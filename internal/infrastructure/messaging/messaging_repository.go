// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package messaging provides NATS-based messaging infrastructure for the indexer service.
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

// MessagingRepository implements the MessagingRepository interface for NATS operations
type MessagingRepository struct {
	conn              *nats.Conn
	authRepo          contracts.AuthRepository
	logger            *slog.Logger
	subscriptions     []*nats.Subscription
	consumeContexts   []jetstream.ConsumeContext
	mu                sync.RWMutex
	wg                sync.WaitGroup // tracks all in-flight handler goroutines (core NATS + JetStream)
	jsWg              sync.WaitGroup // tracks JetStream-only goroutines; waited before conn.Drain()
	dispatchSubs      []*nats.Subscription
	dispatchWg        sync.WaitGroup       // tracks dispatched requests until they finish; waited before conn.Drain()
	serveSubs         []*nats.Subscription // QueueSubscribeWithReplyLimit subscriptions; stopped first on drain
	serveWg           sync.WaitGroup       // tracks serve handlers until they reply; waited before conn.Drain()
	drainTimeout      time.Duration
	isShuttingDown    bool
	pendingMsgLimit   int
	pendingBytesLimit int
	sem               chan struct{}
	// ackWait is the JetStream consumer AckWait, passed through from config
	// so it can be kept decoupled from (and larger than) the OpenSearch
	// client timeout rather than sharing a hardcoded constant with it.
	ackWait time.Duration
	// maxAckPending is the JetStream consumer's MaxAckPending — a
	// durable-consumer-wide (cluster-wide) limit shared across every pod
	// running this deployment, unlike workerCount which is per-pod.
	maxAckPending int
	// legacyConsumer and legacyAdvisorySub are set by ConsumeLegacyAccess and
	// SubscribeLegacyAccessAdvisory, and stopped first on drain.
	legacyConsumer    *legacyAccessConsumer
	legacyAdvisorySub *nats.Subscription
}

// NewMessagingRepository creates a new NATS messaging repository with auth delegation
func NewMessagingRepository(conn *nats.Conn, authRepo contracts.AuthRepository, logger *slog.Logger, drainTimeout time.Duration, pendingMsgLimit int, pendingBytesLimit int, workerCount int, ackWait time.Duration, maxAckPending int) *MessagingRepository {
	msgLogger := logging.WithComponent(logger, constants.ComponentNATS)

	if workerCount <= 0 {
		msgLogger.Warn("Invalid workerCount, falling back to default", "provided", workerCount, "default", constants.DefaultWorkerCount)
		workerCount = constants.DefaultWorkerCount
	}

	if ackWait <= 0 {
		msgLogger.Warn("Invalid ackWait, falling back to default", "provided", ackWait, "default", constants.DefaultAckWait)
		ackWait = constants.DefaultAckWait
	}

	// A non-positive maxAckPending (e.g. a caller bypassing config.LoadConfig's
	// validated derivation) falls back to workerCount, the single-pod-
	// equivalent behavior this knob replaced.
	if maxAckPending <= 0 {
		msgLogger.Warn("Invalid maxAckPending, falling back to workerCount", "provided", maxAckPending, "worker_count", workerCount)
		maxAckPending = workerCount
	}

	repo := &MessagingRepository{
		conn:              conn,
		authRepo:          authRepo,
		logger:            msgLogger,
		subscriptions:     make([]*nats.Subscription, 0),
		drainTimeout:      drainTimeout,
		isShuttingDown:    false,
		pendingMsgLimit:   pendingMsgLimit,
		pendingBytesLimit: pendingBytesLimit,
		sem:               make(chan struct{}, workerCount),
		ackWait:           ackWait,
		maxAckPending:     maxAckPending,
	}

	// Log initialization
	msgLogger.Info("NATS messaging repository initialized", "drain_timeout", drainTimeout, "worker_count", workerCount, "max_ack_pending", maxAckPending, "auth_repo_configured", authRepo != nil)

	return repo
}

// =================
// NATS MESSAGE OPERATIONS (preserved from MessageRepository)
// =================

// Subscribe subscribes to NATS messages
func (r *MessagingRepository) Subscribe(ctx context.Context, subject string, handler contracts.MessageHandler) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.isShuttingDown {
		return fmt.Errorf("cannot subscribe to %s: repository is shutting down", subject)
	}

	if !r.IsConnected() {
		return fmt.Errorf("cannot subscribe to %s: NATS connection not available", subject)
	}

	r.logger.InfoContext(ctx, "Creating NATS subscription", "subject", subject)

	// Create the NATS message handler
	natsHandler := func(msg *nats.Msg) {
		// Extract trace context from incoming message headers, preserving cancellation/deadline from ctx.
		msgCtx := otel.GetTextMapPropagator().Extract(ctx, natsHeaderCarrier(msg.Header))
		data := append([]byte(nil), msg.Data...)
		msgSubject := msg.Subject
		r.wg.Add(1)
		r.sem <- struct{}{}
		go func() {
			defer func() {
				<-r.sem
				r.wg.Done()
			}()

			spanCtx, span := tracer.Start(msgCtx, "nats.process",
				trace.WithSpanKind(trace.SpanKindConsumer),
				trace.WithAttributes(
					attribute.String("messaging.system", "nats"),
					attribute.String("messaging.destination.name", msgSubject),
					attribute.String("messaging.operation.type", "process"),
					attribute.Int("messaging.message.body.size", len(data)),
				),
			)
			defer span.End()

			spanCtx, logger := logging.WithRequestID(spanCtx, r.logger)
			logger.Debug("NATS message received", "subject", msgSubject, "size", len(data))

			if err := handler.Handle(spanCtx, data, msgSubject); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				logger.Error("Message handler failed", "error", err.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}
		}()
	}

	// Subscribe to the subject
	sub, err := r.conn.Subscribe(subject, natsHandler)
	if err != nil {
		r.logger.Error("Failed to subscribe to NATS", "subject", subject, "error", err.Error())
		return fmt.Errorf("failed to subscribe to subject %s: %w", subject, err)
	}

	if err := sub.SetPendingLimits(r.pendingMsgLimit, r.pendingBytesLimit); err != nil {
		_ = sub.Unsubscribe()
		return fmt.Errorf("failed to set pending limits on subscription %s: %w", subject, err)
	}

	// Store the subscription for cleanup
	r.subscriptions = append(r.subscriptions, sub)

	r.logger.Info("NATS subscription created successfully", "subject", subject)
	return nil
}

