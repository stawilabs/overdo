package conversation

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/pitabwire/util"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const (
	// turnLease is how long a delivery may go on without renewing what it
	// holds; after that another may take over. The queue's ack_wait is longer.
	turnLease = appconfig.ConversationTurnLease

	// maxWaiting is how many messages of one person may wait at a time. More are
	// closed, as each that waits keeps a worker busy and a place in the queue.
	maxWaiting = 3
	// burstWindow is how long one notice stands for all that was closed.
	burstWindow = time.Minute

	defaultRetryFor = 30 * time.Second
	// defaultGiveUpAfter outlasts most outages. One that is longer costs the replies
	// of the few messages in hand; the others were not tried yet.
	defaultGiveUpAfter = 6 * time.Hour
	firstRetryPause    = 200 * time.Millisecond
	maxRetryPause      = 2 * time.Second
)

var (
	errTurnLeased    = errors.New("another delivery is working on this turn")
	errPersonClaimed = errors.New("another message of this person is being worked on")
)

// hold is what one delivery holds exclusively: the turns it works on and, once
// claimed, the person. Every write that could undo someone else's is made
// conditional on it. Its own turn it holds between attempts too, which is how
// newer messages see that one is waiting.
type hold struct {
	userID       string
	messageID    string
	arrived      time.Time            // when this delivery began
	claimedUntil time.Time            // zero until the person is claimed
	leases       map[string]time.Time // message id -> end of its lease
	conv         *models.Conversation // as opened by this delivery, nil before
	turn         *models.Turn         // its own, nil before it was read
	fresh        bool                 // this is the first delivery of its turn
	waiting      bool                 // it was found a place among those that wait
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
	if hd.claimedUntil.IsZero() {
		return nil
	}
	if err := h.States.RenewClaim(ctx, hd.userID, hd.messageID, hd.claimedUntil, until); err != nil {
		return err
	}
	hd.claimedUntil = until
	return nil
}

// release gives up the person and the turns in hd, its own only when own is
// set, so that others can go on at once. When it fails, or the process dies,
// the leases run out instead.
func (h *inboundHandler) release(ctx context.Context, hd *hold, own bool) {
	for id, until := range hd.leases {
		if id == hd.messageID && !own {
			continue
		}
		if err := h.Turns.ReleaseLease(ctx, id, until); err != nil {
			util.Log(ctx).WithError(err).Warn("could not release a turn", "message_id", id)
		}
		delete(hd.leases, id)
	}
	if hd.claimedUntil.IsZero() {
		return
	}
	if err := h.States.ReleaseClaim(ctx, hd.userID, hd.messageID, hd.claimedUntil); err != nil {
		util.Log(ctx).WithError(err).Warn("could not release a conversation", "message_id", hd.messageID)
	}
	hd.claimedUntil = time.Time{}
}

// awaitTurn fails while an older message of the person is being worked on or
// waiting, so that they are taken in the order they came. One that nobody is
// working on has no lease and is not waited for.
//
// It reports true for a message that came while enough were waiting. One that waited
// before keeps its place. So does a stop or resume, in place of those right before it.
func (h *inboundHandler) awaitTurn(ctx context.Context, hd *hold, turn *models.Turn, silence string) (bool, error) {
	older, err := h.Turns.ActiveBefore(ctx, turn, h.clock(), catchUpWindow)
	if err != nil || older == 0 {
		return false, err
	}
	if older > maxWaiting && len(turn.Plan) == 0 { // besides these, one is being worked on
		if silence != "" {
			err = h.replaceSilences(ctx, turn)
		} else if !hd.waiting && hd.fresh {
			return true, nil
		}
	}
	hd.waiting = true
	return false, cmp.Or(err, errPersonClaimed)
}

// replaceSilences closes every stop and resume that waits right before turn, which is
// one too. So only the person's last wish waits in excess, however often it changed.
func (h *inboundHandler) replaceSilences(ctx context.Context, turn *models.Turn) error {
	waiting, err := h.Turns.WaitingBefore(ctx, turn, catchUpWindow)
	if err != nil {
		return err
	}
	for _, w := range waiting {
		if w.Intent == "" || len(w.Plan) > 0 { // only stop and resume have an intent so early
			return nil
		}
		if err = h.drop(ctx, w); err != nil && !errors.Is(err, repository.ErrConflict) {
			return err
		}
	}
	return nil
}

// retry runs attempt until it succeeds, for up to retryFor after it first
// failed. That rides out what passes quickly: the person's previous message
// still being worked on, a lost race, a dropped connection, a service that is
// restarting. Anything longer is left to the queue.
func retry(ctx context.Context, retryFor time.Duration, id string, attempt func() error) error {
	var giveUpAt time.Time
	for pause := firstRetryPause; ; pause = min(pause+pause, maxRetryPause) {
		err := attempt()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if giveUpAt.IsZero() {
			giveUpAt = time.Now().Add(retryFor)
		}
		wait := firstRetryPause + rand.N(pause) //nolint:gosec // retry jitter, not security
		var throttled *calendar.ThrottledError
		if errors.As(err, &throttled) {
			wait += throttled.RetryAfter // sooner is pointless
		}
		if time.Now().Add(wait).After(giveUpAt) {
			return err
		}
		util.Log(ctx).WithError(err).Debug("trying a message again", "id", id)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}
