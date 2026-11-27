// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

// accessCheckTimeout bounds one access-check or read-tuples request. Callers
// wait 15 s, so it must stay below that.
const accessCheckTimeout = 10 * time.Second

// cacheLookupBudget bounds the marker read and the cache lookup of one
// request. Every line not resolved by then is answered by OpenFGA, so a slow
// cache costs at most this much of the request deadline.
const cacheLookupBudget = time.Second

// Reply bodies of lfx.access_check.request. Callers match them verbatim.
const (
	replyExtractFailed = "failed to extract check requests"
	replyNoRequests    = "no check requests found"
	replyCheckFailed   = "failed to check relationship"
)

// AccessCheckHandler answers lfx.access_check.request: one
// "<object>#<relation>@<user>" line per check in, one "<line>\t<true|false>"
// line per check out. It never logs request or reply lines, which carry
// usernames.
type AccessCheckHandler struct {
	checker      contracts.AccessChecker
	cache        contracts.FGACache
	timeout      time.Duration
	lookupBudget time.Duration
	logger       *slog.Logger
}

// NewAccessCheckHandler builds the handler over checker. A nil cache sends
// every line to OpenFGA.
func NewAccessCheckHandler(checker contracts.AccessChecker, cache contracts.FGACache, logger *slog.Logger) *AccessCheckHandler {
	return &AccessCheckHandler{
		checker:      checker,
		cache:        cache,
		timeout:      accessCheckTimeout,
		lookupBudget: cacheLookupBudget,
		logger:       logging.WithComponent(logger, "access_check"),
	}
}

// HandleWithReply answers one request. The returned error marks the request
// failed for tracing; its text is fixed and carries no request data.
func (h *AccessCheckHandler) HandleWithReply(ctx context.Context, data []byte, _ string, reply func([]byte) error) error {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	logger := logging.FromContext(ctx, h.logger)

	requests, err := parseCheckRequests(data)
	if err != nil {
		logger.WarnContext(ctx, "Rejected access check request", "error", err.Error(), "payload_bytes", len(data))
		return failWith(reply, replyExtractFailed)
	}
	if len(requests) == 0 {
		logger.WarnContext(ctx, "Access check request has no checks")
		return send(reply, []byte(replyNoRequests))
	}

	marker, cached, markerRead := h.lookup(ctx, requests)
	results, hits, checked, err := h.checkMisses(ctx, requests, cached)
	if err != nil {
		logging.LogError(logger, "Access check failed", err, "checks", len(requests))
		return failWith(reply, replyCheckFailed)
	}

	body, allowed, itemErrors := formatCheckReply(results)
	if err := send(reply, body); err != nil {
		return err
	}
	logger.InfoContext(ctx, "Answered access check request",
		"checks", len(results), "allowed", allowed, "item_errors", itemErrors,
		"cache_hits", hits)
	if markerRead {
		h.writeBack(ctx, checked, marker)
	}
	return nil
}

// lookup returns the cached answers for requests, keyed by relation key, and
// whether the marker was read. Any cache error leaves every line to OpenFGA;
// the cache logs and counts its own failures.
func (h *AccessCheckHandler) lookup(ctx context.Context, requests []contracts.CheckRequest) (contracts.InvalidationMarker, map[string]bool, bool) {
	if h.cache == nil {
		return contracts.InvalidationMarker{}, nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, h.lookupBudget)
	defer cancel()
	marker, err := h.cache.CurrentMarker(ctx)
	if err != nil {
		return contracts.InvalidationMarker{}, nil, false
	}
	seen := make(map[string]struct{}, len(requests))
	keys := make([]string, 0, len(requests))
	for _, r := range requests {
		key := r.RelationKey()
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	cached, err := h.cache.Get(ctx, keys, marker)
	if err != nil {
		return marker, nil, true
	}
	return marker, cached, true
}

// checkMisses answers from cached where it can and asks OpenFGA for the rest.
// It returns every result in request order, the number of lines the cache
// answered, and OpenFGA's error-free answers keyed by relation key.
func (h *AccessCheckHandler) checkMisses(
	ctx context.Context, requests []contracts.CheckRequest, cached map[string]bool,
) (results []contracts.CheckResult, hits int, checked map[string]bool, err error) {
	results = make([]contracts.CheckResult, len(requests))
	var misses []contracts.CheckRequest
	var missAt []int
	for i, r := range requests {
		if allowed, ok := cached[r.RelationKey()]; ok {
			results[i] = contracts.CheckResult{Key: r.Key, Allowed: allowed}
			hits++
			continue
		}
		misses = append(misses, r)
		missAt = append(missAt, i)
	}
	if len(misses) == 0 {
		return results, hits, nil, nil
	}
	answers, err := h.checker.BatchCheck(ctx, misses)
	if err != nil {
		return nil, 0, nil, err
	}
	checked = make(map[string]bool, len(answers))
	for j, r := range answers {
		results[missAt[j]] = r
		if r.Err == nil {
			checked[misses[j].RelationKey()] = r.Allowed
		}
	}
	return results, hits, checked, nil
}

// writeBack caches OpenFGA's answers after the reply was sent. The cache
// bounds the write by its own timeout, so it does not borrow from the request
// deadline, and logs and counts its own failures.
func (h *AccessCheckHandler) writeBack(ctx context.Context, checked map[string]bool, marker contracts.InvalidationMarker) {
	if len(checked) == 0 {
		return
	}
	_ = h.cache.Set(context.WithoutCancel(ctx), checked, marker)
}

// formatCheckReply renders results in request order without a trailing
// newline, as fga-sync does. An item OpenFGA could not answer is denied.
func formatCheckReply(results []contracts.CheckResult) (body []byte, allowed, itemErrors int) {
	body = make([]byte, 0, 80*len(results))
	for i, r := range results {
		if i > 0 {
			body = append(body, '\n')
		}
		body = append(body, r.Key...)
		switch {
		case r.Err != nil:
			itemErrors++
			body = append(body, "\tfalse"...)
		case r.Allowed:
			allowed++
			body = append(body, "\ttrue"...)
		default:
			body = append(body, "\tfalse"...)
		}
	}
	return body, allowed, itemErrors
}

// failWith sends text as the reply and returns it as the request's error,
// or the send error when the reply could not be sent.
func failWith(reply func([]byte) error, text string) error {
	if err := send(reply, []byte(text)); err != nil {
		return err
	}
	return errors.New(text)
}

// send replies when the caller supplied a reply subject.
func send(reply func([]byte) error, body []byte) error {
	if reply == nil {
		return nil
	}
	return reply(body)
}
