// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const modelKey = "project:p1#writer@user:example-user"

// sharedBucket returns stores for each model over one bucket, as replicas on
// different models share fga-sync's bucket.
func sharedBucket(t *testing.T, modelIDs ...string) ([]*natsKVStore, jetstream.KeyValue) {
	t.Helper()
	js := connectJetStream(t, startJetStream(t))
	name := newBucketName()
	kv := createBucket(t, js, name)
	stores := make([]*natsKVStore, len(modelIDs))
	for i, modelID := range modelIDs {
		stores[i] = newNATSKVStore(js, name, modelID)
		require.NoError(t, stores[i].connect(testContext(t)))
	}
	return stores, kv
}

func getOne(t *testing.T, c *natsKVStore, relationKey string) map[string]bool {
	t.Helper()
	ctx := testContext(t)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	got, err := c.Get(ctx, []string{relationKey}, m)
	require.NoError(t, err)
	return got
}

func TestNATSKV_EntriesAreScopedToTheModel(t *testing.T) {
	t.Run("written back", func(t *testing.T) {
		stores, _ := sharedBucket(t, testModelA, testModelB)
		ctx := testContext(t)
		m, err := stores[0].CurrentMarker(ctx)
		require.NoError(t, err)
		require.NoError(t, stores[0].Set(ctx, map[string]bool{modelKey: true}, m))

		assert.Equal(t, map[string]bool{modelKey: true}, getOne(t, stores[0], modelKey))
		assert.Empty(t, getOne(t, stores[1], modelKey), "an answer under another model")
	})
	t.Run("seeded", func(t *testing.T) {
		stores, _ := sharedBucket(t, testModelA, testModelB)
		ctx := testContext(t)
		before, err := stores[0].CurrentMarker(ctx)
		require.NoError(t, err)
		m, onlyMine, err := stores[0].Invalidate(ctx, before)
		require.NoError(t, err)
		require.True(t, onlyMine)
		require.NoError(t, stores[0].Seed(ctx, []string{modelKey}, m))

		assert.Equal(t, map[string]bool{modelKey: true}, getOne(t, stores[0], modelKey))
		assert.Empty(t, getOne(t, stores[1], modelKey), "an answer under another model")
	})
	t.Run("written by fga-sync", func(t *testing.T) {
		stores, kv := sharedBucket(t, testModelA, testModelB)
		_, err := kv.Put(testContext(t), CacheKey(testModelB, modelKey), []byte("false"))
		require.NoError(t, err)

		assert.Empty(t, getOne(t, stores[0], modelKey), "an answer under another model")
		assert.Equal(t, map[string]bool{modelKey: false}, getOne(t, stores[1], modelKey))
	})
}

func TestNATSKV_WithoutWellFormedModelEntriesAreUnused(t *testing.T) {
	for _, modelID := range []string{"", "fixture-model", "01arz3ndektsv4rrffq69g5fav"} {
		t.Run(modelID, func(t *testing.T) {
			stores, kv := sharedBucket(t, modelID)
			c := stores[0]
			ctx := testContext(t)
			puts := countPuts(c)
			_, err := kv.Put(ctx, CacheKey(testModelA, modelKey), []byte("true"))
			require.NoError(t, err)
			if modelID != "" {
				_, err = kv.Put(ctx, CacheKey(modelID, modelKey), []byte("true"))
				require.NoError(t, err)
			}

			assert.Empty(t, getOne(t, c, modelKey))

			before, err := c.CurrentMarker(ctx)
			require.NoError(t, err)
			require.NoError(t, c.Set(ctx, map[string]bool{"obj:1#writer@user:a": true}, before))
			m, onlyMine, err := c.Invalidate(ctx, before)
			require.NoError(t, err)
			require.True(t, onlyMine)
			require.NoError(t, c.Seed(ctx, []string{"obj:2#writer@user:a"}, m))
			assert.Zero(t, puts.Load(), "no entry is written")

			_, err = kv.Get(ctx, InvalidationKey)
			assert.NoError(t, err, "the invalidation marker is still written")
		})
	}
}

// Entries written before model scoping have no model in their key; a
// well-formed model never names them.
func TestNATSKV_OldFormatEntryIsIgnored(t *testing.T) {
	stores, kv := sharedBucket(t, testModelA)
	_, err := kv.Put(testContext(t), relationKeyPrefix+cacheKeyEncoder.EncodeToString([]byte(modelKey)), []byte("true"))
	require.NoError(t, err)

	assert.Empty(t, getOne(t, stores[0], modelKey))
}

// fga-sync's markers carry no model, so each one makes the entries of every
// model stale.
func TestNATSKV_MarkersApplyToEntriesOfEveryModel(t *testing.T) {
	markers := map[string]string{
		"global": InvalidationKey,
		"type":   TypeMarkerKey("project"),
		"user":   UserMarkerKey("project", "user:example-user"),
	}
	for name, marker := range markers {
		t.Run(name, func(t *testing.T) {
			stores, kv := sharedBucket(t, testModelA, testModelB)
			ctx := testContext(t)
			for _, modelID := range []string{testModelA, testModelB} {
				_, err := kv.Put(ctx, CacheKey(modelID, modelKey), []byte("true"))
				require.NoError(t, err)
			}
			for _, c := range stores {
				require.Equal(t, map[string]bool{modelKey: true}, getOne(t, c, modelKey), "fresh before the marker")
			}

			putMarker(marker, "1")(context.Background(), kv)

			for _, c := range stores {
				assert.Empty(t, getOne(t, c, modelKey), c.modelID)
			}
		})
	}
}

// A replica that restarts on the same model keeps reading what it wrote.
func TestNATSKV_RestartedReplicaKeepsAnswering(t *testing.T) {
	js := connectJetStream(t, startJetStream(t))
	name := newBucketName()
	createBucket(t, js, name)
	ctx := testContext(t)
	first := newNATSKVStore(js, name, testModelA)
	require.NoError(t, first.connect(ctx))
	m, err := first.CurrentMarker(ctx)
	require.NoError(t, err)
	require.NoError(t, first.Set(ctx, map[string]bool{modelKey: true}, m))

	restarted := newNATSKVStore(js, name, testModelA)
	require.NoError(t, restarted.connect(ctx))
	assert.Equal(t, map[string]bool{modelKey: true}, getOne(t, restarted, modelKey))

	upgraded := newNATSKVStore(js, name, testModelB)
	require.NoError(t, upgraded.connect(ctx))
	assert.Empty(t, getOne(t, upgraded, modelKey), "a replica restarted on a new model")
}
