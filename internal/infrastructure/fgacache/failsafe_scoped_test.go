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

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// scopedFakeStore is a fakeStore that can also invalidate by tuples.
type scopedFakeStore struct {
	*fakeStore
	tuples   []contracts.FGATuple
	marker   contracts.InvalidationMarker
	onlyMine bool
	err      error
}

func (f *scopedFakeStore) InvalidateTuples(
	_ context.Context, _ contracts.InvalidationMarker, tuples []contracts.FGATuple,
) (contracts.InvalidationMarker, bool, error) {
	f.calls.Add(1)
	f.tuples = tuples
	return f.marker, f.onlyMine, f.err
}

func TestFailSafe_InvalidateTuples(t *testing.T) {
	tuples := []contracts.FGATuple{{Object: "project:p1", Relation: "writer", User: "user:example-user"}}

	t.Run("forwards to a store that scopes invalidations", func(t *testing.T) {
		logger, _ := newTestLogger()
		want := contracts.NewTimeMarker(time.Unix(100, 0)).WithOwnRevisions(map[string]uint64{"inv.t.project": 7})
		store := &scopedFakeStore{fakeStore: newFakeStore(), marker: want, onlyMine: true}
		c := newFailSafe(store, time.Second, time.Hour, logger)
		defer c.Close()
		waitReady(t, c)

		m, onlyMine, err := c.InvalidateTuples(context.Background(), contracts.InvalidationMarker{}, tuples)

		require.NoError(t, err)
		assert.True(t, onlyMine)
		assert.Equal(t, want, m)
		assert.Equal(t, tuples, store.tuples)
	})

	t.Run("invalidates globally through a store that does not", func(t *testing.T) {
		logger, _ := newTestLogger()
		store := newFakeStore()
		c := newFailSafe(store, time.Second, time.Hour, logger)
		defer c.Close()
		waitReady(t, c)

		_, onlyMine, err := c.InvalidateTuples(context.Background(), contracts.InvalidationMarker{}, tuples)

		require.NoError(t, err)
		assert.True(t, onlyMine)
		assert.Equal(t, int64(1), store.calls.Load(), "Invalidate is called once")
	})

	t.Run("reaches the store while it is down", func(t *testing.T) {
		logger, _ := newTestLogger()
		store := &scopedFakeStore{fakeStore: newFakeStore(), onlyMine: true}
		store.setConnectErr(errors.New("connection refused"))
		c := newFailSafe(store, time.Second, time.Hour, logger)
		defer c.Close()

		_, _, err := c.InvalidateTuples(context.Background(), contracts.InvalidationMarker{}, tuples)

		require.NoError(t, err)
		assert.Equal(t, tuples, store.tuples)
	})

	t.Run("a store failure is a bypass", func(t *testing.T) {
		logger, _ := newTestLogger()
		store := &scopedFakeStore{fakeStore: newFakeStore(), err: errors.New("kv down")}
		c := newFailSafe(store, time.Second, time.Hour, logger)
		defer c.Close()
		waitReady(t, c)

		_, onlyMine, err := c.InvalidateTuples(context.Background(), contracts.InvalidationMarker{}, tuples)

		require.ErrorIs(t, err, contracts.ErrCacheBypassed)
		assert.False(t, onlyMine)
	})
}
