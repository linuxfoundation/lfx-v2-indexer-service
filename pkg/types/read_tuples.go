// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package types

// ReadTuplesRequest is the lfx.access_check.read_tuples request body.
type ReadTuplesRequest struct {
	User       string `json:"user"`
	ObjectType string `json:"object_type"`
}

// ReadTuplesResponse is the lfx.access_check.read_tuples reply body. Results
// has no omitempty: callers receive "results":null on an error reply and []
// when the user has no tuples, as fga-sync sends them.
type ReadTuplesResponse struct {
	Results []string `json:"results"`
	Error   string   `json:"error,omitempty"`
}