// QueueSubscribe subscribes to NATS messages with queue group for load balancing
func (r *MessagingRepository) QueueSubscribe(ctx context.Context, subject string, queue string, handler contracts.MessageHandler) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.isShuttingDown {
		return fmt.Errorf("cannot queue subscribe to %s: repository is shutting down", subject)
	}

	if !r.IsConnected() {
		return fmt.Errorf("cannot queue subscribe to %s: NATS connection not available", subject)
	}

	r.logger.InfoContext(ctx, "Creating NATS queue subscription", "subject", subject, "queue", queue)

	// Create the NATS message handler
	natsHandler := func(msg *nats.Msg) {
		// Extract trace context from incoming message headers, preserving cancellation/deadline from ctx.
		msgCtx := otel.GetTextMapPropagator().Extract(ctx, natsHeaderCarrier(msg.Header))
		// Deep-copy message data before handing off to goroutine
		data := append([]byte(nil), msg.Data...)
		msgSubject := msg.Subject
		r.wg.Add(1)
		r.sem <- struct{}{}
		go func() {
			defer func() {
				<-r.sem
				r.wg.Done()
			}()

			spanCtx, span := tracer.Start(msgCtx, "nats.process",
				trace.WithSpanKind(trace.SpanKindConsumer),
				trace.WithAttributes(
					attribute.String("messaging.system", "nats"),
					attribute.String("messaging.destination.name", msgSubject),
					attribute.String("messaging.operation.type", "process"),
					attribute.Int("messaging.message.body.size", len(data)),
				),
			)
			defer span.End()

			spanCtx, logger := logging.WithRequestID(spanCtx, r.logger)
			logger.Debug("NATS queue message received", "subject", msgSubject, "queue", queue, "size", len(data))

			if err := handler.Handle(spanCtx, data, msgSubject); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				logger.Error("Queue message handler failed", "queue", queue, "error", err.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}
		}()
	}

	// Subscribe to the subject with queue group
	sub, err := r.conn.QueueSubscribe(subject, queue, natsHandler)
	if err != nil {
		r.logger.Error("Failed to queue subscribe to NATS", "subject", subject, "queue", queue, "error", err.Error())
		return fmt.Errorf("failed to queue subscribe to subject %s with queue %s: %w", subject, queue, err)
	}

	if err := sub.SetPendingLimits(r.pendingMsgLimit, r.pendingBytesLimit); err != nil {
		_ = sub.Unsubscribe()
		return fmt.Errorf("failed to set pending limits on subscription %s: %w", subject, err)
	}

	// Store the subscription for cleanup
	r.subscriptions = append(r.subscriptions, sub)

	r.logger.Info("NATS queue subscription created successfully", "subject", subject, "queue", queue)
	return nil
}

// QueueSubscribeWithReply subscribes to NATS messages with queue group and reply support
func (r *MessagingRepository) QueueSubscribeWithReply(ctx context.Context, subject string, queue string, handler contracts.MessageHandlerWithReply) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.queueSubscribeWithReply(ctx, subject, queue, handler, r.sem, nil)
	return err
}

// QueueSubscribeWithReplyLimit gives subs one pool of limit workers, so these
// handlers neither wait for nor starve the shared indexing workers. The
// service context is cancelled before the drain, and a handler that inherited
// it would fail every request a queue-group peer could have answered.
func (r *MessagingRepository) QueueSubscribeWithReplyLimit(ctx context.Context, queue string, subs []contracts.ReplySubscription, limit int) error {
	if limit <= 0 {
		return fmt.Errorf("cannot queue subscribe with reply in %s: limit %d must be positive", queue, limit)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sem := make(chan struct{}, limit)
	for _, s := range subs {
		sub, err := r.queueSubscribeWithReply(context.WithoutCancel(ctx), s.Subject, queue, s.Handler, sem, &r.serveWg)
		if err != nil {
			return err
		}
		r.serveSubs = append(r.serveSubs, sub)
	}
	return nil
}

// queueSubscribeWithReply must be called with r.mu held. served, when not nil,
// also tracks each handler; it must only be waited on once the subscription
// has stopped delivering.
func (r *MessagingRepository) queueSubscribeWithReply(ctx context.Context, subject string, queue string, handler contracts.MessageHandlerWithReply, sem chan struct{}, served *sync.WaitGroup) (*nats.Subscription, error) {
	if r.isShuttingDown {
		return nil, fmt.Errorf("cannot queue subscribe with reply to %s: repository is shutting down", subject)
	}

	if !r.IsConnected() {
		return nil, fmt.Errorf("cannot queue subscribe with reply to %s: NATS connection not available", subject)
	}

	r.logger.InfoContext(ctx, "Creating NATS queue subscription with reply", "subject", subject, "queue", queue)

	// Create the NATS message handler with reply support
	natsHandler := func(msg *nats.Msg) {
		// Extract trace context from incoming message headers, preserving cancellation/deadline from ctx.
		msgCtx := otel.GetTextMapPropagator().Extract(ctx, natsHeaderCarrier(msg.Header))
		// Deep-copy fields before msg may be reused after callback returns
		data := append([]byte(nil), msg.Data...)
		msgSubject := msg.Subject
		replySubject := msg.Reply

		r.wg.Add(1)
		if served != nil {
			served.Add(1)
		}
		sem <- struct{}{}
		go func() {
			defer func() {
				<-sem
				if served != nil {
					served.Done()
				}
				r.wg.Done()
			}()

			spanCtx, span := tracer.Start(msgCtx, "nats.process",
				trace.WithSpanKind(trace.SpanKindConsumer),
				trace.WithAttributes(
					attribute.String("messaging.system", "nats"),
					attribute.String("messaging.destination.name", msgSubject),
					attribute.String("messaging.operation.type", "process"),
					attribute.Int("messaging.message.body.size", len(data)),
				),
			)
			defer span.End()

			spanCtx, logger := logging.WithRequestID(spanCtx, r.logger)
			logger.Debug("NATS queue message with reply received", "subject", msgSubject, "queue", queue, "has_reply", replySubject != "")

			var replyFunc func([]byte) error
			if replySubject != "" {
				replyFunc = func(replyData []byte) error {
					return r.publishReply(spanCtx, logger, replySubject, replyData)
				}
			}

			if err := handler.HandleWithReply(spanCtx, data, msgSubject, replyFunc); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				logger.Error("Queue message with reply handler failed", "queue", queue, "error", err.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}
		}()
	}

	// Subscribe to the subject with queue group
	sub, err := r.conn.QueueSubscribe(subject, queue, natsHandler)
	if err != nil {
		r.logger.Error("Failed to queue subscribe with reply to NATS", "subject", subject, "queue", queue, "error", err.Error())
		return nil, fmt.Errorf("failed to queue subscribe with reply to subject %s with queue %s: %w", subject, queue, err)
	}

	if err := sub.SetPendingLimits(r.pendingMsgLimit, r.pendingBytesLimit); err != nil {
		_ = sub.Unsubscribe()
		return nil, fmt.Errorf("failed to set pending limits on subscription %s: %w", subject, err)
	}

	// Store the subscription for cleanup
	r.subscriptions = append(r.subscriptions, sub)

	r.logger.Info("NATS queue subscription with reply created successfully", "subject", subject, "queue", queue)
	return sub, nil
}

// publishReply sends a reply in a Producer span and injects its trace context.
func (r *MessagingRepository) publishReply(ctx context.Context, logger *slog.Logger, replySubject string, replyData []byte) error {
	logger.Debug("Sending reply to NATS message", "reply_subject", replySubject, "reply_size", len(replyData))
	replyCtx, replySpan := tracer.Start(ctx, "nats.reply.publish",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", replySubject),
			attribute.Int("messaging.message.body.size", len(replyData)),
		),
	)
	defer replySpan.End()

	replyMsg := nats.NewMsg(replySubject)
	replyMsg.Header = make(nats.Header)
	replyMsg.Data = replyData
	otel.GetTextMapPropagator().Inject(replyCtx, natsHeaderCarrier(replyMsg.Header))

	if err := r.conn.PublishMsg(replyMsg); err != nil {
		replySpan.RecordError(err)
		replySpan.SetStatus(codes.Error, err.Error())
		logger.Error("Failed to send reply", "reply_subject", replySubject, "error", err.Error())
		return err
	}
	replySpan.SetStatus(codes.Ok, "")
	return nil
}

