// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const scopedKey = "project:p1#writer@user:example-user"

func newScopedStore(t *testing.T, modelID string) (*natsKVStore, jetstream.KeyValue) {
	t.Helper()
	js := connectJetStream(t, startJetStream(t))
	name := newBucketName()
	kv := createBucket(t, js, name)
	c := newNATSKVStore(js, name, modelID)
	require.NoError(t, c.connect(testContext(t)))
	return c, kv
}

// countPuts makes c count its writes of relation keys; a skipped Set makes
// none, where a hidden one would make and then remove them.
func countPuts(c *natsKVStore) *atomic.Int32 {
	var puts atomic.Int32
	c.kv = &faultKV{KeyValue: c.kv, beforePut: func(key string) {
		if strings.HasPrefix(key, relationKeyPrefix) {
			puts.Add(1)
		}
	}}
	return &puts
}

// putEntry writes a cached result as fga-sync does.
func putEntry(t *testing.T, kv jetstream.KeyValue, relationKey string, allowed bool) {
	t.Helper()
	_, err := kv.Put(testContext(t), CacheKey(testModelA, relationKey), []byte(fmt.Sprint(allowed)))
	require.NoError(t, err)
}

// fga-sync in scoped mode records a revocation only in its type or user
// marker, so an entry written before either must not be served.
func TestNATSKV_GetHonorsFGASyncScopedMarkers(t *testing.T) {
	tests := []struct {
		name      string
		marker    string
		wantFresh bool
	}{
		{"type marker after the entry", TypeMarkerKey("project"), false},
		{"user marker after the entry", UserMarkerKey("project", "user:example-user"), false},
		{"another user's marker", UserMarkerKey("project", "user:someone-else"), true},
		{"another type's marker", TypeMarkerKey("committee"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			c, kv := newScopedStore(t, testModelA)
			putEntry(t, kv, scopedKey, true)
			putMarker(tt.marker, "1")(ctx, kv)

			m, err := c.CurrentMarker(ctx)
			require.NoError(t, err)
			got, err := c.Get(ctx, []string{scopedKey}, m)
			require.NoError(t, err)
			if tt.wantFresh {
				assert.Equal(t, map[string]bool{scopedKey: true}, got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

func TestNATSKV_GetServesAnEntryWrittenAfterItsMarkers(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	putMarker(TypeMarkerKey("project"), "1")(ctx, kv)
	putMarker(UserMarkerKey("project", "user:example-user"), "1")(ctx, kv)
	putEntry(t, kv, scopedKey, false)

	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	got, err := c.Get(ctx, []string{scopedKey}, m)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{scopedKey: false}, got)
}

// An unreadable marker may hide a revocation, so the key is answered by
// OpenFGA rather than the cache; keys it does not apply to are still served.
func TestNATSKV_GetTreatsAnUnreadableScopedMarkerAsStale(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	unscoped := "bad type:1#writer@user:example-user"
	putEntry(t, kv, scopedKey, true)
	putEntry(t, kv, unscoped, true)

	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	c.kv = markerReadFailsKV{kv}
	got, err := c.Get(ctx, []string{scopedKey, unscoped}, m)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{unscoped: true}, got)
}

// concurrencyKV records the most reads in flight at once.
type concurrencyKV struct {
	jetstream.KeyValue
	inFlight atomic.Int32
	peak     atomic.Int32
}

func (kv *concurrencyKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	n := kv.inFlight.Add(1)
	defer kv.inFlight.Add(-1)
	for {
		peak := kv.peak.Load()
		if n <= peak || kv.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond)
	return kv.KeyValue.Get(ctx, key)
}

func TestNATSKV_GetReadsInParallelUpToTheLookupLimit(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	keys := make([]string, 300)
	for i := range keys {
		keys[i] = fmt.Sprintf("project:p%d#writer@user:u%d", i, i)
		putEntry(t, kv, keys[i], true)
	}

	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	counting := &concurrencyKV{KeyValue: kv}
	c.kv = counting
	got, err := c.Get(ctx, keys, m)
	require.NoError(t, err)

	assert.Len(t, got, len(keys))
	assert.LessOrEqual(t, counting.peak.Load(), int32(lookupConcurrency))
	assert.Greater(t, counting.peak.Load(), int32(1), "reads ran in parallel")
}

func TestNATSKV_SetSkipsWhenAScopedMarkerMovedSinceTheMarkerWasRead(t *testing.T) {
	tests := []struct {
		name   string
		marker string
	}{
		{"type marker", TypeMarkerKey("project")},
		{"user marker", UserMarkerKey("project", "user:example-user")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			c, kv := newScopedStore(t, testModelA)
			m, err := c.CurrentMarker(ctx)
			require.NoError(t, err)
			putMarker(tt.marker, "1")(ctx, kv)
			puts := countPuts(c)

			require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m))

			assert.Zero(t, puts.Load(), "nothing was written")
			_, err = kv.Get(ctx, CacheKey(testModelA, scopedKey))
			assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
		})
	}
}

func TestNATSKV_SetKeepsResultsWhenOnlyUnrelatedMarkersMoved(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	putMarker(TypeMarkerKey("committee"), "1")(ctx, kv)
	putMarker(UserMarkerKey("project", "user:someone-else"), "1")(ctx, kv)

	require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m))

	got, err := c.Get(ctx, []string{scopedKey}, m)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{scopedKey: true}, got)
}

