// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package contracts

import "context"

// CheckRequest is one "<object>#<relation>@<user>" line of an access-check
// request, already validated. Key is the line as sent, echoed in the reply.
type CheckRequest struct {
	Key      string
	Object   string
	Relation string
	User     string
}

// RelationKey returns the FGA cache key input. It is built from the parts, as
// lfx-v2-fga-sync builds it, so both services read and write the same entry.
func (r CheckRequest) RelationKey() string {
	return r.Object + "#" + r.Relation + "@" + r.User
}

// CheckResult is OpenFGA's answer for one CheckRequest. Err is set when
// OpenFGA could not answer that item; such a result must not be cached.
type CheckResult struct {
	Key     string
	Allowed bool
	Err     error
}

// AccessChecker answers access checks against the platform OpenFGA store and
// the authorization model this replica is configured with.
type AccessChecker interface {
	// BatchCheck returns one result per request, in request order.
	BatchCheck(ctx context.Context, requests []CheckRequest) ([]CheckResult, error)
}

// UserTupleReader reads a user's direct tuples on one object type.
type UserTupleReader interface {
	// ReadUserTuples returns every direct tuple for user on objects of
	// objectType, as "<object>#<relation>@<user>" strings, across all pages.
	ReadUserTuples(ctx context.Context, user, objectType string) ([]string, error)
}
