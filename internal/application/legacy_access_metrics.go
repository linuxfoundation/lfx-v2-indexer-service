// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// legacyAccessMetrics counts settled legacy access-mutation deliveries and
// exhausted messages, as fga-sync's sync_ack, sync_transient_attempts,
// sync_terminal and sync_max_deliver_exhausted do.
type legacyAccessMetrics struct {
	acknowledged           metric.Int64Counter
	transient              metric.Int64Counter
	terminated             metric.Int64Counter
	maxDeliveriesExhausted metric.Int64Counter
}

func defaultLegacyAccessMetrics() *legacyAccessMetrics {
	return newLegacyAccessMetrics(otel.GetMeterProvider())
}

func newLegacyAccessMetrics(provider metric.MeterProvider) *legacyAccessMetrics {
	meter := provider.Meter(deliveryMeterName)
	return &legacyAccessMetrics{
		acknowledged: deliveryCounter(meter, "indexer_legacy_access.acknowledged", "{message}",
			"Legacy access mutations applied and acknowledged"),
		transient: deliveryCounter(meter, "indexer_legacy_access.transient", "{attempt}",
			"Legacy access mutation attempts left for redelivery"),
		terminated: deliveryCounter(meter, "indexer_legacy_access.terminated", "{message}",
			"Legacy access mutations rejected and terminated"),
		maxDeliveriesExhausted: deliveryCounter(meter, "indexer_legacy_access.max_deliveries_exhausted", "{message}",
			"Legacy access mutations that exhausted their deliveries unapplied"),
	}
}

func (m *legacyAccessMetrics) add(ctx context.Context, counter metric.Int64Counter) {
	counter.Add(ctx, 1)
}
