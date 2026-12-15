// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/mocks"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/presentation/handlers"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// testModelID is a valid ULID, which the OpenFGA SDK requires of a model ID.
// It is kept off the lines that name OPENFGA_AUTH_MODEL_ID: the secret scanner
// reads a key name and a high-entropy value on one line as a credential.
const testModelID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// SetupNATSSubscriptions is what main runs, so it must start the access-check
// subscriptions itself.
func TestAccessCheckStartup(t *testing.T) {
	tests := []struct {
		name      string
		enabled   bool
		apiURL    string
		noNATS    bool
		noStoreID bool
		noModelID bool
		valkey    bool
		retired   bool // FGA_SYNC_RETIRED
		wantError string
		wantSubs  []string
	}{
		{name: "off by default", apiURL: "http://127.0.0.1:1"},
		{name: "on without OPENFGA_API_URL fails startup", enabled: true, wantError: "ACCESS_CHECK_ENABLED requires the FGA writer"},
		{name: "on without NATS fails startup", enabled: true, apiURL: "http://127.0.0.1:1", noNATS: true, wantError: "ACCESS_CHECK_ENABLED requires the FGA writer"},
		{name: "on without OPENFGA_STORE_ID fails startup", enabled: true, apiURL: "http://127.0.0.1:1", noStoreID: true, wantError: "ACCESS_CHECK_ENABLED requires OPENFGA_STORE_ID"},
		{name: "off without OPENFGA_STORE_ID", apiURL: "http://127.0.0.1:1", noStoreID: true},
		{name: "on without OPENFGA_AUTH_MODEL_ID fails startup", enabled: true, apiURL: "http://127.0.0.1:1", noModelID: true, wantError: "ACCESS_CHECK_ENABLED requires OPENFGA_AUTH_MODEL_ID"},
		{name: "off without OPENFGA_AUTH_MODEL_ID", apiURL: "http://127.0.0.1:1", noModelID: true},
		{name: "on with the valkey cache fails startup", enabled: true, apiURL: "http://127.0.0.1:1", valkey: true, wantError: "ACCESS_CHECK_ENABLED requires CACHE_BACKEND natskv or none"},
		{name: "on with the valkey cache and fga-sync retired", enabled: true, apiURL: "http://127.0.0.1:1", valkey: true, retired: true,
			wantSubs: []string{constants.AccessCheckSubject, constants.ReadTuplesSubject}},
		{name: "off with the valkey cache", apiURL: "http://127.0.0.1:1", valkey: true},
		{name: "on", enabled: true, apiURL: "http://127.0.0.1:1", wantSubs: []string{constants.AccessCheckSubject, constants.ReadTuplesSubject}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.apiURL != "" {
				t.Setenv("OPENFGA_API_URL", tt.apiURL)
			}
			if tt.apiURL != "" {
				storeID := "fixture-store"
				if tt.noStoreID {
					storeID = ""
				}
				t.Setenv("OPENFGA_STORE_ID", storeID)
				modelID := testModelID
				if tt.noModelID {
					modelID = ""
				}
				t.Setenv("OPENFGA_AUTH_MODEL_ID", modelID)
			}
			messaging := mocks.NewMockMessagingRepository()
			c := &Container{
				Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)),
				Config: &config.AppConfig{
					NATS:           config.NATSConfig{IndexerIndexSubject: constants.AllIndexerIndexSubjects},
					AccessCheck:    config.AccessCheckConfig{Enabled: tt.enabled},
					FGASyncRetired: tt.retired,
				},
				MessagingRepository: messaging,
			}
			if !tt.noNATS {
				c.NATSConnection = auditTestNATS(t)
			}
			if tt.valkey {
				c.FGACache = fgacache.New(config.CacheConfig{
					Backend: config.CacheBackendValkey, ValkeyAddr: "127.0.0.1:1", TTL: time.Hour,
					Timeout: 50 * time.Millisecond, RetryInterval: time.Second,
				}, nil, c.Logger)
				t.Cleanup(c.FGACache.Close)
			}
			t.Cleanup(func() {
				if c.fgaWriter != nil {
					c.fgaWriter.Close()
				}
			})

			err := c.initializeApplication()
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			c.IndexingMessageHandler = handlers.NewIndexingMessageHandler(c.MessageProcessor)
			require.NoError(t, c.SetupNATSSubscriptions(context.Background()))

			var subs []string
			for _, call := range messaging.QueueReplySubCalls {
				if call.Limit == 0 {
					continue
				}
				assert.Equal(t, constants.AccessCheckQueue, call.Queue)
				assert.Equal(t, constants.AccessCheckConcurrency, call.Limit)
				subs = append(subs, call.Subject)
			}
			assert.Equal(t, tt.wantSubs, subs)
		})
	}
}

// The cache is never part of readiness: with it unreachable the replica still
// joins fga-sync's queue group and answers from OpenFGA.
func TestAccessCheckStartupWithTheCacheUnreachable(t *testing.T) {
	t.Setenv("OPENFGA_API_URL", "http://127.0.0.1:1")
	t.Setenv("OPENFGA_STORE_ID", "fixture-store")
	t.Setenv("OPENFGA_AUTH_MODEL_ID", testModelID)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	// The test server has no JetStream, so every cache call fails.
	nc := auditTestNATS(t)
	cache := fgacache.New(config.CacheConfig{
		Backend: config.CacheBackendNATSKV, Bucket: "fga-sync-cache", TTL: time.Hour,
		Timeout: 50 * time.Millisecond, RetryInterval: time.Second,
	}, nc, logger)
	t.Cleanup(cache.Close)
	require.Equal(t, config.CacheBackendNATSKV, cache.Backend)
	messaging := mocks.NewMockMessagingRepository()
	c := &Container{
		Logger: logger,
		Config: &config.AppConfig{
			NATS:        config.NATSConfig{IndexerIndexSubject: constants.AllIndexerIndexSubjects},
			AccessCheck: config.AccessCheckConfig{Enabled: true},
		},
		MessagingRepository: messaging,
		NATSConnection:      nc,
		FGACache:            cache,
	}
	t.Cleanup(func() {
		if c.fgaWriter != nil {
			c.fgaWriter.Close()
		}
	})

	require.NoError(t, c.initializeApplication())
	c.IndexingMessageHandler = handlers.NewIndexingMessageHandler(c.MessageProcessor)
	require.NoError(t, c.SetupNATSSubscriptions(context.Background()))

	var subs []string
	for _, call := range messaging.QueueReplySubCalls {
		if call.Limit > 0 {
			subs = append(subs, call.Subject)
		}
	}
	assert.Equal(t, []string{constants.AccessCheckSubject, constants.ReadTuplesSubject}, subs)
	assert.NotNil(t, c.checkCache(), "the unreachable cache is still wired, and bypassed per call")
}
