// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package application provides the core business logic and message processing for the indexer service.
package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/services"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// MessageProcessor orchestrates the complete message processing workflow
// Handles current-resource and opt-in audited messages on the platform V2 subject.
type MessageProcessor struct {
	// Dependencies
	indexerService    *services.IndexerService      // Domain service for business logic
	messagingRepo     contracts.MessagingRepository // Infrastructure for NATS operations
	cleanupRepository contracts.CleanupRepository   // Infrastructure for cleanup operations
	logger            *slog.Logger

	// Configuration
	index           string
	queue           string
	indexingSubject string
	// Audited processing is optional and installed only after production
	// publisher policies and index access have been provisioned.
	auditWorkflow      *AuditWorkflow
	auditRequiredTypes map[string]bool
	// The request/reply subscription is optional so the processor can run
	// the JetStream path alone.
	deliverySubject  string
	deliveryDispatch contracts.DispatchFunc
	// The access-check subscriptions are optional: fga-sync answers these
	// subjects until it stops subscribing to them.
	accessCheckHandler contracts.MessageHandlerWithReply
	readTuplesHandler  contracts.MessageHandlerWithReply
}

// SetAuditWorkflow installs the guarded v2 path and the object types for
// which legacy writes must be refused. Call only during startup, never while
// messages are being consumed. An empty list does not claim audit completeness.
func (mp *MessageProcessor) SetAuditWorkflow(workflow *AuditWorkflow, requiredTypes []string) error {
	if workflow == nil {
		return fmt.Errorf("audit workflow is required")
	}
	for _, objectType := range requiredTypes {
		if !types.ValidAuditObjectType(objectType) {
			return fmt.Errorf("invalid audit-required object type")
		}
	}
	mp.auditWorkflow = workflow
	mp.auditRequiredTypes = make(map[string]bool, len(requiredTypes))
	for _, objectType := range requiredTypes {
		mp.auditRequiredTypes[objectType] = true
	}
	return nil
}

// NewMessageProcessor creates a new message processor
func NewMessageProcessor(
	indexerService *services.IndexerService,
	messagingRepo contracts.MessagingRepository,
	cleanupRepository contracts.CleanupRepository,
	logger *slog.Logger,
) *MessageProcessor {
	return &MessageProcessor{
		indexerService:    indexerService,
		messagingRepo:     messagingRepo,
		cleanupRepository: cleanupRepository,
		logger:            logging.WithComponent(logger, "message_processor"),
		index:             constants.DefaultIndex,
		queue:             constants.DefaultQueue,
		indexingSubject:   constants.AllSubjects,
	}
}

// Configure applies runtime workflow settings loaded by the container.
func (mp *MessageProcessor) Configure(index, queue, indexingSubject string) {
	if index != "" {
		mp.index = index
	}
	if queue != "" {
		mp.queue = queue
	}
	if indexingSubject != "" {
		mp.indexingSubject = indexingSubject
	}
}

// ConfigureDelivery installs the request/reply dispatcher for subject.
func (mp *MessageProcessor) ConfigureDelivery(subject string, dispatch contracts.DispatchFunc) {
	mp.deliverySubject = subject
	mp.deliveryDispatch = dispatch
}

// ConfigureAccessCheck installs the lfx.access_check.request and
// lfx.access_check.read_tuples handlers.
func (mp *MessageProcessor) ConfigureAccessCheck(check, readTuples contracts.MessageHandlerWithReply) {
	mp.accessCheckHandler = check
	mp.readTuplesHandler = readTuples
}

// =================
// MAIN USE CASE METHODS (workflow orchestration)
// =================

// ProcessIndexingMessage handles the complete V2 indexing message workflow
func (mp *MessageProcessor) ProcessIndexingMessage(ctx context.Context, data []byte, subject string) error {
	logger := logging.FromContext(ctx, mp.logger)
	messageID := mp.generateMessageID()

	logger.Debug("Processing indexing message",
		"message_id", messageID,
		"subject", subject,
		"message_type", "V2")

	if mp.auditWorkflow != nil {
		var discriminator map[string]json.RawMessage
		if err := json.Unmarshal(data, &discriminator); err != nil {
			return &rejectedError{fmt.Errorf("invalid indexing message JSON")}
		}
		if _, present := discriminator["schema_version"]; present {
			if err := mp.validateAuditFencedType(discriminator["audit"], subject); err != nil {
				return err
			}
			return mp.auditWorkflow.Process(ctx, data, subject)
		}
		if _, present := discriminator["audit"]; present {
			if err := mp.validateAuditFencedType(discriminator["audit"], subject); err != nil {
				return err
			}
			return mp.auditWorkflow.Process(ctx, data, subject)
		}
		if objectType, ok := ObjectTypeFromSubject(subject); ok && mp.auditRequiredTypes[objectType] {
			return &rejectedError{fmt.Errorf("audited resource type requires schema_version 2")}
		}
	}

	// Create transaction from message data
	transaction, err := mp.createTransaction(data, subject)
	if err != nil {
		return &rejectedError{fmt.Errorf("%s: %w", constants.ErrCreateTransaction, err)}
	}

	// Process the transaction
	result, err := mp.indexerService.ProcessTransaction(ctx, transaction, mp.index)
	if err != nil {
		return fmt.Errorf("failed to process transaction: %w", err)
	}

	// Trigger cleanup check for the processed object
	if result.Success && result.DocumentID != "" {
		mp.cleanupRepository.CheckItem(result.DocumentID)
	} else {
		logger.Warn("Cleanup check skipped - processing failed or no document ID",
			"message_id", messageID,
			"result_success", result.Success,
			"document_id", result.DocumentID)
	}

	logger.Info("Indexing message processed successfully",
		"message_id", messageID,
		"action", transaction.Action,
		"object_type", transaction.ObjectType,
		"document_id", result.DocumentID,
		"subject", subject,
		"index_success", result.IndexSuccess)

	return nil
}