// QueueSubscribeDispatch subscribes with a queue group and hands each message
// to dispatch inside the NATS callback, without a goroutine, so delivery
// order survives until the dispatcher. The processing span ends when
// dispatch calls reply; the drain wait ends when it calls done.
func (r *MessagingRepository) QueueSubscribeDispatch(ctx context.Context, subject string, queue string, dispatch contracts.DispatchFunc) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.isShuttingDown {
		return fmt.Errorf("cannot queue subscribe with dispatch to %s: repository is shutting down", subject)
	}

	if !r.IsConnected() {
		return fmt.Errorf("cannot queue subscribe with dispatch to %s: NATS connection not available", subject)
	}

	r.logger.InfoContext(ctx, "Creating NATS queue subscription with dispatch", "subject", subject, "queue", queue)

	natsHandler := func(msg *nats.Msg) {
		msgCtx := otel.GetTextMapPropagator().Extract(ctx, natsHeaderCarrier(msg.Header))
		data := append([]byte(nil), msg.Data...)
		r.dispatchWg.Add(1)
		spanCtx, reply := r.dispatchReply(msgCtx, msg.Subject, msg.Reply, len(data))
		var once sync.Once
		dispatch(spanCtx, data, msg.Subject, reply, func() { once.Do(r.dispatchWg.Done) })
	}

	sub, err := r.conn.QueueSubscribe(subject, queue, natsHandler)
	if err != nil {
		r.logger.Error("Failed to queue subscribe with dispatch to NATS", "subject", subject, "queue", queue, "error", err.Error())
		return fmt.Errorf("failed to queue subscribe with dispatch to subject %s with queue %s: %w", subject, queue, err)
	}

	if err := sub.SetPendingLimits(r.pendingMsgLimit, r.pendingBytesLimit); err != nil {
		_ = sub.Unsubscribe()
		return fmt.Errorf("failed to set pending limits on subscription %s: %w", subject, err)
	}

	r.subscriptions = append(r.subscriptions, sub)
	r.dispatchSubs = append(r.dispatchSubs, sub)

	r.logger.Info("NATS queue subscription with dispatch created successfully", "subject", subject, "queue", queue)
	return nil
}

// dispatchReply starts the processing span for one dispatched message and
// returns a reply function that publishes at most once, then ends the span.
func (r *MessagingRepository) dispatchReply(msgCtx context.Context, msgSubject, replySubject string, size int) (context.Context, func([]byte) error) {
	spanCtx, span := tracer.Start(msgCtx, "nats.process",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", msgSubject),
			attribute.String("messaging.operation.type", "process"),
			attribute.Int("messaging.message.body.size", size),
		),
	)
	spanCtx, logger := logging.WithRequestID(spanCtx, r.logger)
	logger.Debug("NATS queue message with dispatch received", "subject", msgSubject, "has_reply", replySubject != "")

	var once sync.Once
	return spanCtx, func(replyData []byte) error {
		var err error
		once.Do(func() {
			defer span.End()
			if replySubject != "" {
				err = r.publishReply(spanCtx, logger, replySubject, replyData)
			}
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				return
			}
			span.SetStatus(codes.Ok, "")
		})
		return err
	}
}

// Publish publishes a message to NATS
func (r *MessagingRepository) Publish(ctx context.Context, subject string, data []byte) error {
	logger := logging.FromContext(ctx, r.logger)

	logger.Debug("Publishing message to NATS", "subject", subject, "size", len(data))

	// Check connection state before publishing
	if !r.IsConnected() {
		r.logger.Error("Cannot publish: NATS connection not available", "subject", subject)
		return fmt.Errorf("NATS connection not available for publishing to subject %s", subject)
	}

	ctx, span := tracer.Start(ctx, "nats.publish",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", subject),
			attribute.Int("messaging.message.body.size", len(data)),
		),
	)
	defer span.End()

	msg := nats.NewMsg(subject)
	msg.Header = make(nats.Header)
	msg.Data = data
	otel.GetTextMapPropagator().Inject(ctx, natsHeaderCarrier(msg.Header))

	if err := r.conn.PublishMsg(msg); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.Error("Failed to publish message to NATS", "subject", subject, "error", err.Error())
		return fmt.Errorf("failed to publish message to subject %s: %w", subject, err)
	}

	span.SetStatus(codes.Ok, "")
	logger.Debug("Message published to NATS successfully", "subject", subject, "size", len(data))
	return nil
}

