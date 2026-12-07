// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// legacyAccessShutdownGrace is how long shutdown lets the in-flight delivery
// finish before canceling it, as fga-sync's accessMutationShutdownGrace. A
// var so tests can shorten it.
var legacyAccessShutdownGrace = 5 * time.Second

// legacyAccessRecoveryInterval spaces attempts to recreate a deleted
// consumer, as fga-sync's accessMutationRecoveryInterval. A var so tests can
// shorten it.
var legacyAccessRecoveryInterval = 2 * time.Second

// legacyAccessConsumerConfig is the config the consumer is created with.
// Tests replace it to shorten the BackOff; production never does.
var legacyAccessConsumerConfig = legacyAccessMutationConsumerConfig

// legacyAccessMutationConsumerConfig returns lfx-v2-fga-sync's
// accessMutationConsumerConfig field for field. Both services create the same
// durable consumer with CreateOrUpdateConsumer, so any difference makes each
// start rewrite the other's settings. AckWait stays unset, so the server
// uses the first BackOff step. MaxAckPending 1 keeps one message in flight
// across both services, which keeps the operations on an object in publish
// order.
func legacyAccessMutationConsumerConfig() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Name:          constants.LegacyAccessConsumer,
		Durable:       constants.LegacyAccessConsumer,
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
		MaxDeliver:    7,
		BackOff: []time.Duration{
			2 * time.Minute,
			2 * time.Minute,
			5 * time.Minute,
			10 * time.Minute,
			15 * time.Minute,
			30 * time.Minute,
		},
		MaxAckPending: 1,
		FilterSubjects: []string{
			constants.LegacyUpdateAccessSubject,
			constants.LegacyDeleteAccessSubject,
			constants.LegacyMemberPutSubject,
			constants.LegacyMemberRemoveSubject,
		},
	}
}

type legacyConsumerFactory interface {
	CreateOrUpdateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error)
}

// legacyAccessConsumer owns the consume context and recreates it if the
// shared durable consumer is deleted while the service runs. It is
// fga-sync's accessMutationConsumerManager.
type legacyAccessConsumer struct {
	// ctx is detached from the caller's context, so a delivery in flight at
	// shutdown gets the grace period; cancel ends it after that.
	ctx        context.Context
	cancel     context.CancelFunc
	factory    legacyConsumerFactory
	process    contracts.LegacyAccessProcessor
	logger     *slog.Logger
	current    jetstream.ConsumeContext
	recover    chan struct{}
	stop       chan struct{}
	closed     chan struct{}
	stopOnce   sync.Once
	generation atomic.Uint64
	deleted    atomic.Uint64
	// currentClosed is current.Closed(), taken before current can stop.
	// nats.go returns an already-closed channel once the subscription is
	// unsubscribed, which happens while the last callback may still run.
	currentClosed <-chan struct{}
}

func startLegacyAccessConsumer(
	ctx context.Context, factory legacyConsumerFactory, process contracts.LegacyAccessProcessor, logger *slog.Logger,
) (*legacyAccessConsumer, error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &legacyAccessConsumer{
		ctx:     ctx,
		cancel:  cancel,
		factory: factory,
		process: process,
		logger:  logger,
		recover: make(chan struct{}, 1),
		stop:    make(chan struct{}),
		closed:  make(chan struct{}),
	}
	if err := c.startCurrent(); err != nil {
		cancel()
		return nil, err
	}
	go c.run()
	return c, nil
}

func (c *legacyAccessConsumer) startCurrent() error {
	generation := c.generation.Add(1)
	consumer, err := c.factory.CreateOrUpdateConsumer(c.ctx, constants.LegacyAccessStream, legacyAccessConsumerConfig())
	if err != nil {
		return fmt.Errorf("create or update consumer %s on stream %s: %w",
			constants.LegacyAccessConsumer, constants.LegacyAccessStream, err)
	}
	// The callback runs one delivery at a time and settles it before
	// returning, so Closed fires only after the in-flight delivery is done.
	c.current, err = consumer.Consume(
		func(msg jetstream.Msg) { c.deliver(msg) },
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, consumeErr error) {
			c.handleConsumeError(consumeErr, generation)
		}),
	)
	if err != nil {
		return err
	}
	c.currentClosed = c.current.Closed()
	return nil
}

