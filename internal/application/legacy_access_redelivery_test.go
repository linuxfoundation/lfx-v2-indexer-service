// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// scopedFlushFails invalidates by tuples but fails the global flush.
type scopedFlushFails struct{ scopedRecordingCache }

func (scopedFlushFails) Invalidate(context.Context, contracts.InvalidationMarker) (contracts.InvalidationMarker, bool, error) {
	return contracts.InvalidationMarker{}, false, errors.New("nats: timeout")
}

// A redelivered message may follow an attempt whose tuples landed but whose
// invalidation failed; this attempt then changes nothing for those tuples, so
// only a global flush clears what they left cached.
func TestLegacyAccessHandler_FlushesGloballyAfterRedelivery(t *testing.T) {
	tuples := []contracts.FGATuple{{Object: "committee:fixture-1", Relation: "member", User: "user:fixture-user"}}
	applied := &fakeFGAWriter{result: contracts.FGAWriteResult{Changed: true, Tuples: tuples}}
	rejected := &fakeFGAWriter{err: &contracts.FGARejectedError{Cause: errors.New("relation is not allowed")}}

	tests := []struct {
		name        string
		delivered   uint64
		writer      contracts.FGAWriter
		flushFails  bool
		want        string
		wantGlobal  int
		wantErrPart []string
	}{
		{name: "first delivery is not flushed", delivered: 1, writer: applied, want: "ack"},
		{name: "redelivery is flushed", delivered: 2, writer: applied, want: "ack", wantGlobal: 1},
		{name: "unknown delivery count is flushed", delivered: 0, writer: applied, want: "ack", wantGlobal: 1},
		{name: "rejected redelivery is flushed", delivered: 3, writer: rejected, want: "term", wantGlobal: 1},
		{name: "transient error is not flushed", delivered: 2, writer: &fakeFGAWriter{err: errors.New("openfga request failed")}, want: "none"},
		{name: "failed flush leaves the message for redelivery", delivered: 2, writer: applied, flushFails: true,
			want: "none", wantErrPart: []string{"cache invalidation failed"}},
		{name: "failed flush after a rejection leaves the message for redelivery", delivered: 2, writer: rejected, flushFails: true,
			want: "none", wantErrPart: []string{"cache invalidation failed", "relation is not allowed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingCache{}
			var cache contracts.FGACache = scopedRecordingCache{rec}
			if tt.flushFails {
				cache = scopedFlushFails{scopedRecordingCache{rec}}
			}
			var logs bytes.Buffer
			h := NewLegacyAccessHandler(tt.writer, cache, slog.New(slog.NewJSONHandler(&logs, nil)))
			h.EnableScopedInvalidation()
			d := &fakeDelivery{subject: constants.LegacyMemberPutSubject, delivered: tt.delivered,
				data: legacyMessage(t, "member_put", map[string]string{"uid": "fixture-1"})}

			h.Process(context.Background(), d)

			require.Equal(t, tt.want, d.settled())
			require.Equal(t, tt.wantGlobal, rec.invalidated)
			if len(tt.wantErrPart) > 0 {
				line := logLine(t, logs.String(), "legacy access mutation failed")
				require.Equal(t, "transient", line["classification"])
				for _, part := range tt.wantErrPart {
					require.Contains(t, line["error"], part)
				}
			}
		})
	}
}

// With no cache there is nothing to flush.
func TestLegacyAccessHandler_RedeliveryWithoutCache(t *testing.T) {
	h := NewLegacyAccessHandler(&fakeFGAWriter{}, nil, discardLogger())
	d := &fakeDelivery{subject: constants.LegacyMemberPutSubject, delivered: 2,
		data: legacyMessage(t, "member_put", map[string]string{"uid": "fixture-1"})}

	h.Process(context.Background(), d)

	require.Equal(t, "ack", d.settled())
}
