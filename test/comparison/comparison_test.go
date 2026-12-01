// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

//go:build devcomparison

// Package comparison compares the indexer's access-check answers with the
// live service's for the same requests. See README.md.
package comparison

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/application"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fga"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// requestTimeout is what callers of the live subjects wait.
const requestTimeout = 15 * time.Second

// inputCase is one line of the COMPARISON_INPUT file.
type inputCase struct {
	Category string `json:"category"`
	// Subject is "check" or "read_tuples".
	Subject string `json:"subject"`
	Payload string `json:"payload"`
}

type tally struct{ match, mismatch int }

func TestCompareWithLiveService(t *testing.T) {
	path := os.Getenv("COMPARISON_INPUT")
	if path == "" {
		t.Skip("COMPARISON_INPUT is not set")
	}
	natsURL := os.Getenv("NATS_URL")
	require.NotEmpty(t, natsURL, "NATS_URL is required")
	require.NotContains(t, natsURL, ":4222", "use a local port other than 4222 for the dev port-forward")
	cases := readCases(t, path)

	nc, err := natsgo.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	check, readTuples := localHandlers(t)

	tallies := map[string]*tally{}
	for _, c := range cases {
		subject, local := constants.AccessCheckSubject, contracts.MessageHandlerWithReply(check)
		equal := sameCheckReply
		if c.Subject == "read_tuples" {
			subject, local, equal = constants.ReadTuplesSubject, readTuples, sameReadTuplesReply
		}
		live, err := nc.Request(subject, []byte(c.Payload), requestTimeout)
		require.NoError(t, err, "live request in category %q failed", c.Category)
		got := handle(t, local, subject, []byte(c.Payload))

		if tallies[c.Category] == nil {
			tallies[c.Category] = &tally{}
		}
		if equal(live.Data, got) {
			tallies[c.Category].match++
		} else {
			tallies[c.Category].mismatch++
		}
	}

	mismatches := 0
	for _, category := range slices.Sorted(maps.Keys(tallies)) {
		tl := tallies[category]
		t.Logf("%-24s match=%d mismatch=%d", category, tl.match, tl.mismatch)
		mismatches += tl.mismatch
	}
	require.Zero(t, mismatches, "the indexer answered some requests differently")
}

func readCases(t *testing.T, path string) []inputCase {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var cases []inputCase
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for n := 1; scanner.Scan(); n++ {
		if strings.TrimSpace(scanner.Text()) == "" {
			continue
		}
		var c inputCase
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &c), "input line %d is not a JSON case", n)
		require.Contains(t, []string{"check", "read_tuples"}, c.Subject, "input line %d has an unknown subject", n)
		require.NotEmpty(t, c.Category, "input line %d has no category", n)
		cases = append(cases, c)
	}
	require.NoError(t, scanner.Err())
	require.NotEmpty(t, cases, "COMPARISON_INPUT has no cases")
	return cases
}

// localHandlers builds the indexer's handlers against the OpenFGA store the
// OPENFGA_* variables name, with no cache, and waits until OpenFGA can be read
// and checked.
func localHandlers(t *testing.T) (*application.AccessCheckHandler, *application.ReadTuplesHandler) {
	t.Helper()
	cfg := fga.ConfigFromEnv()
	require.True(t, cfg.Enabled(), "OPENFGA_API_URL is required")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := fga.New(cfg, nil, logger)
	t.Cleanup(w.Close)
	checker, err := w.Checker()
	require.NoError(t, err)
	// Only a successful read and check prove OpenFGA is usable: if both sides
	// failed the same way, their replies would match without testing anything.
	// The store can be readable while checks fail, for example on a bad model.
	probe := []contracts.CheckRequest{{
		Key:      "probe",
		Object:   "project:comparison-store-probe",
		Relation: "viewer",
		User:     "user:comparison-store-probe",
	}}
	require.Eventually(t, func() bool {
		ctx := context.Background()
		if _, err := checker.ReadUserTuples(ctx, "user:comparison-store-probe", "project"); err != nil {
			return false
		}
		results, err := checker.BatchCheck(ctx, probe)
		return err == nil && len(results) == 1 && results[0].Err == nil
	}, 30*time.Second, 200*time.Millisecond, "OpenFGA could not be read and checked")
	return application.NewAccessCheckHandler(checker, nil, logger), application.NewReadTuplesHandler(checker, logger)
}

func handle(t *testing.T, h contracts.MessageHandlerWithReply, subject string, payload []byte) []byte {
	t.Helper()
	var reply []byte
	_ = h.HandleWithReply(context.Background(), payload, subject, func(b []byte) error {
		reply = b
		return nil
	})
	require.NotNil(t, reply, "the local handler sent no reply")
	return reply
}

// sameCheckReply compares replies as multisets of lines: the live service
// does not keep request order.
func sameCheckReply(live, local []byte) bool {
	a := strings.Split(string(live), "\n")
	b := strings.Split(string(local), "\n")
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// sameReadTuplesReply compares error text, null versus empty results, and
// results as multisets.
func sameReadTuplesReply(live, local []byte) bool {
	var a, b types.ReadTuplesResponse
	if json.Unmarshal(live, &a) != nil || json.Unmarshal(local, &b) != nil {
		return string(live) == string(local)
	}
	if a.Error != b.Error || (a.Results == nil) != (b.Results == nil) {
		return false
	}
	slices.Sort(a.Results)
	slices.Sort(b.Results)
	return slices.Equal(a.Results, b.Results)
}

// TestCompareFunctions keeps the comparison rules honest without a cluster.
func TestCompareFunctions(t *testing.T) {
	require.True(t, sameCheckReply([]byte("a\ttrue\nb\tfalse"), []byte("b\tfalse\na\ttrue")))
	require.False(t, sameCheckReply([]byte("a\ttrue"), []byte("a\tfalse")))
	require.False(t, sameCheckReply([]byte("a\ttrue\na\ttrue"), []byte("a\ttrue")), "duplicates count")
	require.True(t, sameReadTuplesReply([]byte(`{"results":["x","y"]}`), []byte(`{"results":["y","x"]}`)))
	require.False(t, sameReadTuplesReply([]byte(`{"results":null,"error":"e"}`), []byte(`{"results":[],"error":"e"}`)))
	require.False(t, sameReadTuplesReply([]byte(`{"results":[]}`), []byte(`{"results":null}`)))
}
