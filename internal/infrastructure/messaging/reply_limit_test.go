// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package messaging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

type replyHandlerFunc func(ctx context.Context, data []byte, subject string, reply func([]byte) error) error

func (f replyHandlerFunc) HandleWithReply(ctx context.Context, data []byte, subject string, reply func([]byte) error) error {
	return f(ctx, data, subject, reply)
}

func serve(subject string, handler contracts.MessageHandlerWithReply) []contracts.ReplySubscription {
	return []contracts.ReplySubscription{{Subject: subject, Handler: handler}}
}

func echo(_ context.Context, data []byte, _ string, reply func([]byte) error) error {
	return reply(data)
}

func TestQueueSubscribeWithReplyLimit_OnePoolForAllSubjects(t *testing.T) {
	nc := startCoreNATS(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := NewMessagingRepository(nc, nil, logger, 5*time.Second, constants.DefaultPendingMsgLimit, constants.DefaultPendingBytesLimit, 1, constants.DefaultAckWait, 0)

	// Every shared indexing worker is busy for the whole test.
	repo.sem <- struct{}{}
	t.Cleanup(func() { <-repo.sem })

	const limit = constants.AccessCheckConcurrency
	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	handler := replyHandlerFunc(func(_ context.Context, data []byte, _ string, reply func([]byte) error) error {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
		return reply(data)
	})
	subjects := []string{"test.reply.limit.a", "test.reply.limit.b"}
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(context.Background(), "q", []contracts.ReplySubscription{
		{Subject: subjects[0], Handler: handler},
		{Subject: subjects[1], Handler: handler},
	}, limit))
	require.NoError(t, nc.Flush())

	const requests = 2 * limit
	replies := make(chan *natsgo.Msg, requests)
	inbox := natsgo.NewInbox()
	sub, err := nc.ChanSubscribe(inbox, replies)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	for i := range requests {
		require.NoError(t, nc.PublishRequest(subjects[i%2], inbox, []byte("x")))
	}

	require.Eventually(t, func() bool { return inFlight.Load() == limit }, 5*time.Second, 10*time.Millisecond,
		"handlers run while the shared workers are all busy")
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(limit), inFlight.Load(), "no more than limit handlers run at once across both subjects")

	close(release)
	for range requests {
		select {
		case <-replies:
		case <-time.After(5 * time.Second):
			t.Fatal("not every request was answered")
		}
	}
	assert.Equal(t, int32(limit), peak.Load())
}

func TestQueueSubscribeWithReplyLimit_HandlersIgnoreServiceCancellation(t *testing.T) {
	nc := startCoreNATS(t)
	repo := newDispatchRepo(t, nc)
	ctx, cancel := context.WithCancel(context.Background())
	handler := replyHandlerFunc(func(ctx context.Context, _ []byte, _ string, reply func([]byte) error) error {
		if ctx.Err() != nil {
			return reply([]byte("cancelled"))
		}
		return reply([]byte("ok"))
	})
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(ctx, "q", serve("test.reply.cancel", handler), 1))
	require.NoError(t, nc.Flush())
	cancel()

	msg, err := nc.Request("test.reply.cancel", nil, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(msg.Data))
}

// A replica whose drain waits on other work must stop taking requests at
// once, so its queue-group peers answer them meanwhile.
func TestDrainWithTimeout_StopsReplySubscriptionsFirst(t *testing.T) {
	nc := startCoreNATS(t)
	draining := newDispatchRepo(t, nc)
	peerConn, err := natsgo.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(peerConn.Close)
	peer := newDispatchRepo(t, peerConn)
	client, err := natsgo.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(client.Close)

	reply := func(name string) contracts.MessageHandlerWithReply {
		return replyHandlerFunc(func(_ context.Context, _ []byte, _ string, reply func([]byte) error) error {
			return reply([]byte(name))
		})
	}
	require.NoError(t, draining.QueueSubscribeWithReplyLimit(context.Background(), "q", serve("test.reply.drain", reply("draining")), 4))
	require.NoError(t, peer.QueueSubscribeWithReplyLimit(context.Background(), "q", serve("test.reply.drain", reply("peer")), 4))

	held := make(chan func(), 1)
	require.NoError(t, draining.QueueSubscribeDispatch(context.Background(), "test.dispatch.held", "d",
		func(_ context.Context, _ []byte, _ string, reply func([]byte) error, done func()) {
			_ = reply(nil)
			held <- done
		}))
	require.NoError(t, nc.Flush())
	require.NoError(t, peerConn.Flush())
	require.NoError(t, client.Publish("test.dispatch.held", nil))
	var done func()
	select {
	case done = <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held request was not dispatched")
	}

	drained := make(chan error, 1)
	go func() { drained <- draining.DrainWithTimeout() }()
	require.Eventually(t, func() bool {
		draining.mu.RLock()
		defer draining.mu.RUnlock()
		return !draining.serveSubs[0].IsValid()
	}, 5*time.Second, 10*time.Millisecond, "the reply subscription stops while the drain waits for dispatched work")

	for range 20 {
		msg, err := client.Request("test.reply.drain", nil, 5*time.Second)
		require.NoError(t, err)
		require.Equal(t, "peer", string(msg.Data))
	}

	done()
	select {
	case err := <-drained:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the drain did not finish after the held request was done")
	}
}

