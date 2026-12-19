// Package trustage hands events to Trustage, the platform's workflow service.
package trustage

import (
	"context"
	"fmt"
	"time"

	"github.com/antinvestor/common/v3/servicecatalog"
	eventv1 "github.com/antinvestor/service-trustage/gen/go/event/v1"
	"github.com/antinvestor/service-trustage/gen/go/event/v1/eventv1connect"
	"github.com/pitabwire/util"
	"google.golang.org/protobuf/types/known/structpb"

	"stawi.org/overdo/pkg/peer"
)

// source names this service in Trustage's event log.
const source = "overdo"

// Events ingests events into Trustage.
type Events struct {
	client eventv1connect.EventServiceClient
}

// NewEvents connects to the Trustage at endpoint. timeout bounds every call.
func NewEvents(ctx context.Context, cfg peer.Config, endpoint string, timeout time.Duration) (*Events, error) {
	client, err := peer.NewClient(
		ctx, cfg, servicecatalog.ServiceTrustage, endpoint, timeout, eventv1connect.NewEventServiceClient)
	if err != nil {
		return nil, fmt.Errorf("trustage event client: %w", err)
	}
	return &Events{client: client}, nil
}

// Ingest records an event, which starts the workflows it triggers. Repeating it
// with the same idempotency key has no further effect.
//
// The event always belongs to this service's own tenancy, whoever ctx acts for.
// Trustage runs a workflow only for events of the tenancy it was registered in,
// and for an internal caller it takes the tenancy from headers that the client
// fills in from ctx.
func (e *Events) Ingest(ctx context.Context, eventType, idempotencyKey string, payload map[string]any) error {
	data, err := structpb.NewStruct(payload)
	if err != nil {
		return fmt.Errorf("encode %s event: %w", eventType, err)
	}
	_, err = e.client.IngestEvent(util.SetTenancy(ctx, nil), &eventv1.IngestEventRequest{
		EventType: eventType, Source: source, IdempotencyKey: idempotencyKey, Payload: data,
	})
	if err != nil {
		return fmt.Errorf("ingest %s event: %w", eventType, err)
	}
	return nil
}
