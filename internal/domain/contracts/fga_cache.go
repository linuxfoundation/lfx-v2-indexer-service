// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package contracts

import (
	"context"
	"errors"
	"time"
)

// ErrCacheBypassed means the FGA cache was not consulted. The caller must
// answer from OpenFGA instead.
var ErrCacheBypassed = errors.New("fga cache bypassed")

// InvalidationMarker is the cut-off read from the cache's invalidation key.
// Callers treat it as opaque: it is a time on NATS KV and a generation and
// counter on Valkey.
type InvalidationMarker struct {
	at         time.Time
	revision   uint64
	startSeq   uint64
	generation string
	counter    int64
	// ownRevisions are the store revisions of the scoped markers written by
	// the invalidation that returned the marker.
	ownRevisions map[string]uint64
}

// NewTimeMarker returns a marker for backends that compare store write times.
func NewTimeMarker(at time.Time) InvalidationMarker {
	return InvalidationMarker{at: at}
}

// WithRevision returns m carrying the store revision of the invalidation key,
// zero when the key is absent, for backends whose Invalidate compares it.
func (m InvalidationMarker) WithRevision(revision uint64) InvalidationMarker {
	m.revision = revision
	return m
}

// Revision returns the store revision set by WithRevision.
func (m InvalidationMarker) Revision() uint64 {
	return m.revision
}

// WithStartSeq returns m carrying the store's last sequence when it was read,
// for backends whose Seed checks which markers were written after it.
func (m InvalidationMarker) WithStartSeq(seq uint64) InvalidationMarker {
	m.startSeq = seq
	return m
}

// StartSeq returns the store sequence set by WithStartSeq.
func (m InvalidationMarker) StartSeq() uint64 {
	return m.startSeq
}

// WithOwnRevisions returns m carrying the store revision of each scoped
// marker key its invalidation wrote, so Seed can tell those writes from any
// other. The map is copied.
func (m InvalidationMarker) WithOwnRevisions(revisions map[string]uint64) InvalidationMarker {
	m.ownRevisions = make(map[string]uint64, len(revisions))
	for key, revision := range revisions {
		m.ownRevisions[key] = revision
	}
	return m
}

// OwnRevision returns the revision set by WithOwnRevisions for key, and
// whether there is one.
func (m InvalidationMarker) OwnRevision(key string) (uint64, bool) {
	revision, ok := m.ownRevisions[key]
	return revision, ok
}

// Scoped reports whether the invalidation that returned m wrote scoped
// markers rather than the global one.
func (m InvalidationMarker) Scoped() bool {
	return len(m.ownRevisions) > 0
}

// NewCounterMarker returns a marker for backends that compare an
// invalidation counter within a generation of the store's contents.
func NewCounterMarker(generation string, counter int64) InvalidationMarker {
	return InvalidationMarker{generation: generation, counter: counter}
}

// Time returns the cut-off time of a time-based marker.
func (m InvalidationMarker) Time() time.Time {
	return m.at
}

// Generation returns the generation of a counter-based marker.
func (m InvalidationMarker) Generation() string {
	return m.generation
}

// Counter returns the counter value of a counter-based marker.
func (m InvalidationMarker) Counter() int64 {
	return m.counter
}

// FGACache caches OpenFGA check results keyed by relation key
// ("<object>#<relation>@<user>"). Get never returns an entry written before
// the marker it is given, and Set does not keep results whose check
// overlapped a later invalidation.
//
// Every method returns ErrCacheBypassed when the cache is off, down, or
// slower than its per-call timeout; the caller then asks OpenFGA.
type FGACache interface {
	// CurrentMarker reads the invalidation marker. Call it before an OpenFGA
	// check and pass the result to Get and Set for that check. If it returns
	// an error, skip Get and Set for that check.
	CurrentMarker(ctx context.Context) (InvalidationMarker, error)

	// Get returns the cached result for each relation key that is present
	// and fresh under m. Absent or stale keys are omitted. A backend shared
	// with lfx-v2-fga-sync also treats a key as stale when it was written
	// before one of fga-sync's narrower markers for the key, or when such a
	// marker cannot be read.
	Get(ctx context.Context, relationKeys []string, m InvalidationMarker) (map[string]bool, error)

	// Set writes check results under the marker read before the check. If an
	// invalidation landed since m, including one of fga-sync's narrower
	// markers for the keys on a shared backend, the results are not kept; on NATS KV a
	// concurrent Get can still see them until they are hidden when the
	// invalidation lands while they are being written. If they cannot be
	// hidden the cache stays down until they are. Callers must not pass
	// results that carried an error.
	Set(ctx context.Context, results map[string]bool, m InvalidationMarker) error

	// Invalidate records an invalidation and returns the marker of that
	// write, for Seed. before is the marker read just before the OpenFGA
	// write; onlyMine reports that no other invalidation landed between
	// before and this one. It is attempted even while the cache is marked
	// down; an error means the invalidation may not have been recorded.
	Invalidate(ctx context.Context, before InvalidationMarker) (m InvalidationMarker, onlyMine bool, err error)

	// Seed writes true for relation keys just written to OpenFGA, under the
	// marker returned by the Invalidate that followed that write. Seed only
	// when that Invalidate reported onlyMine: another invalidation in between
	// may belong to a later change to the same tuples, such as a removal,
	// which the seed would undo. A backend shared with lfx-v2-fga-sync also
	// skips the seed when one of fga-sync's narrower markers for the keys
	// moved during the write.
	Seed(ctx context.Context, relationKeys []string, m InvalidationMarker) error

	// HealthCheck reports whether the store is reachable. It is never part
	// of readiness.
	HealthCheck(ctx context.Context) error
}

// ScopedFGACache is an FGACache that can invalidate only the cached checks a
// set of tuple changes can affect. Its results follow Invalidate's contract,
// and a marker it returns may be passed to Seed. It invalidates globally, as
// Invalidate does, whenever it cannot scope the change.
type ScopedFGACache interface {
	FGACache
	InvalidateTuples(ctx context.Context, before InvalidationMarker, tuples []FGATuple) (m InvalidationMarker, onlyMine bool, err error)
}
