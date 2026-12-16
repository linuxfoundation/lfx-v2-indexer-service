// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// fallbackLogRecord is one JSON log line written by a scoped write's fallback.
type fallbackLogRecord struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Reason string `json:"reason"`
	Error  string `json:"error"`
}

// captureStoreLogs routes the store's log lines, at every level, into a buffer.
func captureStoreLogs(c *natsKVStore) *bytes.Buffer {
	var buf bytes.Buffer
	c.logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &buf
}

func fallbackLogs(t *testing.T, buf *bytes.Buffer) []fallbackLogRecord {
	t.Helper()
	var records []fallbackLogRecord
	scanner := bufio.NewScanner(buf)
	for scanner.Scan() {
		var r fallbackLogRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &r))
		if r.Msg == scopedFallbackLogMessage {
			records = append(records, r)
		}
	}
	return records
}

// A scoped write that falls back to inv must say why: a rising global count
// is only actionable when the reason is visible.
func TestNATSKV_ScopedFallbackLogsReason(t *testing.T) {
	scopedPlan := invalidationPlan{types: []string{"meeting"}, modelID: testModelA}

	cases := []struct {
		name   string
		setup  func(w *scopedWriteKV)
		plan   invalidationPlan
		level  string
		reason string
		hasErr bool
	}{
		{
			name:   "a plan the graph cannot scope",
			plan:   globalPlanFor(globalReasonUnknownRelation),
			level:  "DEBUG",
			reason: globalReasonUnknownRelation,
		},
		{
			name:   "an empty plan",
			plan:   invalidationPlan{},
			level:  "DEBUG",
			reason: globalReasonNoTuples,
		},
		{
			name:   "another announced model",
			setup:  func(w *scopedWriteKV) { setModelMarker(t, w, testModelB) },
			plan:   scopedPlan,
			level:  "WARN",
			reason: globalReasonModelMismatch,
		},
		{
			name: "an unreadable model marker",
			setup: func(w *scopedWriteKV) {
				w.failGet = func(key string) error {
					if key == ModelMarkerKey {
						return errors.New("kv down")
					}
					return nil
				}
			},
			plan:   scopedPlan,
			level:  "WARN",
			reason: globalReasonModelCheckFailed,
		},
		{
			name: "a failed marker write",
			setup: func(w *scopedWriteKV) {
				w.failPut = func(key string) error {
					if key == TypeMarkerKey("meeting") {
						return errors.New("kv unavailable")
					}
					return nil
				}
			},
			plan:   scopedPlan,
			level:  "WARN",
			reason: globalReasonScopedWriteFailed,
			hasErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newScopedWriteStore(t, testModelA)
			buf := captureStoreLogs(c)
			if tc.setup != nil {
				tc.setup(w)
			}
			require.NoError(t, applyPlan(testContext(t), c, tc.plan))
			require.True(t, w.written(InvalidationKey))

			records := fallbackLogs(t, buf)
			require.Len(t, records, 1)
			assert.Equal(t, tc.level, records[0].Level)
			assert.Equal(t, tc.reason, records[0].Reason)
			assert.Equal(t, tc.hasErr, records[0].Error != "")
		})
	}

	t.Run("a scoped write that lands logs no fallback", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		buf := captureStoreLogs(c)
		setModelMarker(t, w, testModelA)
		require.NoError(t, applyPlan(testContext(t), c, scopedPlan))
		assert.Empty(t, fallbackLogs(t, buf))
	})

	t.Run("no tuples with scoping on", func(t *testing.T) {
		c, _ := newScopedWriteStore(t, testModelA)
		buf := captureStoreLogs(c)
		c.setModelGraph(&modelGraph{})
		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, nil)
		require.NoError(t, err)
		records := fallbackLogs(t, buf)
		require.Len(t, records, 1)
		assert.Equal(t, globalReasonNoTuples, records[0].Reason)
	})

	t.Run("scoping off logs nothing", func(t *testing.T) {
		c, _ := newScopedWriteStore(t, testModelA)
		buf := captureStoreLogs(c)
		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, nil)
		require.NoError(t, err)
		assert.Empty(t, fallbackLogs(t, buf))
	})
}
