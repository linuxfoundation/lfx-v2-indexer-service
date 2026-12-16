// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// The planner, model graph and model marker writes in this file port
// lfx-v2-fga-sync's fga_invalidation.go and fga_model_graph.go. Both services
// write the same scoped markers into the same bucket, so a write here must
// produce exactly the keys fga-sync's and this package's lookups read.

const (
	// maxScopedUserMarkers equals lfx-v2-fga-sync's: past it a write's user
	// markers fold into type markers.
	maxScopedUserMarkers = 32

	// invalidationWriteConcurrency bounds parallel marker writes for one batch.
	invalidationWriteConcurrency = 8
	// invalidationFallbackTimeout bounds the global write that runs after a
	// scoped write cannot be trusted.
	invalidationFallbackTimeout = 5 * time.Second
	// modelMarkerReadTimeout bounds the read of inv.model on a scoped write.
	modelMarkerReadTimeout = 2 * time.Second
	// modelMarkerWriteAttempts bounds how often one announcement re-reads
	// inv.model after losing a race to another replica's write.
	modelMarkerWriteAttempts = 5
)

// Reasons a batch is invalidated with inv instead of scoped markers.
const (
	globalReasonNoGraph           = "no_graph"
	globalReasonNoTuples          = "no_tuples"
	globalReasonConditionedTuple  = "conditioned_tuple"
	globalReasonMalformedObject   = "malformed_object"
	globalReasonUnknownRelation   = "unknown_relation"
	globalReasonScopedWriteFailed = "scoped_write_failed"
	globalReasonModelMismatch     = "model_mismatch"
	globalReasonModelCheckFailed  = "model_check_failed"
)

// errOutdatedModel means a newer authorization model has been announced, so
// this replica must not touch inv.model and must invalidate globally.
var errOutdatedModel = errors.New("a newer authorization model has been announced")

// tupleRef is the part of a written or deleted tuple that decides which
// cached checks it can change.
type tupleRef struct {
	user        string
	relation    string
	object      string
	conditioned bool
}

// userMarker names one per-(object type, user) marker.
type userMarker struct {
	typ  string
	user string
}

// invalidationPlan says which markers one batch of tuple changes must write.
// A global plan writes only inv.
type invalidationPlan struct {
	global bool
	reason string
	types  []string
	users  []userMarker
	// modelID is the authorization model the plan was computed under, checked
	// against inv.model before a scoped plan is applied.
	modelID string
}

func globalPlan() invalidationPlan { return invalidationPlan{global: true} }

func globalPlanFor(reason string) invalidationPlan {
	return invalidationPlan{global: true, reason: reason}
}

// markerKeys returns every key the plan writes: type markers, then user
// markers.
func (p invalidationPlan) markerKeys() []string {
	keys := make([]string, 0, len(p.types)+len(p.users))
	for _, typ := range p.types {
		keys = append(keys, TypeMarkerKey(typ))
	}
	for _, u := range p.users {
		keys = append(keys, UserMarkerKey(u.typ, u.user))
	}
	return keys
}

