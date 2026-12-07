// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package messaging

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// legacyStream starts embedded JetStream with fga-sync's stream.
func legacyStream(t *testing.T) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	_, err = js.CreateStream(context.Background(), jetstream.StreamConfig{
		Name: constants.LegacyAccessStream,
		Subjects: []string{
			constants.LegacyUpdateAccessSubject, constants.LegacyDeleteAccessSubject,
			constants.LegacyMemberPutSubject, constants.LegacyMemberRemoveSubject,
		},
	})
	require.NoError(t, err)
	return nc, js
}

// shortBackOff runs the consumer with fga-sync's config and a 1s BackOff, so
// a redelivery can be observed.
func shortBackOff(t *testing.T) {
	t.Helper()
	previous := legacyAccessConsumerConfig
	legacyAccessConsumerConfig = func() jetstream.ConsumerConfig {
		cfg := legacyAccessMutationConsumerConfig()
		cfg.BackOff = []time.Duration{time.Second, time.Second, time.Second, time.Second, time.Second, time.Second}
		return cfg
	}
	t.Cleanup(func() { legacyAccessConsumerConfig = previous })
}

type receivedDelivery struct {
	data      string
	delivered uint64
	at        time.Time
}

// settlingProcessor settles a delivery by its body: "ack", "term", or
// anything else left unsettled. block, when set, holds each delivery until
// it is closed or the attempt context ends.
type settlingProcessor struct {
	mu       sync.Mutex
	received []receivedDelivery
	block    chan struct{}
	notify   chan struct{}
	canceled bool
}

func newSettlingProcessor() *settlingProcessor {
	return &settlingProcessor{notify: make(chan struct{}, 100)}
}

func (p *settlingProcessor) process(ctx context.Context, d contracts.LegacyAccessDelivery) {
	p.mu.Lock()
	p.received = append(p.received, receivedDelivery{data: string(d.Data()), delivered: d.NumDelivered(), at: time.Now()})
	p.mu.Unlock()
	p.notify <- struct{}{}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			p.mu.Lock()
			p.canceled = true
			p.mu.Unlock()
			return
		}
	}
	switch string(d.Data()) {
	case "ack":
		_ = d.Ack()
	case "term":
		_ = d.Term()
	}
}

func (p *settlingProcessor) deliveries() []receivedDelivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]receivedDelivery(nil), p.received...)
}

func (p *settlingProcessor) wait(t *testing.T) {
	t.Helper()
	select {
	case <-p.notify:
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery")
	}
}

func startLegacy(t *testing.T, js jetstream.JetStream, p *settlingProcessor) *legacyAccessConsumer {
	t.Helper()
	c, err := startLegacyAccessConsumer(context.Background(), js, p.process, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	t.Cleanup(func() { c.shutdown(time.Now().Add(5 * time.Second)) })
	return c
}

func publish(t *testing.T, js jetstream.JetStream, body string) {
	t.Helper()
	_, err := js.Publish(context.Background(), constants.LegacyUpdateAccessSubject, []byte(body))
	require.NoError(t, err)
}

// The indexer and fga-sync create the same durable consumer, so each field
// must equal fga-sync's accessMutationConsumerConfig.
func TestLegacyAccessMutationConsumerConfigMatchesFGASync(t *testing.T) {
	require.Equal(t, jetstream.ConsumerConfig{
		Name:          "fga-sync-access-mutation-consumer",
		Durable:       "fga-sync-access-mutation-consumer",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
		MaxDeliver:    7,
		BackOff: []time.Duration{
			2 * time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
		},
		MaxAckPending: 1,
		FilterSubjects: []string{
			"lfx.fga-sync.update_access",
			"lfx.fga-sync.delete_access",
			"lfx.fga-sync.member_put",
			"lfx.fga-sync.member_remove",
		},
	}, legacyAccessMutationConsumerConfig())
	require.Equal(t, "fga-sync-events", constants.LegacyAccessStream)
}

// Creating the consumer again with the same config leaves the server's
// config unchanged, so starting either service does not rewrite it.
func TestLegacyAccessMutationConsumerConfigIsStableOnTheServer(t *testing.T) {
	_, js := legacyStream(t)
	ctx := context.Background()
	first, err := js.CreateOrUpdateConsumer(ctx, constants.LegacyAccessStream, legacyAccessMutationConsumerConfig())
	require.NoError(t, err)
	before := first.CachedInfo().Config

	second, err := js.CreateOrUpdateConsumer(ctx, constants.LegacyAccessStream, legacyAccessMutationConsumerConfig())
	require.NoError(t, err)
	info, err := second.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, before, info.Config)
	require.Equal(t, 2*time.Minute, info.Config.AckWait, "an unset AckWait is the first BackOff step")
}