// waitForHandlers waits for in-flight message handler goroutines to finish,
// bounded by the provided timeout so shutdown cannot hang indefinitely.
// Returns true if the wait timed out, false if all handlers finished in time.
func (r *MessagingRepository) waitForHandlers(timeout time.Duration) bool {
	if timeout <= 0 {
		r.logger.Warn("No time remaining to wait for in-flight NATS handlers")
		return false
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return false
	case <-time.After(timeout):
		r.logger.Warn("Timed out waiting for in-flight NATS handlers", "timeout", timeout)
		return true
	}
}

// stopAccepting stops subs from accepting new requests; requests already
// delivered still run. A closed or draining connection has already stopped
// them.
func (r *MessagingRepository) stopAccepting(subs []*nats.Subscription) {
	if r.conn == nil || r.conn.IsClosed() || r.conn.IsDraining() {
		return
	}
	for _, sub := range subs {
		if err := sub.Drain(); err != nil {
			r.logger.Warn("Failed to drain subscription", "subject", sub.Subject, "error", err.Error())
		}
	}
}

// waitAccepted waits, bounded by deadline, for every request subs accepted to
// finish, whatever the connection state, because accepted work outlives it.
// The wait starts only once each subscription has stopped delivering, so no
// wg.Add can race it.
func (r *MessagingRepository) waitAccepted(subs []*nats.Subscription, wg *sync.WaitGroup, deadline time.Time) {
	if len(subs) == 0 {
		return
	}
	for _, sub := range subs {
		for sub.IsValid() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Until(deadline)):
		r.logger.Warn("Timed out waiting for accepted requests to finish", "subscriptions", len(subs))
	}
}

// waitForJetStreamWorkers waits for all goroutines tracked by r.jsWg to finish,
// bounded by timeout. Returns true if it timed out.
func (r *MessagingRepository) waitForJetStreamWorkers(timeout time.Duration) bool {
	if timeout <= 0 {
		r.logger.Warn("No time remaining to wait for in-flight JetStream workers")
		return true
	}
	done := make(chan struct{})
	go func() {
		r.jsWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return false
	case <-time.After(timeout):
		r.logger.Warn("Timed out waiting for in-flight JetStream workers", "timeout", timeout)
		return true
	}
}

// DrainWithTimeout performs graceful NATS connection drain with timeout
func (r *MessagingRepository) DrainWithTimeout() error {
	r.mu.Lock()
	r.isShuttingDown = true
	totalSubscriptions := len(r.subscriptions)
	dispatchSubs := r.dispatchSubs
	serveSubs := r.serveSubs
	consumeContexts := r.consumeContexts
	r.consumeContexts = nil
	legacyConsumer, legacyAdvisorySub := r.legacyConsumer, r.legacyAdvisorySub
	r.legacyConsumer, r.legacyAdvisorySub = nil, nil
	r.mu.Unlock()

	// Record the deadline before stopping consumers so the entire
	// shutdown sequence — consumer stop plus connection drain — is
	// bounded by drainTimeout.
	deadline := time.Now().Add(r.drainTimeout)

	// Stop accepting dispatch requests before any wait, so a request cannot
	// arrive late and find the shared deadline already spent. Queue-group
	// peers answer the serve subscriptions' requests from here on.
	r.stopAccepting(serveSubs)
	r.stopAccepting(dispatchSubs)

	// Phase 1: Stop JetStream consumers and wait for each one to fully close.
	//
	// In nats.go v1.43, Stop() only signals the internal goroutine to halt by
	// closing sub.done; it returns immediately while the goroutine may still be
	// inside our callback (which spawns a jsWg goroutine before returning).
	// Calling waitForJetStreamWorkers before the internal goroutine has exited
	// creates a race: jsWg.Wait() can observe zero before jsWg.Add(1) fires.
	//
	// The fix: after Stop(), wait for cc.Closed() which is closed only after
	// the internal goroutine has fully exited and will never call our callback
	// again. Only then is it safe to wait on jsWg.
	// Signal every consumer before waiting on any, so a slow one cannot
	// spend the shared deadline while the others keep fetching. The legacy
	// consumer is waited on first: its in-flight delivery gets
	// legacyAccessShutdownGrace before it is canceled and left for
	// redelivery, and it must settle while the connection is open.
	// Each Closed channel is taken before Stop: once the subscription is
	// unsubscribed, nats.go returns an already-closed channel even while
	// the last callback is still running.
	r.signalLegacyAccessStop(legacyConsumer, legacyAdvisorySub)
	closed := make([]<-chan struct{}, len(consumeContexts))
	for i, cc := range consumeContexts {
		closed[i] = cc.Closed()
		cc.Stop()
	}
	if legacyConsumer != nil {
		legacyConsumer.awaitStop(deadline)
	}

	for _, consumerClosed := range closed {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			r.logger.Warn("Drain budget exhausted before all JetStream consumers stopped")
			break
		}
		select {
		case <-consumerClosed:
		case <-time.After(remaining):
			r.logger.Warn("Timed out waiting for JetStream consumer to close",
				"remaining", remaining)
		}
	}

	// Phase 2: Wait for all in-flight JetStream goroutines to finish BEFORE
	// draining the NATS connection. These goroutines publish domain events via
	// conn; if conn.Drain() closes the connection first, those publishes fail.
	// jsWg is separate from wg so we don't accidentally wait for core-NATS
	// callbacks that are still active on the open connection.
	// It is safe to call jsWg.Wait() here because all consumers are fully closed
	// (cc.Closed() returned above) so no new jsWg.Add(1) calls can fire.
	jsWorkersTimedOut := r.waitForJetStreamWorkers(time.Until(deadline))

	// Dispatched requests and serve handlers reply after their NATS callback
	// returns, so they too must finish before conn.Drain(): once it reaches
	// draining publishes, a reply fails and the requester times out.
	r.waitAccepted(dispatchSubs, &r.dispatchWg, deadline)
	r.waitAccepted(serveSubs, &r.serveWg, deadline)

	r.logger.Info("Starting NATS graceful drain sequence", "timeout", r.drainTimeout, "subscriptions", totalSubscriptions)

	if r.conn == nil {
		r.logger.Warn("NATS connection is nil, skipping drain")
		r.waitForHandlers(time.Until(deadline))
		return nil
	}

	if r.conn.IsClosed() {
		r.logger.Info("NATS connection already closed, no drain needed")
		r.waitForHandlers(time.Until(deadline))
		return nil
	}

	if r.conn.IsDraining() {
		r.logger.Info("NATS connection already draining, waiting for completion")
		// Callbacks can still fire until the connection is fully closed, so
		// wait for IsClosed before calling wg.Wait() to avoid a concurrent
		// Add/Wait panic.
		drainDone := make(chan struct{})
		go func() {
			for !r.conn.IsClosed() {
				time.Sleep(100 * time.Millisecond)
			}
			close(drainDone)
		}()
		select {
		case <-drainDone:
		case <-time.After(time.Until(deadline)):
			r.logger.Warn("Timed out waiting for ongoing NATS drain", "timeout", r.drainTimeout)
			return fmt.Errorf("timed out waiting for ongoing NATS drain after %s", r.drainTimeout)
		}
		r.waitForHandlers(time.Until(deadline))
		return nil
	}

	// Phase 3: Drain core NATS subscriptions.
	r.logger.Debug("Initiating NATS connection drain")

	if err := r.conn.Drain(); err != nil {
		r.logger.Error("Failed to start NATS drain", "error", err.Error())
		return fmt.Errorf("failed to drain NATS connection: %w", err)
	}

	// Wait for drain to complete, bounded by the remaining deadline.
	drainTimedOut := false
	select {
	case <-time.After(time.Until(deadline)):
		drainTimedOut = true
		r.logger.Warn("NATS drain timeout reached", "timeout", r.drainTimeout)
	case <-func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			for !r.conn.IsClosed() {
				time.Sleep(100 * time.Millisecond)
			}
			close(done)
		}()
		return done
	}():
		// Drain completed before timeout
	}

	// Phase 4: Wait for core-NATS handler goroutines, bounded by remaining budget.
	// conn.Drain() only waits for subscriber callbacks to return, not for
	// goroutines they spawn; r.wg covers those spawned goroutines.
	handlersTimedOut := r.waitForHandlers(time.Until(deadline))

	if jsWorkersTimedOut || drainTimedOut || handlersTimedOut {
		r.logger.Warn("NATS drain did not complete cleanly",
			"js_workers_timed_out", jsWorkersTimedOut,
			"drain_timed_out", drainTimedOut,
			"handlers_timed_out", handlersTimedOut,
			"subscriptions_processed", totalSubscriptions)
		switch {
		case jsWorkersTimedOut && drainTimedOut && handlersTimedOut:
			return fmt.Errorf("JetStream worker wait, NATS drain, and handler wait all timed out after %s", r.drainTimeout)
		case jsWorkersTimedOut && drainTimedOut:
			return fmt.Errorf("JetStream worker wait and NATS drain both timed out after %s", r.drainTimeout)
		case jsWorkersTimedOut && handlersTimedOut:
			return fmt.Errorf("JetStream worker wait and handler wait both timed out after %s", r.drainTimeout)
		case drainTimedOut && handlersTimedOut:
			return fmt.Errorf("NATS drain and in-flight handler wait both timed out after %s", r.drainTimeout)
		case jsWorkersTimedOut:
			return fmt.Errorf("timed out waiting for in-flight JetStream workers to finish after %s", r.drainTimeout)
		case drainTimedOut:
			return fmt.Errorf("NATS drain timed out after %s", r.drainTimeout)
		default: // handlersTimedOut only
			return fmt.Errorf("NATS drain completed but timed out waiting for in-flight handlers to finish")
		}
	}

	r.logger.Info("NATS drain completed successfully", "subscriptions_processed", totalSubscriptions)
	return nil
}

