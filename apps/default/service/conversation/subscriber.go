package conversation

import (
	"strings"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/queue/protocol"
)

// InboundQueue is the reference of the queue people's messages arrive on.
const InboundQueue = "overdo.conversation.inbound"

// QueueTrustOptions keep message headers from granting anything: with Frame's
// defaults a "roles: internal" header switches tenancy checks off for the
// whole delivery. They apply to every queue of the service.
//
// Pass them to frame.NewServiceWithContext. Frame builds its queue manager
// there, so it ignores them without a word when they reach it through Init.
func QueueTrustOptions() []frame.Option {
	return []frame.Option{
		frame.WithQueueClaimTrust(protocol.TrustTenancyOnly),
		frame.WithLegacyInternalSkip(false),
	}
}

// SubscriberOptions register worker on the inbound queue at uri.
func SubscriberOptions(uri string, worker queue.SubscribeWorker) []frame.Option {
	uri = strings.TrimSpace(uri)
	var opts []frame.Option
	if strings.HasPrefix(uri, "mem://") {
		// An in-memory topic exists only once something publishes to it.
		opts = append(opts, frame.WithRegisterPublisher(InboundQueue, uri))
	}
	return append(opts, frame.WithRegisterSubscriber(InboundQueue, uri, worker))
}

// ownQueueOptions register a queue that Overdo both publishes to and consumes.
func ownQueueOptions(reference, uri string, worker queue.SubscribeWorker) []frame.Option {
	uri = strings.TrimSpace(uri)
	return []frame.Option{
		frame.WithRegisterPublisher(reference, uri),
		frame.WithRegisterSubscriber(reference, uri, worker),
	}
}
