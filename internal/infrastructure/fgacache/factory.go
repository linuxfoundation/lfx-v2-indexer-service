// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"log/slog"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
)

// Cache is the FGA cache selected by configuration.
type Cache struct {
	contracts.FGACache
	contracts.IdentityCache
	// Backend is the backend in use, which is "none" when the configured one
	// could not be used.
	Backend string

	close func()

	// scoped is the NATS KV store, the only backend that can scope an
	// invalidation; nil for the others.
	scoped *natsKVStore
	logger *slog.Logger
	// background is canceled by Close and bounds the follow-up flush.
	background context.Context
	stop       context.CancelFunc
	// workers tracks the follow-up flush and the model-marker keep-alive, so
	// Close returns only after neither can write again.
	workers sync.WaitGroup
	metrics *cacheMetrics
}

// Close stops the cache's background work.
func (c *Cache) Close() {
	if c.stop != nil {
		c.stop()
	}
	c.workers.Wait()
	c.close()
}

// New builds the cache selected by cfg. It never fails: an invalid setting
// turns the cache off with a WARN, because a cache problem must not stop the
// indexer.
func New(cfg config.CacheConfig, nc *natsgo.Conn, logger *slog.Logger) *Cache {
	cfg, reason := cfg.Normalize()
	if reason != "" {
		logger.Warn("FGA cache turned off by an invalid setting", "reason", reason)
	}
	if cfg.Backend != config.CacheBackendNone && !wellFormedModelID(cfg.AuthModelID) {
		logger.Warn("FGA cache entries unused: OPENFGA_AUTH_MODEL_ID is not a well-formed model ID; invalidation markers are still written",
			"model_id_set", cfg.AuthModelID != "")
	}

	switch cfg.Backend {
	case config.CacheBackendNATSKV:
		js, err := jetstream.New(nc)
		if err != nil {
			logger.Warn("FGA cache turned off: JetStream unavailable", "error", err.Error())
			return off()
		}
		return newNATSKVCache(newNATSKVStore(js, cfg.Bucket, cfg.AuthModelID), cfg.Timeout, cfg.RetryInterval, logger)
	case config.CacheBackendValkey:
		store := newValkeyStore(cfg)
		c := newFailSafe(store, cfg.Timeout, cfg.RetryInterval, logger)
		return &Cache{FGACache: c, IdentityCache: c, Backend: cfg.Backend, metrics: defaultMetrics(), close: func() {
			c.Close()
			store.close()
		}}
	case config.CacheBackendNone:
		return off()
	default:
		logger.Warn("FGA cache turned off: unknown backend", "backend", cfg.Backend)
		return off()
	}
}

func newNATSKVCache(store *natsKVStore, timeout, retry time.Duration, logger *slog.Logger) *Cache {
	store.logger = logger
	c := newFailSafe(store, timeout, retry, logger)
	background, stop := context.WithCancel(context.Background())
	return &Cache{
		FGACache: c, IdentityCache: c, Backend: config.CacheBackendNATSKV, close: c.Close,
		scoped: store, logger: logger, background: background, stop: stop, metrics: defaultMetrics(),
	}
}

func off() *Cache {
	return &Cache{
		FGACache: noneCache{}, IdentityCache: noneCache{}, Backend: config.CacheBackendNone, close: func() {},
		metrics: defaultMetrics(),
	}
}
