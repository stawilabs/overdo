package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/pitabwire/util"
	"google.golang.org/protobuf/proto"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// Headers the notification service puts on an inbound message (its
// pkg/constants). They carry the tenancy of the notification itself; the
// lowercase claim headers beside them describe the publishing service.
const (
	headerTenantID    = "X-TENANT_ID"
	headerPartitionID = "X-PARTITION_ID"
)

const (
	// catchUpWindow is how far behind a message an earlier one may be to still
	// be finished before it.
	catchUpWindow = 10 * time.Minute
	// contextTurns is how many earlier exchanges the interpreter is shown.
	contextTurns     = 8
	maxRecentChars   = 500
	maxMessageIDSize = 100
	maxUserIDSize    = 50

	// Turn intents that are not something the person asked for. A deferred
	// turn uses models.TurnDeferred.
	intentOverQuota = "over_quota"
	intentSlowDown  = "slow_down"
	intentGivenUp   = "given_up"
	intentBurst     = "burst"
)

var errTenancySkipped = errors.New("tenancy checks are disabled on this delivery")

// Interpreter reads what a message asks for. Its only failure is the model's.
type Interpreter interface {
	Interpret(ctx context.Context, input *business.InterpretInput) (*business.Intent, error)
}

// InboundDeps is what the inbound handler works with.
type InboundDeps struct {
	Conversations repository.ConversationRepository
	Turns         repository.TurnRepository
	States        repository.StateRepository
	Usage         repository.LLMUsageRepository

	Goals       *business.GoalService
	Coach       *business.CoachService
	Reviews     *business.ReviewService
	Preferences *business.PreferencesService
	Interpreter Interpreter
	Messenger   Messenger
	Planner     *Planner
	// Calendar is nil when no calendar can be connected.
	Calendar *business.CalendarService

	// Routes lists the channels Overdo can send on.
	Routes map[string]string
	// DefaultChannel is used for a person whose channel has no route.
	DefaultChannel string
	// Partitions lists the "<tenant>/<partition>" pairs messages are accepted from.
	Partitions []string
	// InboundLimit caps a person's messages per InboundWindow.
	InboundLimit  int
	InboundWindow time.Duration
	// DailyLLMCalls is the per-person model quota; 0 disables it.
	DailyLLMCalls int
	// RetryFor is how long one delivery keeps trying past a short problem before
	// it goes back to the queue; 0 means 30 seconds.
	RetryFor time.Duration
	// GiveUpAfter is how long after it was first seen a message that fails is
	// given up; 0 means 6 hours.
	GiveUpAfter time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type inboundHandler struct {
	InboundDeps

	partitions map[string]bool
}

// NewInboundHandler returns the queue worker that answers what people write.
//
// Delivery is at least once, and every step can be repeated: a turn row per
// message id, leased to one delivery at a time; the understood plan stored
// before it is applied; business effects keyed by the message id; and the
// reply stored, with its id, before it is sent.
//
// A person's messages are worked on one at a time, each against the result of
// the one before, including one that a crash left half done.
func NewInboundHandler(deps InboundDeps) queue.SubscribeWorker {
	if deps.RetryFor == 0 {
		deps.RetryFor = defaultRetryFor
	}
	if deps.GiveUpAfter == 0 {
		deps.GiveUpAfter = defaultGiveUpAfter
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	partitions := make(map[string]bool, len(deps.Partitions))
	for _, p := range deps.Partitions {
		partitions[strings.TrimSpace(p)] = true
	}
	return &inboundHandler{InboundDeps: deps, partitions: partitions}
}

// Handle answers one inbound notification. A nil return acknowledges it; an
// error has it redelivered.
func (h *inboundHandler) Handle(ctx context.Context, headers map[string]string, body []byte) error {
	// A context that skips tenancy checks cannot be made safe again, so nothing
	// may run on it. QueueTrustOptions keep this from happening.
	if security.IsTenancyChecksOnClaimSkipped(ctx) {
		util.Log(ctx).Error("refusing an inbound message: tenancy checks are disabled")
		return errTenancySkipped
	}

	n := &notificationv1.Notification{}
	if err := proto.Unmarshal(body, n); err != nil {
		countGivenUp(ctx, "undecodable")
		return fmt.Errorf("inbound notification: %w", queue.ErrDecode)
	}
	messageID, userID := n.GetId(), n.GetSource().GetProfileId()
	if n.GetOutBound() || messageID == "" || userID == "" ||
		len(messageID) > maxMessageIDSize || len(userID) > maxUserIDSize {
		util.Log(ctx).Info("dropped a notification that is not an inbound message from a known person",
			"message_id", messageID)
		countGivenUp(ctx, "unaddressed")
		return nil
	}
	tenantID, partitionID := headers[headerTenantID], headers[headerPartitionID]
	if !h.partitions[tenantID+"/"+partitionID] {
		util.Log(ctx).Warn("dropped an inbound message from a partition conversations do not run in",
			"message_id", messageID, "tenant_id", tenantID, "partition_id", partitionID)
		countGivenUp(ctx, "partition")
		return nil
	}

	ctx = actAs(ctx, userID, tenantID, partitionID)
	m := &inbound{id: messageID, userID: userID, channel: n.GetType(), text: cleanText(n.GetData())}
	hd := &hold{userID: userID, messageID: messageID, arrived: time.Now(), leases: map[string]time.Time{}}
	defer h.release(ctx, hd, true)
	err := retry(ctx, h.RetryFor, messageID, func() error { return h.handleTurn(ctx, hd, m) })
	if err != nil && ctx.Err() == nil && !waits(err) && hd.turn != nil &&
		time.Since(hd.turn.CreatedAt) > h.GiveUpAfter {
		err = h.giveUp(ctx, hd, err)
	}
	countReturned(ctx, hd.turn, err)
	return err
}

// giveUp ends a turn that has failed with why for too long. A message that waits for
// another try counts as in hand on the queue, so a few that never succeed would keep
// everyone's from being delivered. The person is told, unless telling them is what fails.
func (h *inboundHandler) giveUp(ctx context.Context, hd *hold, why error) error {
	turn := hd.turn
	if turn.Status == models.TurnReceived {
		if err := h.markApplied(ctx, hd, turn, intentGivenUp, givenUpText); err != nil {
			return errors.Join(why, err)
		}
	}
	if turn.Intent != intentGivenUp || h.reply(ctx, turn) != nil {
		err := h.Turns.MarkStatus(ctx, turn.MessageID, models.TurnRefused)
		if err != nil && !errors.Is(err, repository.ErrConflict) {
			return errors.Join(why, err)
		}
		if err == nil {
			countTurn(ctx, turn, models.TurnRefused)
		}
	}
	util.Log(ctx).WithError(why).Error("gave up a message that kept failing", "message_id", turn.MessageID)
	countGivenUp(ctx, "failing")
	return nil
}

// inbound is one delivery of a message.
type inbound struct{ id, userID, channel, text string }

// actAs makes ctx carry the person as the caller, in the given tenancy and
// with no roles, in each of the places Frame's queue consumer sets.
func actAs(ctx context.Context, userID, tenantID, partitionID string) context.Context {
	claims := &security.AuthenticationClaims{TenantID: tenantID, PartitionID: partitionID, ProfileID: userID}
	ctx = claims.ClaimsToContext(ctx, security.WithoutInternalTenancySkip())
	ctx = util.SetTenancy(ctx, claims)
	return tenancy.WithClaims(ctx, tenancy.ClaimsFromAuth(ctx, claims, tenancy.WithHonorInternalSkip(false)))
}

// handleTurn is one attempt at m. A later one picks up where it got to.
func (h *inboundHandler) handleTurn(ctx context.Context, hd *hold, m *inbound) error {
	turn, err := h.takeTurn(ctx, hd, m)
	if err != nil {
		return err
	}
	hd.turn = turn
	if turn.Status == models.TurnReceived {
		err = h.process(ctx, hd, turn, m.text)
		h.release(ctx, hd, false)
		if err != nil {
			return err
		}
	}
	if turn.Status != models.TurnApplied {
		return nil // answered before, or dropped
	}
	if err = h.reply(ctx, turn); err != nil {
		return err
	}
	if hd.conv != nil {
		planExisting(ctx, h.Conversations, h.Planner, hd.conv)
	}
	return nil
}

// takeTurn finds or creates m's turn and, when it still has to be applied,
// makes sure this delivery holds its lease.
func (h *inboundHandler) takeTurn(ctx context.Context, hd *hold, m *inbound) (*models.Turn, error) {
	now := h.clock()
	until := now.Add(turnLease)
	turn, err := h.Turns.Get(ctx, m.id)
	if repository.IsNotFound(err) {
		var created bool
		turn, created, err = h.Turns.Insert(ctx, &models.Turn{
			MessageID: m.id, UserID: m.userID, Channel: knownChannel(h.Routes, m.channel), LeasedUntil: until,
			Intent: silenceKind(m.text),
		})
		if created {
			hd.fresh = true
			recordLag(ctx, m.id)
			hd.leases[m.id] = until
			return turn, nil
		}
	}
	if err != nil || turn.Status != models.TurnReceived {
		return turn, err
	}
	if _, ok := hd.leases[m.id]; ok {
		err = h.renew(ctx, hd)
		if errors.Is(err, repository.ErrLeaseLost) {
			delete(hd.leases, m.id)
		}
		return turn, err
	}
	taken, err := h.Turns.TakeLease(ctx, m.id, now, turnLease)
	if err != nil {
		return nil, err
	}
	if !taken {
		return nil, errTurnLeased
	}
	hd.leases[m.id] = until
	// Read again under the lease: the previous holder may have stored a plan.
	return h.Turns.Get(ctx, m.id)
}

// process applies turn, after anything the person wrote before it that was
// understood but never finished.
func (h *inboundHandler) process(ctx context.Context, hd *hold, turn *models.Turn, text string) error {
	silence := silenceKind(text)
	if len(turn.Plan) == 0 {
		sent, err := h.Turns.CountUpTo(ctx, turn, h.InboundWindow)
		if err != nil {
			return err
		}
		// Asking for silence is heard however much they wrote.
		if sent > int64(h.InboundLimit) && silence != business.IntentStop {
			return h.slowDown(ctx, hd, turn)
		}
	}
	surplus, err := h.awaitTurn(ctx, hd, turn, silence)
	if err != nil {
		return err
	}
	if surplus {
		return h.closeSurplus(ctx, hd, turn, silence != "")
	}
	if err = h.claimPerson(ctx, hd); err != nil {
		return err
	}
	earlier, err := h.Turns.UnfinishedBefore(ctx, turn, catchUpWindow)
	if err != nil {
		return err
	}
	for _, e := range earlier {
		if err = h.finish(ctx, hd, e); err != nil {
			return err
		}
	}
	return h.apply(ctx, hd, turn, text)
}

// finish completes an earlier turn whose own delivery was cut short.
func (h *inboundHandler) finish(ctx context.Context, hd *hold, turn *models.Turn) error {
	now := h.clock()
	taken, err := h.Turns.TakeLease(ctx, turn.MessageID, now, turnLease)
	if err != nil {
		return err
	}
	if !taken {
		return errTurnLeased
	}
	hd.leases[turn.MessageID] = now.Add(turnLease)
	if err = h.apply(ctx, hd, turn, ""); err != nil {
		return err
	}
	// Its own redelivery sends the reply if this does not.
	if err = h.reply(ctx, turn); err != nil {
		util.Log(ctx).WithError(err).Warn("could not send an earlier reply", "message_id", turn.MessageID)
	}
	return nil
}

// apply works out what the message asks for, does it, and stores the reply on
// the turn, which it leaves applied. It runs with the turn leased and the
// person claimed.
func (h *inboundHandler) apply(ctx context.Context, hd *hold, turn *models.Turn, text string) error {
	var p *plan
	if len(turn.Plan) > 0 {
		if err := json.Unmarshal(turn.Plan, &p); err != nil {
			return fmt.Errorf("decode turn plan: %w", err)
		}
		text = p.Text
	}
	// Doing an old message now could undo what a newer one did.
	idle := []string{models.TurnDeferred, intentSlowDown, intentOverQuota, intentBurst}
	if silenceKind(text) == business.IntentStop {
		// Only what ends a silence says that this one is not wanted any more.
		idle = append(idle, business.KindsBesides(business.IntentResume, business.IntentPause)...)
	}
	late, err := h.Turns.NewerApplied(ctx, turn, idle...)
	if err != nil {
		return err
	}
	if late {
		return h.markApplied(ctx, hd, turn, models.TurnDeferred, skippedText(text))
	}

	conv, err := openConversation(ctx, h.Conversations, h.DefaultChannel, turn.UserID, turn.Channel)
	if err != nil {
		return err
	}
	hd.conv = conv
	r, err := h.newRequest(ctx, conv, text)
	if err != nil {
		return err
	}
	r.messageID, r.seen = turn.MessageID, seenAt(hd)
	if p == nil {
		if p, err = h.understand(ctx, hd, r, turn); err != nil {
			return err
		}
	}
	r.plan = p

	// Most intents call the model once; nothing may happen without the hold.
	if err = h.renew(ctx, hd); err != nil {
		return err
	}
	turnCtx := business.WithTurnKey(ctx, turn.MessageID, turn.CreatedAt)
	out, err := h.dispatch(turnCtx, r)
	if !p.Model && business.UsedModel(turnCtx) {
		p.Model = true
		if saveErr := h.savePlan(ctx, hd, turn, p); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	if err != nil {
		if out = explain(ctx, err, r.title(p.GoalID)); out == nil {
			return err
		}
	}
	if err = h.remember(ctx, hd, turn, text, out); err != nil {
		return err
	}
	intent := p.Intent.Kind
	if out.deferred {
		intent = models.TurnDeferred
	}
	return h.markApplied(ctx, hd, turn, intent, out.text)
}

// markApplied stores the reply under a new id, which every send then reuses.
func (h *inboundHandler) markApplied(
	ctx context.Context,
	hd *hold,
	turn *models.Turn,
	intent, text string,
) error {
	replyID := util.IDString()
	err := h.Turns.MarkApplied(ctx, turn.MessageID, hd.leases[turn.MessageID], intent, replyID, text)
	if err != nil {
		return err
	}
	delete(hd.leases, turn.MessageID)
	turn.Status, turn.Intent, turn.ReplyMessageID, turn.ReplyText = models.TurnApplied, intent, replyID, text
	return nil
}

// reply sends an applied turn's stored reply and closes the turn. A reply that
// can never be delivered closes it too.
func (h *inboundHandler) reply(ctx context.Context, turn *models.Turn) error {
	channel := turn.Channel
	if channel == "" {
		// The message came over a channel Overdo cannot send on.
		conv, err := h.Conversations.Get(ctx, turn.UserID)
		if err != nil && !repository.IsNotFound(err) {
			return err
		}
		if conv != nil {
			channel = conv.Channel
		}
	}
	text, err := h.withLinks(ctx, turn)
	if err != nil {
		return err
	}
	err = h.Messenger.Send(ctx, turn.UserID, channel, turn.ReplyMessageID, turn.MessageID, text)
	status := models.TurnReplied
	switch {
	case errors.Is(err, ErrRefused):
		util.Log(ctx).Error("the notification service refused a reply; it will not be sent again",
			"message_id", turn.MessageID, "reply_message_id", turn.ReplyMessageID)
		status = models.TurnRefused
	case err != nil:
		return fmt.Errorf("send reply: %w", err)
	case turn.Intent == models.TurnDeferred:
		status = models.TurnDeferred
	}
	err = h.Turns.MarkStatus(ctx, turn.MessageID, status)
	if err != nil && !errors.Is(err, repository.ErrConflict) {
		return err
	}
	// A conflict means another delivery already closed the turn.
	if err == nil {
		countTurn(ctx, turn, status)
		if status != models.TurnRefused {
			recordReply(ctx, turn)
		}
	}
	util.Log(ctx).Info("conversation turn closed",
		"message_id", turn.MessageID, "intent", turn.Intent, "status", status)
	return nil
}

// slowDown answers a person over the inbound limit once per window and drops
// the rest of what they send.
func (h *inboundHandler) slowDown(ctx context.Context, hd *hold, turn *models.Turn) error {
	first, err := h.Conversations.ClaimSlowdown(ctx, turn.UserID, turn.MessageID, h.Now(), h.InboundWindow)
	if err != nil {
		return err
	}
	if first {
		return h.markApplied(ctx, hd, turn, intentSlowDown, slowDownText)
	}
	return h.drop(ctx, turn)
}

// closeSurplus closes one message too many. The first of a burst says so, at once
// and before the answers to those that wait. A repeated stop or resume needs no
// words: the one that waits does what it asks for.
func (h *inboundHandler) closeSurplus(ctx context.Context, hd *hold, turn *models.Turn, repeated bool) error {
	if repeated {
		return h.drop(ctx, turn)
	}
	// It may be about their first messages ever.
	if _, err := openConversation(ctx, h.Conversations, h.DefaultChannel, turn.UserID, turn.Channel); err != nil {
		return err
	}
	// Dated a window back, so that it does not stand for the notice of slowDown.
	first, err := h.Conversations.ClaimSlowdown(
		ctx, turn.UserID, turn.MessageID, h.Now().Add(-h.InboundWindow), burstWindow)
	if err != nil {
		return err
	}
	if first {
		return h.markApplied(ctx, hd, turn, intentBurst, burstText)
	}
	turn.Intent = intentBurst
	return h.drop(ctx, turn)
}

// drop closes a turn without a reply.
func (h *inboundHandler) drop(ctx context.Context, turn *models.Turn) error {
	if err := h.Turns.MarkStatus(ctx, turn.MessageID, models.TurnDropped); err != nil {
		return err
	}
	turn.Status = models.TurnDropped
	countTurn(ctx, turn, models.TurnDropped)
	return nil
}

// request is one turn's view of the person.
type request struct {
	userID string
	text   string
	now    time.Time
	// messageID is the message's, and seen when Overdo first saw it.
	messageID string
	seen      time.Time
	conv      *models.Conversation
	prefs     *models.UserPreferences
	goals     []*models.Goal // open goals (active or paused), newest first
	plan      *plan
}

func (h *inboundHandler) newRequest(
	ctx context.Context,
	conv *models.Conversation,
	text string,
) (*request, error) {
	prefs, err := h.Preferences.GetOrCreate(ctx, conv.UserID)
	if err != nil {
		return nil, err
	}
	all, err := h.Goals.ListGoals(ctx, conv.UserID, "")
	if err != nil {
		return nil, err
	}
	r := &request{userID: conv.UserID, text: text, now: h.Now(), conv: conv, prefs: prefs}
	claims := security.ClaimsFromContext(ctx)
	for _, g := range all {
		// The person is the same in every tenant they belong to, so their goals
		// in another one are theirs too, but not part of this conversation.
		if g.TenantID != claims.GetTenantID() || g.PartitionID != claims.GetPartitionID() {
			continue
		}
		if g.Status == models.GoalStatusActive || g.Status == models.GoalStatusPaused {
			r.goals = append(r.goals, g)
		}
	}
	return r, nil
}

func (r *request) goal(id string) *models.Goal {
	for _, g := range r.goals {
		if g.GetID() == id {
			return g
		}
	}
	return nil
}

func (r *request) title(id string) string {
	if g := r.goal(id); g != nil {
		return g.Title
	}
	return ""
}

// understand interprets the message and stores the resulting plan.
func (h *inboundHandler) understand(
	ctx context.Context,
	hd *hold,
	r *request,
	turn *models.Turn,
) (*plan, error) {
	state, err := h.States.Get(ctx, r.userID)
	if err != nil {
		return nil, err
	}
	intent, interpreted, err := h.interpret(ctx, hd, r, state)
	if err != nil {
		return nil, err
	}
	p := resolve(r, state, intent)
	p.Text, p.Model = r.text, interpreted
	return p, h.savePlan(ctx, hd, turn, p)
}

func (h *inboundHandler) savePlan(ctx context.Context, hd *hold, turn *models.Turn, p *plan) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode turn plan: %w", err)
	}
	if err = h.Turns.SavePlan(ctx, turn.MessageID, hd.leases[turn.MessageID], raw); err != nil {
		return err
	}
	turn.Plan = raw
	return nil
}

// interpret reads the message: simple replies directly, the rest with one
// model call counted against the person's quota. It reports whether it made one.
func (h *inboundHandler) interpret(
	ctx context.Context,
	hd *hold,
	r *request,
	state *models.ConversationState,
) (*business.Intent, bool, error) {
	if r.text == "" {
		return business.Unclear(textOnlyText), false, nil
	}
	awaiting, unfinished := strings.TrimSuffix(state.Awaiting, askedAgain), false
	if awaiting == awaitingMinutesOpen {
		awaiting, unfinished = awaitingMinutes, true
	}
	if intent, ok := FastPath(r.text, awaiting); ok {
		if unfinished && intent.Minutes > 0 && !doneRe.MatchString(normalizeReply(r.text)) {
			intent.Completed = false
		}
		return &intent, false, nil
	}

	if err := business.ReserveLLMCall(ctx, h.Usage, r.userID, h.DailyLLMCalls); err != nil {
		if errors.Is(err, business.ErrRateLimited) {
			return &business.Intent{Kind: intentOverQuota}, false, nil
		}
		return nil, false, err
	}
	if awaiting == "" {
		awaiting = "none"
	}
	in := &business.InterpretInput{
		Text: r.text, Awaiting: awaiting, Timezone: r.prefs.Timezone, Now: r.now, Recent: recentTurns(state),
	}
	if awaiting == awaitingAccept || awaiting == awaitingSlot {
		in.Offered = state.OfferedAt
	}
	blocks, err := h.Planner.agreedBlocks(ctx, r.userID)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("reading a message without the agreed times")
	}
	for _, g := range r.goals {
		ref := business.GoalRef{ID: g.GetID(), Title: g.Title}
		if b, ok := blocks[ref.ID]; ok {
			ref.Agreed = &b.Start
		}
		in.Goals = append(in.Goals, ref)
	}
	if err = h.renew(ctx, hd); err != nil {
		return nil, false, err
	}
	intent, err := h.Interpreter.Interpret(ctx, in)
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		util.Log(ctx).WithError(err).Warn("could not interpret a message")
		return &business.Intent{Kind: models.TurnDeferred}, true, nil
	}
	return intent, true, nil
}

