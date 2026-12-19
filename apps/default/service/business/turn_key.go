package business

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/rs/xid"
)

type turnKeyCtx struct{}

// turnState is the mutable per-turn record held in the context: the turn key
// and how many events of each type the turn has already appended.
type turnState struct {
	key    string
	at     time.Time
	mu     sync.Mutex
	counts map[string]int
	// model is set once the turn was allowed a model call.
	model bool
}

// WithTurnKey binds a conversation turn key to ctx. Every event appended
// under the returned context gets the idempotency key
// <turn>:<eventType>:<n>, so a redelivered turn (which starts a fresh context)
// regenerates the same keys and its events take effect once. A turn context
// must be used sequentially: counters are ordered by call order.
//
// startedAt is when the turn was first seen. It dates what the turn creates,
// so a redelivery has to pass the same time.
func WithTurnKey(ctx context.Context, key string, startedAt time.Time) context.Context {
	return context.WithValue(ctx, turnKeyCtx{}, &turnState{key: key, at: startedAt, counts: map[string]int{}})
}

// turnEntityID returns the id of the one entity of the given kind that ctx's
// turn creates, or "" without a turn. Every delivery of the turn gets the same
// id, so it recognises what an earlier one stored. The id is a valid xid, dated
// when the turn started, with a hash of the turn key in place of the random part.
func turnEntityID(ctx context.Context, kind string) string {
	st := turnStateFrom(ctx)
	if st == nil {
		return ""
	}
	var id xid.ID
	sum := sha256.Sum256([]byte(kind + ":" + st.key))
	binary.BigEndian.PutUint32(id[:4], uint32(st.at.Unix())) //nolint:gosec // an xid holds 32-bit seconds
	copy(id[4:], sum[:])
	return id.String()
}

// UsedModel reports whether a model call was made for ctx's turn.
func UsedModel(ctx context.Context) bool {
	st := turnStateFrom(ctx)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.model
}

func noteModelCall(ctx context.Context) {
	if st := turnStateFrom(ctx); st != nil {
		st.mu.Lock()
		st.model = true
		st.mu.Unlock()
	}
}

// NextTurnKey returns the idempotency key the next event of eventType would
// get under ctx's turn, without consuming it.
func NextTurnKey(ctx context.Context, eventType string) (string, bool) {
	st := turnStateFrom(ctx)
	if st == nil {
		return "", false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.format(eventType, st.counts[eventType]+1), true
}

// consumeTurnKey marks the key returned by NextTurnKey as used.
func consumeTurnKey(ctx context.Context, eventType string) {
	st := turnStateFrom(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.counts[eventType]++
	st.mu.Unlock()
}

func (st *turnState) format(eventType string, n int) string {
	return fmt.Sprintf("%s:%s:%d", st.key, eventType, n)
}

func turnStateFrom(ctx context.Context) *turnState {
	st, _ := ctx.Value(turnKeyCtx{}).(*turnState)
	return st
}
