package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"stawi.org/overdo/apps/default/service/models"
)

const (
	columnMessageID    = "message_id"
	columnStatus       = "status"
	columnModifiedAt   = "modified_at"
	columnLeasedUntil  = "leased_until"
	columnClaimedUntil = "claimed_until"
	columnVersion      = "version"
)

// ConversationRepository stores each user's conversation.
type ConversationRepository interface {
	// Get returns the user's conversation or a not-found error.
	Get(ctx context.Context, userID string) (*models.Conversation, error)
	// Upsert creates the conversation, or on an existing one records the
	// channel the user last wrote from. Status, pause and welcome are left
	// alone. c is filled with the stored row.
	Upsert(ctx context.Context, c *models.Conversation) error
	SetChannel(ctx context.Context, userID, channel string) error
	// ClaimWelcomeMessageID stores id as the welcome message id unless one is
	// already stored, and returns the id that is stored: id when this call
	// won, the earlier one otherwise. Concurrent callers all get the same id.
	ClaimWelcomeMessageID(ctx context.Context, userID, id string) (string, error)
	// MarkWelcomeSent records that the welcome was sent. It is a no-op when already recorded.
	MarkWelcomeSent(ctx context.Context, userID string) error
	// MarkTimezoneSet records that the person chose their timezone.
	MarkTimezoneSet(ctx context.Context, userID string) error
	// MarkCheckinsPlanned records that check-ins were planned for the goals the
	// person had before the conversation.
	MarkCheckinsPlanned(ctx context.Context, userID string) error
	// ClaimSlowdown reports whether messageID may carry the one "slow down"
	// reply of the window ending at now. The message that won keeps winning,
	// so its redelivery still replies.
	ClaimSlowdown(ctx context.Context, userID, messageID string, now time.Time, window time.Duration) (bool, error)
	// SetStatus sets the status and, with it, when a pause ends (nil clears it).
	SetStatus(ctx context.Context, userID, status string, pausedUntil *time.Time) error
}

type conversationRepository struct {
	datastore.BaseRepository[*models.Conversation]
}

// NewConversationRepository creates a conversation repository.
func NewConversationRepository(
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
) ConversationRepository {
	return &conversationRepository{
		BaseRepository: datastore.NewBaseRepository[*models.Conversation](
			ctx, dbPool, workMan, func() *models.Conversation { return &models.Conversation{} },
		),
	}
}

func (r *conversationRepository) Get(ctx context.Context, userID string) (*models.Conversation, error) {
	c := &models.Conversation{}
	if err := r.Pool().DB(ctx, false).Where("user_id = ? AND deleted_at IS NULL", userID).First(c).Error; err != nil {
		return nil, fmt.Errorf("get conversation: %w", err)
	}
	return c, nil
}

func (r *conversationRepository) Upsert(ctx context.Context, c *models.Conversation) error {
	db := r.Pool().DB(ctx, false)
	// An empty channel (a send with no known channel) keeps the stored one.
	assign := map[string]any{columnModifiedAt: time.Now()}
	if c.Channel != "" {
		assign["channel"] = c.Channel
	}
	err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: columnUserID}},
		DoUpdates: clause.Assignments(assign),
	}).Create(c).Error
	if err != nil {
		return fmt.Errorf("upsert conversation: %w", err)
	}
	stored, err := r.Get(ctx, c.UserID)
	if err != nil {
		return err
	}
	*c = *stored
	return nil
}

func (r *conversationRepository) SetChannel(ctx context.Context, userID, channel string) error {
	return r.update(ctx, userID, map[string]any{"channel": channel})
}

