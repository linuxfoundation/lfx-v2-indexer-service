// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/application"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/mocks"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

const scopedTestModel = `model
  schema 1.1
type user
type fixture_resource
  relations
    define viewer: [user]
`

var scopedTestTuple = contracts.FGATuple{Object: "fixture_resource:r1", Relation: "viewer", User: "user:fixture-user"}

type modelReader struct {
	model *openfga.AuthorizationModel
	err   error
}

func (r modelReader) ReadAuthorizationModel(context.Context) (*openfga.AuthorizationModel, error) {
	return r.model, r.err
}

func parsedTestModel(t *testing.T) *openfga.AuthorizationModel {
	t.Helper()
	raw, err := transformer.TransformDSLToJSON(scopedTestModel)
	require.NoError(t, err)
	var model openfga.AuthorizationModel
	require.NoError(t, json.Unmarshal([]byte(raw), &model))
	return &model
}

// tupleFGAWriter reports a clean write of one tuple.
type tupleFGAWriter struct{}

func (tupleFGAWriter) Apply(context.Context, string, json.RawMessage) (contracts.FGAWriteResult, error) {
	return contracts.FGAWriteResult{Changed: true, Tuples: []contracts.FGATuple{scopedTestTuple}}, nil
}

// firstDelivery is a legacy stream message delivered for the first time, so
// the handler does not flush globally for a redelivery.
type firstDelivery struct {
	subject string
	data    []byte
	acked   bool
}

func (d *firstDelivery) Subject() string        { return d.subject }
func (d *firstDelivery) Data() []byte           { return d.data }
func (d *firstDelivery) StreamSequence() uint64 { return 1 }
func (d *firstDelivery) NumDelivered() uint64   { return 1 }
func (d *firstDelivery) Ack() error             { d.acked = true; return nil }
func (d *firstDelivery) Term() error            { return nil }

func revisionOf(t *testing.T, kv jetstream.KeyValue, key string) uint64 {
	t.Helper()
	entry, err := kv.Get(context.Background(), key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0
	}
	require.NoError(t, err)
	return entry.Revision()
}

// Scoped invalidation is wired only when INVALIDATION_MODE is scoped and the
// model graph loads, and only for the legacy stream; otherwise startup carries
// on and every write invalidates globally. Request/reply writes always
// invalidate globally.
func TestScopedInvalidationStartup(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		readerErr  error
		wantScoped bool
	}{
		{name: "off by default"},
		{name: "off when global", mode: "global"},
		{name: "on when scoped, with a model graph", mode: "scoped", wantScoped: true},
		{name: "on when scoped, with a model graph that cannot be loaded", mode: "scoped", readerErr: errors.New("openfga unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			nc := jetStreamTestNATS(t)
			js, err := jetstream.New(nc)
			require.NoError(t, err)
			kv, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: constants.SharedFGACacheBucket, History: 1})
			require.NoError(t, err)
			t.Setenv("CACHE_BACKEND", config.CacheBackendNATSKV)
			t.Setenv("CACHE_BUCKET", constants.SharedFGACacheBucket)
			t.Setenv("CACHE_TIMEOUT", "1s")
			t.Setenv("CACHE_RETRY_INTERVAL", "1h")
			t.Setenv("OPENFGA_AUTH_MODEL_ID", testModelID)
			t.Setenv("INVALIDATION_MODE", tt.mode)
			loaded, err := config.LoadConfig()
			require.NoError(t, err)
			cacheConfig := loaded.Cache
			repository := mocks.NewMockMessagingRepository()
			processor := application.NewMessageProcessor(nil, repository, nil, logger)
			c := &Container{
				Logger: logger,
				Config: &config.AppConfig{
					Cache: cacheConfig,
					NATS: config.NATSConfig{IndexerIndexSubject: constants.AllIndexerIndexSubjects, Queue: constants.DefaultQueue,
						WorkerCount: 1, RequestTimeout: 5 * time.Second},
				},
				MessagingRepository: repository,
				MessageProcessor:    processor,
				NATSConnection:      nc,
				FGAWriter:           tupleFGAWriter{},
				FGACache:            fgacache.New(cacheConfig, nc, logger),
			}
			t.Cleanup(c.FGACache.Close)
			require.Eventually(t, func() bool {
				_, err := c.FGACache.CurrentMarker(context.Background())
				return err == nil
			}, 5*time.Second, 10*time.Millisecond)
			c.initializeDelivery()
			c.LegacyAccessHandler = application.NewLegacyAccessHandler(tupleFGAWriter{}, c.FGACache, logger)

			c.enableScopedInvalidation(modelReader{model: parsedTestModel(t), err: tt.readerErr})

			invBefore := revisionOf(t, kv, fgacache.InvalidationKey)
			require.NoError(t, processor.StartDeliverySubscription(context.Background()))
			replies := make(chan string, 1)
			payload := []byte(`{"fga":{"object_type":"fixture_resource","operation":"delete_access","data":{"uid":"r1"}}}`)
			require.NoError(t, repository.SimulateDispatch(context.Background(), constants.AllIndexerIndexSubjects, constants.DefaultQueue,
				constants.IndexerIndexPrefix+"fixture_resource", payload, func(body []byte) error {
					replies <- string(body)
					return nil
				}))
			select {
			case reply := <-replies:
				require.Equal(t, "OK", reply)
			case <-time.After(5 * time.Second):
				t.Fatal("no reply")
			}
			c.DeliveryDispatcher.Wait()

			userMarker := fgacache.UserMarkerKey("fixture_resource", scopedTestTuple.User)
			invAfterReply := revisionOf(t, kv, fgacache.InvalidationKey)
			assert.Greater(t, invAfterReply, invBefore, "a request/reply write moves inv in every mode")
			assert.Zero(t, revisionOf(t, kv, userMarker))

			delivery := &firstDelivery{subject: constants.LegacyMemberPutSubject,
				data: []byte(`{"object_type":"fixture_resource","operation":"member_put","data":{"uid":"r1"}}`)}
			c.LegacyAccessHandler.Process(context.Background(), delivery)
			require.True(t, delivery.acked)
			if tt.wantScoped {
				assert.Equal(t, invAfterReply, revisionOf(t, kv, fgacache.InvalidationKey), "a scoped legacy write leaves inv alone")
				assert.NotZero(t, revisionOf(t, kv, userMarker))
			} else {
				assert.Greater(t, revisionOf(t, kv, fgacache.InvalidationKey), invAfterReply, "a global legacy write moves inv")
				assert.Zero(t, revisionOf(t, kv, userMarker))
			}
		})
	}
}
