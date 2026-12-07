// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fga"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// fakeDelivery records how a delivery was settled.
type fakeDelivery struct {
	subject   string
	data      []byte
	ackErr    error
	mu        sync.Mutex
	acked     int
	termed    int
	sequence  uint64
	delivered uint64
}

func (d *fakeDelivery) Subject() string        { return d.subject }
func (d *fakeDelivery) Data() []byte           { return d.data }
func (d *fakeDelivery) StreamSequence() uint64 { return d.sequence }
func (d *fakeDelivery) NumDelivered() uint64   { return d.delivered }

func (d *fakeDelivery) Ack() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ackErr != nil {
		return d.ackErr
	}
	d.acked++
	return nil
}

func (d *fakeDelivery) Term() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.termed++
	return nil
}

// settled returns "ack", "term" or "none".
func (d *fakeDelivery) settled() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.acked == 1 && d.termed == 0:
		return "ack"
	case d.termed == 1 && d.acked == 0:
		return "term"
	case d.acked == 0 && d.termed == 0:
		return "none"
	}
	return "settled more than once"
}

func legacyMessage(t *testing.T, operation string, data any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"object_type": "committee", "operation": operation, "data": data})
	require.NoError(t, err)
	return body
}

// invalidateFails is a cache whose Invalidate fails.
type invalidateFails struct{ contracts.FGACache }

func (invalidateFails) CurrentMarker(context.Context) (contracts.InvalidationMarker, error) {
	return contracts.InvalidationMarker{}, nil
}

func (invalidateFails) Invalidate(context.Context, contracts.InvalidationMarker) (contracts.InvalidationMarker, bool, error) {
	return contracts.InvalidationMarker{}, false, errors.New("nats: timeout")
}

func TestLegacyAccessHandler_RoutesEachSubject(t *testing.T) {
	for subject, operation := range map[string]string{
		constants.LegacyUpdateAccessSubject: types.FGAOperationUpdateAccess,
		constants.LegacyDeleteAccessSubject: types.FGAOperationDeleteAccess,
		constants.LegacyMemberPutSubject:    types.FGAOperationMemberPut,
		constants.LegacyMemberRemoveSubject: types.FGAOperationMemberRemove,
	} {
		t.Run(operation, func(t *testing.T) {
			writer := &fakeFGAWriter{}
			h := NewLegacyAccessHandler(writer, nil, discardLogger())
			body := legacyMessage(t, operation, map[string]string{"uid": "c1"})
			d := &fakeDelivery{subject: subject, data: body}

			h.Process(context.Background(), d)

			require.Equal(t, "ack", d.settled())
			// The payload reaches the writer unchanged: it is fga-sync's
			// GenericFGAMessage, which FGAOperation decodes as is.
			require.Equal(t, []string{"committee " + string(body)}, writer.calls())
		})
	}
}

func TestLegacyAccessHandler_Outcomes(t *testing.T) {
	// The real writer rejects malformed payloads before any OpenFGA or lease
	// I/O, so these cases need neither.
	realWriter := fga.New(fga.Config{APIURL: "http://127.0.0.1:1", StoreID: "fixture-store"}, nil, discardLogger())
	t.Cleanup(realWriter.Close)

	tests := []struct {
		name    string
		subject string
		body    func(t *testing.T) []byte
		writer  contracts.FGAWriter
		cache   contracts.FGACache
		want    string
		wantErr string
	}{
		{name: "applied", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{}, want: "ack"},
		{name: "operation differs from the subject", subject: constants.LegacyDeleteAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{}, want: "term", wantErr: "invalid operation for delete_access subject"},
		{name: "unknown subject", subject: "lfx.fga-sync.other",
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{}, want: "term", wantErr: "unsupported legacy access subject"},
		{name: "bad JSON", subject: constants.LegacyUpdateAccessSubject,
			body:   func(*testing.T) []byte { return []byte(`{`) },
			writer: &fakeFGAWriter{}, want: "term", wantErr: "invalid message"},
		{name: "missing object_type", subject: constants.LegacyDeleteAccessSubject,
			body:   func(*testing.T) []byte { return []byte(`{"operation":"delete_access","data":{"uid":"c1"}}`) },
			writer: realWriter, want: "term", wantErr: "object_type is required"},
		{name: "bad data", subject: constants.LegacyMemberPutSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "member_put", map[string]any{"uid": 7}) },
			writer: realWriter, want: "term", wantErr: "rejected"},
		{name: "rejected by the writer", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{err: &contracts.FGARejectedError{Cause: errors.New("relation is not allowed")}},
			want:   "term", wantErr: "relation is not allowed"},
		// The lease errors are unexported from the fga package; like these,
		// they are not FGARejectedError, so they classify the same way.
		{name: "OpenFGA unavailable", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{err: errors.New("openfga request failed")}, want: "none", wantErr: "openfga request failed"},
		{name: "lease busy", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{err: errors.New("another request is writing this object")}, want: "none"},
		{name: "lease unavailable", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{err: errors.New("fga write lease unavailable")}, want: "none"},
		{name: "invalidation failed", subject: constants.LegacyUpdateAccessSubject,
			body:   func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{}, cache: invalidateFails{}, want: "none", wantErr: "cache invalidation failed"},
		// An earlier batch landed before the rejection; terminating would
		// leave the cache stale, so the message is redelivered instead.
		{name: "rejected after a batch landed, invalidation failed", subject: constants.LegacyUpdateAccessSubject,
			body: func(t *testing.T) []byte { return legacyMessage(t, "update_access", map[string]string{"uid": "c1"}) },
			writer: &fakeFGAWriter{
				result: contracts.FGAWriteResult{Changed: true},
				err:    &contracts.FGARejectedError{Cause: errors.New("relation is not allowed")},
			},
			cache: invalidateFails{}, want: "none", wantErr: "relation is not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := NewLegacyAccessHandler(tt.writer, tt.cache, slog.New(slog.NewJSONHandler(&logs, nil)))
			d := &fakeDelivery{subject: tt.subject, data: tt.body(t)}

			h.Process(context.Background(), d)

			require.Equal(t, tt.want, d.settled())
			if tt.want == "ack" {
				require.NotContains(t, logs.String(), "legacy access mutation failed")
				return
			}
			line := logLine(t, logs.String(), "legacy access mutation failed")
			classification := map[string]string{"term": "terminal", "none": "transient"}[tt.want]
			require.Equal(t, classification, line["classification"])
			require.Contains(t, line["error"], tt.wantErr)
		})
	}
}

