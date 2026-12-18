package business

import (
	"context"
	"fmt"
	"sync"
)

type turnKeyCtx struct{}

// turnState is the mutable per-turn record held in the context: the turn key
// and how many events of each type the turn has already appended.
type turnState struct {
	key    string
	mu     sync.Mutex
	counts map[string]int
}

// WithTurnKey binds a conversation turn key to ctx. Every event appended
// under the returned context gets the idempotency key
// <turn>:<eventType>:<n>, so a redelivered turn (which starts a fresh context)
// regenerates the same keys and its events take effect once. A turn context
// must be used sequentially: counters are ordered by call order.
func WithTurnKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, turnKeyCtx{}, &turnState{key: key, counts: map[string]int{}})
}

// TurnKeyFrom returns the turn key bound to ctx.
func TurnKeyFrom(ctx context.Context) (string, bool) {
	st := turnStateFrom(ctx)
	if st == nil {
		return "", false
	}
	return st.key, true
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
