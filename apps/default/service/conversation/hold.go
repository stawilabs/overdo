package conversation

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/pitabwire/util"
)

const (
	// turnLease is how long an attempt may go on without renewing what it
	// holds; after that another may take over. The queue's ack_wait is longer.
	turnLease = 3 * time.Minute

	defaultRetryFor = 30 * time.Second
	firstRetryPause = 200 * time.Millisecond
	maxRetryPause   = 2 * time.Second
)

var (
	errTurnLeased    = errors.New("another delivery is working on this turn")
	errPersonClaimed = errors.New("another message of this person is being worked on")
)

// hold is what one attempt holds exclusively: the turns it works on and, once
// claimed, the person. Every write that could undo someone else's is made
// conditional on it.
type hold struct {
	userID       string
	messageID    string
	claimedUntil time.Time            // zero until the person is claimed
	leases       map[string]time.Time // message id -> end of its lease
}

// clock returns the time as the database keeps it, since leases are matched exactly.
func (h *inboundHandler) clock() time.Time {
	return h.Now().UTC().Truncate(time.Microsecond)
}

// claimPerson makes this the only message of the person being worked on.
func (h *inboundHandler) claimPerson(ctx context.Context, hd *hold) error {
	now := h.clock()
	until := now.Add(turnLease)
	ok, err := h.States.Claim(ctx, hd.userID, hd.messageID, now, until)
	if err != nil {
		return err
	}
	if !ok {
		return errPersonClaimed
	}
	hd.claimedUntil = until
	return nil
}

// renew extends everything in hd, or fails when any of it was lost. It comes
// before each model call, as a turn with two slow ones outlasts a single lease.
func (h *inboundHandler) renew(ctx context.Context, hd *hold) error {
	until := h.clock().Add(turnLease)
	for _, id := range slices.Collect(maps.Keys(hd.leases)) {
		if err := h.Turns.RenewLease(ctx, id, hd.leases[id], until); err != nil {
			return err
		}
		hd.leases[id] = until
	}
	if err := h.States.RenewClaim(ctx, hd.userID, hd.messageID, hd.claimedUntil, until); err != nil {
		return err
	}
	hd.claimedUntil = until
	return nil
}

// release gives up hd so that another attempt can start at once. When it
// fails, or the process dies, the leases run out instead.
func (h *inboundHandler) release(ctx context.Context, hd *hold) {
	for id, until := range hd.leases {
		if err := h.Turns.ReleaseLease(ctx, id, until); err != nil {
			util.Log(ctx).WithError(err).Warn("could not release a turn", "message_id", id)
		}
	}
	if hd.claimedUntil.IsZero() {
		return
	}
	if err := h.States.ReleaseClaim(ctx, hd.userID, hd.messageID, hd.claimedUntil); err != nil {
		util.Log(ctx).WithError(err).Warn("could not release a conversation", "message_id", hd.messageID)
	}
}

// retry runs attempt until it succeeds, for up to RetryFor after it first
// failed. That rides out what passes quickly: the person's previous message
// still being worked on, a lost race, a dropped connection, a notification
// service that is restarting. Anything longer is left to the queue.
func (h *inboundHandler) retry(ctx context.Context, messageID string, attempt func() error) error {
	var giveUpAt time.Time
	for pause := firstRetryPause; ; pause = min(pause+pause, maxRetryPause) {
		err := attempt()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if giveUpAt.IsZero() {
			giveUpAt = time.Now().Add(h.RetryFor)
		}
		wait := firstRetryPause + rand.N(pause) //nolint:gosec // retry jitter, not security
		if time.Now().Add(wait).After(giveUpAt) {
			return err
		}
		util.Log(ctx).WithError(err).Debug("trying a message again", "message_id", messageID)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}
