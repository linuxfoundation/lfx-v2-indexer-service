// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// retainedMessages serves retained stream messages by sequence.
type retainedMessages map[uint64][]byte

func (m retainedMessages) LegacyAccessMessage(_ context.Context, sequence uint64) ([]byte, error) {
	data, ok := m[sequence]
	if !ok {
		return nil, errors.New("nats: message not found")
	}
	return data, nil
}

func advisoryPayload(t *testing.T, stream, consumer string, sequence uint64) []byte {
	t.Helper()
	body, err := json.Marshal(maxDeliveryAdvisory{ID: "fixture-advisory", Stream: stream, Consumer: consumer, StreamSeq: sequence, Deliveries: 7})
	require.NoError(t, err)
	return body
}

func TestLegacyAccessAdvisory(t *testing.T) {
	message := legacyMessage(t, "update_access", map[string]any{
		"uid": "c1", "relations": map[string][]string{"writer": {"fixture-username"}},
	})
	tests := []struct {
		name      string
		payload   func(t *testing.T) []byte
		wantCount int64
		wantUID   string
		wantError bool
	}{
		{name: "this consumer", wantCount: 1, wantUID: "c1",
			payload: func(t *testing.T) []byte {
				return advisoryPayload(t, constants.LegacyAccessStream, constants.LegacyAccessConsumer, 42)
			}},
		{name: "message no longer retained", wantCount: 1, wantError: true,
			payload: func(t *testing.T) []byte {
				return advisoryPayload(t, constants.LegacyAccessStream, constants.LegacyAccessConsumer, 43)
			}},
		{name: "another consumer",
			payload: func(t *testing.T) []byte {
				return advisoryPayload(t, constants.LegacyAccessStream, constants.ConsumerNameIndexer, 42)
			}},
		{name: "another stream",
			payload: func(t *testing.T) []byte {
				return advisoryPayload(t, constants.StreamNameIndexEvents, constants.LegacyAccessConsumer, 42)
			}},
		{name: "invalid JSON", payload: func(*testing.T) []byte { return []byte(`{`) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			var logs bytes.Buffer
			h := NewLegacyAccessAdvisoryHandler(retainedMessages{42: message}, slog.New(slog.NewJSONHandler(&logs, nil)))
			h.metrics = newLegacyAccessMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

			h.Handle(context.Background(), tt.payload(t))

			require.Equal(t, tt.wantCount, counterValue(t, reader, "indexer_legacy_access.max_deliveries_exhausted"))
			if tt.wantCount == 0 {
				require.NotContains(t, logs.String(), "legacy access mutation exhausted max deliveries")
				return
			}
			line := logLine(t, logs.String(), "legacy access mutation exhausted max deliveries")
			require.Equal(t, "ERROR", line["level"])
			require.EqualValues(t, 7, line["deliveries"])
			require.Equal(t, tt.wantUID, line["uid"])
			_, hasEnrichmentError := line["enrichment_error"]
			require.Equal(t, tt.wantError, hasEnrichmentError)
			require.NotContains(t, logs.String(), "fixture-username", "logs must not carry tuple users")
		})
	}
}
