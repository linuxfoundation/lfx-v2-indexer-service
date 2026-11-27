// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fga

import (
	"context"
	"errors"
	"net/http"
	"testing"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
)

func checkRequest(object, relation, user string) contracts.CheckRequest {
	return contracts.CheckRequest{Key: tupleString(object, relation, user), Object: object, Relation: relation, User: user}
}

func TestCheckerBatchCheckMapsResultsInRequestOrder(t *testing.T) {
	m := &mockFGAClient{}
	checker := &Checker{client: m}
	requests := []contracts.CheckRequest{
		checkRequest("project:a", "viewer", "user:alice"),
		checkRequest("project:b", "viewer", "user:alice"),
		checkRequest("project:c", "viewer", "user:alice"),
		checkRequest("project:d", "viewer", "user:alice"),
	}
	result := map[string]openfga.BatchCheckSingleResult{
		"1": {Allowed: openfga.PtrBool(true)},
		"2": {Allowed: openfga.PtrBool(false)},
		"3": {Error: &openfga.CheckError{Message: openfga.PtrString("deadline exceeded")}},
	}
	m.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).
		Return(&openfga.BatchCheckResponse{Result: &result}, nil)

	results, err := checker.BatchCheck(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, results, 4)
	assert.Equal(t, contracts.CheckResult{Key: requests[0].Key, Allowed: true}, results[0])
	assert.Equal(t, contracts.CheckResult{Key: requests[1].Key, Allowed: false}, results[1])
	assert.Equal(t, requests[2].Key, results[2].Key)
	assert.Error(t, results[2].Err, "an item OpenFGA could not answer carries its own error")
	assert.False(t, results[2].Allowed)
	assert.ErrorIs(t, results[3].Err, errNoResult, "a missing result is an item error, not a dropped line")

	req := m.Calls[0].Arguments.Get(1).(client.ClientBatchCheckRequest)
	options := m.Calls[0].Arguments.Get(2).(client.BatchCheckOptions)
	require.Len(t, req.Checks, 4)
	assert.Equal(t, "1", req.Checks[0].CorrelationId)
	assert.Equal(t, "project:d", req.Checks[3].Object)
	require.NotNil(t, options.MaxParallelRequests)
	assert.Equal(t, batchCheckMaxParallelRequests, *options.MaxParallelRequests)
	assert.Nil(t, options.MaxBatchSize, "the SDK's default chunk size is used, as fga-sync does")
	assert.Nil(t, options.AuthorizationModelId, "the client's configured model applies")
}

func TestCheckerBatchCheckFailsWhenTheRequestFails(t *testing.T) {
	m := &mockFGAClient{}
	m.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("connection refused"))

	_, err := (&Checker{client: m}).BatchCheck(context.Background(), []contracts.CheckRequest{checkRequest("project:a", "viewer", "user:alice")})
	require.Error(t, err)
}

func TestCheckerErrorsDoNotCarryOpenFGAText(t *testing.T) {
	body := []byte(`{"code":"validation_error","message":"Invalid tuple 'project:p1#viewer@user:alice'"}`)
	httpReq, err := http.NewRequest(http.MethodPost, "http://openfga.invalid/stores/store/batch-check", nil)
	require.NoError(t, err)
	httpResp := &http.Response{StatusCode: http.StatusBadRequest, Request: httpReq, Header: http.Header{}}
	validation := openfga.NewFgaApiValidationError("BatchCheck", nil, httpResp, body, "store")
	require.Contains(t, validation.Error(), "alice", "the SDK error quotes the tuple")

	m := &mockFGAClient{}
	m.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).Return(nil, validation)
	m.On("Read", mock.Anything, mock.Anything, mock.Anything).Return((*client.ClientReadResponse)(nil), validation)
	checker := &Checker{client: m}

	_, err = checker.BatchCheck(context.Background(), []contracts.CheckRequest{checkRequest("project:p1", "viewer", "user:alice")})
	require.EqualError(t, err, "openfga batch check: validation error")
	_, err = checker.ReadUserTuples(context.Background(), "user:alice", "project")
	require.EqualError(t, err, "openfga read: validation error")

	m2 := &mockFGAClient{}
	m2.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).Return(nil, context.DeadlineExceeded)
	_, err = (&Checker{client: m2}).BatchCheck(context.Background(), []contracts.CheckRequest{checkRequest("project:p1", "viewer", "user:alice")})
	require.ErrorIs(t, err, context.DeadlineExceeded, "context errors stay matchable")

	item := map[string]openfga.BatchCheckSingleResult{"1": {Error: &openfga.CheckError{Message: openfga.PtrString("Invalid tuple 'project:p1#viewer@user:alice'")}}}
	m3 := &mockFGAClient{}
	m3.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).Return(&openfga.BatchCheckResponse{Result: &item}, nil)
	results, err := (&Checker{client: m3}).BatchCheck(context.Background(), []contracts.CheckRequest{checkRequest("project:p1", "viewer", "user:alice")})
	require.NoError(t, err)
	require.ErrorIs(t, results[0].Err, errCheckItem)
	assert.NotContains(t, results[0].Err.Error(), "alice")
}

