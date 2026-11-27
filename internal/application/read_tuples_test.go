// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

type fakeTupleReader struct {
	results    []string
	err        error
	user, kind string
	calls      int
	deadline   bool
}

func (f *fakeTupleReader) ReadUserTuples(ctx context.Context, user, objectType string) ([]string, error) {
	f.calls++
	f.user, f.kind = user, objectType
	_, f.deadline = ctx.Deadline()
	return f.results, f.err
}

func TestReadTuplesHandler(t *testing.T) {
	tests := []struct {
		name      string
		payload   string
		reader    *fakeTupleReader
		wantReply string
		wantErr   string
		wantRead  bool
	}{
		{
			name:      "tuples",
			payload:   `{"user":"user:alice","object_type":"project"}`,
			reader:    &fakeTupleReader{results: []string{"project:p1#writer@user:alice", "project:p2#auditor@user:alice"}},
			wantReply: `{"results":["project:p1#writer@user:alice","project:p2#auditor@user:alice"]}`,
			wantRead:  true,
		},
		{
			name:      "no tuples is an empty array",
			payload:   `{"user":"user:alice","object_type":"project"}`,
			reader:    &fakeTupleReader{},
			wantReply: `{"results":[]}`,
			wantRead:  true,
		},
		{
			name:      "OpenFGA failure",
			payload:   `{"user":"user:alice","object_type":"project"}`,
			reader:    &fakeTupleReader{err: errors.New("store unavailable")},
			wantReply: `{"results":null,"error":"failed to read tuples"}`,
			wantErr:   readTuplesReadFailed,
			wantRead:  true,
		},
		{
			name:      "invalid JSON",
			payload:   `not-json user:alice`,
			reader:    &fakeTupleReader{},
			wantReply: `{"results":null,"error":"invalid request payload"}`,
			wantErr:   readTuplesInvalidPayload,
		},
		{
			name:      "missing user",
			payload:   `{"object_type":"project"}`,
			reader:    &fakeTupleReader{},
			wantReply: `{"results":null,"error":"user and object_type are required"}`,
			wantErr:   readTuplesMissingFields,
		},
		{
			name:      "missing object type",
			payload:   `{"user":"user:alice"}`,
			reader:    &fakeTupleReader{},
			wantReply: `{"results":null,"error":"user and object_type are required"}`,
			wantErr:   readTuplesMissingFields,
		},
		{
			name:      "object type with a colon",
			payload:   `{"user":"user:alice","object_type":"project:"}`,
			reader:    &fakeTupleReader{},
			wantReply: `{"results":null,"error":"object_type must not contain ':'"}`,
			wantErr:   readTuplesInvalidType,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger, logs := logging.TestLogger(t)
			rec := &replyRecorder{}
			err := NewReadTuplesHandler(tt.reader, logger).HandleWithReply(context.Background(), []byte(tt.payload), "lfx.access_check.read_tuples", rec.fn())

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, rec.replies, 1)
			assert.Equal(t, tt.wantReply, string(rec.replies[0]), "reply bytes match fga-sync's")
			if tt.wantRead {
				assert.Equal(t, 1, tt.reader.calls)
				assert.Equal(t, "user:alice", tt.reader.user)
				assert.Equal(t, "project", tt.reader.kind)
				assert.True(t, tt.reader.deadline, "OpenFGA is read under the handler deadline")
			} else {
				assert.Zero(t, tt.reader.calls)
			}
			assert.NotContains(t, logs.String(), "alice", "logs never carry the user or the results")
		})
	}
}

func TestReadTuplesHandlerNoReplySubject(t *testing.T) {
	reader := &fakeTupleReader{}
	h := NewReadTuplesHandler(reader, logging.NewLogger(false))

	require.NoError(t, h.HandleWithReply(context.Background(), []byte(`{"user":"user:a","object_type":"project"}`), "s", nil))
	assert.Equal(t, 1, reader.calls, "the request is still processed")
	require.EqualError(t, h.HandleWithReply(context.Background(), []byte(`{}`), "s", nil), readTuplesMissingFields)
}

func TestReadTuplesHandlerReplyError(t *testing.T) {
	h := NewReadTuplesHandler(&fakeTupleReader{}, logging.NewLogger(false))
	rec := &replyRecorder{err: errors.New("connection closed")}

	err := h.HandleWithReply(context.Background(), []byte(`{"user":"user:a","object_type":"project"}`), "s", rec.fn())
	require.EqualError(t, err, "connection closed")
}