// A marker that names no start sequence cannot tell which scoped markers
// came after it, so any existing one blocks the write.
func TestNATSKV_SetWithoutAStartSequenceSkipsWhenAScopedMarkerExists(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	putMarker(TypeMarkerKey("project"), "1")(ctx, kv)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	puts := countPuts(c)

	require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m.WithStartSeq(0)))

	assert.Zero(t, puts.Load(), "nothing was written")
	_, err = kv.Get(ctx, CacheKey(testModelA, scopedKey))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

func TestNATSKV_SetSkipsWhenFGASyncAnnouncedAnotherModel(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	putMarker(ModelMarkerKey, testModelB)(ctx, kv)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	puts := countPuts(c)

	require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m))

	assert.Zero(t, puts.Load(), "nothing was written")
	_, err = kv.Get(ctx, CacheKey(testModelA, scopedKey))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

// Reads stop under the same inv.model conditions as Set and Seed.
func TestNATSKV_GetServesNothingWhenFGASyncAnnouncedAnotherModel(t *testing.T) {
	tests := []struct {
		name      string
		modelID   string
		prepare   func(context.Context, jetstream.KeyValue)
		failModel bool
		wantHit   bool
	}{
		{name: "pinned, another model announced", modelID: testModelA, prepare: putMarker(ModelMarkerKey, testModelB)},
		{name: "pinned, same model announced", modelID: testModelA, prepare: putMarker(ModelMarkerKey, testModelA), wantHit: true},
		{name: "pinned, no model announced", modelID: testModelA, wantHit: true},
		{name: "pinned, model marker unreadable", modelID: testModelA, failModel: true},
		{name: "unpinned serves nothing", prepare: putMarker(ModelMarkerKey, testModelA)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			c, kv := newScopedStore(t, tt.modelID)
			if tt.prepare != nil {
				tt.prepare(ctx, kv)
			}
			putEntry(t, kv, scopedKey, true)
			fault := &faultKV{KeyValue: c.kv}
			fault.failModelGet.Store(tt.failModel)
			c.kv = fault
			m, err := c.CurrentMarker(ctx)
			require.NoError(t, err)

			got, err := c.Get(ctx, []string{scopedKey}, m)

			require.NoError(t, err)
			if tt.wantHit {
				assert.Equal(t, map[string]bool{scopedKey: true}, got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

// Once another model is seen, a model marker that then expires keeps reads
// off, as it keeps seeds off.
func TestNATSKV_GetStaysOffAfterTheModelMarkerExpires(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	putEntry(t, kv, scopedKey, true)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)

	putMarker(ModelMarkerKey, testModelB)(ctx, kv)
	got, err := c.Get(ctx, []string{scopedKey}, m)
	require.NoError(t, err)
	assert.Empty(t, got)

	require.NoError(t, kv.Delete(ctx, ModelMarkerKey))
	got, err = c.Get(ctx, []string{scopedKey}, m)
	require.NoError(t, err)
	assert.Empty(t, got, "still off after the marker is gone")

	putMarker(ModelMarkerKey, testModelA)(ctx, kv)
	got, err = c.Get(ctx, []string{scopedKey}, m)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{scopedKey: true}, got, "back on once this model is announced again")
}

// A revocation fga-sync records while the results are being written removes
// them; the marker is only rewritten when the removal fails.
func TestNATSKV_SetRemovesResultsWhenAScopedMarkerMovesDuringItsWrites(t *testing.T) {
	ctx := testContext(t)
	c, kv, _ := newFaultStore(t)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	c.afterWrites = func() { putMarker(UserMarkerKey("project", "user:example-user"), "1")(ctx, kv) }

	require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m))

	_, err = kv.Get(ctx, CacheKey(testModelA, scopedKey))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
	_, err = kv.Get(ctx, InvalidationKey)
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "inv is not written when the removal succeeds")
}

