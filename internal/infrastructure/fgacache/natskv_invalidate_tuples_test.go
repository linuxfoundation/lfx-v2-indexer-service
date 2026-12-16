// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// scopedTuple is the write behind scopedKey: under roundTripModel it is
// planned as the user marker for project and that user.
var scopedTuple = contracts.FGATuple{Object: "project:p1", Relation: "writer", User: "user:example-user"}

var scopedUserMarker = UserMarkerKey("project", "user:example-user")

func newGraphStore(t *testing.T) (*natsKVStore, *scopedWriteKV) {
	t.Helper()
	c, w := newScopedWriteStore(t, testModelA)
	c.setModelGraph(graphFromDSL(t, roundTripModel))
	return c, w
}

func revisionOf(t *testing.T, kv jetstream.KeyValue, key string) uint64 {
	t.Helper()
	entry, err := kv.Get(testContext(t), key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0
	}
	require.NoError(t, err)
	return entry.Revision()
}

// Whenever the write cannot be scoped, InvalidateTuples must be Invalidate:
// inv moves and the marker is the one Invalidate would return.
func TestNATSKV_InvalidateTuplesFallsBackToInvalidate(t *testing.T) {
	tests := []struct {
		name    string
		noGraph bool
		tuples  []contracts.FGATuple
		failPut func(key string) error
	}{
		{name: "no model graph", noGraph: true, tuples: []contracts.FGATuple{scopedTuple}},
		{name: "no tuples"},
		{name: "global plan", tuples: []contracts.FGATuple{{Object: "project:p1", Relation: "unknown", User: "user:example-user"}}},
		{name: "conditioned tuple", tuples: []contracts.FGATuple{{Object: "project:p1", Relation: "writer", User: "user:example-user", Conditioned: true}}},
		{
			name:   "scoped write failure",
			tuples: []contracts.FGATuple{scopedTuple},
			failPut: func(key string) error {
				if key == scopedUserMarker {
					return errors.New("kv unavailable")
				}
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newScopedWriteStore(t, testModelA)
			if !tt.noGraph {
				c.setModelGraph(graphFromDSL(t, roundTripModel))
			}
			w.failPut = tt.failPut
			ctx := testContext(t)
			before, err := c.CurrentMarker(ctx)
			require.NoError(t, err)

			m, onlyMine, err := c.InvalidateTuples(ctx, before, tt.tuples)

			require.NoError(t, err)
			assert.True(t, onlyMine)
			assert.True(t, w.written(InvalidationKey), "inv must be written")
			current, err := c.CurrentMarker(ctx)
			require.NoError(t, err)
			assert.Equal(t, current.Time(), m.Time(), "the marker of the global write")
			assert.Equal(t, before.StartSeq(), m.StartSeq())
			_, own := m.OwnRevision(scopedUserMarker)
			assert.False(t, own, "a global invalidation owns no scoped marker")
		})
	}
}

func TestNATSKV_InvalidateTuplesScopedLeavesInvAlone(t *testing.T) {
	c, w := newGraphStore(t)
	ctx := testContext(t)
	_, err := w.KeyValue.Put(ctx, InvalidationKey, []byte("1"))
	require.NoError(t, err)
	otherKey := RelationKey("project:p1", "writer", "user:someone-else")
	putEntry(t, w.KeyValue, scopedKey, true)
	putEntry(t, w.KeyValue, otherKey, true)
	invRevision := revisionOf(t, w.KeyValue, InvalidationKey)
	before, err := c.CurrentMarker(ctx)
	require.NoError(t, err)

	m, onlyMine, err := c.InvalidateTuples(ctx, before, []contracts.FGATuple{scopedTuple})

	require.NoError(t, err)
	assert.True(t, onlyMine)
	assert.Equal(t, []string{scopedUserMarker}, w.writtenKeys())
	assert.Equal(t, invRevision, revisionOf(t, w.KeyValue, InvalidationKey), "inv must not move")
	assert.Equal(t, before.Time(), m.Time())
	assert.Equal(t, before.Revision(), m.Revision())
	assert.Equal(t, before.StartSeq(), m.StartSeq())
	own, ok := m.OwnRevision(scopedUserMarker)
	require.True(t, ok)
	assert.Equal(t, revisionOf(t, w.KeyValue, scopedUserMarker), own)
	assert.Empty(t, getOne(t, c, scopedKey), "the changed user's entry must not be served")
	assert.Equal(t, map[string]bool{otherKey: true}, getOne(t, c, otherKey))
}