// A request this replica accepted before the drain has no peer to answer it,
// so the drain must wait for its reply before closing the connection.
func TestDrainWithTimeout_WaitsForAcceptedReplies(t *testing.T) {
	nc := startCoreNATS(t)
	repo := newDispatchRepo(t, nc)
	client, err := natsgo.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(client.Close)

	started := make(chan struct{})
	release := make(chan struct{})
	handler := replyHandlerFunc(func(_ context.Context, _ []byte, _ string, reply func([]byte) error) error {
		close(started)
		<-release
		return reply([]byte("answered"))
	})
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(context.Background(), "q", serve("test.reply.inflight", handler), 1))
	require.NoError(t, nc.Flush())

	answer := make(chan *natsgo.Msg, 1)
	go func() {
		msg, err := client.Request("test.reply.inflight", nil, 10*time.Second)
		if err == nil {
			answer <- msg
		}
		close(answer)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not accepted")
	}

	drained := make(chan error, 1)
	go func() { drained <- repo.DrainWithTimeout() }()
	require.Eventually(t, func() bool {
		repo.mu.RLock()
		defer repo.mu.RUnlock()
		return !repo.serveSubs[0].IsValid()
	}, 5*time.Second, 10*time.Millisecond, "the drain has stopped the subscription")
	assert.False(t, nc.IsDraining() || nc.IsClosed(), "the connection stays open while a reply is pending")

	close(release)
	msg, ok := <-answer
	require.True(t, ok, "the accepted request got no reply")
	assert.Equal(t, "answered", string(msg.Data))
	select {
	case err := <-drained:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the drain did not finish after the reply was sent")
	}
}

func TestQueueSubscribeWithReplyLimit_ProcessSpan(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	// The global provider delegates only to the first provider any test sets,
	// so the package tracer is replaced directly.
	previous := tracer
	tracer = tp.Tracer("test")
	nc := startCoreNATS(t)
	t.Cleanup(func() { tracer = previous; _ = tp.Shutdown(context.Background()) })

	repo := newDispatchRepo(t, nc)
	handler := replyHandlerFunc(func(_ context.Context, data []byte, _ string, reply func([]byte) error) error {
		if err := reply(data); err != nil {
			return err
		}
		if string(data) == "fail" {
			return errors.New("handler failed")
		}
		return nil
	})
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(context.Background(), "q", serve("test.reply.span", handler), 1))
	require.NoError(t, nc.Flush())

	for _, body := range []string{"ok", "fail"} {
		_, err := nc.Request("test.reply.span", []byte(body), 5*time.Second)
		require.NoError(t, err)
	}

	var statuses []codes.Code
	require.Eventually(t, func() bool {
		statuses = statuses[:0]
		for _, s := range exporter.GetSpans() {
			if s.Name != "nats.process" {
				continue
			}
			assert.Equal(t, trace.SpanKindConsumer, s.SpanKind)
			assert.Contains(t, s.Attributes, attribute.String("messaging.destination.name", "test.reply.span"))
			statuses = append(statuses, s.Status.Code)
		}
		return len(statuses) == 2
	}, 5*time.Second, 10*time.Millisecond)
	assert.ElementsMatch(t, []codes.Code{codes.Ok, codes.Error}, statuses)
}

func TestQueueSubscribeWithReplyLimit_RejectsNonPositiveLimit(t *testing.T) {
	nc := startCoreNATS(t)
	repo := newDispatchRepo(t, nc)

	for _, limit := range []int{0, -1} {
		err := repo.QueueSubscribeWithReplyLimit(context.Background(), "q", serve("test.reply.limit", replyHandlerFunc(echo)), limit)
		assert.ErrorContains(t, err, "must be positive")
	}
}
