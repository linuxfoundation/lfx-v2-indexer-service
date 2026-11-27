// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// Error texts of lfx.access_check.read_tuples. Callers match them verbatim.
const (
	readTuplesInvalidPayload = "invalid request payload"
	readTuplesMissingFields  = "user and object_type are required"
	readTuplesInvalidType    = "object_type must not contain ':'"
	readTuplesReadFailed     = "failed to read tuples"
	readTuplesMarshalFailed  = "failed to marshal response"
)

// ReadTuplesHandler answers lfx.access_check.read_tuples with a user's
// direct tuples on one object type. It never logs the user or the results.
type ReadTuplesHandler struct {
	reader  contracts.UserTupleReader
	timeout time.Duration
	logger  *slog.Logger
}

// NewReadTuplesHandler builds the handler over reader.
func NewReadTuplesHandler(reader contracts.UserTupleReader, logger *slog.Logger) *ReadTuplesHandler {
	return &ReadTuplesHandler{
		reader:  reader,
		timeout: accessCheckTimeout,
		logger:  logging.WithComponent(logger, "read_tuples"),
	}
}

// HandleWithReply answers one request. The returned error marks the request
// failed for tracing; its text is fixed and carries no request data.
func (h *ReadTuplesHandler) HandleWithReply(ctx context.Context, data []byte, _ string, reply func([]byte) error) error {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	logger := logging.FromContext(ctx, h.logger)

	var req types.ReadTuplesRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.WarnContext(ctx, "Rejected read tuples request", "reason", "invalid JSON", "payload_bytes", len(data))
		return failReadTuples(reply, readTuplesInvalidPayload)
	}
	if req.User == "" || req.ObjectType == "" {
		logger.WarnContext(ctx, "Rejected read tuples request", "reason", "missing field",
			"has_user", req.User != "", "has_object_type", req.ObjectType != "")
		return failReadTuples(reply, readTuplesMissingFields)
	}
	if strings.Contains(req.ObjectType, ":") {
		logger.WarnContext(ctx, "Rejected read tuples request", "reason", "object_type contains ':'")
		return failReadTuples(reply, readTuplesInvalidType)
	}

	results, err := h.reader.ReadUserTuples(ctx, req.User, req.ObjectType)
	if err != nil {
		logging.LogError(logger, "Read tuples failed", err, "object_type", req.ObjectType)
		return failReadTuples(reply, readTuplesReadFailed)
	}
	if results == nil {
		results = []string{}
	}
	body, err := json.Marshal(types.ReadTuplesResponse{Results: results})
	if err != nil {
		logging.LogError(logger, "Read tuples reply could not be encoded", err)
		return failReadTuples(reply, readTuplesMarshalFailed)
	}
	if err := send(reply, body); err != nil {
		return err
	}
	logger.InfoContext(ctx, "Answered read tuples request", "object_type", req.ObjectType, "count", len(results))
	return nil
}

// failReadTuples sends the JSON error reply and returns text as the
// request's error, or the send error when the reply could not be sent.
func failReadTuples(reply func([]byte) error, text string) error {
	body, err := json.Marshal(types.ReadTuplesResponse{Error: text})
	if err != nil {
		return errors.New(text)
	}
	if err := send(reply, body); err != nil {
		return err
	}
	return errors.New(text)
}