func TestLegacyConsumerSettlesEachOutcome(t *testing.T) {
	shortBackOff(t)
	_, js := legacyStream(t)
	p := newSettlingProcessor()
	startLegacy(t, js, p)

	publish(t, js, "ack")
	publish(t, js, "term")
	publish(t, js, "none")
	for range 4 {
		p.wait(t)
	}
	// Let a second BackOff step pass: only the unsettled message returns.
	time.Sleep(1500 * time.Millisecond)

	got := p.deliveries()
	var none []receivedDelivery
	counts := map[string]int{}
	for _, d := range got {
		counts[d.data]++
		if d.data == "none" {
			none = append(none, d)
		}
	}
	require.Equal(t, 1, counts["ack"])
	require.Equal(t, 1, counts["term"])
	require.GreaterOrEqual(t, counts["none"], 2)
	require.EqualValues(t, 2, none[1].delivered)
	require.GreaterOrEqual(t, none[1].at.Sub(none[0].at), 900*time.Millisecond,
		"an unsettled message must wait out the BackOff step, not be Nak'ed")
}

func TestLegacyConsumerHoldsOneMessageInFlight(t *testing.T) {
	_, js := legacyStream(t)
	p := newSettlingProcessor()
	p.block = make(chan struct{})
	startLegacy(t, js, p)

	publish(t, js, "ack")
	publish(t, js, "ack")
	p.wait(t)
	time.Sleep(500 * time.Millisecond)
	require.Len(t, p.deliveries(), 1, "the second message must wait for the first to settle")

	close(p.block)
	p.wait(t)
	require.Len(t, p.deliveries(), 2)
}

func TestLegacyConsumerRecreatesADeletedConsumer(t *testing.T) {
	previous := legacyAccessRecoveryInterval
	legacyAccessRecoveryInterval = 100 * time.Millisecond
	t.Cleanup(func() { legacyAccessRecoveryInterval = previous })
	_, js := legacyStream(t)
	p := newSettlingProcessor()
	startLegacy(t, js, p)
	ctx := context.Background()

	require.NoError(t, js.DeleteConsumer(ctx, constants.LegacyAccessStream, constants.LegacyAccessConsumer))
	require.Eventually(t, func() bool {
		consumer, err := js.Consumer(ctx, constants.LegacyAccessStream, constants.LegacyAccessConsumer)
		return err == nil && consumer.CachedInfo().Config.MaxAckPending == 1
	}, 15*time.Second, 50*time.Millisecond, "the deleted consumer was not recreated")

	// The recreated consumer delivers again.
	require.Eventually(t, func() bool {
		publish(t, js, "ack")
		select {
		case <-p.notify:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 10*time.Second, 10*time.Millisecond)
}

// newLegacyRepository opens its own connection, because drain closes it.
func newLegacyRepository(t *testing.T, server *nats.Conn, drainTimeout time.Duration) *MessagingRepository {
	t.Helper()
	nc, err := nats.Connect(server.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return NewMessagingRepository(nc, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), drainTimeout,
		constants.DefaultPendingMsgLimit, constants.DefaultPendingBytesLimit, 1, constants.DefaultAckWait, 1)
}

// Drain stops fetching, lets the in-flight delivery finish within the grace
// period, and returns only after it settled, so the container closes the
// cache after the last invalidation.
func TestLegacyConsumerDrainLetsTheInFlightDeliveryFinish(t *testing.T) {
	nc, js := legacyStream(t)
	repo := newLegacyRepository(t, nc, 5*time.Second)
	p := newSettlingProcessor()
	p.block = make(chan struct{})
	require.NoError(t, repo.ConsumeLegacyAccess(context.Background(), p.process))

	publish(t, js, "ack")
	publish(t, js, "ack")
	p.wait(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(p.block)
	}()
	require.NoError(t, repo.DrainWithTimeout())

	got := p.deliveries()
	require.Len(t, got, 1, "drain must stop fetching before the next message")
	require.False(t, p.canceled, "a delivery finishing within the grace period must not be canceled")
	info, err := js.Consumer(context.Background(), constants.LegacyAccessStream, constants.LegacyAccessConsumer)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.CachedInfo().AckFloor.Stream, "the in-flight delivery was acknowledged")
}

func TestLegacyConsumerDrainCancelsAStuckDeliveryAfterTheGrace(t *testing.T) {
	previous := legacyAccessShutdownGrace
	legacyAccessShutdownGrace = 200 * time.Millisecond
	t.Cleanup(func() { legacyAccessShutdownGrace = previous })
	nc, js := legacyStream(t)
	repo := newLegacyRepository(t, nc, 5*time.Second)
	p := newSettlingProcessor()
	p.block = make(chan struct{}) // never closed
	require.NoError(t, repo.ConsumeLegacyAccess(context.Background(), p.process))

	publish(t, js, "ack")
	p.wait(t)
	start := time.Now()
	require.NoError(t, repo.DrainWithTimeout())

	require.Less(t, time.Since(start), 3*time.Second)
	p.mu.Lock()
	defer p.mu.Unlock()
	require.True(t, p.canceled, "the stuck delivery is canceled after the grace period and left for redelivery")
}

func TestConsumeLegacyAccessFailsWithoutTheStream(t *testing.T) {
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	repo := newLegacyRepository(t, nc, time.Second)
	err = repo.ConsumeLegacyAccess(context.Background(), newSettlingProcessor().process)
	require.ErrorContains(t, err, "create or update consumer fga-sync-access-mutation-consumer on stream fga-sync-events")
}

// unsubscribedConsumeContext behaves like nats.go v1.53.1: Closed fires when
// the last callback returns, but once Stop has unsubscribed, a new Closed
// call returns an already-closed channel.
type unsubscribedConsumeContext struct {
	stopped       chan struct{}
	callbackDone  chan struct{}
	stopOnce      sync.Once
	alreadyClosed chan struct{}
	closeOnce     sync.Once
}

func newUnsubscribedConsumeContext() *unsubscribedConsumeContext {
	return &unsubscribedConsumeContext{
		stopped: make(chan struct{}), callbackDone: make(chan struct{}), alreadyClosed: make(chan struct{}),
	}
}

func (c *unsubscribedConsumeContext) Stop()  { c.stopOnce.Do(func() { close(c.stopped) }) }
func (c *unsubscribedConsumeContext) Drain() { c.Stop() }
func (c *unsubscribedConsumeContext) Closed() <-chan struct{} {
	select {
	case <-c.stopped:
		c.closeOnce.Do(func() { close(c.alreadyClosed) })
		return c.alreadyClosed
	default:
		return c.callbackDone
	}
}

// requireBlockedUntilCallbackDone runs wait and checks it returns only after
// the running callback finished.
func requireBlockedUntilCallbackDone(t *testing.T, cc *unsubscribedConsumeContext, wait func()) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		wait()
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("returned while the callback was still running")
	case <-time.After(200 * time.Millisecond):
	}
	close(cc.callbackDone)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the callback finished")
	}
}

