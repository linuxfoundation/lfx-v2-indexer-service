// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

// fakeChecker answers from allowed by request key; keys in itemErr fail
// individually.
type fakeChecker struct {
	allowed  map[string]bool
	itemErr  map[string]bool
	err      error
	calls    [][]contracts.CheckRequest
	deadline bool
}

func (f *fakeChecker) BatchCheck(ctx context.Context, requests []contracts.CheckRequest) ([]contracts.CheckResult, error) {
	f.calls = append(f.calls, requests)
	_, f.deadline = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	results := make([]contracts.CheckResult, len(requests))
	for i, r := range requests {
		results[i] = contracts.CheckResult{Key: r.Key, Allowed: f.allowed[r.Key]}
		if f.itemErr[r.Key] {
			results[i] = contracts.CheckResult{Key: r.Key, Err: errors.New("deadline exceeded")}
		}
	}
	return results, nil
}

// replyRecorder captures replies; a nil *replyRecorder means no reply subject.
type replyRecorder struct {
	replies [][]byte
	err     error
}

func (r *replyRecorder) fn() func([]byte) error {
	if r == nil {
		return nil
	}
	return func(b []byte) error {
		r.replies = append(r.replies, b)
		return r.err
	}
}

func TestAccessCheckHandler(t *testing.T) {
	const (
		alice   = "project:123#writer@user:alice"
		bob     = "project:789#viewer@user:bob"
		charlie = "project:999#auditor@user:charlie"
	)
	tests := []struct {
		name       string
		payload    string
		checker    *fakeChecker
		wantReply  string
		wantErr    string
		wantChecks int
	}{
		{
			name:       "allowed",
			payload:    alice,
			checker:    &fakeChecker{allowed: map[string]bool{alice: true}},
			wantReply:  alice + "\ttrue",
			wantChecks: 1,
		},
		{
			name:       "denied",
			payload:    alice,
			checker:    &fakeChecker{},
			wantReply:  alice + "\tfalse",
			wantChecks: 1,
		},
		{
			name:       "several lines answered in request order with duplicates kept",
			payload:    bob + "\n" + alice + "\n\n" + bob + "\n",
			checker:    &fakeChecker{allowed: map[string]bool{alice: true}},
			wantReply:  bob + "\tfalse\n" + alice + "\ttrue\n" + bob + "\tfalse",
			wantChecks: 3,
		},
		{
			name:       "an item OpenFGA could not answer is denied",
			payload:    alice + "\n" + bob + "\n" + charlie,
			checker:    &fakeChecker{allowed: map[string]bool{bob: true, alice: true}, itemErr: map[string]bool{alice: true, charlie: true}},
			wantReply:  alice + "\tfalse\n" + bob + "\ttrue\n" + charlie + "\tfalse",
			wantChecks: 3,
		},
		{
			name:      "invalid line",
			payload:   "project:123writer@user:alice",
			checker:   &fakeChecker{},
			wantReply: replyExtractFailed,
			wantErr:   replyExtractFailed,
		},
		{
			name:      "no checks is not an error",
			payload:   "\n\n",
			checker:   &fakeChecker{},
			wantReply: replyNoRequests,
		},
		{
			name:       "OpenFGA failure",
			payload:    alice,
			checker:    &fakeChecker{err: errors.New("connection refused")},
			wantReply:  replyCheckFailed,
			wantErr:    replyCheckFailed,
			wantChecks: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger, logs := logging.TestLogger(t)
			rec := &replyRecorder{}
			err := NewAccessCheckHandler(tt.checker, nil, logger).HandleWithReply(context.Background(), []byte(tt.payload), "lfx.access_check.request", rec.fn())

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, rec.replies, 1)
			assert.Equal(t, tt.wantReply, string(rec.replies[0]))
			if tt.wantChecks > 0 {
				require.Len(t, tt.checker.calls, 1)
				assert.Len(t, tt.checker.calls[0], tt.wantChecks)
				assert.True(t, tt.checker.deadline, "OpenFGA is called under the handler deadline")
			} else {
				assert.Empty(t, tt.checker.calls)
			}
			for _, secret := range []string{"alice", "bob", "charlie", "project:123"} {
				assert.NotContains(t, logs.String(), secret, "logs carry counts and outcomes only")
			}
		})
	}
}

