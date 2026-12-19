package conversation_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
)

// fakeNotifier is an in-process NotificationService that records every Send.
type fakeNotifier struct {
	notificationv1connect.UnimplementedNotificationServiceHandler

	mu   sync.Mutex
	sent []*notificationv1.Notification
	code connect.Code // when set, every Send fails with it
}

func (f *fakeNotifier) Send(
	_ context.Context,
	req *notificationv1.SendRequest,
	stream notificationv1connect.NotificationServiceSendServerStream,
) error {
	f.mu.Lock()
	f.sent = append(f.sent, req.GetData()...)
	code := f.code
	f.mu.Unlock()
	if code != 0 {
		return connect.NewError(code, "no")
	}
	return stream.Send(&notificationv1.SendResponse{})
}

func (f *fakeNotifier) Sent() []*notificationv1.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*notificationv1.Notification(nil), f.sent...)
}

func notifierHandler(fake *fakeNotifier) http.Handler {
	mux := http.NewServeMux()
	server := connect.NewServer()
	notificationv1connect.RegisterNotificationServiceHandler(server, fake)
	connecthttp.Mount(mux, server)
	return mux
}

// newFakeNotifier serves a fakeNotifier over HTTP and returns it with a client for it.
func newFakeNotifier(t *testing.T) (*fakeNotifier, notificationv1connect.NotificationServiceClient) {
	t.Helper()
	fake := &fakeNotifier{}
	srv := httptest.NewServer(notifierHandler(fake))
	t.Cleanup(srv.Close)
	client := notificationv1connect.NewNotificationServiceClient(
		connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	return fake, client
}