func TestDrainWaitsForAJetStreamCallbackStillRunningAfterStop(t *testing.T) {
	repo := newLegacyRepository(t, startCoreNATS(t), 5*time.Second)
	cc := newUnsubscribedConsumeContext()
	repo.consumeContexts = append(repo.consumeContexts, cc)

	requireBlockedUntilCallbackDone(t, cc, func() { require.NoError(t, repo.DrainWithTimeout()) })
}

func TestLegacyConsumerStopWaitsForTheRunningDelivery(t *testing.T) {
	cc := newUnsubscribedConsumeContext()
	c := &legacyAccessConsumer{current: cc, currentClosed: cc.Closed()}

	requireBlockedUntilCallbackDone(t, cc, c.stopCurrent)
}

// A consumer deleted while the connection is down never reports
// ErrConsumerDeleted; after the reconnect every pull gets no responders.
func TestLegacyConsumerRecreatesAConsumerDeletedWhileDisconnected(t *testing.T) {
	previous := legacyAccessRecoveryInterval
	legacyAccessRecoveryInterval = 100 * time.Millisecond
	t.Cleanup(func() { legacyAccessRecoveryInterval = previous })
	opts := &server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true}
	s, err := server.NewServer(opts)
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	nc, err := nats.Connect(s.ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(2*time.Second))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	_, err = js.CreateStream(context.Background(), jetstream.StreamConfig{
		Name: constants.LegacyAccessStream, Subjects: []string{constants.LegacyUpdateAccessSubject},
	})
	require.NoError(t, err)
	p := newSettlingProcessor()
	startLegacy(t, js, p)
	publish(t, js, "ack")
	p.wait(t)

	// Restart the server on the same port and store, and delete the
	// consumer before the client reconnects.
	opts.Port = s.Addr().(*net.TCPAddr).Port
	s.Shutdown()
	s.WaitForShutdown()
	restarted, err := server.NewServer(opts)
	require.NoError(t, err)
	go restarted.Start()
	require.True(t, restarted.ReadyForConnections(10*time.Second))
	t.Cleanup(restarted.Shutdown)
	admin, err := nats.Connect(restarted.ClientURL())
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	adminJS, err := jetstream.New(admin)
	require.NoError(t, err)
	require.NoError(t, adminJS.DeleteConsumer(context.Background(), constants.LegacyAccessStream, constants.LegacyAccessConsumer))
	require.False(t, nc.IsConnected(), "the consumer must be deleted while the client is disconnected")

	require.Eventually(t, func() bool {
		_, err := adminJS.Consumer(context.Background(), constants.LegacyAccessStream, constants.LegacyAccessConsumer)
		return err == nil
	}, 15*time.Second, 50*time.Millisecond, "the consumer deleted while disconnected was not recreated")
	publish(t, adminJS, "ack")
	p.wait(t)
}