// Close closes the NATS connection and all subscriptions
func (r *MessagingRepository) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	logger := r.logger
	totalSubscriptions := len(r.subscriptions)

	logger.Info("Initiating NATS repository close sequence", "total_subscriptions", totalSubscriptions)

	// First, attempt graceful drain if not already shutting down
	if !r.isShuttingDown {
		logger.Info("Close called without drain, attempting graceful drain first")
		r.mu.Unlock() // Unlock to call DrainWithTimeout
		if err := r.DrainWithTimeout(); err != nil {
			logger.Warn("Graceful drain failed, proceeding with immediate close", "error", err.Error())
		}
		r.mu.Lock() // Re-lock for the rest of the method
	}

	// Unsubscribe from all subscriptions with detailed tracking
	subscriptionErrors := 0
	for i, sub := range r.subscriptions {
		if sub == nil {
			logger.Warn("Null subscription found during cleanup", "index", i)
			continue
		}

		if !sub.IsValid() {
			logger.Debug("Invalid subscription found during cleanup", "index", i)
			continue
		}

		logger.Debug("Unsubscribing from subscription",
			"index", i,
			"subject", sub.Subject,
			"queue", sub.Queue)

		if err := sub.Unsubscribe(); err != nil {
			subscriptionErrors++
			logger.Error("Failed to unsubscribe from subscription", "index", i, "subject", sub.Subject, "error", err.Error())
		} else {
			logger.Debug("Successfully unsubscribed from subscription",
				"index", i,
				"subject", sub.Subject,
				"queue", sub.Queue)
		}
	}

	// Clear subscriptions array
	r.subscriptions = nil
	r.dispatchSubs = nil

	logger.Info("Subscription cleanup completed",
		"total_subscriptions", totalSubscriptions,
		"subscription_errors", subscriptionErrors,
		"success_rate", fmt.Sprintf("%.2f%%", float64(totalSubscriptions-subscriptionErrors)/float64(totalSubscriptions)*100))

	// Close the connection if not already closed
	if r.conn != nil && !r.conn.IsClosed() {
		logger.Info("Closing NATS connection",
			"connection_status", r.conn.Status().String())

		r.conn.Close()

		logger.Info("NATS connection closed successfully")
	} else {
		logger.Info("NATS connection already closed or nil")
	}

	logger.Info("NATS repository close sequence completed", "subscription_errors", subscriptionErrors)
	return nil
}

