// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// maxCheckLineBytes must equal fga-sync's maxRelationKeyBytes: callers see
// the same rejections whichever service answers.
const maxCheckLineBytes = 1024

// openfgaWhitespace is the set OpenFGA's `\s` matches (Go RE2): narrower than
// unicode.IsSpace, which would also reject vertical tab and Unicode spaces
// that OpenFGA accepts.
const openfgaWhitespace = "\t\n\f\r "

// parseCheckRequests parses a newline-separated list of
// "<object>#<relation>@<user>" lines, skipping empty lines. One invalid line
// fails the whole request, as OpenFGA fails a whole batch check on one
// invalid item. Errors never include the line.
func parseCheckRequests(payload []byte) ([]contracts.CheckRequest, error) {
	requests := make([]contracts.CheckRequest, 0)
	for _, line := range bytes.Split(payload, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		request, err := parseCheckRequest(line)
		if err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, nil
}

func parseCheckRequest(line []byte) (contracts.CheckRequest, error) {
	if len(line) > maxCheckLineBytes {
		return contracts.CheckRequest{}, fmt.Errorf("invalid check request: line is %d bytes, limit is %d", len(line), maxCheckLineBytes)
	}
	objectRelation, user, found := bytes.Cut(line, []byte("@"))
	if !found {
		return contracts.CheckRequest{}, errors.New("invalid check request: missing @")
	}
	object, relation, found := bytes.Cut(objectRelation, []byte("#"))
	if !found {
		return contracts.CheckRequest{}, errors.New("invalid check request: missing #")
	}

	request := contracts.CheckRequest{
		Key:      string(line),
		Object:   string(object),
		Relation: string(relation),
		User:     string(user),
	}
	if err := validateCheckField("object", request.Object, 2, 256, openfgaWhitespace); err != nil {
		return contracts.CheckRequest{}, err
	}
	if err := validateCheckField("relation", request.Relation, 1, 50, openfgaWhitespace+":#@"); err != nil {
		return contracts.CheckRequest{}, err
	}
	if err := validateCheckField("user", request.User, 2, 512, openfgaWhitespace); err != nil {
		return contracts.CheckRequest{}, err
	}
	return request, nil
}

// validateCheckField applies one OpenFGA CheckRequestTupleKey field rule
// (openfga/api openfga_service.proto): a length in characters, as OpenFGA's
// regular expressions count, and characters the field may not contain. The
// limits must equal OpenFGA's; stricter ones would reject checks OpenFGA
// answers today.
func validateCheckField(name, value string, minChars, maxChars int, disallowed string) error {
	if n := utf8.RuneCountInString(value); n < minChars || n > maxChars {
		return fmt.Errorf("invalid check request: %s is %d characters, allowed %d-%d", name, n, minChars, maxChars)
	}
	if strings.ContainsAny(value, disallowed) {
		return fmt.Errorf("invalid check request: %s contains a disallowed character", name)
	}
	return nil
}
