// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// legacyAccessAttemptTimeout bounds one delivery attempt, including the wait
// for a busy object lease. It is fga-sync's accessMutationProcessingTimeout:
// shorter than the first 2m BackOff step, so an attempt cannot overlap its own
// redelivery.
const legacyAccessAttemptTimeout = 90 * time.Second

// legacyAccessOperations maps each legacy subject to the only operation its
// payload may carry.
var legacyAccessOperations = map[string]string{
	constants.LegacyUpdateAccessSubject: types.FGAOperationUpdateAccess,
	constants.LegacyDeleteAccessSubject: types.FGAOperationDeleteAccess,
	constants.LegacyMemberPutSubject:    types.FGAOperationMemberPut,
	constants.LegacyMemberRemoveSubject: types.FGAOperationMemberRemove,
}

type legacyAccessOutcome int

const (
	legacyAccessApplied legacyAccessOutcome = iota
	legacyAccessRejected
	legacyAccessTransient
)

var errLegacyCacheInvalidation = errors.New("cache invalidation failed")

// LegacyAccessHandler applies messages from lfx-v2-fga-sync's fga-sync-events
// stream with the same writer and cache invalidation as the request/reply
// path, and settles each one as fga-sync does: Ack once applied, Term once
// proven invalid, and no settlement on a transient error.
type LegacyAccessHandler struct {
	fga            fgaApplier
	attemptTimeout time.Duration
	metrics        *legacyAccessMetrics
	logger         *slog.Logger
}

// NewLegacyAccessHandler builds the handler. The cache must be the shared
// NATS KV cache that fga-sync answers access checks from.
func NewLegacyAccessHandler(fga contracts.FGAWriter, cache contracts.FGACache, logger *slog.Logger) *LegacyAccessHandler {
	logger = logging.WithComponent(logger, "legacy_access")
	return &LegacyAccessHandler{
		fga:            fgaApplier{fga: fga, cache: cache, logger: logger},
		attemptTimeout: legacyAccessAttemptTimeout,
		metrics:        defaultLegacyAccessMetrics(),
		logger:         logger,
	}
}

// EnableScopedInvalidation makes FGA writes invalidate only the cache
// markers their tuples can affect. Call it before the handler starts.
func (h *LegacyAccessHandler) EnableScopedInvalidation() {
	h.fga.scoped = true
}

// Process applies one delivery and settles it. It never Naks.
func (h *LegacyAccessHandler) Process(ctx context.Context, delivery contracts.LegacyAccessDelivery) {
	ctx, cancel := context.WithTimeout(ctx, h.attemptTimeout)
	defer cancel()
	outcome, err := h.handle(ctx, delivery.Subject(), delivery.Data())
	if outcome != legacyAccessTransient {
		if invErr := h.invalidateAfterRedelivery(ctx, delivery); invErr != nil {
			if err != nil {
				invErr = fmt.Errorf("%w; the message was also rejected: %v", invErr, err)
			}
			outcome, err = legacyAccessTransient, invErr
		}
	}
	switch outcome {
	case legacyAccessApplied:
		if ackErr := delivery.Ack(); ackErr != nil {
			h.logFailure(ctx, delivery, "acknowledgement", ackErr)
			return
		}
		h.metrics.add(ctx, h.metrics.acknowledged)
		h.logger.InfoContext(ctx, "legacy access mutation applied", h.deliveryAttrs(delivery)...)
	case legacyAccessRejected:
		if termErr := delivery.Term(); termErr != nil {
			h.logFailure(ctx, delivery, "termination_acknowledgement", termErr)
			return
		}
		h.metrics.add(ctx, h.metrics.terminated)
		h.logFailure(ctx, delivery, "terminal", err)
	default:
		h.metrics.add(ctx, h.metrics.transient)
		h.logFailure(ctx, delivery, "transient", err)
	}
}

// handle applies one message. The returned error text is safe to log:
// FGAWriter.Apply replaces OpenFGA errors, which can hold usernames, with
// fixed text.
func (h *LegacyAccessHandler) handle(ctx context.Context, subject string, data []byte) (legacyAccessOutcome, error) {
	operation, ok := legacyAccessOperations[subject]
	if !ok {
		return legacyAccessRejected, errors.New("unsupported legacy access subject")
	}
	var op types.FGAOperation
	if err := json.Unmarshal(data, &op); err != nil {
		return legacyAccessRejected, fmt.Errorf("invalid message: %w", err)
	}
	if op.Operation != operation {
		return legacyAccessRejected, fmt.Errorf("invalid operation for %s subject", operation)
	}
	out := h.fga.apply(ctx, op.ObjectType, data)
	if out.writeErr != nil {
		// An earlier batch may have landed before the rejection; terminating
		// then would leave fga-sync answering from stale cache entries.
		if out.invalidateErr == nil && errors.As(out.writeErr, new(*contracts.FGARejectedError)) {
			return legacyAccessRejected, out.writeErr
		}
		return legacyAccessTransient, out.writeErr
	}
	if out.invalidateErr != nil {
		return legacyAccessTransient, errLegacyCacheInvalidation
	}
	return legacyAccessApplied, nil
}

// invalidateAfterRedelivery writes the global cache marker after a
// redelivered message is applied or rejected, as lfx-v2-fga-sync's
// invalidateAfterRedelivery does on the same consumer. An earlier attempt by
// either service may have written the tuples and failed to invalidate, so
// this attempt changes nothing for them and a scoped invalidation would leave
// their cached answers live. Zero means the delivery count is unknown and is
// treated as a redelivery. A failed write leaves the message for redelivery.
func (h *LegacyAccessHandler) invalidateAfterRedelivery(ctx context.Context, delivery contracts.LegacyAccessDelivery) error {
	if h.fga.cache == nil || delivery.NumDelivered() == 1 {
		return nil
	}
	invCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheInvalidationTimeout)
	defer cancel()
	if _, _, err := h.fga.cache.Invalidate(invCtx, contracts.InvalidationMarker{}); err != nil {
		h.logger.ErrorContext(ctx, "FGA cache invalidation failed after a redelivered legacy access mutation", "error", err.Error())
		return errLegacyCacheInvalidation
	}
	return nil
}

func (h *LegacyAccessHandler) logFailure(ctx context.Context, delivery contracts.LegacyAccessDelivery, classification string, err error) {
	attrs := append([]any{"classification", classification, "error", err.Error()}, h.deliveryAttrs(delivery)...)
	h.logger.ErrorContext(ctx, "legacy access mutation failed", attrs...)
}

// deliveryAttrs names the delivery and its object without user values.
func (h *LegacyAccessHandler) deliveryAttrs(delivery contracts.LegacyAccessDelivery) []any {
	objectType, uid, err := legacyAccessObject(delivery.Data())
	attrs := []any{
		"subject", delivery.Subject(),
		"stream_sequence", delivery.StreamSequence(),
		"delivery_count", delivery.NumDelivered(),
		"object_type", objectType,
		"uid", uid,
	}
	if err != nil {
		attrs = append(attrs, "object_context_error", err.Error())
	}
	return attrs
}

// legacyAccessObject reads the object type and uid of a legacy message for
// logs.
func legacyAccessObject(data []byte) (objectType, uid string, err error) {
	var op types.FGAOperation
	if err := json.Unmarshal(data, &op); err != nil {
		return "", "", fmt.Errorf("decode legacy access message: %w", err)
	}
	var object struct {
		UID string `json:"uid"`
	}
	if err := op.UnmarshalData(&object); err != nil {
		return op.ObjectType, "", fmt.Errorf("decode legacy access object: %w", err)
	}
	return op.ObjectType, object.UID, nil
}
