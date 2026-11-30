// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/messaging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// A cache key built from a line this long would exceed the NATS server's
// control-line limit (4,096 bytes by default), and the server would close the
// connection every request and cache call of the replica shares.
func TestAccessCheckOverNATS_OversizedLineLeavesTheConnectionUp(t *testing.T) {
	cache, kv, s := natsKVCache(t)
	putCached(t, kv, freshKey, true)
	checker := &fakeChecker{}

	nc, err := natsgo.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	repo := messaging.NewMessagingRepository(nc, nil, discardLogger(), 5*time.Second,
		constants.DefaultPendingMsgLimit, constants.DefaultPendingBytesLimit, 1, constants.DefaultAckWait, 0)
	require.NoError(t, repo.QueueSubscribeWithReplyLimit(context.Background(), constants.AccessCheckQueue, []contracts.ReplySubscription{
		{Subject: constants.AccessCheckSubject, Handler: NewAccessCheckHandler(checker, cache, discardLogger())},
	}, constants.AccessCheckConcurrency))
	require.NoError(t, nc.Flush())

	client, err := natsgo.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(client.Close)

	oversized := "project:p1#viewer@user:" + strings.Repeat("a", 4096)
	msg, err := client.Request(constants.AccessCheckSubject, []byte(oversized), 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, replyExtractFailed, string(msg.Data))
	assert.Empty(t, checker.calls, "an oversized line never reaches OpenFGA")

	// The checker answers false for every key, so true can only come from
	// the cache: its connection is still up.
	msg, err = client.Request(constants.AccessCheckSubject, []byte(freshKey), 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, freshKey+"\ttrue", string(msg.Data))
	assert.True(t, nc.IsConnected())
}
