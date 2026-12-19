package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	eventv1 "github.com/antinvestor/service-trustage/gen/go/event/v1"
	"github.com/antinvestor/service-trustage/gen/go/event/v1/eventv1connect"
)

// What people say. Everything else needs the model.
const (
	sayTimezone = "My timezone is "
	sayGoal     = "I want to write a book"
	saySmall    = "That sounds good to me today"
)

// fakes are the services around Overdo. They note which messages Overdo handed over.
type fakes struct {
	notificationv1connect.UnimplementedNotificationServiceHandler
	eventv1connect.UnimplementedEventServiceHandler

	modelTakes, sendTakes atomic.Int64 // nanoseconds
	modelCalls, timers    atomic.Int64

	mu sync.Mutex
	// Of each message that answers another, by the id of that one; and of those that
	// answer none, by person: when the first try was done, and the ids that were used.
	done map[string]time.Time
	ids  map[string]map[string]int
	// The different messages that each person got, whatever they answer.
	got map[string]map[string]bool
}

func newFakes() *fakes {
	return &fakes{
		done: map[string]time.Time{}, ids: map[string]map[string]int{}, got: map[string]map[string]bool{},
	}
}

func (f *fakes) serve(ctx context.Context, address string) (*http.Server, error) {
	mux := http.NewServeMux()
	server := connect.NewServer()
	notificationv1connect.RegisterNotificationServiceHandler(server, f)
	eventv1connect.RegisterEventServiceHandler(server, f)
	connecthttp.Mount(mux, server)
	mux.HandleFunc("POST /v1/chat/completions", f.complete)
	return listen(ctx, address, mux)
}

// Send implements the notification service.
func (f *fakes) Send(
	_ context.Context,
	req *notificationv1.SendRequest,
	stream notificationv1connect.NotificationServiceSendServerStream,
) error {
	time.Sleep(time.Duration(f.sendTakes.Load()))
	now := time.Now()
	f.mu.Lock()
	for _, n := range req.GetData() {
		person, key := n.GetRecipient().GetProfileId(), n.GetParentId()
		if key == "" {
			key = person
		}
		if f.got[person] == nil {
			f.got[person] = map[string]bool{}
		}
		f.got[person][n.GetId()] = true
		if f.ids[key] == nil {
			f.ids[key], f.done[key] = map[string]int{}, now
		}
		f.ids[key][n.GetId()]++
	}
	f.mu.Unlock()
	return stream.Send(&notificationv1.SendResponse{})
}

// IngestEvent implements Trustage, whose timers never go off here.
func (f *fakes) IngestEvent(context.Context, *eventv1.IngestEventRequest) (*eventv1.IngestEventResponse, error) {
	f.timers.Add(1)
	return &eventv1.IngestEventResponse{}, nil
}

// complete implements the model.
func (f *fakes) complete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		http.Error(w, "not a chat completion", http.StatusBadRequest)
		return
	}
	f.modelCalls.Add(1)
	time.Sleep(time.Duration(f.modelTakes.Load()))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "x", "object": "chat.completion", "model": "fake",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": think(req.Messages[len(req.Messages)-1].Content)},
		}},
	})
}

// think answers the last prompt of a completion.
func think(prompt string) string {
	_, message, interpret := strings.Cut(prompt, "## Message to classify")
	if !interpret {
		return `{"next_action":"Write one page","estimated_minutes":30,"rationale":""}`
	}
	if _, zone, ok := strings.Cut(message, sayTimezone); ok {
		zone, _, _ = strings.Cut(zone, "<")
		return fmt.Sprintf(`{"kind":"set_timezone","timezone":%q,"confidence":1}`, strings.TrimSpace(zone))
	}
	if strings.Contains(message, sayGoal) {
		return `{"kind":"create_goal","title":"Write a book","confidence":1}`
	}
	return `{"kind":"smalltalk","confidence":1}`
}

// finished returns when the first answer to key was handed over.
func (f *fakes) finished(key string) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.done[key]
	return at, ok
}

// sends returns how many different messages went out for key, and how many times one
// that was already out was handed over again.
func (f *fakes) sends(key string) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	again := 0
	for _, n := range f.ids[key] {
		again += n - 1
	}
	return len(f.ids[key]), again
}

// received returns how many different messages a person got.
func (f *fakes) received(person string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got[person])
}

// serveIdentity plays the identity provider, which the service needs to start, until
// ctx ends. Its tokens open nothing.
func serveIdentity(ctx context.Context, address string) error {
	base := "http://" + address
	answer := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", answer(map[string]any{
		"issuer": base, "token_endpoint": base + "/token", "jwks_uri": base + "/jwks",
	}))
	mux.HandleFunc("GET /jwks", answer(map[string]any{"keys": []any{}}))
	mux.HandleFunc("POST /token", answer(map[string]any{
		"access_token": "fake", "token_type": "Bearer", "expires_in": int(time.Hour.Seconds()),
	}))
	s, err := listen(ctx, address, mux)
	if err != nil {
		return err
	}
	<-ctx.Done()
	return s.Close()
}

func listen(ctx context.Context, address string, handler http.Handler) (*http.Server, error) {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("fake services: %w", err)
	}
	const headerTimeout = 10 * time.Second
	s := &http.Server{Handler: handler, ReadHeaderTimeout: headerTimeout}
	go func() { _ = s.Serve(listener) }()
	return s, nil
}
