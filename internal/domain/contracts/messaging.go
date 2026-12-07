// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package contracts defines the interfaces and contracts for the domain layer of the LFX indexer service.
package contracts

import (
	"context"
)

// MessageHandler defines the interface for handling messages
type MessageHandler interface {
	Handle(ctx context.Context, data []byte, subject string) error
}

// MessageHandlerWithReply defines the interface for handling messages with reply support
type MessageHandlerWithReply interface {
	HandleWithReply(ctx context.Context, data []byte, subject string, reply func([]byte) error) error
}

// ReplySubscription is one subject of a QueueSubscribeWithReplyLimit call
// and the handler that answers it.
type ReplySubscription struct {
	Subject string
	Handler MessageHandlerWithReply
}

// DispatchFunc receives each message of a QueueSubscribeDispatch
// subscription inside the NATS callback, in delivery order. It must call
// reply exactly once per message, even when the request carried no reply
// subject (reply then publishes nothing), and then done exactly once when
// all work for the message has stopped. Work can outlive a timeout reply and
// still publish events or invalidate the cache, so drain waits for done.
type DispatchFunc func(ctx context.Context, data []byte, subject string, reply func([]byte) error, done func())

// MessagePublisher publishes a post-index event without coupling callers to
// subscription management or transport authentication.
type MessagePublisher interface {
	Publish(ctx context.Context, subject string, data []byte) error
}

// MessagingRepository defines the interface for NATS message operations and authentication
type MessagingRepository interface {
	MessagePublisher
	TokenValidator
	// NATS message operations

	// Subscribe subscribes to NATS messages
	Subscribe(ctx context.Context, subject string, handler MessageHandler) error

	// QueueSubscribe subscribes to NATS messages with queue group for load balancing
	QueueSubscribe(ctx context.Context, subject string, queue string, handler MessageHandler) error

	// QueueSubscribeWithReply subscribes to NATS messages with queue group and reply support
	QueueSubscribeWithReply(ctx context.Context, subject string, queue string, handler MessageHandlerWithReply) error

	// QueueSubscribeWithReplyLimit subscribes each of subs in queue with one
	// worker pool, limit handlers wide, shared by all of them and separate
	// from the shared workers. Handlers do not inherit ctx's cancellation,
	// and draining stops these subscriptions before anything else, so a
	// replica that is shutting down stops taking requests instead of
	// failing them.
	QueueSubscribeWithReplyLimit(ctx context.Context, queue string, subs []ReplySubscription, limit int) error

	// QueueSubscribeDispatch subscribes with a queue group and calls dispatch
	// synchronously for each message, so the dispatcher sees messages in the
	// order NATS delivered them and decides its own concurrency.
	QueueSubscribeDispatch(ctx context.Context, subject string, queue string, dispatch DispatchFunc) error

	// Close closes the NATS connection
	Close() error

	// HealthCheck checks the health of the NATS connection
	HealthCheck(ctx context.Context) error

	// DrainWithTimeout performs graceful NATS connection drain with timeout.
	// All active JetStream consumers created via ConsumeWithJetStream are
	// stopped before the underlying connection is drained.
	DrainWithTimeout() error

	// ConsumeWithJetStream creates a durable JetStream consumer on streamName,
	// filtering on filterSubjects, and calls handler for each message with
	// AckExplicit policy. On handler error the message is NAKed with
	// exponential-backoff jitter; on success it is ACKed. The consumer is
	// stopped automatically when DrainWithTimeout is called.
	ConsumeWithJetStream(ctx context.Context, streamName string, filterSubjects []string, handler func(context.Context, []byte, string) error) error

	// ConsumeLegacyAccess attaches to lfx-v2-fga-sync's durable consumer on
	// the fga-sync-events stream with fga-sync's settings, recreating it if
	// it is deleted. DrainWithTimeout stops it first and gives the in-flight
	// delivery a grace period before canceling it.
	ConsumeLegacyAccess(ctx context.Context, process LegacyAccessProcessor) error

	// SubscribeLegacyAccessAdvisory queue-subscribes handle to the
	// consumer's max-delivery advisories in fga-sync's queue group, so one
	// replica of either service handles each advisory.
	SubscribeLegacyAccessAdvisory(ctx context.Context, handle func(ctx context.Context, payload []byte)) error

	// LegacyAccessMessage returns the body of the fga-sync-events message at
	// sequence, while the stream still retains it.
	LegacyAccessMessage(ctx context.Context, sequence uint64) ([]byte, error)

	// Authentication operations (from AuthRepository)

	// ParsePrincipals parses principals from HTTP headers with delegation support
	ParsePrincipals(ctx context.Context, headers map[string]string) ([]Principal, error)
}