// remember records the exchange and what the coach now waits for. The turn's
// effects have already happened, so losing a race to Start, which may change
// the state at any time, is settled here by saving on top of it. An attempt
// that no longer holds the person saves nothing.
func (h *inboundHandler) remember(
	ctx context.Context,
	hd *hold,
	turn *models.Turn,
	text string,
	out *outcome,
) error {
	var err error
	for range stateSaveTries {
		var state *models.ConversationState
		if state, err = h.States.Get(ctx, turn.UserID); err != nil {
			return err
		}
		state.ClaimedBy, state.ClaimedUntil = hd.messageID, hd.claimedUntil
		turnTo(state, out.next)
		if state.Turns, err = addExchange(state.Turns, exchange{
			MessageID: turn.MessageID, User: truncate(text, maxRecentChars), Overdo: truncate(out.text, maxRecentChars),
		}); err != nil {
			return err
		}
		err = h.States.SaveClaimed(ctx, state)
		if !errors.Is(err, repository.ErrConflict) || errors.Is(err, repository.ErrLeaseLost) {
			return err
		}
	}
	return err
}

// exchange is one message and its reply, as kept in the conversation state.
type exchange struct {
	MessageID string `json:"id"`
	User      string `json:"user"`
	Overdo    string `json:"overdo"`
}

