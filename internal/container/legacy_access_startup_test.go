// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/mocks"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/presentation/handlers"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// jetStreamTestNATS is auditTestNATS with JetStream, for the lock bucket.
func jetStreamTestNATS(t *testing.T) *natsgo.Conn {
	t.Helper()
	s, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	t.Cleanup(s.Shutdown)
	nc, err := natsgo.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}

func TestLegacyAccessMutationStartup(t *testing.T) {
	const lockBucket = "indexer-fga-locks-test"
	tests := []struct {
		name        string
		enabled     bool
		noAPIURL    bool
		backend     string
		cacheBucket string
		lockTTL     time.Duration // 0: no lock bucket
		noStoreID   bool
		noModelID   bool
		noSharedKV  bool   // skip creating the fga-sync-cache bucket
		retired     bool   // FGA_SYNC_RETIRED
		modelID     string // overrides testModelID
		consumeErr  bool
		advisoryErr bool
		wantError   string
		// wantSetupError is the SetupNATSSubscriptions error.
		wantSetupError string
	}{
		{name: "off with cache none", backend: config.CacheBackendNone},
		{name: "on without OPENFGA_API_URL", enabled: true, noAPIURL: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires the FGA writer"},
		{name: "on without OPENFGA_STORE_ID", enabled: true, noStoreID: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires OPENFGA_STORE_ID"},
		{name: "on with a model ID the SDK refuses", enabled: true, modelID: "not-a-ulid", backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires the FGA writer: fga writer is not configured"},
		{name: "on without OPENFGA_AUTH_MODEL_ID", enabled: true, noModelID: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires OPENFGA_AUTH_MODEL_ID"},
		{name: "on without the fga-sync-cache bucket", enabled: true, noSharedKV: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires the KV bucket fga-sync-cache"},
		{name: "on with cache none", enabled: true, backend: config.CacheBackendNone, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BACKEND natskv"},
		{name: "on with the valkey cache", enabled: true, backend: config.CacheBackendValkey, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BACKEND natskv"},
		{name: "on with the valkey cache and fga-sync retired", enabled: true, retired: true, backend: config.CacheBackendValkey,
			noSharedKV: true, lockTTL: time.Minute},
		{name: "on with the valkey cache, fga-sync retired, without the lock bucket", enabled: true, retired: true,
			backend: config.CacheBackendValkey, noSharedKV: true, wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires the FGA lock bucket"},
		{name: "on with cache none and fga-sync retired", enabled: true, retired: true, backend: config.CacheBackendNone, lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BACKEND natskv"},
		{name: "on with another cache bucket", enabled: true, backend: config.CacheBackendNATSKV, cacheBucket: "indexer-cache", lockTTL: time.Minute,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BUCKET fga-sync-cache"},
		{name: "on without the lock bucket", enabled: true, backend: config.CacheBackendNATSKV,
			wantError: "LEGACY_ACCESS_MUTATION_ENABLED requires the FGA lock bucket"},
		{name: "on with a lock bucket TTL below 60s", enabled: true, backend: config.CacheBackendNATSKV, lockTTL: 59 * time.Second,
			wantError: "twice the lease hold"},
		{name: "on", enabled: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute},
		{name: "on with the consumer failing to start", enabled: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			consumeErr: true, wantSetupError: "failed to start legacy access mutation consumer"},
		{name: "on with the advisory subscription failing to start", enabled: true, backend: config.CacheBackendNATSKV, lockTTL: time.Minute,
			advisoryErr: true, wantSetupError: "failed to start max-delivery advisory subscription"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.noAPIURL {
				t.Setenv("OPENFGA_API_URL", "http://127.0.0.1:1")
				if !tt.noStoreID {
					t.Setenv("OPENFGA_STORE_ID", "fixture-store")
				}
				if !tt.noModelID {
					modelID := testModelID
					if tt.modelID != "" {
						modelID = tt.modelID
					}
					t.Setenv("OPENFGA_AUTH_MODEL_ID", modelID)
				}
			}
			t.Setenv("OPENFGA_LOCK_BUCKET", lockBucket)
			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			nc := jetStreamTestNATS(t)
			js, err := jetstream.New(nc)
			require.NoError(t, err)
			if !tt.noSharedKV {
				_, err = js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: constants.SharedFGACacheBucket, History: 1})
				require.NoError(t, err)
			}
			if tt.lockTTL > 0 {
				_, err = js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: lockBucket, History: 1, TTL: tt.lockTTL})
				require.NoError(t, err)
			}
			cacheBucket := tt.cacheBucket
			if cacheBucket == "" {
				cacheBucket = constants.SharedFGACacheBucket
			}
			cacheConfig := config.CacheConfig{
				Backend: tt.backend, Bucket: cacheBucket, TTL: time.Hour,
				Timeout: 50 * time.Millisecond, RetryInterval: time.Second,
			}
			if tt.backend == config.CacheBackendValkey {
				cacheConfig.ValkeyAddr = "127.0.0.1:1"
			}
			messaging := mocks.NewMockMessagingRepository()
			if tt.consumeErr {
				messaging.LegacyAccessError = errors.New("nats: stream not found")
			}
			if tt.advisoryErr {
				messaging.LegacyAdvisoryError = errors.New("nats: connection closed")
			}
			c := &Container{
				Logger: logger,
				Config: &config.AppConfig{
					NATS:                 config.NATSConfig{IndexerIndexSubject: constants.AllIndexerIndexSubjects},
					Cache:                cacheConfig,
					LegacyAccessMutation: config.LegacyAccessMutationConfig{Enabled: tt.enabled},
					FGASyncRetired:       tt.retired,
				},
				MessagingRepository: messaging,
				NATSConnection:      nc,
				FGACache:            fgacache.New(cacheConfig, nc, logger),
			}
			t.Cleanup(c.FGACache.Close)
			t.Cleanup(func() {
				if c.fgaWriter != nil {
					c.fgaWriter.Close()
				}
			})

			err = c.initializeApplication()
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)

			c.IndexingMessageHandler = handlers.NewIndexingMessageHandler(c.MessageProcessor)
			err = c.SetupNATSSubscriptions(context.Background())
			if tt.wantSetupError != "" {
				require.ErrorContains(t, err, tt.wantSetupError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.enabled, messaging.LegacyAccessProcessor != nil, "the consumer starts only with the flag on")
			require.Equal(t, tt.enabled, messaging.LegacyAccessAdvisory != nil, "the advisory subscription starts only with the flag on")
		})
	}
}
