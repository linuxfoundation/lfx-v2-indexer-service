// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package application

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
)

func TestParseCheckRequests(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    []string
		wantErr bool
	}{
		{name: "single request", payload: "project:123#writer@user:456", want: []string{"project:123#writer@user:456"}},
		{name: "two requests", payload: "project:123#writer@user:456\nproject:789#viewer@user:456", want: []string{"project:123#writer@user:456", "project:789#viewer@user:456"}},
		{name: "empty lines skipped", payload: "project:123#writer@user:456\n\nproject:789#viewer@user:456\n", want: []string{"project:123#writer@user:456", "project:789#viewer@user:456"}},
		{name: "duplicates kept", payload: "project:1#viewer@user:a\nproject:1#viewer@user:a", want: []string{"project:1#viewer@user:a", "project:1#viewer@user:a"}},
		{name: "missing @", payload: "project:123#writeruser:456", wantErr: true},
		{name: "missing #", payload: "project:123writer@user:456", wantErr: true},
		{name: "one invalid line fails the request", payload: "project:123#writer@user:456\nbad", wantErr: true},
		{name: "empty payload", payload: "", want: []string{}},
		{name: "only newlines", payload: "\n\n\n", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests, err := parseCheckRequests([]byte(tt.payload))
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, requests)
				return
			}
			require.NoError(t, err)
			keys := make([]string, 0, len(requests))
			for _, r := range requests {
				keys = append(keys, r.Key)
			}
			assert.Equal(t, tt.want, keys)
		})
	}
}

func TestParseCheckRequestFields(t *testing.T) {
	request, err := parseCheckRequest([]byte("project:p1#viewer@user:a@b"))
	require.NoError(t, err)
	assert.Equal(t, contracts.CheckRequest{Key: "project:p1#viewer@user:a@b", Object: "project:p1", Relation: "viewer", User: "user:a@b"}, request)
}