// planInvalidation decides which markers a batch of tuple changes must bump.
//
// For each tuple the model graph gives the object types whose check results
// can change. If the tuple's subject is one concrete user, only that user's
// checks can change, so the plan is a (type, user) marker per affected type.
// Any other subject (a wildcard, a userset such as team#member, or an object
// such as a parent project) can change results for an unknown set of users,
// so the plan is a type marker per affected type. A tuple on a tupleset
// relation (the "parent" in "viewer from parent") is treated the same way
// even when its subject is a user, because that user is the object being
// traversed rather than the one gaining access.
//
// Anything the graph cannot vouch for yields the global plan: no graph, a
// malformed object, a relation the model does not define, or a conditioned
// tuple whose effect depends on request context the cache key does not carry.
func (g *modelGraph) planInvalidation(tuples []tupleRef) invalidationPlan {
	if g == nil {
		return globalPlanFor(globalReasonNoGraph)
	}
	if len(tuples) == 0 {
		return globalPlanFor(globalReasonNoTuples)
	}

	types := make(map[string]struct{})
	users := make(map[userMarker]struct{})

	for _, tuple := range tuples {
		if tuple.conditioned {
			return globalPlanFor(globalReasonConditionedTuple)
		}
		typ, ok := objectType(tuple.object)
		if !ok {
			return globalPlanFor(globalReasonMalformedObject)
		}
		affected, ok := g.affectedTypes(typ, tuple.relation)
		if !ok {
			return globalPlanFor(globalReasonUnknownRelation)
		}
		// A concrete user is only scoped when the tuple grants that user
		// access. On a tupleset relation the subject is the object being
		// traversed, so other users' checks through it change too.
		perUser := isConcreteUser(tuple.user) && !g.isTupleset(typ, tuple.relation)
		for _, affectedType := range affected {
			if perUser {
				users[userMarker{typ: affectedType, user: tuple.user}] = struct{}{}
			} else {
				types[affectedType] = struct{}{}
			}
		}
	}

	// Fold user markers into type markers when a bulk write would otherwise
	// issue too many Puts.
	if len(users) > maxScopedUserMarkers {
		for marker := range users {
			types[marker.typ] = struct{}{}
		}
		users = nil
	}

	plan := invalidationPlan{}
	for typ := range types {
		plan.types = append(plan.types, typ)
	}
	sort.Strings(plan.types)
	for marker := range users {
		// A type marker already covers every user of that type.
		if _, covered := types[marker.typ]; covered {
			continue
		}
		plan.users = append(plan.users, marker)
	}
	sort.Slice(plan.users, func(i, j int) bool {
		if plan.users[i].typ != plan.users[j].typ {
			return plan.users[i].typ < plan.users[j].typ
		}
		return plan.users[i].user < plan.users[j].user
	})
	return plan
}

// InvalidateTuples invalidates what a write of tuples can change: only the
// scoped markers the model graph plans for them, or inv, exactly as Invalidate
// does, when there is no graph or the plan is global. A scoped invalidation
// leaves inv alone, so the marker it returns is before carrying the revisions
// of its own marker writes: a seed under it ignores only those.
func (s *natsKVStore) InvalidateTuples(
	ctx context.Context, before contracts.InvalidationMarker, tuples []contracts.FGATuple,
) (contracts.InvalidationMarker, bool, error) {
	graph := s.graph.Load()
	if graph == nil {
		return s.Invalidate(ctx, before)
	}
	if len(tuples) == 0 {
		s.logFallback(ctx, globalReasonNoTuples, nil)
		return s.Invalidate(ctx, before)
	}
	refs := make([]tupleRef, len(tuples))
	for i, t := range tuples {
		refs[i] = tupleRef{user: t.User, relation: t.Relation, object: t.Object, conditioned: t.Conditioned}
	}
	return s.invalidateTuples(ctx, graph, refs, before)
}

// setModelGraph makes InvalidateTuples plan scoped invalidations with graph.
func (s *natsKVStore) setModelGraph(graph *modelGraph) {
	s.graph.Store(graph)
}

// invalidateTuples plans the invalidation for one batch of tuple changes
// under the store's model and applies it.
func (s *natsKVStore) invalidateTuples(
	ctx context.Context, graph *modelGraph, tuples []tupleRef, before contracts.InvalidationMarker,
) (contracts.InvalidationMarker, bool, error) {
	plan := graph.planInvalidation(tuples)
	if !plan.global {
		plan.modelID = s.modelID
	}
	return s.applyInvalidation(ctx, plan, before)
}

// applyInvalidation bumps the markers in plan. A global plan is Invalidate.
// If any scoped marker fails to write, it falls back to Invalidate: a
// partially applied scoped invalidation must never leave stale entries alive.
func (s *natsKVStore) applyInvalidation(
	ctx context.Context, plan invalidationPlan, before contracts.InvalidationMarker,
) (contracts.InvalidationMarker, bool, error) {
	if plan.global || (len(plan.types) == 0 && len(plan.users) == 0) {
		reason := plan.reason
		if reason == "" {
			reason = globalReasonNoTuples
		}
		s.logFallback(ctx, reason, nil)
		return s.Invalidate(ctx, before)
	}
	kv, err := s.bound(ctx)
	if err != nil {
		return contracts.InvalidationMarker{}, false, err
	}
	if reason := checkModelMarker(ctx, kv, plan.modelID); reason != "" {
		s.logFallback(ctx, reason, nil)
		return s.invalidateFallback(ctx, before)
	}

	keys := plan.markerKeys()
	own, others, err := writeScopedMarkers(ctx, kv, keys, before.StartSeq())
	if err != nil {
		s.logFallback(ctx, globalReasonScopedWriteFailed, err)
		return s.invalidateFallback(ctx, before)
	}
	return before.WithStartSeq(before.StartSeq()).WithOwnRevisions(own), !others, nil
}

