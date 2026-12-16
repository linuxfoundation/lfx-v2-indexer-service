// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
)

const (
	globalInvalidations = "fga_cache.invalidations_global"
	scopedInvalidations = "fga_cache.invalidations_scoped"
)

func meterCache(c *Cache) *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	c.metrics = newCacheMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	return reader
}

func newScopingTestCache(t *testing.T) *Cache {
	t.Helper()
	c, _, _ := newScopedTestCache(t)
	require.True(t, c.EnableScopedInvalidation(testContext(t), &fakeModelReader{model: parseModelDSL(t, roundTripModel)}))
	return c
}

// invalidateFailingStore fails every invalidation in the store.
type invalidateFailingStore struct {
	*fakeStore
}

func (invalidateFailingStore) Invalidate(context.Context, contracts.InvalidationMarker) (contracts.InvalidationMarker, bool, error) {
	return contracts.InvalidationMarker{}, false, errors.New("store unavailable")
}

func newStoreBackedCache(t *testing.T, inner store, backend string) *Cache {
	t.Helper()
	logger, _ := newTestLogger()
	fs := newFailSafe(inner, time.Second, time.Hour, logger)
	t.Cleanup(fs.Close)
	waitReady(t, fs)
	return &Cache{FGACache: fs, IdentityCache: fs, Backend: backend, close: func() {}}
}

// Each invalidation the applier requests counts once, by whether it ended up
// writing scoped markers or the global one.
func TestCache_InvalidationCounters(t *testing.T) {
	t.Run("scoped markers written count as scoped", func(t *testing.T) {
		c := newScopingTestCache(t)
		reader := meterCache(c)

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{scopedTuple})

		require.NoError(t, err)
		assert.Equal(t, int64(1), counterValue(t, reader, scopedInvalidations))
		assert.Zero(t, counterValue(t, reader, globalInvalidations))
	})

	t.Run("a plain invalidation counts as global", func(t *testing.T) {
		c := newScopingTestCache(t)
		reader := meterCache(c)

		_, _, err := c.Invalidate(testContext(t), contracts.InvalidationMarker{})

		require.NoError(t, err)
		assert.Equal(t, int64(1), counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})

	t.Run("a scoped request that falls back counts as global", func(t *testing.T) {
		c := newScopingTestCache(t)
		reader := meterCache(c)
		conditioned := scopedTuple
		conditioned.Conditioned = true

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{conditioned})

		require.NoError(t, err)
		assert.Equal(t, int64(1), counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})

	t.Run("natskv without scoping counts as global", func(t *testing.T) {
		c, _, _ := newScopedTestCache(t)
		reader := meterCache(c)

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{scopedTuple})

		require.NoError(t, err)
		assert.Equal(t, int64(1), counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})

	t.Run("valkey counts as global", func(t *testing.T) {
		c := newStoreBackedCache(t, newFakeStore(), config.CacheBackendValkey)
		reader := meterCache(c)

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{scopedTuple})
		require.NoError(t, err)
		_, _, err = c.Invalidate(testContext(t), contracts.InvalidationMarker{})
		require.NoError(t, err)

		assert.Equal(t, int64(2), counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})

	t.Run("the none backend writes no marker and counts nothing", func(t *testing.T) {
		c := off()
		reader := meterCache(c)

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{scopedTuple})
		assert.ErrorIs(t, err, contracts.ErrCacheBypassed)
		_, _, err = c.Invalidate(testContext(t), contracts.InvalidationMarker{})
		assert.ErrorIs(t, err, contracts.ErrCacheBypassed)

		assert.Zero(t, counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})

	t.Run("a failed invalidation is not counted", func(t *testing.T) {
		c := newStoreBackedCache(t, invalidateFailingStore{fakeStore: newFakeStore()}, config.CacheBackendValkey)
		reader := meterCache(c)

		_, _, err := c.InvalidateTuples(testContext(t), contracts.InvalidationMarker{}, []contracts.FGATuple{scopedTuple})
		require.Error(t, err)
		_, _, err = c.Invalidate(testContext(t), contracts.InvalidationMarker{})
		require.Error(t, err)

		assert.Zero(t, counterValue(t, reader, globalInvalidations))
		assert.Zero(t, counterValue(t, reader, scopedInvalidations))
	})
}