func (c *legacyAccessConsumer) deliver(msg jetstream.Msg) {
	ctx := otel.GetTextMapPropagator().Extract(c.ctx, natsHeaderCarrier(msg.Headers()))
	ctx, span := tracer.Start(ctx, "jetstream.process",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", msg.Subject()),
			attribute.String("messaging.operation.type", "process"),
			attribute.String("messaging.consumer.group.name", constants.LegacyAccessConsumer),
		),
	)
	defer span.End()
	c.process(ctx, newLegacyDelivery(msg))
}

// handleConsumeError recreates the consumer when it was deleted. A deletion
// while the connection was down never reports ErrConsumerDeleted: after the
// reconnect every pull fails with ErrNoResponders, which nats.go's ordered
// consumer also treats as a reason to recreate. Other errors, such as missed
// heartbeats, are recovered by nats.go itself.
func (c *legacyAccessConsumer) handleConsumeError(err error, generation uint64) {
	c.logger.Error("legacy access mutation consumer error", "error", err.Error(),
		"stream", constants.LegacyAccessStream, "consumer", constants.LegacyAccessConsumer)
	if !errors.Is(err, jetstream.ErrConsumerDeleted) && !errors.Is(err, nats.ErrNoResponders) {
		return
	}
	for deleted := c.deleted.Load(); deleted < generation; deleted = c.deleted.Load() {
		if c.deleted.CompareAndSwap(deleted, generation) {
			break
		}
	}
	select {
	case c.recover <- struct{}{}:
	default:
	}
}

func (c *legacyAccessConsumer) run() {
	defer close(c.closed)
	for {
		select {
		case <-c.stop:
			c.stopCurrent()
			return
		case <-c.recover:
			// A deletion reported by an older consume context was already
			// recovered.
			if c.deleted.Load() < c.generation.Load() {
				continue
			}
			if !c.recoverCurrent() {
				return
			}
		}
	}
}

// recoverCurrent stops the current consume context and waits for it to
// close, then recreates the consumer every legacyAccessRecoveryInterval until
// it succeeds or the consumer is stopped. It reports whether to keep running.
func (c *legacyAccessConsumer) recoverCurrent() bool {
	// nats.go stops the context itself on ErrConsumerDeleted, but keeps
	// pulling after ErrNoResponders. Stop is a no-op when already stopped.
	c.current.Stop()
	select {
	case <-c.currentClosed:
	case <-c.stop:
		c.stopCurrent()
		return false
	}
	for {
		select {
		case <-c.stop:
			return false
		default:
		}
		err := c.startCurrent()
		if err == nil {
			select {
			case <-c.stop:
				c.stopCurrent()
				return false
			default:
			}
			return true
		}
		c.logger.Error("failed to recreate legacy access mutation consumer", "error", err.Error(),
			"stream", constants.LegacyAccessStream, "consumer", constants.LegacyAccessConsumer)
		timer := time.NewTimer(legacyAccessRecoveryInterval)
		select {
		case <-timer.C:
		case <-c.stop:
			timer.Stop()
			return false
		}
	}
}

func (c *legacyAccessConsumer) stopCurrent() {
	if c.current == nil {
		return
	}
	c.current.Stop()
	<-c.currentClosed
}

// shutdown stops fetching, lets the in-flight delivery finish for up to
// legacyAccessShutdownGrace, then cancels it. Both waits end at deadline. A
// canceled delivery is left unsettled and redelivered after its BackOff
// step.
func (c *legacyAccessConsumer) shutdown(deadline time.Time) {
	c.signalStop()
	c.awaitStop(deadline)
}

// signalStop stops fetching without waiting, so a caller can signal every
// consumer before it spends the shared deadline waiting on any of them.
func (c *legacyAccessConsumer) signalStop() {
	c.stopOnce.Do(func() { close(c.stop) })
}

// awaitStop is the waiting half of shutdown; signalStop must come first.
func (c *legacyAccessConsumer) awaitStop(deadline time.Time) {
	grace := min(legacyAccessShutdownGrace, time.Until(deadline))
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-c.closed:
		c.cancel()
		return
	case <-timer.C:
	}
	c.cancel()
	wait := time.NewTimer(time.Until(deadline))
	defer wait.Stop()
	select {
	case <-c.closed:
	case <-wait.C:
		c.logger.Warn("Timed out waiting for the legacy access mutation consumer to close")
	}
}