// scopedFallbackLogMessage is logged, with the reason, each time a scoped
// invalidation writes inv instead. fga-sync records the same reasons on its
// invalidation span; here the log carries them because the counters are not
// exported by default.
const scopedFallbackLogMessage = "scoped FGA cache invalidation fell back to the global marker"

// logFallback records why a scoped invalidation wrote inv. Reasons that come
// from the write's own tuples are expected and logged at debug; a model
// mismatch or a failed marker read or write is logged at warn, because each
// wipes the whole shared cache for a reason operators must see.
func (s *natsKVStore) logFallback(ctx context.Context, reason string, err error) {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	attrs := []any{"reason", reason}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	switch reason {
	case globalReasonModelMismatch, globalReasonModelCheckFailed, globalReasonScopedWriteFailed:
		logger.WarnContext(ctx, scopedFallbackLogMessage, attrs...)
	default:
		logger.DebugContext(ctx, scopedFallbackLogMessage, attrs...)
	}
}

// invalidateFallback runs Invalidate on its own deadline: the scoped work
// before it may have used up the caller's, and then it could not write inv
// even if the bucket has recovered, leaving nothing invalidated.
func (s *natsKVStore) invalidateFallback(
	ctx context.Context, before contracts.InvalidationMarker,
) (contracts.InvalidationMarker, bool, error) {
	fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), invalidationFallbackTimeout)
	defer cancel()
	return s.Invalidate(fallbackCtx, before)
}

// writeScopedMarkers bumps each key and returns the revision it wrote there.
// others reports that another invalidation wrote one of the keys after
// startSeq. Each write is conditional on the revision just read: a plain Put
// would replace a concurrent write to the same key, and the seed that follows
// could then no longer see it.
func writeScopedMarkers(
	ctx context.Context, kv jetstream.KeyValue, keys []string, startSeq uint64,
) (own map[string]uint64, others bool, err error) {
	revisions := make([]uint64, len(keys))
	sawOther := make([]bool, len(keys))
	errs := make([]error, len(keys))
	forEachBounded(len(keys), invalidationWriteConcurrency, func(i int) {
		revisions[i], sawOther[i], errs[i] = writeScopedMarker(ctx, kv, keys[i], startSeq)
	})
	own = make(map[string]uint64, len(keys))
	for i, key := range keys {
		if errs[i] != nil {
			return nil, false, errs[i]
		}
		own[key] = revisions[i]
		others = others || sawOther[i]
	}
	return own, others, nil
}

// writeScopedMarker writes one marker. When the conditional write fails,
// for a conflict or otherwise, it writes unconditionally and reports another
// writer: treating a failure as a conflict only costs the seed.
func writeScopedMarker(ctx context.Context, kv jetstream.KeyValue, key string, startSeq uint64) (uint64, bool, error) {
	var (
		revision uint64
		other    bool
	)
	entry, err := kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		revision, err = kv.Create(ctx, key, []byte("1"))
	case err != nil:
	default:
		other = entry.Revision() > startSeq
		revision, err = kv.Update(ctx, key, []byte("1"), entry.Revision())
	}
	if err != nil {
		other = true
		revision, err = kv.Put(ctx, key, []byte("1"))
	}
	return revision, other, err
}

// invalidateGlobally writes inv as lfx-v2-fga-sync does: unconditionally,
// without the revision bookkeeping of Invalidate.
func invalidateGlobally(ctx context.Context, kv jetstream.KeyValue) error {
	_, err := kv.Put(ctx, InvalidationKey, []byte("1"))
	return err
}

