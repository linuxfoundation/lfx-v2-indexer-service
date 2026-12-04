// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
)

// testModelID is a well-formed authorization model ID.
const testModelID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

const (
	freshKey   = "fixture_resource:obj1#viewer@user:fixture-a"
	missKey    = "fixture_resource:obj2#viewer@user:fixture-b"
	staleKey   = "fixture_resource:obj3#viewer@user:fixture-c"
	revokedKey = "fixture_meeting:m1#viewer@user:fixture-a"
)

func putCached(t *testing.T, kv jetstream.KeyValue, relationKey string, allowed bool) {
	t.Helper()
	value := "false"
	if allowed {
		value = "true"
	}
	_, err := kv.Put(context.Background(), fgacache.CacheKey(testModelID, relationKey), []byte(value))
	require.NoError(t, err)
}

func putInv(t *testing.T, kv jetstream.KeyValue, key string) {
	t.Helper()
	_, err := kv.Put(context.Background(), key, []byte("1"))
	require.NoError(t, err)
}

func checkOnce(t *testing.T, h *AccessCheckHandler, lines ...string) string {
	t.Helper()
	rec := &replyRecorder{}
	require.NoError(t, h.HandleWithReply(context.Background(), []byte(strings.Join(lines, "\n")), "s", rec.fn()))
	require.Len(t, rec.replies, 1)
	return string(rec.replies[0])
}

func sentKeys(calls [][]contracts.CheckRequest) []string {
	var keys []string
	for _, call := range calls {
		for _, r := range call {
			keys = append(keys, r.Key)
		}
	}
	return keys
}

// A result cached as allowed before the last invalidation is not trusted:
// OpenFGA answers again, and its revocation wins.
func TestAccessCheckCache_RevokedAccessOverridesStaleCache(t *testing.T) {
	cache, kv, _ := natsKVCache(t)
	putCached(t, kv, revokedKey, true)
	putInv(t, kv, "inv")
	checker := &fakeChecker{allowed: map[string]bool{revokedKey: false}}

	got := checkOnce(t, NewAccessCheckHandler(checker, cache, discardLogger()), revokedKey)

	assert.Equal(t, revokedKey+"\tfalse", got)
	assert.Equal(t, []string{revokedKey}, sentKeys(checker.calls))
}

func TestAccessCheckCache_MixedCacheOutcomes(t *testing.T) {
	cache, kv, _ := natsKVCache(t)
	putCached(t, kv, staleKey, true)
	putInv(t, kv, "inv")
	putCached(t, kv, freshKey, true)
	checker := &fakeChecker{allowed: map[string]bool{missKey: false, staleKey: true}}

	got := checkOnce(t, NewAccessCheckHandler(checker, cache, discardLogger()), freshKey, missKey, staleKey)

	assert.Equal(t, freshKey+"\ttrue\n"+missKey+"\tfalse\n"+staleKey+"\ttrue", got)
	assert.Equal(t, []string{missKey, staleKey}, sentKeys(checker.calls), "the fresh hit never reaches OpenFGA")
}

// fga-sync in scoped mode records a revocation only in its user marker.
func TestAccessCheckCache_FGASyncUserMarkerOverridesCachedAllow(t *testing.T) {
	cache, kv, _ := natsKVCache(t)
	putCached(t, kv, revokedKey, true)
	putInv(t, kv, fgacache.UserMarkerKey("fixture_meeting", "user:fixture-a"))
	checker := &fakeChecker{allowed: map[string]bool{revokedKey: false}}

	got := checkOnce(t, NewAccessCheckHandler(checker, cache, discardLogger()), revokedKey)

	assert.Equal(t, revokedKey+"\tfalse", got)
}

// A tuple change delivered to the indexer itself invalidates the cache, so a
// later check does not answer from the entry cached before it.
func TestAccessCheckCache_RevocationFromTheIndexerWritePath(t *testing.T) {
	cache, kv, _ := natsKVCache(t)
	putCached(t, kv, revokedKey, true)
	checker := &fakeChecker{allowed: map[string]bool{revokedKey: false}}
	h := NewAccessCheckHandler(checker, cache, discardLogger())
	require.Equal(t, revokedKey+"\ttrue", checkOnce(t, h, revokedKey), "served from the cache before the change")

	delivery := newTestDeliveryHandler(&fakeIndex{}, &fakeFGAWriter{result: contracts.FGAWriteResult{Changed: true}}, cache)
	require.Equal(t, "OK", deliver(t, delivery, deliverySubject, indexRequest(t, fgaOnly)))

	assert.Equal(t, revokedKey+"\tfalse", checkOnce(t, h, revokedKey))
}

func TestAccessCheckCache_CachesOpenFGAAnswersAfterTheReply(t *testing.T) {
	cache, _, _ := natsKVCache(t)
	checker := &fakeChecker{
		allowed: map[string]bool{freshKey: true, missKey: false},
		itemErr: map[string]bool{staleKey: true},
	}
	h := NewAccessCheckHandler(checker, cache, discardLogger())
	payload := []byte(strings.Join([]string{freshKey, missKey, staleKey}, "\n"))

	var cachedAtReply map[string]bool
	require.NoError(t, h.HandleWithReply(context.Background(), payload, "s", func([]byte) error {
		m, err := cache.CurrentMarker(context.Background())
		require.NoError(t, err)
		cachedAtReply, err = cache.Get(context.Background(), []string{freshKey, missKey}, m)
		require.NoError(t, err)
		return nil
	}))
	assert.Empty(t, cachedAtReply, "the reply goes out before the write-back")

	checker.calls = nil
	got := checkOnce(t, h, freshKey, missKey, staleKey)
	assert.Equal(t, freshKey+"\ttrue\n"+missKey+"\tfalse\n"+staleKey+"\tfalse", got)
	assert.Equal(t, []string{staleKey}, sentKeys(checker.calls), "an item error is never cached")
}