// HealthCheck checks the health of the NATS connection
func (r *MessagingRepository) HealthCheck(ctx context.Context) error {
	r.logger.Debug("NATS health check initiated")

	// Check basic connection state
	if r.conn == nil {
		r.logger.Warn("NATS health check failed: connection is nil")
		return fmt.Errorf("%s: NATS connection is nil", constants.ErrHealthCheck)
	}

	r.logger.Debug("NATS connection diagnostics", "status", r.conn.Status().String(), "connected", r.conn.IsConnected())

	if !r.conn.IsConnected() {
		r.logger.Warn("NATS health check failed: connection not connected", "status", r.conn.Status().String())
		return fmt.Errorf("%s: NATS connection is not connected", constants.ErrHealthCheck)
	}

	// Check if we can get server info
	if r.conn.Status() != nats.CONNECTED {
		r.logger.Warn("NATS health check failed: connection status not connected",
			"status", r.conn.Status().String(),
			"expected", nats.CONNECTED.String())
		return fmt.Errorf("%s: NATS connection status is not connected: %s", constants.ErrHealthCheck, r.conn.Status())
	}

	// Check subscription health
	r.mu.RLock()
	totalSubs := len(r.subscriptions)
	activeSubs := 0
	for _, sub := range r.subscriptions {
		if sub != nil && sub.IsValid() {
			activeSubs++
		}
	}
	r.mu.RUnlock()

	healthRatio := float64(activeSubs) / float64(totalSubs) * 100
	if totalSubs > 0 && healthRatio < 90 {
		r.logger.Warn("NATS subscription health degraded",
			"total_subscriptions", totalSubs,
			"active_subscriptions", activeSubs,
			"health_ratio", fmt.Sprintf("%.2f%%", healthRatio))
	}

	// Check auth repository if configured
	if r.authRepo != nil {
		if err := r.authRepo.HealthCheck(ctx); err != nil {
			r.logger.Warn("NATS auth repository health check failed",
				"error", err.Error())
			// Don't fail the overall health check for auth issues
		}
	}

	r.logger.Debug("NATS health check completed successfully", "status", "healthy", "subscriptions", totalSubs)

	return nil
}

// =================
// AUTHENTICATION OPERATIONS (delegated to AuthRepository)
// =================

// ValidateToken validates a JWT token and returns principal information
func (r *MessagingRepository) ValidateToken(ctx context.Context, token string) (*contracts.Principal, error) {
	r.logger.Debug("NATS delegating token validation to auth repository")

	if r.authRepo == nil {
		r.logger.Error("Token validation failed: auth repository not configured")
		return nil, fmt.Errorf(constants.ErrAuthRepoNotConfigured)
	}

	principal, err := r.authRepo.ValidateToken(ctx, token)
	if err != nil {
		return nil, err
	}

	r.logger.Debug("Token validation delegation completed successfully")
	return principal, nil
}

// ParsePrincipals parses principals from HTTP headers with delegation support
func (r *MessagingRepository) ParsePrincipals(ctx context.Context, headers map[string]string) ([]contracts.Principal, error) {
	r.logger.Debug("NATS delegating principal parsing to auth repository", "headers_count", len(headers))

	if r.authRepo == nil {
		r.logger.Error("Principal parsing failed: auth repository not configured")
		return nil, fmt.Errorf(constants.ErrAuthRepoNotConfigured)
	}

	principals, err := r.authRepo.ParsePrincipals(ctx, headers)
	if err != nil {
		return nil, err
	}

	r.logger.Debug("Principal parsing delegation completed successfully", "principals_count", len(principals))
	return principals, nil
}

// =================
// UTILITY METHODS (preserved)
// =================

// GetConnection returns the underlying NATS connection
func (r *MessagingRepository) GetConnection() *nats.Conn {
	return r.conn
}

// GetSubscriptionCount returns the number of active subscriptions
func (r *MessagingRepository) GetSubscriptionCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.subscriptions)
}

// IsConnected checks if the NATS connection is active
func (r *MessagingRepository) IsConnected() bool {
	return r.conn != nil && r.conn.IsConnected()
}

// GetMetrics returns messaging repository metrics for monitoring
func (r *MessagingRepository) GetMetrics() map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Calculate subscription health
	totalSubs := len(r.subscriptions)
	activeSubs := 0
	for _, sub := range r.subscriptions {
		if sub != nil && sub.IsValid() {
			activeSubs++
		}
	}

	healthRatio := float64(0)
	if totalSubs > 0 {
		healthRatio = float64(activeSubs) / float64(totalSubs) * 100
	}

	connectionStatus := "unknown"
	connected := false
	if r.conn != nil {
		connectionStatus = r.conn.Status().String()
		connected = r.conn.IsConnected()
	}

	workerCapacity := cap(r.sem)
	workersInFlight := len(r.sem)

	return map[string]interface{}{
		"connection_status":    connectionStatus,
		"connected":            connected,
		"total_subscriptions":  totalSubs,
		"active_subscriptions": activeSubs,
		"subscription_health":  fmt.Sprintf("%.2f%%", healthRatio),
		"is_shutting_down":     r.isShuttingDown,
		"drain_timeout":        r.drainTimeout,
		"auth_repo_configured": r.authRepo != nil,
		"worker_capacity":      workerCapacity,
		"workers_in_flight":    workersInFlight,
	}
}

// GetConnectionStatus returns detailed connection status for monitoring
func (r *MessagingRepository) GetConnectionStatus() map[string]interface{} {
	status := map[string]interface{}{
		"component":          "messaging_repository",
		"status":             "initialized",
		"subscription_count": len(r.subscriptions),
		"is_shutting_down":   r.isShuttingDown,
	}

	if r.conn != nil && r.conn.IsConnected() {
		status["status"] = "connected"
		if r.conn.ConnectedUrl() != "" {
			status["connected_url"] = r.conn.ConnectedUrl()
		}
	} else if r.conn != nil {
		switch {
		case r.conn.IsClosed():
			status["status"] = "closed"
		case r.conn.IsReconnecting():
			status["status"] = "reconnecting"
		}
	}

	return status
}

// =================
// JETSTREAM OPERATIONS
// =================

