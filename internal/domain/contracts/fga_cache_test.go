// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package contracts

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestInvalidationMarkerOwnRevisions(t *testing.T) {
	revisions := map[string]uint64{"inv.t.project": 7}
	base := NewTimeMarker(time.Unix(1, 0)).WithStartSeq(5)

	m := base.WithOwnRevisions(revisions)
	revisions["inv.t.project"] = 8
	revisions["inv.t.team"] = 9

	got, ok := m.OwnRevision("inv.t.project")
	assert.True(t, ok)
	assert.Equal(t, uint64(7), got, "a later change to the caller's map must not reach the marker")
	_, ok = m.OwnRevision("inv.t.team")
	assert.False(t, ok)
	_, ok = base.OwnRevision("inv.t.project")
	assert.False(t, ok, "the marker it was made from is unchanged")
	assert.Equal(t, base.Time(), m.Time())
	assert.Equal(t, base.StartSeq(), m.StartSeq())
}

func TestInvalidationMarkerScoped(t *testing.T) {
	assert.False(t, NewTimeMarker(time.Unix(1, 0)).Scoped())
	assert.False(t, NewTimeMarker(time.Unix(1, 0)).WithOwnRevisions(nil).Scoped())
	assert.True(t, NewTimeMarker(time.Unix(1, 0)).WithOwnRevisions(map[string]uint64{"inv.t.project": 7}).Scoped())
}