func TestParseCheckRequestLimits(t *testing.T) {
	line := func(object, relation, user string) string {
		return object + "#" + relation + "@" + user
	}
	pad := func(prefix string, r rune, chars int) string {
		return prefix + strings.Repeat(string(r), chars-len([]rune(prefix)))
	}

	tests := []struct {
		name    string
		line    string
		wantErr bool
	}{
		{name: "object at 256 characters", line: line(pad("project:", 'a', 256), "viewer", "user:u1")},
		{name: "object at 257 characters", line: line(pad("project:", 'a', 257), "viewer", "user:u1"), wantErr: true},
		{name: "object of multi-byte characters at 256", line: line(pad("project:", 'é', 256), "viewer", "user:u1")},
		{name: "object of multi-byte characters at 257", line: line(pad("project:", 'é', 257), "viewer", "user:u1"), wantErr: true},
		{name: "object at 2 characters", line: line("pj", "viewer", "user:u1")},
		{name: "object of 1 character", line: line("p", "viewer", "user:u1"), wantErr: true},
		{name: "relation at 50 characters", line: line("project:p1", strings.Repeat("r", 50), "user:u1")},
		{name: "relation at 51 characters", line: line("project:p1", strings.Repeat("r", 51), "user:u1"), wantErr: true},
		{name: "relation of multi-byte characters at 50", line: line("project:p1", strings.Repeat("é", 50), "user:u1")},
		{name: "relation of multi-byte characters at 51", line: line("project:p1", strings.Repeat("é", 51), "user:u1"), wantErr: true},
		{name: "relation at 1 character", line: line("project:p1", "r", "user:u1")},
		{name: "empty relation", line: line("project:p1", "", "user:u1"), wantErr: true},
		{name: "relation containing a colon", line: line("project:p1", "view:er", "user:u1"), wantErr: true},
		{name: "relation containing a hash", line: line("project:p1", "view#er", "user:u1"), wantErr: true},
		{name: "space in relation", line: line("project:p1", "view er", "user:u1"), wantErr: true},
		{name: "form feed in relation", line: line("project:p1", "view\fer", "user:u1"), wantErr: true},
		{name: "carriage return in relation", line: line("project:p1", "viewer\r", "user:u1"), wantErr: true},
		{name: "user at 2 characters", line: line("project:p1", "viewer", "u1")},
		{name: "tab in user", line: line("project:p1", "viewer", "user:u\t1"), wantErr: true},
		{name: "tab in object", line: line("project:p\t1", "viewer", "user:u1"), wantErr: true},
		{name: "user at 512 characters", line: line("project:p1", "viewer", pad("user:", 'u', 512))},
		{name: "user at 513 characters", line: line("project:p1", "viewer", pad("user:", 'u', 513)), wantErr: true},
		{name: "user of 512 multi-byte characters is over the line byte limit", line: line("project:p1", "viewer", pad("user:", 'é', 512)), wantErr: true},
		{name: "user of multi-byte characters within the line byte limit", line: line("project:p1", "viewer", pad("user:", 'é', 400))},
		{name: "user of 1 character", line: line("project:p1", "viewer", "u"), wantErr: true},
		{name: "user containing @ is kept whole", line: line("project:p1", "viewer", "user:a@b")},
		// 256 + 1 + 7 + 1 + 5 + 377*2 = 1024 bytes; every field is within its character limit.
		{name: "line of exactly 1024 bytes", line: line(pad("project:", 'a', 256), "viewers", "user:"+strings.Repeat("é", 377))},
		// 256 + 1 + 6 + 1 + 5 + 378*2 = 1025 bytes.
		{name: "line of 1025 bytes", line: line(pad("project:", 'a', 256), "viewer", "user:"+strings.Repeat("é", 378)), wantErr: true},
		{
			name:    "4-byte characters within every field limit but over 1024 bytes",
			line:    line(pad("project:", '😀', 256), strings.Repeat("😀", 50), pad("user:", '😀', 512)),
			wantErr: true,
		},
		{name: "space in object", line: line("project:p 1", "viewer", "user:u1"), wantErr: true},
		{name: "tab in relation", line: line("project:p1", "viewer\tx", "user:u1"), wantErr: true},
		{name: "form feed in user", line: line("project:p1", "viewer", "user:u\f1"), wantErr: true},
		{name: "carriage return in user", line: line("project:p1", "viewer", "user:u1\r"), wantErr: true},
		{name: "vertical tab in object is accepted, as OpenFGA does", line: line("project:p\v1", "viewer", "user:u1")},
		{name: "no-break space in user is accepted, as OpenFGA does", line: line("project:p1", "viewer", "user:u\u00a01")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseCheckRequest([]byte(tt.line))
			if tt.wantErr {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), tt.line, "error must not echo the line")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// The first @ ends the relation and the first # ends the object, as in
// fga-sync, so both services split a line into the same fields.
func TestParseCheckRequestSplitsOnTheFirstSeparators(t *testing.T) {
	request, err := parseCheckRequest([]byte("project:p1#view@er@user:u1"))
	require.NoError(t, err)
	assert.Equal(t, "view", request.Relation)
	assert.Equal(t, "er@user:u1", request.User)

	_, err = parseCheckRequest([]byte("proj#ect:p1#viewer@user:u1"))
	require.Error(t, err, "the relation then contains : and #")
}

// Every key read or written for an accepted line stays under half of the NATS
// server's default 4096-byte control-line limit, even for a direct get, whose
// subject carries the key.
func TestCacheKeyBoundForLongestAcceptedLine(t *testing.T) {
	const maxKeyBytes = 1670 // "rel." + model ID + "." + unpadded base32 of maxCheckLineBytes
	require.Equal(t, fgacache.MaxRelationKeyBytes, maxCheckLineBytes, "the write path seeds only keys an access check accepts")
	directGetPrefix := "$JS.API.DIRECT.GET.KV_fga-sync-cache."
	lines := map[string]string{
		"longest ASCII line": "project:" + strings.Repeat("a", 248) + "#" + strings.Repeat("r", 50) +
			"@user:" + strings.Repeat("u", 507),
		"1024-byte line of multi-byte characters": "project:" + strings.Repeat("a", 248) + "#viewers@user:" +
			strings.Repeat("é", 377),
	}
	for name, l := range lines {
		t.Run(name, func(t *testing.T) {
			request, err := parseCheckRequest([]byte(l))
			require.NoError(t, err, "line must be accepted")
			key := fgacache.CacheKey(testModelID, request.RelationKey())
			assert.LessOrEqual(t, len(key), maxKeyBytes)
			assert.Less(t, len(directGetPrefix+key), 4096/2)
		})
	}
}

func TestParseCheckRequestErrorsDoNotEchoLine(t *testing.T) {
	for _, l := range []string{"project:p1-viewer-user:u1", "project:p1viewer@user:u1"} {
		_, err := parseCheckRequest([]byte(l))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), l)
	}
}
