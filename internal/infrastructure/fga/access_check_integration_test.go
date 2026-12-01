// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fga_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/application"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/messaging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// TestAccessCheckIntegration sends both access-check subjects through core
// NATS to the handlers backed by a real OpenFGA store.
func TestAccessCheckIntegration(t *testing.T) {
	url := openFGAURL(t)
	storeName := fmt.Sprintf("gh2022-it-%d", time.Now().UnixNano())
	admin := newIntegrationStore(t, url, storeName)
	w := newResolvedWriter(t, url, storeName)
	writeTuple(t, admin, "project:p1", "writer", "user:alice")
	writeTuple(t, admin, "project:p2", "writer", "user:alice")

	checker, err := w.Checker()
	require.NoError(t, err)
	nc := startNATS(t)
	repo := messaging.NewMessagingRepository(nc, nil, logger(), 5*time.Second,
		constants.DefaultPendingMsgLimit, constants.DefaultPendingBytesLimit, constants.DefaultWorkerCount, constants.DefaultAckWait, 0)
	ctx := testContext(t)
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(ctx, constants.AccessCheckQueue, []contracts.ReplySubscription{
		{Subject: constants.AccessCheckSubject, Handler: application.NewAccessCheckHandler(checker, nil, logger())},
		{Subject: constants.ReadTuplesSubject, Handler: application.NewReadTuplesHandler(checker, logger())},
	}, constants.AccessCheckConcurrency))
	require.NoError(t, nc.Flush())

	t.Run("access check", func(t *testing.T) {
		msg, err := nc.Request(constants.AccessCheckSubject,
			[]byte("project:p1#writer@user:alice\nproject:p1#viewer@user:alice\nproject:p2#writer@user:alice"), 15*time.Second)
		require.NoError(t, err)
		assert.Equal(t, "project:p1#writer@user:alice\ttrue\nproject:p1#viewer@user:alice\tfalse\nproject:p2#writer@user:alice\ttrue", string(msg.Data))
	})
	t.Run("an unknown relation is an item error, answered false", func(t *testing.T) {
		msg, err := nc.Request(constants.AccessCheckSubject, []byte("project:p1#no_such_relation@user:alice\nproject:p1#writer@user:alice"), 15*time.Second)
		require.NoError(t, err)
		assert.Equal(t, "project:p1#no_such_relation@user:alice\tfalse\nproject:p1#writer@user:alice\ttrue", string(msg.Data))
	})
	t.Run("read tuples", func(t *testing.T) {
		msg, err := nc.Request(constants.ReadTuplesSubject, []byte(`{"user":"user:alice","object_type":"project"}`), 15*time.Second)
		require.NoError(t, err)
		assert.JSONEq(t, `{"results":["project:p1#writer@user:alice","project:p2#writer@user:alice"]}`, string(msg.Data))
	})
	t.Run("read tuples for a user without tuples", func(t *testing.T) {
		msg, err := nc.Request(constants.ReadTuplesSubject, []byte(`{"user":"user:nobody","object_type":"project"}`), 15*time.Second)
		require.NoError(t, err)
		assert.Equal(t, `{"results":[]}`, string(msg.Data))
	})
}

func startNATS(t *testing.T) *natsgo.Conn {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second))
	t.Cleanup(s.Shutdown)
	nc, err := natsgo.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}
