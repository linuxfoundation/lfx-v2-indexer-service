// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

// fgaApplyOutcome is what one FGA operation did to OpenFGA and to the shared
// FGA cache.
type fgaApplyOutcome struct {
	result contracts.FGAWriteResult
	// writeErr is the error from FGAWriter.Apply.
	writeErr error
	// invalidateErr is set when tuples may have changed but the cache marker
	// could not be advanced, so cached answers from before the write may
	// still be served. The caller must not report success.
	invalidateErr error
}

// fgaApplier writes one FGA operation and invalidates the shared FGA cache.
// The request/reply delivery handler and the legacy access-mutation consumer
// share it, so both invalidate the same way after a tuple change.
type fgaApplier struct {
	fga    contracts.FGAWriter
	cache  contracts.FGACache
	logger *slog.Logger
	// scoped invalidates only the cache markers the written tuples can
	// affect, when the cache supports it.
	scoped bool
}

// apply writes operation and then invalidates the cache. A nil cache means
// there is nothing to invalidate.
func (a fgaApplier) apply(ctx context.Context, objectType string, operation json.RawMessage) fgaApplyOutcome {
	// Read before Apply, so Invalidate can tell whether another writer
	// invalidated while this write was in flight. A failed read only costs
	// the seed.
	var before contracts.InvalidationMarker
	var beforeErr error
	if a.cache != nil {
		before, beforeErr = a.cache.CurrentMarker(ctx)
	}
	result, err := a.fga.Apply(ctx, objectType, operation)
	out := fgaApplyOutcome{result: result, writeErr: err}
	// A successful Apply invalidates even when it changed nothing: it may be
	// the replay of a request whose tuples landed but whose invalidation
	// failed, and that replay must not reply OK over a stale cache. A failed
	// Apply invalidates only if an earlier batch landed. Only a clean write
	// seeds.
	if a.cache == nil || (err != nil && !result.Changed) {
		return out
	}
	seedKeys := result.SeedKeys
	if err != nil || beforeErr != nil {
		seedKeys = nil
	}
	out.invalidateErr = a.invalidate(ctx, objectType, result.Tuples, seedKeys, before)
	return out
}

// invalidate advances the shared cache marker before the caller reports
// success, so no check answered from an entry cached before this write is
// served again. Seeding only adds entries newer than the marker, and only
// when no other writer invalidated since before; a skipped or failed seed
// costs a cache miss, never a wrong answer.
func (a fgaApplier) invalidate(
	ctx context.Context, objectType string, tuples []contracts.FGATuple, seedKeys []string, before contracts.InvalidationMarker,
) error {
	logger := logging.FromContext(ctx, a.logger)
	// Detached so a request that hit its deadline after tuples landed still
	// invalidates.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheInvalidationTimeout)
	defer cancel()
	var (
		marker   contracts.InvalidationMarker
		onlyMine bool
		err      error
	)
	if scoped, ok := a.cache.(contracts.ScopedFGACache); ok && a.scoped {
		marker, onlyMine, err = scoped.InvalidateTuples(ctx, before, tuples)
	} else {
		marker, onlyMine, err = a.cache.Invalidate(ctx, before)
	}
	if err != nil {
		logger.Error("FGA cache invalidation failed after an FGA write", "object_type", objectType, "error", err.Error())
		return err
	}
	if len(seedKeys) == 0 || !onlyMine {
		return nil
	}
	if err := a.cache.Seed(ctx, seedKeys, marker); err != nil {
		logger.Warn("FGA cache seed failed", "object_type", objectType, "keys", len(seedKeys), "error", err.Error())
	}
	return nil
}