// validateAuditFencedType protects mutation/reindex/sync revisions from legacy
// overwrites, while allowing separately approved backfill-only bootstrap.
func (mp *MessageProcessor) validateAuditFencedType(raw json.RawMessage, subject string) error {
	var audit struct {
		Origin types.AuditOrigin `json:"origin"`
	}
	if err := json.Unmarshal(raw, &audit); err != nil {
		return &rejectedError{fmt.Errorf("invalid audit metadata")}
	}
	if audit.Origin.RequiresLegacyFence() {
		objectType, ok := ObjectTypeFromSubject(subject)
		if !ok || !mp.auditRequiredTypes[objectType] {
			return &rejectedError{fmt.Errorf("mutation/reindex/sync resource type is not audit-required")}
		}
	}
	return nil
}

// =================
// TRANSACTION CREATION METHODS (simplified using service)
// =================

// createTransaction creates an LFXTransaction from V2 message data
func (mp *MessageProcessor) createTransaction(data []byte, subject string) (*contracts.LFXTransaction, error) {
	// Parse message data
	var messageData map[string]any
	if err := json.Unmarshal(data, &messageData); err != nil {
		return nil, fmt.Errorf("failed to unmarshal message data: %w", err)
	}

	// Extract object type from subject (lfx.index.{object_type} or lfx.indexer.index.{object_type})
	objectType, found := ObjectTypeFromSubject(subject)
	if !found {
		return nil, fmt.Errorf("invalid V2 subject format: %s", subject)
	}

	// Use service method for transaction creation
	transaction, err := mp.indexerService.CreateTransactionFromMessage(messageData, objectType)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", constants.ErrCreateV2Transaction, err)
	}

	return transaction, nil
}

// =================
// SUBSCRIPTION METHODS (streamlined from MessageProcessor)
// =================

// StartSubscriptions starts all NATS subscriptions (consolidated)
func (mp *MessageProcessor) StartSubscriptions(ctx context.Context) error {
	logger := logging.FromContext(ctx, mp.logger)

	logger.Info("Starting NATS subscriptions for indexing workflow",
		"queue", mp.queue,
		"index", mp.index)

	// Subscribe to V2 indexing messages
	if err := mp.subscribeTo(ctx, mp.indexingSubject, "V2 indexing messages"); err != nil {
		logger.Error("Failed to subscribe to V2 messages",
			"subjects", mp.indexingSubject,
			"queue", mp.queue,
			"error", err.Error())
		return fmt.Errorf("failed to subscribe to V2 messages: %w", err)
	}

	logger.Info("V2 subscription successful",
		"subjects", mp.indexingSubject,
		"queue", mp.queue)

	if mp.deliveryDispatch != nil {
		if err := mp.StartDeliverySubscription(ctx); err != nil {
			return err
		}
	}

	if err := mp.StartAccessCheckSubscriptions(ctx); err != nil {
		return err
	}

	logger.Info("All NATS subscriptions started successfully",
		"v2_subjects", mp.indexingSubject,
		"queue", mp.queue)

	return nil
}

// StartDeliverySubscription subscribes the request/reply dispatcher on core
// NATS with the processor's queue group. No stream captures the subject.
func (mp *MessageProcessor) StartDeliverySubscription(ctx context.Context) error {
	logger := logging.FromContext(ctx, mp.logger)
	if mp.deliveryDispatch == nil || mp.deliverySubject == "" {
		return fmt.Errorf("request/reply delivery is not configured")
	}
	if err := mp.messagingRepo.QueueSubscribeDispatch(ctx, mp.deliverySubject, mp.queue, mp.deliveryDispatch); err != nil {
		logging.LogError(logger, "Failed to subscribe to request/reply indexing", err,
			"subject", mp.deliverySubject,
			"queue", mp.queue)
		return fmt.Errorf("failed to subscribe to %s: %w", mp.deliverySubject, err)
	}
	logger.Info("Request/reply indexing subscription successful",
		"subject", mp.deliverySubject,
		"queue", mp.queue)
	return nil
}