// A failed Ack leaves the message for redelivery and is not counted.
func TestLegacyAccessHandler_AckFailure(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	var logs bytes.Buffer
	h := NewLegacyAccessHandler(&fakeFGAWriter{}, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	h.metrics = newLegacyAccessMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	d := &fakeDelivery{subject: constants.LegacyDeleteAccessSubject,
		data: legacyMessage(t, "delete_access", map[string]string{"uid": "c1"}), ackErr: errors.New("nats: connection closed")}

	h.Process(context.Background(), d)

	require.Equal(t, "acknowledgement", logLine(t, logs.String(), "legacy access mutation failed")["classification"])
	require.Zero(t, counterValue(t, reader, "indexer_legacy_access.acknowledged"))
}

func TestLegacyAccessHandler_MetricsAndLogs(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	var logs bytes.Buffer
	writer := &fakeFGAWriter{}
	h := NewLegacyAccessHandler(writer, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	h.metrics = newLegacyAccessMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	update := legacyMessage(t, "update_access", map[string]any{
		"uid": "c1", "relations": map[string][]string{"writer": {"fixture-username"}},
	})

	h.Process(context.Background(), &fakeDelivery{subject: constants.LegacyUpdateAccessSubject, data: update, sequence: 41, delivered: 1})
	h.Process(context.Background(), &fakeDelivery{subject: constants.LegacyDeleteAccessSubject, data: update, sequence: 42, delivered: 1})
	writer.err = errors.New("openfga request failed")
	h.Process(context.Background(), &fakeDelivery{subject: constants.LegacyUpdateAccessSubject, data: update, sequence: 43, delivered: 2})

	require.EqualValues(t, 1, counterValue(t, reader, "indexer_legacy_access.acknowledged"))
	require.EqualValues(t, 1, counterValue(t, reader, "indexer_legacy_access.terminated"))
	require.EqualValues(t, 1, counterValue(t, reader, "indexer_legacy_access.transient"))

	line := logLine(t, logs.String(), "legacy access mutation failed")
	require.Equal(t, "committee", line["object_type"])
	require.Equal(t, "c1", line["uid"])
	require.EqualValues(t, 42, line["stream_sequence"])
	require.NotContains(t, logs.String(), "fixture-username", "logs must not carry tuple users")
}

// Another holder keeps the object's lease for 2s: the attempt waits for it
// within its own 90s budget and is applied, not left for a 2m redelivery.
func TestLegacyAccessHandler_WaitsForABusyLease(t *testing.T) {
	js := legacyLockBucket(t, "fixture-locks")
	lease := fga.NewKVLease(js, "fixture-locks", discardLogger())
	object := "committee:c1"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, release, err := lease.Acquire(ctx, object)
	require.NoError(t, err)
	go func() {
		time.Sleep(2 * time.Second)
		release()
	}()

	h := NewLegacyAccessHandler(&leasedWriter{lease: lease, object: object}, nil, discardLogger())
	d := &fakeDelivery{subject: constants.LegacyUpdateAccessSubject, data: legacyMessage(t, "update_access", map[string]string{"uid": "c1"})}
	start := time.Now()
	h.Process(context.Background(), d)

	require.Equal(t, "ack", d.settled())
	require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
}

// leasedWriter takes the object's write lease as fga.Writer does.
type leasedWriter struct {
	lease  fga.Lease
	object string
}

func (w *leasedWriter) Apply(ctx context.Context, _ string, _ json.RawMessage) (contracts.FGAWriteResult, error) {
	_, release, err := w.lease.Acquire(ctx, w.object)
	if err != nil {
		return contracts.FGAWriteResult{}, err
	}
	release()
	return contracts.FGAWriteResult{Changed: true}, nil
}

func legacyLockBucket(t *testing.T, bucket string) jetstream.JetStream {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	t.Cleanup(s.Shutdown)
	nc, err := natsgo.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	_, err = js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: bucket, History: 1, TTL: time.Minute})
	require.NoError(t, err)
	return js
}

func counterValue(t *testing.T, reader *sdkmetric.ManualReader, name string) int64 {
	t.Helper()
	data, ok := collectDelivery(t, reader)[name]
	if !ok {
		return 0
	}
	return sumFor(t, data, []attribute.KeyValue{}...)
}

// logLine returns the first JSON log line with msg.
func logLine(t *testing.T, logs, msg string) map[string]any {
	t.Helper()
	for _, raw := range strings.Split(strings.TrimSpace(logs), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(raw), &line) == nil && line["msg"] == msg {
			return line
		}
	}
	t.Fatalf("no %q log line in:\n%s", msg, logs)
	return nil
}