// scopedSeed runs a scoped write as the applier does, with during acting as
// any other invalidation between this call's marker writes and its seed. It
// returns whether the seeded key is readable and Seed's error.
func scopedSeed(t *testing.T, during func(ctx context.Context, c *natsKVStore, kv jetstream.KeyValue)) (bool, error) {
	t.Helper()
	c, w := newGraphStore(t)
	ctx := testContext(t)
	before, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	m, onlyMine, err := c.InvalidateTuples(ctx, before, []contracts.FGATuple{scopedTuple})
	require.NoError(t, err)
	require.True(t, onlyMine)
	if during != nil {
		during(ctx, c, w.KeyValue)
	}
	seedErr := c.Seed(ctx, []string{scopedKey}, m)
	return getOne(t, c, scopedKey)[scopedKey], seedErr
}

func TestNATSKV_SeedAfterScopedInvalidation(t *testing.T) {
	t.Run("the call's own marker does not cancel its seed", func(t *testing.T) {
		seeded, err := scopedSeed(t, nil)
		require.NoError(t, err)
		assert.True(t, seeded)
	})

	// A concurrent revocation of the same tuple bumps the same marker after
	// ours; seeding over it would restore the revoked access.
	t.Run("another write to the same marker after ours cancels the seed", func(t *testing.T) {
		seeded, err := scopedSeed(t, func(ctx context.Context, _ *natsKVStore, kv jetstream.KeyValue) {
			putMarker(scopedUserMarker, "1")(ctx, kv)
		})
		require.ErrorIs(t, err, errSeedOvertaken)
		assert.False(t, seeded)
	})

	t.Run("another call in the same replica cancels the seed", func(t *testing.T) {
		seeded, err := scopedSeed(t, func(ctx context.Context, c *natsKVStore, _ jetstream.KeyValue) {
			other, err := c.CurrentMarker(ctx)
			require.NoError(t, err)
			_, _, err = c.InvalidateTuples(ctx, other, []contracts.FGATuple{scopedTuple})
			require.NoError(t, err)
		})
		require.ErrorIs(t, err, errSeedOvertaken)
		assert.False(t, seeded)
	})

	t.Run("a different marker key of the seed moving cancels the seed", func(t *testing.T) {
		seeded, err := scopedSeed(t, func(ctx context.Context, _ *natsKVStore, kv jetstream.KeyValue) {
			putMarker(TypeMarkerKey("project"), "1")(ctx, kv)
		})
		require.ErrorIs(t, err, errSeedOvertaken)
		assert.False(t, seeded)
	})

	t.Run("inv moving cancels the seed", func(t *testing.T) {
		seeded, _ := scopedSeed(t, func(ctx context.Context, _ *natsKVStore, kv jetstream.KeyValue) {
			putMarker(InvalidationKey, "1")(ctx, kv)
		})
		assert.False(t, seeded)
	})
}

// A write another invalidation made to the same marker between before and
// this call's own write is overwritten by it, so the revision alone cannot
// show it; the call must not report the invalidation as only its own.
func TestNATSKV_InvalidateTuplesReportsAMarkerWrittenSinceBefore(t *testing.T) {
	t.Run("written before the call", func(t *testing.T) {
		c, w := newGraphStore(t)
		ctx := testContext(t)
		before, err := c.CurrentMarker(ctx)
		require.NoError(t, err)
		putMarker(scopedUserMarker, "1")(ctx, w.KeyValue)

		_, onlyMine, err := c.InvalidateTuples(ctx, before, []contracts.FGATuple{scopedTuple})

		require.NoError(t, err)
		assert.False(t, onlyMine)
		assert.False(t, w.written(InvalidationKey), "the write itself stays scoped")
	})

	t.Run("written between the call's read and its write", func(t *testing.T) {
		c, w := newGraphStore(t)
		ctx := testContext(t)
		before, err := c.CurrentMarker(ctx)
		require.NoError(t, err)
		w.afterGet = func(key string) {
			if key == scopedUserMarker {
				w.afterGet = nil
				putMarker(scopedUserMarker, "1")(ctx, w.KeyValue)
			}
		}

		_, onlyMine, err := c.InvalidateTuples(ctx, before, []contracts.FGATuple{scopedTuple})

		require.NoError(t, err)
		assert.False(t, onlyMine)
		assert.True(t, w.written(scopedUserMarker))
	})

	t.Run("written before before was read", func(t *testing.T) {
		c, w := newGraphStore(t)
		ctx := testContext(t)
		putMarker(scopedUserMarker, "1")(ctx, w.KeyValue)
		before, err := c.CurrentMarker(ctx)
		require.NoError(t, err)

		_, onlyMine, err := c.InvalidateTuples(ctx, before, []contracts.FGATuple{scopedTuple})

		require.NoError(t, err)
		assert.True(t, onlyMine)
	})
}
