// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// HealthCheck runs on the fail-safe probe while access checks call Get on the
// same store. kv.Status rewrites stream info on the shared bucket handle that
// a concurrent Get reads, so the race detector flags HealthCheck if it uses
// that handle.
func TestNATSKV_HealthCheckDoesNotRaceGet(t *testing.T) {
	c, _ := newScopedStore(t, testModelA)
	ctx := testContext(t)
	keys := []string{RelationKey("project:p1", "viewer", "user:example-user")}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				assert.NoError(t, c.HealthCheck(ctx))
			}
		})
		wg.Go(func() {
			for range 20 {
				_, err := c.Get(ctx, keys, contracts.InvalidationMarker{})
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
}
