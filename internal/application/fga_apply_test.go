// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// recordingCache records which invalidation the applier asked for, and the
// marker each seed was made under.
type recordingCache struct {
	contracts.FGACache
	invalidated    int
	byTuples       [][]contracts.FGATuple
	seededUnder    []contracts.InvalidationMarker
	scopedMarker   contracts.InvalidationMarker
	scopedOnlyMine bool
}

func (c *recordingCache) CurrentMarker(context.Context) (contracts.InvalidationMarker, error) {
	return contracts.NewTimeMarker(time.Unix(1, 0)).WithStartSeq(5), nil
}

func (c *recordingCache) Invalidate(context.Context, contracts.InvalidationMarker) (contracts.InvalidationMarker, bool, error) {
	c.invalidated++
	return contracts.NewTimeMarker(time.Unix(2, 0)), true, nil
}

func (c *recordingCache) Seed(_ context.Context, _ []string, m contracts.InvalidationMarker) error {
	c.seededUnder = append(c.seededUnder, m)
	return nil
}

// scopedRecordingCache also implements the optional scoped invalidation.
type scopedRecordingCache struct{ *recordingCache }

func (c scopedRecordingCache) InvalidateTuples(
	_ context.Context, _ contracts.InvalidationMarker, tuples []contracts.FGATuple,
) (contracts.InvalidationMarker, bool, error) {
	c.byTuples = append(c.byTuples, tuples)
	return c.scopedMarker, c.scopedOnlyMine, nil
}

func TestFGAApplier_ScopedInvalidation(t *testing.T) {
	tuples := []contracts.FGATuple{{Object: "fixture_resource:fixture-1", Relation: "viewer", User: "user:fixture-user"}}
	seedKey := "fixture_resource:fixture-1#viewer@user:fixture-user"
	scopedMarker := contracts.NewTimeMarker(time.Unix(1, 0)).WithStartSeq(5).WithOwnRevisions(map[string]uint64{"inv.t.fixture_resource": 6})
	result := contracts.FGAWriteResult{Changed: true, SeedKeys: []string{seedKey}, Tuples: tuples}

	tests := []struct {
		name         string
		scoped       bool
		scopedCache  bool
		onlyMine     bool
		wantScoped   bool
		wantSeededBy *contracts.InvalidationMarker
	}{
		{name: "off by default, a scoped cache is invalidated globally", scopedCache: true, onlyMine: true},
		{name: "on, a scoped cache is invalidated by tuples and seeded under its marker", scoped: true, scopedCache: true, onlyMine: true, wantScoped: true, wantSeededBy: &scopedMarker},
		{name: "on, a scoped invalidation another writer overlapped is not seeded", scoped: true, scopedCache: true, wantScoped: true},
		{name: "on, a cache without scoped invalidation is invalidated globally", scoped: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingCache{scopedMarker: scopedMarker, scopedOnlyMine: tt.onlyMine}
			var cache contracts.FGACache = rec
			if tt.scopedCache {
				cache = scopedRecordingCache{rec}
			}
			a := fgaApplier{fga: &fakeFGAWriter{result: result}, cache: cache, logger: discardLogger(), scoped: tt.scoped}

			out := a.apply(context.Background(), "fixture_resource", json.RawMessage(`{}`))

			require.NoError(t, out.invalidateErr)
			if tt.wantScoped {
				assert.Equal(t, 0, rec.invalidated)
				assert.Equal(t, [][]contracts.FGATuple{tuples}, rec.byTuples)
			} else {
				assert.Equal(t, 1, rec.invalidated)
				assert.Empty(t, rec.byTuples)
			}
			switch {
			case tt.wantSeededBy != nil:
				assert.Equal(t, []contracts.InvalidationMarker{*tt.wantSeededBy}, rec.seededUnder)
			case tt.wantScoped:
				assert.Empty(t, rec.seededUnder)
			default:
				assert.Len(t, rec.seededUnder, 1)
			}
		})
	}
}

// Only the legacy stream can switch to scoped invalidation: the delivery
// handler has no switch, so request/reply writes always invalidate globally.
func TestDeliveryAndLegacyHandlers_ScopedInvalidationIsOffByDefault(t *testing.T) {
	d := NewDeliveryHandler(&fakeIndex{}, &fakeFGAWriter{}, nil, time.Second, discardLogger())
	l := NewLegacyAccessHandler(&fakeFGAWriter{}, nil, discardLogger())
	assert.False(t, d.fga.scoped)
	assert.False(t, l.fga.scoped)

	l.EnableScopedInvalidation()
	assert.True(t, l.fga.scoped)
}