// warnCounter counts WARN records.
type warnCounter struct {
	warns atomic.Int32
}

func (w *warnCounter) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnCounter) WithAttrs([]slog.Attr) slog.Handler       { return w }
func (w *warnCounter) WithGroup(string) slog.Handler            { return w }
func (w *warnCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		w.warns.Add(1)
	}
	return nil
}

// With the cache unreachable every request is answered by OpenFGA within the
// deadline, and the cache warns once per retry interval, not per request.
func TestAccessCheckCache_UnreachableCacheAnswersFromOpenFGA(t *testing.T) {
	const retry = 100 * time.Millisecond
	tests := []struct {
		name    string
		backend string
		cache   func(t *testing.T, logger *slog.Logger) *fgacache.Cache
	}{
		{"valkey with no server", config.CacheBackendValkey, func(_ *testing.T, logger *slog.Logger) *fgacache.Cache {
			return fgacache.New(config.CacheConfig{
				Backend: config.CacheBackendValkey, ValkeyAddr: "127.0.0.1:1", TTL: time.Hour,
				Timeout: 50 * time.Millisecond, RetryInterval: retry,
			}, nil, logger)
		}},
		{"natskv with no bucket", config.CacheBackendNATSKV, func(t *testing.T, logger *slog.Logger) *fgacache.Cache {
			_, _, s := natsKVCache(t)
			nc, err := natsgo.Connect(s.ClientURL())
			require.NoError(t, err)
			t.Cleanup(nc.Close)
			return fgacache.New(config.CacheConfig{
				Backend: config.CacheBackendNATSKV, Bucket: "fixture-missing-bucket",
				Timeout: 50 * time.Millisecond, RetryInterval: retry,
			}, nc, logger)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counter := &warnCounter{}
			cache := tt.cache(t, slog.New(counter))
			t.Cleanup(cache.Close)
			require.Equal(t, tt.backend, cache.Backend, "the cache must be on and unreachable, not turned off")
			checker := &fakeChecker{allowed: map[string]bool{freshKey: true}}
			h := NewAccessCheckHandler(checker, cache, discardLogger())

			start := time.Now()
			requests := 0
			for time.Since(start) < 5*retry {
				began := time.Now()
				assert.Equal(t, freshKey+"\ttrue", checkOnce(t, h, freshKey))
				assert.Less(t, time.Since(began), accessCheckTimeout)
				requests++
				time.Sleep(5 * time.Millisecond)
			}
			elapsed := time.Since(start)

			warns := int(counter.warns.Load())
			assert.Equal(t, requests, len(checker.calls), "every request reached OpenFGA")
			assert.Positive(t, warns)
			assert.LessOrEqual(t, warns, int(elapsed/retry)+2, "one WARN per retry interval")
			assert.Less(t, warns, requests, "not one WARN per request")
		})
	}
}

// slowCache reads the marker but never finishes a lookup in time.
type slowCache struct {
	contracts.FGACache
	mu   sync.Mutex
	sets []map[string]bool
}

func (*slowCache) CurrentMarker(context.Context) (contracts.InvalidationMarker, error) {
	return contracts.NewTimeMarker(time.Now()), nil
}

func (*slowCache) Get(ctx context.Context, _ []string, _ contracts.InvalidationMarker) (map[string]bool, error) {
	<-ctx.Done()
	return nil, contracts.ErrCacheBypassed
}

func (c *slowCache) Set(_ context.Context, results map[string]bool, _ contracts.InvalidationMarker) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets = append(c.sets, results)
	return nil
}

func TestAccessCheckCache_LookupSlowerThanItsBudgetStillAnswers(t *testing.T) {
	cache := &slowCache{}
	checker := &fakeChecker{allowed: map[string]bool{freshKey: true}}
	h := NewAccessCheckHandler(checker, cache, discardLogger())
	h.lookupBudget = 20 * time.Millisecond

	began := time.Now()
	got := checkOnce(t, h, freshKey, missKey)

	assert.Equal(t, freshKey+"\ttrue\n"+missKey+"\tfalse", got)
	assert.Less(t, time.Since(began), time.Second)
	assert.Equal(t, []map[string]bool{{freshKey: true, missKey: false}}, cache.sets,
		"answers are still cached under the marker read before OpenFGA")
}

// The handler must read and write the entry fga-sync builds from the parts.
func TestAccessCheckCache_UsesTheRelationKey(t *testing.T) {
	r := contracts.CheckRequest{Key: freshKey, Object: "fixture_resource:obj1", Relation: "viewer", User: "user:fixture-a"}
	assert.Equal(t, "fixture_resource:obj1#viewer@user:fixture-a", r.RelationKey())
	assert.Equal(t, fgacache.RelationKey(r.Object, r.Relation, r.User), r.RelationKey())
}