// decodeExchanges reads the exchanges kept in the conversation state.
func decodeExchanges(stored []byte) ([]exchange, error) {
	var all []exchange
	if len(stored) > 0 {
		if err := json.Unmarshal(stored, &all); err != nil {
			return nil, fmt.Errorf("decode recent turns: %w", err)
		}
	}
	return all, nil
}

// hasExchange reports whether messageID is among the stored exchanges.
func hasExchange(stored []byte, messageID string) (bool, error) {
	all, err := decodeExchanges(stored)
	return slices.ContainsFunc(all, func(e exchange) bool { return e.MessageID == messageID }), err
}

// addExchange appends e to the stored exchanges, replacing what an earlier
// delivery of the same message recorded, and keeps the last contextTurns.
func addExchange(stored []byte, e exchange) ([]byte, error) {
	all, err := decodeExchanges(stored)
	if err != nil {
		return nil, err
	}
	kept := make([]exchange, 0, len(all)+1)
	for _, old := range all {
		if old.MessageID != e.MessageID {
			kept = append(kept, old)
		}
	}
	kept = append(kept, e)
	raw, err := json.Marshal(kept[max(0, len(kept)-contextTurns):])
	if err != nil {
		return nil, fmt.Errorf("encode recent turns: %w", err)
	}
	return raw, nil
}

func recentTurns(state *models.ConversationState) []business.TurnSummary {
	all, err := decodeExchanges(state.Turns)
	if err != nil {
		return nil // the context only helps the reading; go on without it
	}
	var out []business.TurnSummary
	for _, e := range all {
		if e.User != "" { // empty when Overdo wrote first
			out = append(out, business.TurnSummary{Role: "user", Text: e.User})
		}
		out = append(out, business.TurnSummary{Role: "overdo", Text: e.Overdo})
	}
	return out
}

// cleanText makes a message storable (Postgres refuses NUL) and bounds it.
func cleanText(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	return truncate(strings.TrimSpace(s), business.MaxMessageChars)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
