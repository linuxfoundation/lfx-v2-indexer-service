// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

// legacyAccessAdvisoryLookupTimeout bounds the retained-message lookup. The
// exhaustion is counted before it, so a timeout loses only the object
// context.
const legacyAccessAdvisoryLookupTimeout = 5 * time.Second

// legacyAccessMessages returns a retained fga-sync-events message.
type legacyAccessMessages interface {
	LegacyAccessMessage(ctx context.Context, sequence uint64) ([]byte, error)
}

// maxDeliveryAdvisory is the JetStream max-delivery advisory payload.
type maxDeliveryAdvisory struct {
	ID         string `json:"id"`
	Stream     string `json:"stream"`
	Consumer   string `json:"consumer"`
	StreamSeq  uint64 `json:"stream_seq"`
	Deliveries uint64 `json:"deliveries"`
}

// LegacyAccessAdvisoryHandler records a legacy access mutation that used up
// its deliveries without being applied. Advisories are not persisted: one
// sent while no replica of either service is subscribed is lost, so the
// stream's pending count is monitored as well.
type LegacyAccessAdvisoryHandler struct {
	messages legacyAccessMessages
	metrics  *legacyAccessMetrics
	logger   *slog.Logger
}

// NewLegacyAccessAdvisoryHandler builds the handler.
func NewLegacyAccessAdvisoryHandler(messages legacyAccessMessages, logger *slog.Logger) *LegacyAccessAdvisoryHandler {
	return &LegacyAccessAdvisoryHandler{
		messages: messages,
		metrics:  defaultLegacyAccessMetrics(),
		logger:   logging.WithComponent(logger, "legacy_access"),
	}
}

// Handle counts and logs one advisory for the shared consumer and ignores any
// other.
func (h *LegacyAccessAdvisoryHandler) Handle(ctx context.Context, payload []byte) {
	var advisory maxDeliveryAdvisory
	if err := json.Unmarshal(payload, &advisory); err != nil {
		h.logger.WarnContext(ctx, "ignored invalid max-delivery advisory", "error", err.Error())
		return
	}
	if err := validateMaxDeliveryAdvisory(advisory); err != nil {
		h.logger.WarnContext(ctx, "ignored max-delivery advisory", "error", err.Error())
		return
	}
	h.metrics.add(ctx, h.metrics.maxDeliveriesExhausted)

	lookupCtx, cancel := context.WithTimeout(ctx, legacyAccessAdvisoryLookupTimeout)
	defer cancel()
	var objectType, uid string
	data, err := h.messages.LegacyAccessMessage(lookupCtx, advisory.StreamSeq)
	if err == nil {
		objectType, uid, err = legacyAccessObject(data)
	}
	attrs := []any{
		"advisory_id", advisory.ID,
		"stream_sequence", advisory.StreamSeq,
		"deliveries", advisory.Deliveries,
		"object_type", objectType,
		"uid", uid,
	}
	if err != nil {
		attrs = append(attrs, "enrichment_error", err.Error())
	}
	h.logger.ErrorContext(ctx, "legacy access mutation exhausted max deliveries", attrs...)
}

func validateMaxDeliveryAdvisory(advisory maxDeliveryAdvisory) error {
	switch {
	case advisory.Stream != constants.LegacyAccessStream:
		return errors.New("max-delivery advisory has unexpected stream")
	case advisory.Consumer != constants.LegacyAccessConsumer:
		return errors.New("max-delivery advisory has unexpected consumer")
	case advisory.StreamSeq == 0:
		return errors.New("max-delivery advisory has no stream sequence")
	default:
		return nil
	}
}