// StartAccessCheckSubscriptions joins fga-sync's queue group on both
// access-check subjects, sharing one worker pool as fga-sync does, so a
// request is answered by exactly one replica of either service. It does
// nothing when access checks are not configured.
func (mp *MessageProcessor) StartAccessCheckSubscriptions(ctx context.Context) error {
	if mp.accessCheckHandler == nil {
		return nil
	}
	logger := logging.FromContext(ctx, mp.logger)
	if mp.readTuplesHandler == nil {
		return fmt.Errorf("access check is configured without a read tuples handler")
	}
	subs := []contracts.ReplySubscription{
		{Subject: constants.AccessCheckSubject, Handler: mp.accessCheckHandler},
		{Subject: constants.ReadTuplesSubject, Handler: mp.readTuplesHandler},
	}
	if err := mp.messagingRepo.QueueSubscribeWithReplyLimit(ctx, constants.AccessCheckQueue, subs, constants.AccessCheckConcurrency); err != nil {
		logging.LogError(logger, "Failed to subscribe to access check subjects", err,
			"queue", constants.AccessCheckQueue)
		return fmt.Errorf("failed to subscribe to access check subjects: %w", err)
	}
	logger.Info("Access check subscriptions successful",
		"subjects", []string{constants.AccessCheckSubject, constants.ReadTuplesSubject},
		"queue", constants.AccessCheckQueue,
		"concurrency", constants.AccessCheckConcurrency)
	return nil
}

// subscribeTo subscribes to a NATS subject with the message handler
func (mp *MessageProcessor) subscribeTo(ctx context.Context, subject, description string) error {
	logger := logging.FromContext(ctx, mp.logger)

	logger.Debug("Subscribing to NATS subject",
		"subject", subject,
		"queue", mp.queue,
		"description", description)

	// Create handler that routes to appropriate processing method
	handler := &indexingHandler{useCase: mp}

	// Attempt subscription
	if err := mp.messagingRepo.QueueSubscribeWithReply(ctx, subject, mp.queue, handler); err != nil {
		logging.LogError(logger, "Failed to subscribe to NATS subject", err,
			"subject", subject,
			"queue", mp.queue,
			"description", description)

		return fmt.Errorf("failed to subscribe to %s: %w", subject, err)
	}

	logger.Debug("Successfully subscribed to NATS subject",
		"subject", subject,
		"queue", mp.queue,
		"description", description)

	return nil
}

// indexingHandler handles NATS messages and routes them to the appropriate message processor method
type indexingHandler struct {
	useCase *MessageProcessor
}

// HandleWithReply processes messages with reply support
func (h *indexingHandler) HandleWithReply(ctx context.Context, data []byte, subject string, reply func([]byte) error) error {
	messageID := h.useCase.generateMessageID()
	logger := logging.FromContext(ctx, h.useCase.logger)

	// When the caller supplied a reply subject they are waiting for an ACK, so
	// use refresh=wait_for to make the document immediately searchable.
	if reply != nil {
		ctx = logging.WithRefreshWaitFor(ctx)
	}

	err := h.useCase.ProcessIndexingMessage(ctx, data, subject)

	// Errors are logged at the top-level NATS handler

	// Handle reply if function provided
	if reply != nil {
		var replyErr error

		if err != nil {
			// Send error reply
			errorMsg := fmt.Sprintf("ERROR: %s", err.Error())
			replyErr = reply([]byte(errorMsg))
			if replyErr != nil {
				logger.Error("Failed to send error reply",
					"message_id", messageID,
					"subject", subject,
					"original_error", err.Error(),
					"reply_error", replyErr.Error())
			}
		} else {
			// Send success reply
			successMsg := "OK"
			replyErr = reply([]byte(successMsg))
			if replyErr != nil {
				logger.Error("Failed to send success reply",
					"message_id", messageID,
					"subject", subject,
					"reply_error", replyErr.Error())
			}
		}
	}

	logger.Debug("Message handler completed",
		"message_id", messageID,
		"subject", subject,
		"success", err == nil)

	return err
}

// =================
// HELPER METHODS
// =================

// generateMessageID generates a unique message ID for tracking
func (mp *MessageProcessor) generateMessageID() string {
	timestamp := strconv.FormatInt(time.Now().UnixNano(), 10)

	// Generate a short random suffix
	randBytes := make([]byte, 4)
	if _, err := rand.Read(randBytes); err != nil {
		// Fallback to timestamp only if random generation fails
		return fmt.Sprintf("msg_%s", timestamp)
	}

	return fmt.Sprintf("msg_%s_%s", timestamp, hex.EncodeToString(randBytes))
}