func TestCheckerBatchCheckFailsOnEmptyResult(t *testing.T) {
	empty := map[string]openfga.BatchCheckSingleResult{}
	for name, resp := range map[string]*openfga.BatchCheckResponse{
		"nil response": nil,
		"nil result":   {},
		"empty result": {Result: &empty},
	} {
		t.Run(name, func(t *testing.T) {
			m := &mockFGAClient{}
			m.On("BatchCheck", mock.Anything, mock.Anything, mock.Anything).Return(resp, nil)

			_, err := (&Checker{client: m}).BatchCheck(context.Background(), []contracts.CheckRequest{checkRequest("project:a", "viewer", "user:alice")})
			require.Error(t, err, "fga-sync fails the whole request when OpenFGA returns no results")
		})
	}
}

func TestWriterCheckerWhenTurnedOff(t *testing.T) {
	w := New(Config{}, nil, logging.NewLogger(false))
	t.Cleanup(w.Close)

	checker, err := w.Checker()
	require.ErrorIs(t, err, contracts.ErrFGANotConfigured)
	assert.Nil(t, checker)
}

func TestWriterCheckerWhenConfigured(t *testing.T) {
	w := New(Config{APIURL: "http://127.0.0.1:1", StoreID: "store"}, nil, logging.NewLogger(false))
	t.Cleanup(w.Close)

	checker, err := w.Checker()
	require.NoError(t, err)
	assert.NotNil(t, checker)
}

func TestCheckerReadUserTuplesReadsEveryPage(t *testing.T) {
	m := &mockFGAClient{}
	tuple := func(object, relation, user string) openfga.Tuple {
		return openfga.Tuple{Key: openfga.TupleKey{Object: object, Relation: relation, User: user}}
	}
	m.On("Read", mock.Anything, mock.Anything, mock.MatchedBy(func(o client.ClientReadOptions) bool { return o.ContinuationToken == nil })).
		Return(&client.ClientReadResponse{
			Tuples:            []openfga.Tuple{tuple("project:a", "writer", "user:alice"), tuple("", "writer", "user:alice")},
			ContinuationToken: "next",
		}, nil).Once()
	m.On("Read", mock.Anything, mock.Anything, mock.MatchedBy(func(o client.ClientReadOptions) bool {
		return o.ContinuationToken != nil && *o.ContinuationToken == "next"
	})).Return(&client.ClientReadResponse{Tuples: []openfga.Tuple{tuple("project:b", "viewer", "user:alice")}}, nil).Once()

	results, err := (&Checker{client: m}).ReadUserTuples(context.Background(), "user:alice", "project")
	require.NoError(t, err)
	assert.Equal(t, []string{"project:a#writer@user:alice", "project:b#viewer@user:alice"}, results)

	req := m.Calls[0].Arguments.Get(1).(client.ClientReadRequest)
	assert.Equal(t, "user:alice", *req.User)
	assert.Equal(t, "project:", *req.Object)
	m.AssertExpectations(t)
}

func TestCheckerReadUserTuplesEmptyIsNotNil(t *testing.T) {
	m := &mockFGAClient{}
	m.On("Read", mock.Anything, mock.Anything, mock.Anything).Return(&client.ClientReadResponse{}, nil)

	results, err := (&Checker{client: m}).ReadUserTuples(context.Background(), "user:alice", "project")
	require.NoError(t, err)
	assert.NotNil(t, results, "an empty result must encode as [] like fga-sync's, not null")
	assert.Empty(t, results)
}

func TestNewHTTPClientPoolSizes(t *testing.T) {
	c := newHTTPClient()
	assert.Equal(t, httpTimeout, c.Timeout)
	_, traced := c.Transport.(*otelhttp.Transport)
	assert.True(t, traced, "requests stay traced")

	transport := newTransport()
	assert.Equal(t, 100, transport.MaxIdleConns)
	assert.Equal(t, 64, transport.MaxIdleConnsPerHost)
	assert.Equal(t, 64, transport.MaxConnsPerHost)
	assert.NotSame(t, http.DefaultTransport, transport)
	assert.Zero(t, http.DefaultTransport.(*http.Transport).MaxConnsPerHost, "the shared default is not modified")
}