// legacyDelivery adapts a jetstream.Msg, reading its metadata once.
type legacyDelivery struct {
	jetstream.Msg
	sequence  uint64
	delivered uint64
}

func newLegacyDelivery(msg jetstream.Msg) legacyDelivery {
	d := legacyDelivery{Msg: msg}
	if meta, err := msg.Metadata(); err == nil && meta != nil {
		d.sequence = meta.Sequence.Stream
		d.delivered = meta.NumDelivered
	}
	return d
}

func (d legacyDelivery) StreamSequence() uint64 { return d.sequence }
func (d legacyDelivery) NumDelivered() uint64   { return d.delivered }

// ConsumeLegacyAccess attaches to lfx-v2-fga-sync's durable consumer on the
// fga-sync-events stream. It does not use ConsumeWithJetStream, which creates
// the indexer's own consumer and Naks on error.
func (r *MessagingRepository) ConsumeLegacyAccess(ctx context.Context, process contracts.LegacyAccessProcessor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isShuttingDown {
		return fmt.Errorf("cannot consume %s: repository is shutting down", constants.LegacyAccessStream)
	}
	if r.legacyConsumer != nil {
		return fmt.Errorf("legacy access mutation consumer already started")
	}
	js, err := jetstream.New(r.conn)
	if err != nil {
		return fmt.Errorf("failed to create JetStream client: %w", err)
	}
	consumer, err := startLegacyAccessConsumer(ctx, js, process, r.logger)
	if err != nil {
		return err
	}
	r.legacyConsumer = consumer
	r.logger.InfoContext(ctx, "Legacy access mutation consumer started",
		"stream", constants.LegacyAccessStream, "consumer", constants.LegacyAccessConsumer)
	return nil
}

// SubscribeLegacyAccessAdvisory queue-subscribes handle to the shared
// consumer's max-delivery advisories. Advisories are not persisted, so this
// is best effort.
func (r *MessagingRepository) SubscribeLegacyAccessAdvisory(ctx context.Context, handle func(context.Context, []byte)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isShuttingDown {
		return fmt.Errorf("cannot subscribe to max-delivery advisories: repository is shutting down")
	}
	if r.conn == nil {
		return fmt.Errorf("cannot subscribe to max-delivery advisories: NATS connection not available")
	}
	sub, err := r.conn.QueueSubscribe(constants.LegacyAccessMaxDeliveryAdvisorySubject, constants.LegacyAccessAdvisoryQueue,
		func(msg *nats.Msg) { handle(context.WithoutCancel(ctx), msg.Data) })
	if err != nil {
		return fmt.Errorf("subscribe to max-delivery advisories: %w", err)
	}
	r.legacyAdvisorySub = sub
	return nil
}

// LegacyAccessMessage returns the body of the fga-sync-events message at
// sequence.
func (r *MessagingRepository) LegacyAccessMessage(ctx context.Context, sequence uint64) ([]byte, error) {
	js, err := jetstream.New(r.conn)
	if err != nil {
		return nil, fmt.Errorf("failed to create JetStream client: %w", err)
	}
	stream, err := js.Stream(ctx, constants.LegacyAccessStream)
	if err != nil {
		return nil, fmt.Errorf("get stream %s: %w", constants.LegacyAccessStream, err)
	}
	msg, err := stream.GetMsg(ctx, sequence)
	if err != nil {
		return nil, err
	}
	return msg.Data, nil
}

// signalLegacyAccessStop drains the advisory subscription and tells the
// legacy consumer to stop fetching, without waiting. Drain, not Unsubscribe,
// lets an advisory callback already running finish its log and counter.
func (r *MessagingRepository) signalLegacyAccessStop(consumer *legacyAccessConsumer, advisory *nats.Subscription) {
	if advisory != nil {
		if err := advisory.Drain(); err != nil {
			r.logger.Warn("Failed to drain the max-delivery advisory subscription", "error", err.Error())
		}
	}
	if consumer != nil {
		consumer.signalStop()
	}
}