// acquireWorkerSlot blocks until a local worker slot (r.sem) is free or ctx
// is canceled, reporting whether it acquired a slot. AckWait's redelivery
// timer starts at JetStream delivery — before this call is ever reached —
// so under uneven per-pod load (rollout, replica outage) a message can
// queue here for longer than AckWait while waiting for local worker
// capacity, causing a premature redelivery before its handler even starts.
// Sending periodic InProgress heartbeats while queued resets that timer
// without acking, so slow-but-alive queueing no longer competes with
// AckWait the way it did with a plain blocking send. ctx is canceled by the
// caller (cmd/lfx-indexer/main.go) before DrainWithTimeout is called, so
// this must stop waiting rather than start a handler with an
// already-canceled context; the caller must not release a slot it never
// acquired.
func (r *MessagingRepository) acquireWorkerSlot(ctx context.Context, msg jetstream.Msg, subject string) bool {
	if ctx.Err() != nil {
		return false
	}

	select {
	case r.sem <- struct{}{}:
		// select does not favor one ready case over another, so a slot send
		// can still win a race against an already-canceled ctx; recheck
		// before honoring it.
		if ctx.Err() != nil {
			<-r.sem
			return false
		}
		return true
	default:
	}

	// A third of AckWait leaves two more chances to heartbeat before AckWait
	// would otherwise expire, tolerating a missed or slow heartbeat.
	heartbeat := time.NewTicker(r.ackWait / 3)
	defer heartbeat.Stop()
	for {
		select {
		case r.sem <- struct{}{}:
			if ctx.Err() != nil {
				<-r.sem
				r.logger.WarnContext(ctx, "Abandoning wait for a worker slot, context canceled",
					"subject", subject)
				return false
			}
			// The ticker only fires every ackWait/3; without a heartbeat
			// here the handler can start with as little as ~2/3 of AckWait
			// left if acquisition lands just before the next tick.
			if err := msg.InProgress(); err != nil {
				r.logger.WarnContext(ctx, "Failed to send JetStream InProgress heartbeat on worker slot acquisition",
					"error", err,
					"subject", subject)
			}
			return true
		case <-ctx.Done():
			r.logger.WarnContext(ctx, "Abandoning wait for a worker slot, context canceled",
				"subject", subject)
			return false
		case <-heartbeat.C:
			if err := msg.InProgress(); err != nil {
				r.logger.WarnContext(ctx, "Failed to send JetStream InProgress heartbeat while queued for a worker slot",
					"error", err,
					"subject", subject)
			}
		}
	}
}