// checkModelMarker returns the global reason a scoped plan must not be applied,
// or "" when it may. A scoped plan is only valid if no replica on a different
// authorization model has announced itself: such a replica's graph may have
// dependencies this one lacks. A missing marker is a match, because it expires
// long after any rollout has finished. A read failure is not, since global
// invalidation is always safe.
func checkModelMarker(ctx context.Context, kv jetstream.KeyValue, modelID string) string {
	if modelID == "" {
		return ""
	}
	readCtx, cancel := context.WithTimeout(ctx, modelMarkerReadTimeout)
	defer cancel()
	entry, err := kv.Get(readCtx, ModelMarkerKey)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return ""
	case err != nil:
		return globalReasonModelCheckFailed
	case string(entry.Value()) != modelID:
		return globalReasonModelMismatch
	}
	return ""
}

// announceModel records modelID as the authorization model in use. It reports
// whether it flushed the cache.
//
//   - No marker, or one for an older model: bump inv, then write the marker.
//     The marker goes last so that it only ever means "the flush after the
//     previous model completed": a replica that finds its own model's marker
//     can skip the flush. If the flush fails nothing is announced and the
//     caller retries the whole announcement.
//   - The same model: only refresh the marker's TTL. A pod restart must not
//     flush the whole cache.
//   - A newer model: return errOutdatedModel without changing anything, so an
//     outdated replica cannot take the marker back.
//
// Every marker write is conditional on the revision just read (Create when
// there was none), so a newer announcement that lands between the read and
// the write is never overwritten: the write conflicts and the marker is read
// again.
func (s *natsKVStore) announceModel(ctx context.Context, modelID string) (flushed bool, err error) {
	kv, err := s.bound(ctx)
	if err != nil {
		return false, err
	}
	for range modelMarkerWriteAttempts {
		entry, getErr := kv.Get(ctx, ModelMarkerKey)
		var writeMarker func() error
		switch {
		case errors.Is(getErr, jetstream.ErrKeyNotFound):
			writeMarker = func() error {
				_, e := kv.Create(ctx, ModelMarkerKey, []byte(modelID))
				return e
			}
		case getErr != nil:
			return flushed, fmt.Errorf("error reading model marker: %w", getErr)
		case string(entry.Value()) > modelID:
			return false, errOutdatedModel
		case string(entry.Value()) == modelID:
			_, putErr := kv.Update(ctx, ModelMarkerKey, []byte(modelID), entry.Revision())
			if isRevisionConflict(putErr) {
				continue
			}
			// A failed refresh is not fatal: the marker still names this model.
			return flushed, nil
		default:
			writeMarker = func() error {
				_, e := kv.Update(ctx, ModelMarkerKey, []byte(modelID), entry.Revision())
				return e
			}
		}
		if flushErr := invalidateGlobally(ctx, kv); flushErr != nil {
			return flushed, fmt.Errorf("error flushing the cache for the model announcement: %w", flushErr)
		}
		flushed = true
		putErr := writeMarker()
		if isRevisionConflict(putErr) {
			continue // another replica announced first; read it again
		}
		if putErr != nil {
			return true, fmt.Errorf("error writing model marker: %w", putErr)
		}
		return true, nil
	}
	return flushed, errors.New("model marker kept changing while announcing the model")
}

// renewModelMarker renews inv.model's TTL while it still names modelID, as
// lfx-v2-fga-sync's keepModelMarkerAlive does. A missing marker is left alone,
// and a conflicting write (another replica announced or renewed first) is not
// an error. A marker that cannot be read is reported, so a renewal that keeps
// failing shows up in the logs before the marker expires.
func (s *natsKVStore) renewModelMarker(ctx context.Context) error {
	kv, err := s.bound(ctx)
	if err != nil {
		return err
	}
	entry, err := kv.Get(ctx, ModelMarkerKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error reading model marker: %w", err)
	}
	if string(entry.Value()) != s.modelID {
		return nil
	}
	if _, err = kv.Update(ctx, ModelMarkerKey, []byte(s.modelID), entry.Revision()); err != nil &&
		!isRevisionConflict(err) {
		return err
	}
	return nil
}

// isRevisionConflict reports whether a conditional write lost to another
// writer. Create reports that as ErrKeyExists. Update reports
// ErrKeyRevisionMismatch, and matches ErrKeyExists only on a bucket with one
// replica, so checking ErrKeyExists alone misses conflicts on replicated
// buckets.
func isRevisionConflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch)
}
