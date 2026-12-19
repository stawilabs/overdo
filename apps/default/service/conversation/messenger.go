// Package conversation lets Overdo talk to people through the notification
// service. It contains nothing specific to any chat product.
package conversation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	commonv1 "buf.build/gen/go/antinvestor/common/protocolbuffers/go/common/v1"
	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"connectrpc.com/connect/v2"
	"github.com/antinvestor/common/v3/servicecatalog"
	"github.com/rs/xid"
	"google.golang.org/protobuf/types/known/structpb"

	"stawi.org/overdo/pkg/peer"
)

// Messenger delivers a reply to a user over one of their channels.
type Messenger interface {
	// Send queues text for userID on channel. messageID must be a valid xid
	// (ErrInvalidMessageID otherwise); the notification service dedupes on it.
	// parentID is the message this one answers, or empty; one that is not a
	// valid xid is left out. ErrRefused means that sending the message again is
	// pointless.
	Send(ctx context.Context, userID, channel, messageID, parentID, text string) error
	// SendTemplate is Send for a message Overdo starts: the notification service
	// writes it from the template registered under that name and vars.
	SendTemplate(ctx context.Context, userID, channel, messageID, template string, vars map[string]string) error
}

// ErrInvalidMessageID means a message id is not a valid xid. The notification
// service dedupes only xids and silently replaces any other id, so a retry
// with one would be delivered twice.
var ErrInvalidMessageID = errors.New("message id must be a valid xid")

// ErrRefused means the notification service will never accept this message, so
// sending it again is pointless.
var ErrRefused = errors.New("the notification service refused the message")

type messenger struct {
	client         notificationv1connect.NotificationServiceClient
	routes         map[string]string
	defaultChannel string
}

// NewMessenger returns a Messenger that sends through the notification service.
// routes maps a channel to its notification route; a channel without a route
// is sent over defaultChannel.
func NewMessenger(
	notifier notificationv1connect.NotificationServiceClient,
	routes map[string]string,
	defaultChannel string,
) Messenger {
	return &messenger{client: notifier, routes: routes, defaultChannel: defaultChannel}
}

func (m *messenger) Send(ctx context.Context, userID, channel, messageID, parentID, text string) error {
	if _, err := xid.FromString(parentID); err != nil {
		parentID = ""
	}
	return m.deliver(ctx, userID, channel, &notificationv1.Notification{Id: messageID, ParentId: parentID, Data: text})
}

func (m *messenger) SendTemplate(
	ctx context.Context,
	userID, channel, messageID, template string,
	vars map[string]string,
) error {
	return m.deliver(ctx, userID, channel,
		&notificationv1.Notification{Id: messageID, Template: template, Payload: textStruct(vars)})
}

func textStruct(values map[string]string) *structpb.Struct {
	out := &structpb.Struct{Fields: make(map[string]*structpb.Value, len(values))}
	for name, value := range values {
		out.Fields[name] = structpb.NewStringValue(value)
	}
	return out
}

// deliver addresses n and hands it over. n.Data must stay empty for a template,
// as the notification service would send it instead.
func (m *messenger) deliver(ctx context.Context, userID, channel string, n *notificationv1.Notification) error {
	if _, err := xid.FromString(n.GetId()); err != nil {
		return fmt.Errorf("%w: %q", ErrInvalidMessageID, n.GetId())
	}
	if _, ok := m.routes[channel]; !ok {
		channel = m.defaultChannel
	}
	n.Recipient = &commonv1.ContactLink{ProfileId: userID}
	n.Type, n.RouteId = channel, m.routes[channel]
	n.OutBound, n.AutoRelease = true, true

	err := m.send(ctx, n)
	countSend(ctx, err)
	return err
}

func (m *messenger) send(ctx context.Context, n *notificationv1.Notification) error {
	stream, err := m.client.Send(ctx, &notificationv1.SendRequest{Data: []*notificationv1.Notification{n}})
	if err != nil {
		return sendError(err)
	}
	defer func() { _ = stream.Close() }()

	// The call only completes once the stream has been drained.
	for {
		if _, recvErr := stream.Receive(); recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return nil
			}
			return sendError(recvErr)
		}
	}
}

// sendError marks an error that no retry can cure with ErrRefused: the message
// itself is wrong. Anything else, such as missing permissions or an unknown
// route, is ours to fix and must not cost anyone their reply.
func sendError(err error) error {
	if connect.CodeOf(err) == connect.CodeInvalidArgument {
		return fmt.Errorf("send notification: %w: %w", ErrRefused, err)
	}
	return fmt.Errorf("send notification: %w", err)
}

// NewNotificationClient builds the notification service client. timeout bounds
// every call.
func NewNotificationClient(
	ctx context.Context,
	cfg peer.Config,
	endpoint string,
	timeout time.Duration,
) (notificationv1connect.NotificationServiceClient, error) {
	return peer.NewClient(ctx, cfg, servicecatalog.ServiceNotification, endpoint, timeout,
		notificationv1connect.NewNotificationServiceClient)
}