// ConsumeWithJetStream creates a durable JetStream consumer on streamName,
// filtering on filterSubjects, and delivers messages to handler. On handler
// error the message is NAKed with exponential-backoff jitter; on success it
// is ACKed. The consumer is stopped automatically when DrainWithTimeout is
// called.
func (r *MessagingRepository) ConsumeWithJetStream(
	ctx context.Context,
	streamName string,
	filterSubjects []string,
	handler func(context.Context, []byte, string) error,
) error {
	js, err := jetstream.New(r.conn)
	if err != nil {
		r.logger.ErrorContext(ctx, "Failed to create JetStream client for consumer",
			"error", err,
			"stream", streamName,
			"consumer", constants.ConsumerNameIndexer)
		return fmt.Errorf("failed to create JetStream client: %w", err)
	}

	cfg := jetstream.ConsumerConfig{
		Name:           constants.ConsumerNameIndexer,
		Durable:        constants.ConsumerNameIndexer,
		FilterSubjects: filterSubjects,
		AckPolicy:      jetstream.AckExplicitPolicy,
		// MaxDeliver: 5 = 1 initial delivery + up to 4 redeliveries (~15 s total;
		// nakDelay caps at 1s, 2s, 4s, 8s — the 5-min ceiling needs delivery ≥10).
		// After 5 attempts JetStream stops redelivering to this consumer; the
		// stream message stays until maxAge/maxBytes eviction (not deleted).
		MaxDeliver: 5,
		AckWait:    r.ackWait,
		// r.maxAckPending bounds outstanding deliveries across the whole
		// durable consumer (cluster-wide, shared by every pod), not just this
		// pod's worker capacity (cap(r.sem)). A message queued for a local
		// worker slot (see acquireWorkerSlot) heartbeats instead of blocking
		// AckWait's clock, so it can now occupy a MaxAckPending slot
		// indefinitely while queued — including on a persistently
		// overloaded pod — rather than expiring and freeing that slot for a
		// healthier replica. Size r.maxAckPending to the aggregate worker
		// capacity across all replicas (e.g. workerCount * replica count) —
		// not just this pod's — so one pod's backlog can't starve the rest
		// of the consumer's throughput.
		MaxAckPending: r.maxAckPending,
		// DeliverAllPolicy (the default) is intentionally used here rather than
		// DeliverNewPolicy. DeliverNewPolicy would skip any messages that landed
		// in the stream between stream-CRD creation and pod startup — a real loss
		// window since Argo CD applies the CRD before the Deployment rolls out.
		// With DeliverAllPolicy:
		//   - First creation (new deployment): stream is brand-new so there is
		//     nothing to replay; all messages are effectively "new".
		//   - Pod restart: NATS server restores the durable consumer's ACK floor
		//     automatically; messages are not replayed from the beginning.
	}

	consumer, err := js.CreateOrUpdateConsumer(ctx, streamName, cfg)
	if err != nil {
		r.logger.ErrorContext(ctx, "Failed to create JetStream durable consumer",
			"error", err,
			"stream", streamName,
			"consumer", cfg.Name)
		return fmt.Errorf("failed to create JetStream consumer on stream %s: %w", streamName, err)
	}

	// consumeErrHandler is called by the nats.go library when a consumer-level
	// error occurs. Not all errors are terminal: nats.go sends transient errors
	// such as ErrNoHeartbeat and ErrConsumerLeadershipChanged to this handler
	// but auto-recovers from them internally. Exiting on those would cause all
	// replicas to restart simultaneously during a brief NATS interruption.
	//
	// Terminal errors (ErrConsumerDeleted, ErrBadRequest) stop the consume loop
	// permanently — no further messages will ever be delivered. The only
	// recovery is a pod restart to recreate/reattach the consumer.
	consumeErrHandler := func(_ jetstream.ConsumeContext, err error) {
		isTerminal := errors.Is(err, jetstream.ErrConsumerDeleted) ||
			errors.Is(err, jetstream.ErrBadRequest)

		if isTerminal {
			r.logger.Error("JetStream consumer encountered a terminal error — exiting for pod restart",
				"error", err,
				"stream", streamName,
				"consumer", cfg.Name)
			os.Exit(1)
		}

		// Transient errors: log at Warn and let nats.go auto-recover.
		r.logger.Warn("JetStream consumer transient error (auto-recovering)",
			"error", err,
			"stream", streamName,
			"consumer", cfg.Name)
	}

	consumeCtx, err := consumer.Consume(func(msg jetstream.Msg) {
		// Extract trace context and snapshot message fields while still
		// in the consumer callback goroutine (msg is only valid here).
		msgCtx := otel.GetTextMapPropagator().Extract(ctx, natsHeaderCarrier(msg.Headers()))
		data := append([]byte(nil), msg.Data()...)
		subject := msg.Subject()

		// Track in r.wg (all handlers) AND r.jsWg (JetStream-only) so
		// DrainWithTimeout can wait for JetStream workers before draining the
		// connection (preventing domain-event publishes on a closed connection).
		r.wg.Add(1)
		r.jsWg.Add(1)
		// Acquiring the worker slot happens inside this goroutine, not the
		// callback, so the callback returns immediately and nats.go can keep
		// delivering. nats.go's client buffers and invokes this callback
		// serially: if acquiring instead blocked the callback itself, every
		// message still sitting in that client-side buffer behind the one
		// currently waiting would receive no InProgress heartbeat and could
		// hit AckWait and redeliver before this callback ever reached it.
		// Spawning per-message means every delivered message heartbeats on
		// its own while queued for a slot, regardless of how many others are
		// ahead of it.
		go func() {
			defer func() {
				r.jsWg.Done()
				r.wg.Done()
			}()
			if !r.acquireWorkerSlot(msgCtx, msg, subject) {
				// ctx was canceled while queued; no slot was acquired, so
				// none must be released. The connection is still open during
				// drain, so Nak immediately instead of leaving the message
				// un-acked: it was recently heartbeated, so waiting out a
				// full AckWait would otherwise delay handoff to a surviving
				// replica for no benefit, at the same delivery-count cost.
				if err := msg.Nak(); err != nil {
					r.logger.WarnContext(msgCtx, "Failed to Nak message abandoned while queued for a worker slot",
						"error", err,
						"subject", subject)
				}
				return
			}
			defer func() { <-r.sem }()

			spanCtx, span := tracer.Start(msgCtx, "jetstream.process",
				trace.WithSpanKind(trace.SpanKindConsumer),
				trace.WithAttributes(
					attribute.String("messaging.system", "nats"),
					attribute.String("messaging.destination.name", subject),
					attribute.String("messaging.operation.type", "process"),
					attribute.Int("messaging.message.body.size", len(data)),
				),
			)
			defer span.End()

			if err := handler(spanCtx, data, subject); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				r.logger.ErrorContext(spanCtx, "JetStream message handler failed — NAKing with backoff",
					"error", err,
					"subject", subject,
					"consumer", cfg.Name)
				// MaxDeliver stops delivery after this attempt. Surface a separate
				// actionable signal while the source stream still has the message;
				// never include raw payload, headers or actor references in it.
				if meta, metaErr := msg.Metadata(); metaErr == nil && meta != nil &&
					meta.NumDelivered >= uint64(cfg.MaxDeliver) {
					r.logger.ErrorContext(spanCtx, "JetStream message exhausted delivery attempts — durable reconciliation required",
						"subject", subject,
						"stream", streamName,
						"consumer", cfg.Name,
						"stream_sequence", meta.Sequence.Stream)
				}
				if nakErr := msg.NakWithDelay(nakDelay(msg)); nakErr != nil {
					r.logger.ErrorContext(spanCtx, "Failed to NAK JetStream message",
						"error", nakErr,
						"subject", subject)
				}
				return
			}
			span.SetStatus(codes.Ok, "")
			if ackErr := msg.Ack(); ackErr != nil {
				r.logger.ErrorContext(spanCtx, "Failed to ACK JetStream message",
					"error", ackErr,
					"subject", subject)
			}
		}()
	}, jetstream.ConsumeErrHandler(consumeErrHandler))
	if err != nil {
		r.logger.ErrorContext(ctx, "Failed to start JetStream consume loop",
			"error", err,
			"stream", streamName,
			"consumer", cfg.Name)
		return fmt.Errorf("failed to start JetStream consume loop: %w", err)
	}

	r.logger.InfoContext(ctx, "JetStream durable consumer started",
		"stream", streamName,
		"consumer", cfg.Name,
		"filter_subjects", filterSubjects)

	// Guard against a race where DrainWithTimeout has already copied and
	// cleared consumeContexts before we append: if shutdown has started,
	// stop the consumer immediately so it is not leaked.
	r.mu.Lock()
	if r.isShuttingDown {
		r.mu.Unlock()
		consumeCtx.Stop()
		return fmt.Errorf("cannot start JetStream consumer on %s: messaging repository is shutting down", streamName)
	}
	r.consumeContexts = append(r.consumeContexts, consumeCtx)
	r.mu.Unlock()

	return nil
}

// nakMaxBackoff is the upper bound on the NAK retry delay. Without a cap,
// the exponential formula would grow without bound (e.g. 2^17 s ≈ 36 h),
// causing messages to wait longer than the stream's maxAge (24 h) and be
// dropped before their next delivery attempt.
const nakMaxBackoff = 5 * time.Minute

// nakMaxExp is the maximum exponent used in the backoff formula. At exponent 9,
// 2^9 s = 512 s > nakMaxBackoff (300 s), so the cap always fires for attempts
// beyond 10. Capping here prevents the multiplication
//
//	time.Second * time.Duration(math.Pow(2, exp))
//
// from overflowing int64 at delivery 35+ (where 2^34 * 1e9 ≈ 1.72e19 > int64
// max ≈ 9.22e18), which would produce a negative duration and panic rand.Int63n.
const nakMaxExp = 9

// nakDelay returns an exponential backoff duration with full jitter based on
// the message delivery attempt count, capped at nakMaxBackoff. Full jitter
// (random in [0, cap]) prevents correlated retries across service replicas.
//
// Attempt 1 → rand(0, 1s)
// Attempt 2 → rand(0, 2s)
// ...
// Attempt ≥10 → rand(0, 5min)  (capped)
func nakDelay(msg jetstream.Msg) time.Duration {
	meta, err := msg.Metadata()
	if err != nil || meta == nil {
		return time.Second
	}
	exp := float64(meta.NumDelivered - 1)
	if exp > nakMaxExp {
		exp = nakMaxExp
	}
	maxDelay := time.Second * time.Duration(math.Pow(2, exp))
	if maxDelay > nakMaxBackoff {
		maxDelay = nakMaxBackoff
	}
	return time.Duration(rand.Int63n(int64(maxDelay) + 1))
}