func (r *conversationRepository) ClaimWelcomeMessageID(ctx context.Context, userID, id string) (string, error) {
	res := r.Pool().DB(ctx, false).Table(models.Conversation{}.TableName()).
		Where("user_id = ? AND welcome_message_id = '' AND deleted_at IS NULL", userID).
		Updates(map[string]any{"welcome_message_id": id, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return "", fmt.Errorf("claim welcome message id: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return id, nil
	}
	c, err := r.Get(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("claim welcome message id: %w", err)
	}
	if c.WelcomeMessageID == "" {
		return "", fmt.Errorf("claim welcome message id: %w", ErrConflict)
	}
	return c.WelcomeMessageID, nil
}

func (r *conversationRepository) MarkWelcomeSent(ctx context.Context, userID string) error {
	now := time.Now()
	res := r.Pool().DB(ctx, false).Table(models.Conversation{}.TableName()).
		Where("user_id = ? AND welcome_sent_at IS NULL AND deleted_at IS NULL", userID).
		Updates(map[string]any{"welcome_sent_at": now, columnModifiedAt: now})
	if res.Error != nil {
		return fmt.Errorf("mark welcome sent: %w", res.Error)
	}
	return nil
}

func (r *conversationRepository) MarkTimezoneSet(ctx context.Context, userID string) error {
	return r.update(ctx, userID, map[string]any{"timezone_set": true})
}

func (r *conversationRepository) MarkCheckinsPlanned(ctx context.Context, userID string) error {
	return r.update(ctx, userID, map[string]any{"checkins_planned_at": time.Now()})
}

func (r *conversationRepository) ClaimSlowdown(
	ctx context.Context,
	userID, messageID string,
	now time.Time,
	window time.Duration,
) (bool, error) {
	res := r.Pool().DB(ctx, false).Table(models.Conversation{}.TableName()).
		Where("user_id = ? AND deleted_at IS NULL", userID).
		Where("slowdown_at IS NULL OR slowdown_at <= ? OR slowdown_message_id = ?", now.Add(-window), messageID).
		Updates(map[string]any{"slowdown_at": now, "slowdown_message_id": messageID, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return false, fmt.Errorf("claim slowdown: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *conversationRepository) SetStatus(
	ctx context.Context,
	userID, status string,
	pausedUntil *time.Time,
) error {
	return r.update(ctx, userID, map[string]any{columnStatus: status, "paused_until": pausedUntil})
}

func (r *conversationRepository) update(ctx context.Context, userID string, set map[string]any) error {
	set[columnModifiedAt] = time.Now()
	res := r.Pool().DB(ctx, false).Table(models.Conversation{}.TableName()).
		Where("user_id = ? AND deleted_at IS NULL", userID).Updates(set)
	if res.Error != nil {
		return fmt.Errorf("update conversation: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("update conversation: %w", gorm.ErrRecordNotFound)
	}
	return nil
}

// TurnRepository stores inbound turns and arbitrates who may process one.
type TurnRepository interface {
	// Insert stores a new turn. When the message already has one, it returns
	// that turn with created false and stores nothing.
	Insert(ctx context.Context, t *models.Turn) (existing *models.Turn, created bool, err error)
	// Get returns the message's turn or a not-found error.
	Get(ctx context.Context, messageID string) (*models.Turn, error)
	// TakeLease claims a received turn for lease from now. It reports false
	// when the turn is not received or another worker's lease is still running.
	TakeLease(ctx context.Context, messageID string, now time.Time, lease time.Duration) (bool, error)
	// RenewLease moves the end of the lease from leasedUntil to until. Like
	// every write under a lease it returns ErrLeaseLost when that lease is no
	// longer the current one.
	RenewLease(ctx context.Context, messageID string, leasedUntil, until time.Time) error
	// ReleaseLease ends the lease that runs until leasedUntil, so the next
	// delivery can start at once. Any other lease is left alone.
	ReleaseLease(ctx context.Context, messageID string, leasedUntil time.Time) error
	// SavePlan stores what a received turn asks for, under the lease that runs
	// until leasedUntil.
	SavePlan(ctx context.Context, messageID string, leasedUntil time.Time, plan []byte) error
	// MarkApplied records the outcome of a received turn, under the lease that
	// runs until leasedUntil.
	MarkApplied(ctx context.Context, messageID string, leasedUntil time.Time, intent, replyID, replyText string) error
	// MarkStatus moves a turn to status. Replied and dropped turns never change and
	// an applied one only becomes replied, refused, or deferred when its intent
	// is TurnDeferred; otherwise it returns ErrConflict.
	MarkStatus(ctx context.Context, messageID, status string) error
	// CountUpTo counts the user's turns in the window that ends with t, t
	// included. Later turns do not count, so a redelivery gets the same answer.
	CountUpTo(ctx context.Context, t *models.Turn, window time.Duration) (int64, error)
	// ActiveBefore counts the user's unapplied turns from the window before t
	// whose lease still runs: those being worked on or waiting. Turns are
	// ordered by arrival here and below.
	ActiveBefore(ctx context.Context, t *models.Turn, now time.Time, window time.Duration) (int64, error)
	// FollowsWaiting reports whether the latest of those unapplied turns, active or
	// not, is active and was stored with intent.
	FollowsWaiting(
		ctx context.Context,
		t *models.Turn,
		intent string,
		now time.Time,
		window time.Duration,
	) (bool, error)
	// UnfinishedBefore returns the user's turns from the window before t that
	// were understood but not applied, oldest first. Only turns of t's tenancy
	// count, as the caller acts in that one.
	UnfinishedBefore(ctx context.Context, t *models.Turn, window time.Duration) ([]*models.Turn, error)
	// NewerApplied reports whether a turn of the user's that came after t has
	// been applied, or may have been: it has a plan, and died before it was
	// marked. Turns with one of the idle intents did nothing and do not count.
	NewerApplied(ctx context.Context, t *models.Turn, idle ...string) (bool, error)
}

type turnRepository struct {
	datastore.BaseRepository[*models.Turn]
}

// NewTurnRepository creates a turn repository.
func NewTurnRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) TurnRepository {
	return &turnRepository{
		BaseRepository: datastore.NewBaseRepository[*models.Turn](
			ctx, dbPool, workMan, func() *models.Turn { return &models.Turn{} },
		),
	}
}

func (r *turnRepository) Insert(ctx context.Context, t *models.Turn) (*models.Turn, bool, error) {
	if t.Status == "" {
		t.Status = models.TurnReceived
	}
	res := r.Pool().DB(ctx, false).Clauses(clause.OnConflict{DoNothing: true}).Create(t)
	if res.Error != nil {
		return nil, false, fmt.Errorf("insert turn: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return t, true, nil
	}
	existing, err := r.Get(ctx, t.MessageID)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

func (r *turnRepository) Get(ctx context.Context, messageID string) (*models.Turn, error) {
	t := &models.Turn{}
	err := r.Pool().DB(ctx, false).Where("message_id = ? AND deleted_at IS NULL", messageID).First(t).Error
	if err != nil {
		return nil, fmt.Errorf("get turn: %w", err)
	}
	return t, nil
}

func (r *turnRepository) TakeLease(
	ctx context.Context,
	messageID string,
	now time.Time,
	lease time.Duration,
) (bool, error) {
	res := r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()).
		Where("message_id = ? AND status = ? AND leased_until < ? AND deleted_at IS NULL",
			messageID, models.TurnReceived, now).
		Updates(map[string]any{columnLeasedUntil: now.Add(lease), columnModifiedAt: now})
	if res.Error != nil {
		return false, fmt.Errorf("take turn lease: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *turnRepository) RenewLease(ctx context.Context, messageID string, leasedUntil, until time.Time) error {
	res := r.underLease(ctx, messageID, leasedUntil).
		Updates(map[string]any{columnLeasedUntil: until, columnModifiedAt: time.Now()})
	return held("renew turn lease", res)
}

// held returns the error of a write that is conditional on a lease or claim.
func held(op string, res *gorm.DB) error {
	if res.Error != nil {
		return fmt.Errorf("%s: %w", op, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%s: %w", op, ErrLeaseLost)
	}
	return nil
}

func (r *turnRepository) ReleaseLease(ctx context.Context, messageID string, leasedUntil time.Time) error {
	if err := r.underLease(ctx, messageID, leasedUntil).
		Updates(map[string]any{columnLeasedUntil: time.Unix(0, 0), columnModifiedAt: time.Now()}).Error; err != nil {
		return fmt.Errorf("release turn lease: %w", err)
	}
	return nil
}

func (r *turnRepository) SavePlan(
	ctx context.Context,
	messageID string,
	leasedUntil time.Time,
	plan []byte,
) error {
	res := r.underLease(ctx, messageID, leasedUntil).
		Updates(map[string]any{"plan": datatypes.JSON(plan), columnModifiedAt: time.Now()})
	return held("save turn plan", res)
}

// underLease selects the received turn while the lease until leasedUntil is the current one.
func (r *turnRepository) underLease(ctx context.Context, messageID string, leasedUntil time.Time) *gorm.DB {
	return r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()).
		Where("message_id = ? AND status = ? AND leased_until = ? AND deleted_at IS NULL",
			messageID, models.TurnReceived, leasedUntil)
}

func (r *turnRepository) MarkApplied(
	ctx context.Context,
	messageID string,
	leasedUntil time.Time,
	intent, replyID, replyText string,
) error {
	res := r.underLease(ctx, messageID, leasedUntil).
		Updates(map[string]any{
			columnStatus:       models.TurnApplied,
			"intent":           intent,
			"reply_message_id": replyID,
			"reply_text":       replyText,
			columnModifiedAt:   time.Now(),
		})
	return held("mark turn applied", res)
}

func (r *turnRepository) MarkStatus(ctx context.Context, messageID, status string) error {
	// A replied or dropped turn is final; an applied one ends by its reply.
	db := r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()).
		Where("message_id = ? AND deleted_at IS NULL", messageID)
	open := []string{models.TurnReceived, models.TurnDeferred}
	switch status {
	case models.TurnReplied:
		db = db.Where("status IN ?", append(open, models.TurnApplied))
	case models.TurnRefused:
		db = db.Where("status = ?", models.TurnApplied)
	case models.TurnDeferred:
		db = db.Where("status = ? OR (status = ? AND intent = ?)",
			models.TurnReceived, models.TurnApplied, models.TurnDeferred)
	default:
		db = db.Where("status IN ?", open)
	}
	res := db.Updates(map[string]any{columnStatus: status, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return fmt.Errorf("mark turn %s: %w", status, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("mark turn %s: %w", status, ErrConflict)
	}
	return nil
}

func (r *turnRepository) CountUpTo(ctx context.Context, t *models.Turn, window time.Duration) (int64, error) {
	var n int64
	err := r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()).
		Where("user_id = ? AND created_at >= ? AND seq <= ? AND deleted_at IS NULL",
			t.UserID, t.CreatedAt.Add(-window), t.Seq).Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("count turns: %w", err)
	}
	return n, nil
}

func (r *turnRepository) ActiveBefore(
	ctx context.Context,
	t *models.Turn,
	now time.Time,
	window time.Duration,
) (int64, error) {
	var n int64
	err := before(r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()), t, window).
		Where("leased_until >= ?", now).Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("count active turns: %w", err)
	}
	return n, nil
}

func (r *turnRepository) FollowsWaiting(
	ctx context.Context,
	t *models.Turn,
	intent string,
	now time.Time,
	window time.Duration,
) (bool, error) {
	var last []*models.Turn
	err := before(r.Pool().DB(ctx, false), t, window).Order("seq DESC").Limit(1).Find(&last).Error
	if err != nil {
		return false, fmt.Errorf("find the turn before: %w", err)
	}
	return len(last) == 1 && last[0].Intent == intent && !last[0].LeasedUntil.Before(now), nil
}

// before selects the user's unapplied turns from the window before t.
func before(db *gorm.DB, t *models.Turn, window time.Duration) *gorm.DB {
	return db.Where("user_id = ? AND seq < ? AND created_at >= ? AND status = ? AND deleted_at IS NULL",
		t.UserID, t.Seq, t.CreatedAt.Add(-window), models.TurnReceived)
}

func (r *turnRepository) UnfinishedBefore(
	ctx context.Context,
	t *models.Turn,
	window time.Duration,
) ([]*models.Turn, error) {
	var turns []*models.Turn
	err := before(r.Pool().DB(ctx, false), t, window).
		Where("plan IS NOT NULL").
		Where("tenant_id = ? AND partition_id = ?", t.TenantID, t.PartitionID).
		Order("seq").Find(&turns).Error
	if err != nil {
		return nil, fmt.Errorf("find unfinished turns: %w", err)
	}
	return turns, nil
}

func (r *turnRepository) NewerApplied(ctx context.Context, t *models.Turn, idle ...string) (bool, error) {
	db := r.Pool().DB(ctx, false).Table(models.Turn{}.TableName()).
		Where("user_id = ? AND seq > ? AND deleted_at IS NULL", t.UserID, t.Seq).
		Where("status IN ? OR (status = ? AND plan IS NOT NULL)",
			[]string{models.TurnApplied, models.TurnReplied, models.TurnRefused}, models.TurnReceived)
	if len(idle) > 0 {
		db = db.Where("intent NOT IN ?", idle)
	}
	var n int64
	if err := db.Count(&n).Error; err != nil {
		return false, fmt.Errorf("look for newer turns: %w", err)
	}
	return n > 0, nil
}

// StateRepository stores each conversation's working state.
type StateRepository interface {
	// Get returns the user's state or a not-found error.
	Get(ctx context.Context, userID string) (*models.ConversationState, error)
	// Save inserts a state that does not exist yet, or updates the existing
	// one provided s still carries the version it was read at. It returns
	// ErrConflict when another writer got there first, and advances s.Version on success.
	Save(ctx context.Context, s *models.ConversationState) error

	// Claim gives messageID the person until the given time, so that one message
	// of theirs is worked on at a time. It reports false while another claim
	// runs. The state is created when there is none yet.
	Claim(ctx context.Context, userID, messageID string, now, until time.Time) (bool, error)
	// RenewClaim moves the end of messageID's claim from claimedUntil to until.
	// It returns ErrLeaseLost when that claim is no longer the current one.
	RenewClaim(ctx context.Context, userID, messageID string, claimedUntil, until time.Time) error
	// ReleaseClaim ends messageID's claim. Any other claim is left alone.
	ReleaseClaim(ctx context.Context, userID, messageID string, claimedUntil time.Time) error
	// SaveClaimed is Save for the holder of the claim s carries: without the
	// claim it writes nothing and returns ErrLeaseLost.
	SaveClaimed(ctx context.Context, s *models.ConversationState) error
}

type stateRepository struct {
	datastore.BaseRepository[*models.ConversationState]
}

// NewStateRepository creates a conversation state repository.
func NewStateRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) StateRepository {
	return &stateRepository{
		BaseRepository: datastore.NewBaseRepository[*models.ConversationState](
			ctx, dbPool, workMan, func() *models.ConversationState { return &models.ConversationState{} },
		),
	}
}

func (r *stateRepository) Get(ctx context.Context, userID string) (*models.ConversationState, error) {
	s := &models.ConversationState{}
	if err := r.Pool().DB(ctx, false).Where("user_id = ? AND deleted_at IS NULL", userID).First(s).Error; err != nil {
		return nil, fmt.Errorf("get conversation state: %w", err)
	}
	return s, nil
}

func (r *stateRepository) Save(ctx context.Context, s *models.ConversationState) error {
	db := r.Pool().DB(ctx, false)
	if s.ID == "" {
		if len(s.Turns) == 0 {
			s.Turns = []byte("[]")
		}
		if err := db.Create(s).Error; err != nil {
			if IsUniqueViolation(err) {
				return fmt.Errorf("save conversation state: %w", ErrConflict)
			}
			return fmt.Errorf("save conversation state: %w", err)
		}
		return nil
	}

	res, next := update(db.Where("user_id = ?", s.UserID), s)
	if res.Error != nil {
		return fmt.Errorf("save conversation state: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("save conversation state: %w", ErrConflict)
	}
	s.Version = next
	return nil
}

// update writes s to the row db selects, provided it still has s's version.
func update(db *gorm.DB, s *models.ConversationState) (*gorm.DB, uint) {
	next := s.Version + 1
	return db.Table(models.ConversationState{}.TableName()).
		Where("version = ? AND deleted_at IS NULL", s.Version).
		Updates(map[string]any{
			"focus_goal_id":   s.FocusGoalID,
			"awaiting":        s.Awaiting,
			"offered_task_id": s.OfferedTaskID,
			"offered_at":      s.OfferedAt,
			"turns":           s.Turns,
			columnVersion:     next,
			columnModifiedAt:  time.Now(),
		}), next
}

func (r *stateRepository) Claim(
	ctx context.Context,
	userID, messageID string,
	now, until time.Time,
) (bool, error) {
	res := r.Pool().DB(ctx, false).Table(models.ConversationState{}.TableName()).
		Where("user_id = ? AND claimed_until < ? AND deleted_at IS NULL", userID, now).
		Updates(map[string]any{"claimed_by": messageID, columnClaimedUntil: until, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return false, fmt.Errorf("claim conversation: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return true, nil
	}
	_, err := r.Get(ctx, userID)
	if !IsNotFound(err) {
		return false, err
	}
	err = r.Save(ctx, &models.ConversationState{UserID: userID, ClaimedBy: messageID, ClaimedUntil: until})
	if errors.Is(err, ErrConflict) {
		return false, nil // created by someone else just now
	}
	return err == nil, err
}

func (r *stateRepository) RenewClaim(
	ctx context.Context,
	userID, messageID string,
	claimedUntil, until time.Time,
) error {
	res := r.underClaim(ctx, userID, messageID, claimedUntil).
		Updates(map[string]any{columnClaimedUntil: until, columnModifiedAt: time.Now()})
	return held("renew conversation claim", res)
}

func (r *stateRepository) ReleaseClaim(
	ctx context.Context,
	userID, messageID string,
	claimedUntil time.Time,
) error {
	err := r.underClaim(ctx, userID, messageID, claimedUntil).Updates(map[string]any{
		"claimed_by": "", columnClaimedUntil: time.Unix(0, 0), columnModifiedAt: time.Now(),
	}).Error
	if err != nil {
		return fmt.Errorf("release conversation claim: %w", err)
	}
	return nil
}

// underClaim selects the state while messageID's claim until claimedUntil is the current one.
func (r *stateRepository) underClaim(
	ctx context.Context,
	userID, messageID string,
	claimedUntil time.Time,
) *gorm.DB {
	return r.Pool().DB(ctx, false).Table(models.ConversationState{}.TableName()).
		Where("user_id = ? AND claimed_by = ? AND claimed_until = ? AND deleted_at IS NULL",
			userID, messageID, claimedUntil)
}

func (r *stateRepository) SaveClaimed(ctx context.Context, s *models.ConversationState) error {
	res, next := update(r.underClaim(ctx, s.UserID, s.ClaimedBy, s.ClaimedUntil), s)
	if res.Error != nil {
		return fmt.Errorf("save conversation state: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		s.Version = next
		return nil
	}
	current, err := r.Get(ctx, s.UserID)
	if err != nil {
		return err
	}
	if current.ClaimedBy != s.ClaimedBy || !current.ClaimedUntil.Equal(s.ClaimedUntil) {
		return fmt.Errorf("save conversation state: %w", ErrLeaseLost)
	}
	return fmt.Errorf("save conversation state: %w", ErrConflict)
}

// LLMUsageRepository counts what a user gets a limited number of per day: LLM
// calls and check-ins.
type LLMUsageRepository interface {
	// Reserve takes one call of the user's quota for day (a UTC date) and
	// reports whether there was one left. Concurrent reservations never
	// exceed quota.
	Reserve(ctx context.Context, userID string, day time.Time, quota int) (bool, error)
	// ClaimCheckin takes one of the limit check-ins that c's user may get on the
	// calendar date of now, which is in the user's timezone, and reports whether
	// there was one. Claim before sending. A version of a check-in has one claim a
	// day however often it asks, and concurrent claims never exceed limit. A
	// check-in at a time the person agreed to needs none.
	ClaimCheckin(ctx context.Context, c *models.Checkin, now time.Time, limit int) (bool, error)
}

type llmUsageRepository struct {
	datastore.BaseRepository[*models.LLMUsage]
}

// NewLLMUsageRepository creates an LLM usage repository.
func NewLLMUsageRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) LLMUsageRepository {
	return &llmUsageRepository{
		BaseRepository: datastore.NewBaseRepository[*models.LLMUsage](
			ctx, dbPool, workMan, func() *models.LLMUsage { return &models.LLMUsage{} },
		),
	}
}

func (r *llmUsageRepository) Reserve(ctx context.Context, userID string, day time.Time, quota int) (bool, error) {
	if quota < 1 {
		return false, nil
	}
	day = dateOf(day)
	db := r.Pool().DB(ctx, false)

	// First call of the day: the unique (user_id, day) row admits one inserter.
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.LLMUsage{UserID: userID, Day: day, Calls: 1})
	if res.Error != nil {
		return false, fmt.Errorf("reserve llm call: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return true, nil
	}

	// The row exists: count one more call only while under quota.
	res = db.Table(models.LLMUsage{}.TableName()).
		Where("user_id = ? AND day = ? AND calls < ? AND deleted_at IS NULL", userID, day, quota).
		Updates(map[string]any{"calls": gorm.Expr("calls + 1"), columnModifiedAt: time.Now()})
	if res.Error != nil {
		return false, fmt.Errorf("reserve llm call: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *llmUsageRepository) ClaimCheckin(
	ctx context.Context,
	c *models.Checkin,
	now time.Time,
	limit int,
) (bool, error) {
	if c.Kind == models.CheckinBlockStart || c.Kind == models.CheckinResumeGoal {
		return true, nil
	}
	day, claim := dateOf(now), fmt.Sprintf("%s:%d", c.GetID(), c.Version)
	db := r.Pool().DB(ctx, false)
	// A pass that loses reads again. It can lose to limit claims and to one model
	// call that starts the day's row.
	for range limit + 2 {
		row := &models.LLMUsage{}
		err := db.Where("user_id = ? AND day = ? AND deleted_at IS NULL", c.UserID, day).First(row).Error
		if err != nil && !IsNotFound(err) {
			return false, fmt.Errorf("claim check-in: %w", err)
		}
		claims := strings.Fields(row.CheckinClaims)
		if slices.Contains(claims, claim) {
			return true, nil
		}
		if len(claims) >= limit {
			return false, nil
		}
		next := strings.Join(append(claims, claim), " ")

		if IsNotFound(err) {
			row = &models.LLMUsage{UserID: c.UserID, Day: day, CheckinClaims: next}
			row.CopyPartitionInfo(&c.BaseModel)
			created := db.Clauses(clause.OnConflict{DoNothing: true}).Create(row)
			if created.Error != nil {
				return false, fmt.Errorf("claim check-in: %w", created.Error)
			}
			if created.RowsAffected == 1 {
				return true, nil
			}
			continue
		}
		res := db.Table(models.LLMUsage{}.TableName()).
			Where("id = ? AND checkin_claims = ?", row.GetID(), row.CheckinClaims).
			Updates(map[string]any{"checkin_claims": next, columnModifiedAt: time.Now()})
		if res.Error != nil {
			return false, fmt.Errorf("claim check-in: %w", res.Error)
		}
		if res.RowsAffected == 1 {
			return true, nil
		}
	}
	return false, fmt.Errorf("claim check-in: %w", ErrConflict)
}

// dateOf is the calendar date of t, as the day column keeps it.
func dateOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
