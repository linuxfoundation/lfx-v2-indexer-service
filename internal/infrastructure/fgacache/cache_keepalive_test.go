// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shortKeepAlive(t *testing.T) {
	t.Helper()
	every := modelMarkerKeepAliveInterval
	modelMarkerKeepAliveInterval = 5 * time.Millisecond
	t.Cleanup(func() { modelMarkerKeepAliveInterval = every })
}

func modelMarkerWrites(w *scopedWriteKV) int {
	n := 0
	for _, k := range w.writeOrder() {
		if k == ModelMarkerKey {
			n++
		}
	}
	return n
}

func TestCache_KeepsModelMarkerAlive(t *testing.T) {
	reader := func(t *testing.T) *fakeModelReader {
		return &fakeModelReader{model: parseModelDSL(t, roundTripModel)}
	}

	t.Run("renews its own marker until closed", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		shortKeepAlive(t)
		c, _, w := newScopedTestCache(t)

		require.True(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
		assert.Eventually(t, func() bool { return modelMarkerWrites(w) >= 3 },
			2*time.Second, 5*time.Millisecond, "the announcement and at least two renewals")
		assert.Equal(t, testModelA, modelMarkerValue(t, w))

		c.Close()
		after := modelMarkerWrites(w)
		assert.Never(t, func() bool { return modelMarkerWrites(w) > after },
			50*time.Millisecond, 5*time.Millisecond, "no renewal after Close")
	})

	t.Run("leaves a newer model's marker alone", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		shortKeepAlive(t)
		c, _, w := newScopedTestCache(t)
		setModelMarker(t, w, testModelB)

		assert.False(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
		assert.Never(t, func() bool { return modelMarkerWrites(w) > 0 },
			50*time.Millisecond, 5*time.Millisecond)
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
	})

	t.Run("does not recreate a marker that expired", func(t *testing.T) {
		shortAnnounceDelays(t, time.Hour)
		shortKeepAlive(t)
		c, _, w := newScopedTestCache(t)

		require.True(t, c.EnableScopedInvalidation(testContext(t), reader(t)))
		require.NoError(t, w.Delete(testContext(t), ModelMarkerKey))
		w.resetWrites()
		assert.Never(t, func() bool { return modelMarkerWrites(w) > 0 },
			50*time.Millisecond, 5*time.Millisecond)
	})
}
