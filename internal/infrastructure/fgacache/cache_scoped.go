// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"errors"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// The announcement below follows lfx-v2-fga-sync's startup: both services
// announce into the same inv.model, so a rollout of either one fences the
// other's outdated replicas.

// modelFollowUpDelay equals lfx-v2-fga-sync's: it outlasts the slowest path by
// which a replica on the previous model can still write after an
// announcement. It is a variable so tests do not wait on it.
var modelFollowUpDelay = 15 * time.Second

// modelAnnounceRetryDelay separates announcement attempts. It is a variable so
// tests do not wait on it.
var modelAnnounceRetryDelay = time.Second

// modelAnnounceAttempts is how many times startup tries to record the model
// announcement.
const modelAnnounceAttempts = 3

// modelMarkerKeepAliveInterval equals lfx-v2-fga-sync's. inv.model is written
// once at announcement and expires with the bucket TTL (3h by default); without
// renewal, a replica left on an older model after that would find no marker and
// take it for "nobody has announced". It is a variable so tests do not wait.
var modelMarkerKeepAliveInterval = time.Hour

// Invalidate invalidates the whole cache and counts it.
func (c *Cache) Invalidate(
	ctx context.Context, before contracts.InvalidationMarker,
) (contracts.InvalidationMarker, bool, error) {
	return c.counted(ctx)(c.FGACache.Invalidate(ctx, before))
}

// InvalidateTuples scopes the invalidation when the backend can, and is
// Invalidate otherwise.
func (c *Cache) InvalidateTuples(
	ctx context.Context, before contracts.InvalidationMarker, tuples []contracts.FGATuple,
) (contracts.InvalidationMarker, bool, error) {
	if scoped, ok := c.FGACache.(contracts.ScopedFGACache); ok {
		return c.counted(ctx)(scoped.InvalidateTuples(ctx, before, tuples))
	}
	return c.Invalidate(ctx, before)
}

// counted counts a successful invalidation once, here rather than in each
// backend, so a scoped request that fell back to the global marker counts as
// global. A failed one is already counted as an error or bypass.
func (c *Cache) counted(ctx context.Context) func(
	contracts.InvalidationMarker, bool, error,
) (contracts.InvalidationMarker, bool, error) {
	return func(m contracts.InvalidationMarker, onlyMine bool, err error) (contracts.InvalidationMarker, bool, error) {
		if err == nil {
			c.metrics.invalidated(ctx, m)
		}
		return m, onlyMine, err
	}
}

// EnableScopedInvalidation loads the authorization model's graph, announces the
// pinned model to the shared bucket and, when both succeed, makes the cache
// scope each invalidation to what a write can change. It reports whether it
// did. Every failure leaves the cache invalidating globally; none is fatal.
// The model is announced even without a graph: replicas on an older model
// must still learn that a newer one exists.
func (c *Cache) EnableScopedInvalidation(ctx context.Context, reader AuthorizationModelReader) bool {
	if c.scoped == nil {
		return false
	}
	graph, graphErr := loadModelGraph(ctx, reader)
	if graphErr != nil {
		c.logger.Error("could not build the authorization model graph; invalidating the FGA cache globally",
			"error", graphErr.Error())
	}
	err := c.announceModel(ctx)
	if c.scoped.modelID != "" && (err == nil || errors.Is(err, errOutdatedModel)) {
		c.workers.Go(func() { c.keepModelMarkerAlive(modelMarkerKeepAliveInterval) })
	}
	if err != nil {
		if errors.Is(err, errOutdatedModel) {
			c.logger.Warn("a newer authorization model has been announced; invalidating the FGA cache globally")
		} else {
			c.logger.Error("could not announce the authorization model; invalidating the FGA cache globally",
				"error", err.Error())
		}
		return false
	}
	if graphErr != nil {
		return false
	}
	c.scoped.setModelGraph(graph)
	c.logger.Info("scoped FGA cache invalidation enabled", "model_id", c.scoped.modelID)
	return true
}

// announceModel records the pinned model in inv.model, retrying a failed
// attempt but not errOutdatedModel. When any attempt flushed the cache it
// schedules one more flush, even if a later attempt or the whole announcement
// failed: an attempt can flush and then fail to write a marker that still
// lands, leaving the next attempt nothing to flush. Each attempt has its own
// deadline so an unreachable bucket cannot hold up startup.
func (c *Cache) announceModel(ctx context.Context) error {
	modelID := c.scoped.modelID
	if modelID == "" {
		return nil
	}
	anyFlushed := false
	defer func() {
		if anyFlushed {
			delay, retryDelay := modelFollowUpDelay, modelAnnounceRetryDelay
			c.workers.Go(func() { c.followUpFlush(delay, retryDelay) })
		}
	}()
	var err error
	for attempt := range modelAnnounceAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(modelAnnounceRetryDelay):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, invalidationFallbackTimeout)
		var flushed bool
		flushed, err = c.scoped.announceModel(attemptCtx, modelID)
		cancel()
		anyFlushed = anyFlushed || flushed
		if err == nil {
			return nil
		}
		if errors.Is(err, errOutdatedModel) {
			return err
		}
		c.logger.Warn("could not announce the authorization model", "attempt", attempt+1, "error", err.Error())
	}
	return err
}

// followUpFlush bumps inv once more after delay, clearing what a replica on
// the previous model wrote before it noticed the announcement. It stops when
// the cache is closed. The delays are arguments, read by the caller, so the
// goroutine never reads a package variable a later test is changing.
func (c *Cache) followUpFlush(delay, retryDelay time.Duration) {
	wait := delay
	var err error
	for attempt := range modelAnnounceAttempts {
		timer := time.NewTimer(wait)
		select {
		case <-c.background.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = retryDelay
		flushCtx, cancel := context.WithTimeout(c.background, invalidationFallbackTimeout)
		err = c.flush(flushCtx)
		cancel()
		if err == nil {
			return
		}
		c.logger.Warn("follow-up FGA cache flush after the model announcement failed", "attempt", attempt+1, "error", err.Error())
	}
	c.logger.Error("follow-up FGA cache flush after the model announcement gave up; entries written by "+
		"old-model replicas during the rollout may stay cached until they expire", "error", err.Error())
}

// keepModelMarkerAlive renews inv.model every interval until the cache is
// closed. It also runs on an outdated replica, as in lfx-v2-fga-sync, where it
// renews nothing until its own model is announced again.
func (c *Cache) keepModelMarkerAlive(every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-c.background.Done():
			return
		case <-ticker.C:
		}
		renewCtx, cancel := context.WithTimeout(c.background, modelMarkerReadTimeout)
		err := c.scoped.renewModelMarker(renewCtx)
		cancel()
		if err != nil {
			c.logger.Warn("could not renew the authorization model marker", "error", err.Error())
		}
	}
}

func (c *Cache) flush(ctx context.Context) error {
	kv, err := c.scoped.bound(ctx)
	if err != nil {
		return err
	}
	return invalidateGlobally(ctx, kv)
}
