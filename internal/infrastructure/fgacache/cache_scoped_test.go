// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

func newScopedTestCache(t *testing.T) (*Cache, *natsKVStore, *scopedWriteKV) {
	t.Helper()
	store, w := newScopedWriteStore(t, testModelA)
	logger, _ := newTestLogger()
	c := newNATSKVCache(store, time.Second, time.Hour, logger)
	t.Cleanup(c.Close)
	// The first probe's bucket status read races a concurrent Get inside
	// nats.go, so the test starts once it is done.
	waitReady(t, c.FGACache.(*failSafe))
	return c, store, w
}

func shortAnnounceDelays(t *testing.T, followUp time.Duration) {
	t.Helper()
	retry, delay := modelAnnounceRetryDelay, modelFollowUpDelay
	modelAnnounceRetryDelay, modelFollowUpDelay = time.Millisecond, followUp
	t.Cleanup(func() { modelAnnounceRetryDelay, modelFollowUpDelay = retry, delay })
}

func TestCache_EnableScopedInvalidation(t *testing.T) {
	reader := func(t *testing.T) *fakeModelReader {
		return &fakeModelReader{model: parseModelDSL(t, roundTripModel)}
	}

	t.Run("loads the graph, announces the model and flushes once more after", func(t *testing.T) {
		shortAnnounceDelays(t, 10*time.Millisecond)
		c, store, w := newScopedTestCache(t)

		require.True(t, c.EnableScopedInvalidation(testContext(t), reader(t)))

		assert.NotNil(t, store.graph.Load())
		assert.Equal(t, testModelA, modelMarkerValue(t, w))
		assert.Eventually(t, func() bool {
			n := 0
			for _, k := range w.writeOrder() {
				if k == InvalidationKey {
					n++
				}
			}
			return n == 2
		}, 2*time.Second, 5*time.Millisecond, "the announcement flush and the follow-up flush")
		_, scoped := c.FGACache.(contracts.ScopedFGACache)
		assert.True(t, scoped)
	})

	t.Run("a flush by a failed attempt still gets its follow-up flush", func(t *testing.T) {
		shortAnnounceDelays(t, 10*time.Millisecond)
		c, _, w := newScopedTestCache(t)
		var markerWrites atomic.Int64
		w.failPut = func(key string) error {
			if key != ModelMarkerKey || markerWrites.Add(1) > 1 {
				return nil
			}
			// The write lands but its reply is lost, so the next attempt finds
			// the marker in place and has nothing to flush.
			_, err := w.KeyValue.Put(testContext(t), ModelMarkerKey, []byte(testModelA))
			require.NoError(t, err)
			return errors.New("nats: timeout")
		}

		require.True(t, c.EnableScopedInvalidation(testContext(t), reader(t)))

		assert.Eventually(t, func() bool {
			n := 0
			for _, k := range w.writeOrder() {
				if k == InvalidationKey {
					n++
				}
			}
			return n == 2
		}, 2*time.Second, 5*time.Millisecond, "the first attempt's flush and the follow-up flush")
	})

	t.Run("a graph that cannot be loaded stays global and still announces", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		c, store, w := newScopedTestCache(t)

		ok := c.EnableScopedInvalidation(testContext(t), &fakeModelReader{err: errors.New("openfga unavailable")})

		assert.False(t, ok)
		assert.Nil(t, store.graph.Load())
		assert.Equal(t, testModelA, modelMarkerValue(t, w))
	})

	t.Run("an outdated replica stays global", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		c, store, w := newScopedTestCache(t)
		setModelMarker(t, w, testModelB)

		assert.False(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
		assert.Nil(t, store.graph.Load())
		assert.Equal(t, testModelB, modelMarkerValue(t, w), "a newer announcement is never taken back")
	})

	t.Run("an announcement that keeps failing stays global", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		c, store, w := newScopedTestCache(t)
		w.failGet = func(key string) error {
			if key == ModelMarkerKey {
				return errors.New("kv down")
			}
			return nil
		}

		assert.False(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
		assert.Nil(t, store.graph.Load())
	})

	t.Run("a backend without scoped invalidation stays global", func(t *testing.T) {
		c := off()
		defer c.Close()
		assert.False(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
	})
}

func TestCache_InvalidateTuplesWithoutScopingIsInvalidate(t *testing.T) {
	c := off()
	defer c.Close()
	tuples := []contracts.FGATuple{{Object: "project:p1", Relation: "writer", User: "user:example-user"}}

	m, onlyMine, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, tuples)
	wantM, wantOnlyMine, wantErr := c.Invalidate(testContext(t), contracts.InvalidationMarker{})

	assert.Equal(t, wantM, m)
	assert.Equal(t, wantOnlyMine, onlyMine)
	assert.Equal(t, wantErr, err)
}