func TestNATSKV_SetRewritesInvWhenAScopedMarkerMovesAndRemovalFails(t *testing.T) {
	ctx := testContext(t)
	c, kv, fault := newFaultStore(t)
	fault.failDelete = true
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	c.afterWrites = func() { putMarker(TypeMarkerKey("project"), "1")(ctx, kv) }

	require.NoError(t, c.Set(ctx, map[string]bool{scopedKey: true}, m))

	current, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	assert.True(t, current.Time().After(m.Time()), "inv was rewritten")
	got, err := c.Get(ctx, []string{scopedKey}, current)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Writing a large batch one key at a time outlasts the cache timeout, and the
// fail-safe then takes the cache down for the whole replica.
func TestNATSKV_SetWritesALargeBatchInParallel(t *testing.T) {
	c, kv := newScopedStore(t, testModelA)
	m, err := c.CurrentMarker(testContext(t))
	require.NoError(t, err)
	results := make(map[string]bool, 400)
	keys := make([]string, 0, 400)
	for i := range 400 {
		key := fmt.Sprintf("project:p%d#writer@user:example-user", i)
		results[key] = i%2 == 0
		keys = append(keys, key)
	}
	var inFlight, peak atomic.Int32
	c.kv = &faultKV{KeyValue: kv, beforePut: func(string) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}}

	// Serially the writes alone take 2s.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, c.Set(ctx, results, m))

	got, err := c.Get(testContext(t), keys, m)
	require.NoError(t, err)
	assert.Equal(t, results, got)
	assert.LessOrEqual(t, peak.Load(), int32(lookupConcurrency))
	assert.Greater(t, peak.Load(), int32(1), "writes ran in parallel")
}

// gatedKV holds result reads until released; marker reads pass through.
type gatedKV struct {
	jetstream.KeyValue
	inFlight atomic.Int32
	release  chan struct{}
}

func (kv *gatedKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if strings.HasPrefix(key, relationKeyPrefix) {
		kv.inFlight.Add(1)
		defer kv.inFlight.Add(-1)
		<-kv.release
	}
	return kv.KeyValue.Get(ctx, key)
}

// Each call's fan-out is bounded, and so is the sum over concurrent calls,
// since every replica's cache traffic lands on one single-node bucket.
func TestNATSKV_ConcurrentCallsShareTheStoreOperationBudget(t *testing.T) {
	ctx := testContext(t)
	c, kv := newScopedStore(t, testModelA)
	m, err := c.CurrentMarker(ctx)
	require.NoError(t, err)
	gated := &gatedKV{KeyValue: kv, release: make(chan struct{})}
	c.kv = gated

	const calls = 4
	errs := make(chan error, calls)
	for call := range calls {
		keys := make([]string, lookupConcurrency)
		for i := range keys {
			keys[i] = fmt.Sprintf("project:c%dp%d#writer@user:example-user", call, i)
		}
		go func() {
			_, err := c.Get(ctx, keys, m)
			errs <- err
		}()
	}

	require.Eventually(t, func() bool { return gated.inFlight.Load() == maxKVOps }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(maxKVOps), gated.inFlight.Load(), "no more than the store budget runs at once")
	close(gated.release)
	for range calls {
		require.NoError(t, <-errs)
	}
}
