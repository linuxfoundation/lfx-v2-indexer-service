// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fga

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// batchCheckMaxParallelRequests caps the HTTP requests one BatchCheck fans
// out after the SDK chunks it, as lfx-v2-fga-sync does. With
// AccessCheckConcurrency handlers per pod this stays within
// httpMaxConnsPerHost.
const batchCheckMaxParallelRequests int32 = 4

// errNoResult marks a check OpenFGA returned no result for.
var errNoResult = errors.New("openfga returned no result for this check")

// errCheckItem marks a check OpenFGA could not answer.
var errCheckItem = errors.New("openfga could not answer this check")

// opaqueError reports an OpenFGA failure by class only. OpenFGA's error
// bodies quote the offending tuple, user included, and callers log these
// errors.
func opaqueError(op string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, ErrStoreNotResolved):
		return fmt.Errorf("openfga %s: %w", op, err)
	}
	var (
		validation openfga.FgaApiValidationError
		auth       openfga.FgaApiAuthenticationError
		notFound   openfga.FgaApiNotFoundError
		rateLimit  openfga.FgaApiRateLimitExceededError
		internal   openfga.FgaApiInternalError
		api        openfga.FgaApiError
	)
	class := "request failed"
	switch {
	case errors.As(err, &validation):
		class = "validation error"
	case errors.As(err, &auth):
		class = "authentication error"
	case errors.As(err, &notFound):
		class = "not found"
	case errors.As(err, &rateLimit):
		class = "rate limited"
	case errors.As(err, &internal):
		class = "internal error"
	case errors.As(err, &api):
		class = fmt.Sprintf("api error (HTTP %d)", api.ResponseStatusCode())
	}
	return fmt.Errorf("openfga %s: %s", op, class)
}

// Checker answers access checks and tuple reads through the Writer's OpenFGA
// client, so it shares the store the Writer resolves.
type Checker struct {
	client fgaClient
}

var (
	_ contracts.AccessChecker   = (*Checker)(nil)
	_ contracts.UserTupleReader = (*Checker)(nil)
)

// Checker returns a Checker that uses w's OpenFGA client, or w's
// contracts.ErrFGANotConfigured error when w is turned off.
func (w *Writer) Checker() (*Checker, error) {
	if w.disabled != nil {
		return nil, w.disabled
	}
	return &Checker{client: w.store.client}, nil
}

// BatchCheck returns one result per request, in request order. An item
// OpenFGA could not answer carries Err; the call itself fails only when the
// whole request does.
func (c *Checker) BatchCheck(ctx context.Context, requests []contracts.CheckRequest) ([]contracts.CheckResult, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	checks := make([]client.ClientBatchCheckItem, len(requests))
	for i, r := range requests {
		checks[i] = client.ClientBatchCheckItem{
			User:          r.User,
			Relation:      r.Relation,
			Object:        r.Object,
			CorrelationId: strconv.Itoa(i + 1),
		}
	}
	maxParallel := batchCheckMaxParallelRequests
	resp, err := c.client.BatchCheck(ctx,
		client.ClientBatchCheckRequest{Checks: checks},
		client.BatchCheckOptions{MaxParallelRequests: &maxParallel},
	)
	if err != nil {
		return nil, opaqueError("batch check", err)
	}
	if resp == nil || resp.Result == nil || len(*resp.Result) == 0 {
		return nil, errors.New("openfga batch check returned no results")
	}
	byID := *resp.Result
	results := make([]contracts.CheckResult, len(requests))
	for i, r := range requests {
		results[i] = contracts.CheckResult{Key: r.Key}
		single, ok := byID[checks[i].CorrelationId]
		switch {
		case !ok:
			results[i].Err = errNoResult
		case single.HasError():
			results[i].Err = errCheckItem
		default:
			results[i].Allowed = single.GetAllowed()
		}
	}
	return results, nil
}

// ReadUserTuples returns every direct tuple for user on objects of
// objectType, across all pages, as "<object>#<relation>@<user>". Tuples with
// an empty part are skipped, as fga-sync skips them.
func (c *Checker) ReadUserTuples(ctx context.Context, user, objectType string) ([]string, error) {
	req := client.ClientReadRequest{
		User:   openfga.PtrString(user),
		Object: openfga.PtrString(objectType + ":"),
	}
	options := client.ClientReadOptions{}
	results := make([]string, 0)
	for {
		resp, err := c.client.Read(ctx, req, options)
		if err != nil {
			return nil, opaqueError("read", err)
		}
		for _, t := range resp.Tuples {
			if t.Key.Object == "" || t.Key.Relation == "" || t.Key.User == "" {
				continue
			}
			results = append(results, tupleString(t.Key.Object, t.Key.Relation, t.Key.User))
		}
		if resp.ContinuationToken == "" {
			return results, nil
		}
		options.ContinuationToken = openfga.PtrString(resp.ContinuationToken)
	}
}