func TestAccessCheckHandlerNoReplySubject(t *testing.T) {
	checker := &fakeChecker{}
	h := NewAccessCheckHandler(checker, nil, logging.NewLogger(false))

	require.NoError(t, h.HandleWithReply(context.Background(), []byte("project:1#viewer@user:a"), "s", nil))
	assert.Len(t, checker.calls, 1, "the request is still processed")
	require.EqualError(t, h.HandleWithReply(context.Background(), []byte("bad"), "s", nil), replyExtractFailed)
}

func TestAccessCheckHandlerReplyError(t *testing.T) {
	h := NewAccessCheckHandler(&fakeChecker{}, nil, logging.NewLogger(false))
	rec := &replyRecorder{err: errors.New("connection closed")}

	err := h.HandleWithReply(context.Background(), []byte("bad"), "s", rec.fn())
	require.EqualError(t, err, "connection closed", "a failed send is reported over the original failure")
}

func TestAccessCheckHandlerRejectsOversizedLine(t *testing.T) {
	checker := &fakeChecker{}
	rec := &replyRecorder{}
	line := "project:p1#viewer@user:" + string(make([]byte, maxCheckLineBytes))

	err := NewAccessCheckHandler(checker, nil, logging.NewLogger(false)).HandleWithReply(context.Background(), []byte(line), "s", rec.fn())
	require.EqualError(t, err, replyExtractFailed)
	assert.Equal(t, replyExtractFailed, string(rec.replies[0]))
	assert.Empty(t, checker.calls)
}

// countingCache counts every cache call; any other method panics.
type countingCache struct {
	contracts.FGACache
	calls atomic.Int32
}

func (c *countingCache) CurrentMarker(context.Context) (contracts.InvalidationMarker, error) {
	c.calls.Add(1)
	return contracts.InvalidationMarker{}, nil
}

func (c *countingCache) Get(context.Context, []string, contracts.InvalidationMarker) (map[string]bool, error) {
	c.calls.Add(1)
	return nil, nil
}

func (c *countingCache) Set(context.Context, map[string]bool, contracts.InvalidationMarker) error {
	c.calls.Add(1)
	return nil
}

// One invalid line rejects the whole request before it reaches the cache or
// OpenFGA, and neither the reply nor the logs repeat any line.
func TestAccessCheckHandlerRejectsAnInvalidLineAmongValidOnes(t *testing.T) {
	const (
		valid   = "project:p1#viewer@user:fixture-a"
		invalid = "project:p2#view er@user:fixture-b"
	)
	logger, logs := logging.TestLogger(t)
	checker := &fakeChecker{}
	cache := &countingCache{}
	rec := &replyRecorder{}

	err := NewAccessCheckHandler(checker, cache, logger).
		HandleWithReply(context.Background(), []byte(valid+"\n"+invalid+"\n"+valid), "s", rec.fn())

	require.EqualError(t, err, replyExtractFailed)
	require.Len(t, rec.replies, 1)
	assert.Equal(t, replyExtractFailed, string(rec.replies[0]))
	assert.Empty(t, checker.calls)
	assert.Zero(t, cache.calls.Load())
	for _, secret := range []string{"fixture-a", "fixture-b", "project:p"} {
		assert.NotContains(t, logs.String(), secret)
	}
}

func TestAccessCheckHandlerDeadline(t *testing.T) {
	h := NewAccessCheckHandler(&blockingChecker{}, nil, logging.NewLogger(false))
	h.timeout = 20 * time.Millisecond
	rec := &replyRecorder{}

	start := time.Now()
	err := h.HandleWithReply(context.Background(), []byte("project:1#viewer@user:a"), "s", rec.fn())
	require.EqualError(t, err, replyCheckFailed)
	assert.Equal(t, replyCheckFailed, string(rec.replies[0]))
	assert.Less(t, time.Since(start), time.Second)
}

// blockingChecker waits for the context, as a hung OpenFGA call would.
type blockingChecker struct{}

func (blockingChecker) BatchCheck(ctx context.Context, _ []contracts.CheckRequest) ([]contracts.CheckResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
