// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
)

// These cases are ported from lfx-v2-fga-sync's fga_invalidation_test.go and
// fga_model_graph_test.go. Both services write scoped markers into the same
// bucket, so the planner must agree with fga-sync's case for case.

// ── Model fixtures ───────────────────────────────────────────────────────────

// parseModelDSL converts OpenFGA DSL into the SDK model OpenFGA returns.
func parseModelDSL(t *testing.T, dsl string) *openfga.AuthorizationModel {
	t.Helper()
	modelJSON, err := transformer.TransformDSLToJSON(dsl)
	require.NoError(t, err)
	var model openfga.AuthorizationModel
	require.NoError(t, json.Unmarshal([]byte(modelJSON), &model))
	return &model
}

func graphFromDSL(t *testing.T, dsl string) *modelGraph {
	t.Helper()
	g, err := newModelGraph(parseModelDSL(t, dsl))
	require.NoError(t, err)
	return g
}

// platformGraph is the graph for testdata/model.fga, a byte-identical copy of
// lfx-v2-fga-sync's snapshot of the platform model. The closures below were
// derived by hand from that file.
func platformGraph(t *testing.T) *modelGraph {
	t.Helper()
	data, err := os.ReadFile("testdata/model.fga")
	require.NoError(t, err)
	return graphFromDSL(t, string(data))
}

// ── Bucket wrapper ───────────────────────────────────────────────────────────

// scopedWriteKV wraps a real bucket so a test can fail or stall chosen reads
// and writes, and see which keys were written and in what order.
type scopedWriteKV struct {
	jetstream.KeyValue
	failGet func(key string) error
	failPut func(key string) error
	// hangGet and hangPut block the call until its context ends, like a NATS
	// request that exhausts its deadline.
	hangGet func(key string) bool
	hangPut func(key string) bool
	// afterGet runs after a Get has read the bucket and before the caller
	// sees the result, so a test can land another replica's write between a
	// read and the conditional write that follows it.
	afterGet func(key string)

	gets    atomic.Int64
	mu      sync.Mutex
	getKeys []string
	writes  []string
}

func (w *scopedWriteKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	w.gets.Add(1)
	w.mu.Lock()
	w.getKeys = append(w.getKeys, key)
	w.mu.Unlock()
	if w.hangGet != nil && w.hangGet(key) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if w.failGet != nil {
		if err := w.failGet(key); err != nil {
			return nil, err
		}
	}
	entry, err := w.KeyValue.Get(ctx, key)
	if w.afterGet != nil {
		w.afterGet(key)
	}
	return entry, err
}

func (w *scopedWriteKV) beforeWrite(ctx context.Context, key string) error {
	if w.hangPut != nil && w.hangPut(key) {
		<-ctx.Done()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.failPut != nil {
		return w.failPut(key)
	}
	return nil
}

func (w *scopedWriteKV) recordWrite(key string, err error) {
	if err != nil {
		return
	}
	w.mu.Lock()
	w.writes = append(w.writes, key)
	w.mu.Unlock()
}

func (w *scopedWriteKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	if err := w.beforeWrite(ctx, key); err != nil {
		return 0, err
	}
	rev, err := w.KeyValue.Put(ctx, key, value)
	w.recordWrite(key, err)
	return rev, err
}

func (w *scopedWriteKV) PutString(ctx context.Context, key, value string) (uint64, error) {
	return w.Put(ctx, key, []byte(value))
}

func (w *scopedWriteKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if err := w.beforeWrite(ctx, key); err != nil {
		return 0, err
	}
	rev, err := w.KeyValue.Create(ctx, key, value, opts...)
	w.recordWrite(key, err)
	return rev, err
}

func (w *scopedWriteKV) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	if err := w.beforeWrite(ctx, key); err != nil {
		return 0, err
	}
	rev, err := w.KeyValue.Update(ctx, key, value, revision)
	w.recordWrite(key, err)
	return rev, err
}

// writeOrder returns every successful write in the order it happened.
func (w *scopedWriteKV) writeOrder() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.writes...)
}

// writtenKeys returns the distinct keys written, sorted.
func (w *scopedWriteKV) writtenKeys() []string {
	seen := make(map[string]struct{})
	for _, k := range w.writeOrder() {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (w *scopedWriteKV) written(key string) bool {
	for _, k := range w.writeOrder() {
		if k == key {
			return true
		}
	}
	return false
}

func (w *scopedWriteKV) readKey(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range w.getKeys {
		if k == key {
			return true
		}
	}
	return false
}

func (w *scopedWriteKV) resetWrites() {
	w.mu.Lock()
	w.writes = nil
	w.mu.Unlock()
}

// newScopedWriteStore returns a store on embedded NATS whose bucket is
// wrapped, plus the wrapper.
func newScopedWriteStore(t *testing.T, modelID string) (*natsKVStore, *scopedWriteKV) {
	t.Helper()
	c, kv := newScopedStore(t, modelID)
	w := &scopedWriteKV{KeyValue: kv}
	c.kv = w
	return c, w
}

// applyPlan and invalidateRefs apply an invalidation with no marker read
// before it, for tests that only look at which keys were written.
func applyPlan(ctx context.Context, c *natsKVStore, plan invalidationPlan) error {
	_, _, err := c.applyInvalidation(ctx, plan, contracts.InvalidationMarker{})
	return err
}

func invalidateRefs(ctx context.Context, c *natsKVStore, graph *modelGraph, tuples []tupleRef) error {
	_, _, err := c.invalidateTuples(ctx, graph, tuples, contracts.InvalidationMarker{})
	return err
}

func setModelMarker(t *testing.T, w *scopedWriteKV, modelID string) {
	t.Helper()
	_, err := w.KeyValue.Put(testContext(t), ModelMarkerKey, []byte(modelID))
	require.NoError(t, err)
}

func modelMarkerValue(t *testing.T, w *scopedWriteKV) string {
	t.Helper()
	entry, err := w.KeyValue.Get(testContext(t), ModelMarkerKey)
	require.NoError(t, err)
	return string(entry.Value())
}

func b32(s string) string { return cacheKeyEncoder.EncodeToString([]byte(s)) }

// ── Marker keys ──────────────────────────────────────────────────────────────

// The planner's keys must be the exact keys Get reads, so the expectations
// are built from the read path's own key helpers as well as spelled out.
func TestInvalidationPlan_MarkerKeysMatchTheReadPath(t *testing.T) {
	plan := invalidationPlan{
		types: []string{"b", "a"},
		users: []userMarker{{typ: "c", user: "user:x"}},
	}
	assert.Equal(t, []string{TypeMarkerKey("b"), TypeMarkerKey("a"), UserMarkerKey("c", "user:x")}, plan.markerKeys(),
		"type markers then user markers, in plan order")
	assert.Equal(t, []string{"inv.t.b", "inv.t.a", "inv.u.c." + b32("user:x")}, plan.markerKeys())

	t.Run("every key a scoped relation key is checked against can be written", func(t *testing.T) {
		relationKey := RelationKey("meeting:m1", "viewer", "user:a")
		plan := invalidationPlan{
			types: []string{"meeting"},
			users: []userMarker{{typ: "meeting", user: "user:a"}},
		}
		assert.ElementsMatch(t, markerKeysFor(relationKey), plan.markerKeys())
	})
}

// ── Plan building ────────────────────────────────────────────────────────────

func usersFor(user string, types ...string) []userMarker {
	out := make([]userMarker, 0, len(types))
	for _, typ := range types {
		out = append(out, userMarker{typ: typ, user: user})
	}
	return sortedUserMarkers(out)
}

func sortedUserMarkers(in []userMarker) []userMarker {
	out := append([]userMarker(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].typ != out[j].typ {
			return out[i].typ < out[j].typ
		}
		return out[i].user < out[j].user
	})
	return out
}

// assertTeamMemberPlan checks the plan for user:a joining team:t1. The closure
// is large, so it asserts the plan's shape rather than every type.
func assertTeamMemberPlan(t *testing.T, plan invalidationPlan) {
	t.Helper()
	require.False(t, plan.global)
	assert.Empty(t, plan.types, "a user subject must not produce type markers")
	byType := make(map[string]bool)
	for _, m := range plan.users {
		assert.Equal(t, "user:a", m.user)
		byType[m.typ] = true
	}
	for _, typ := range []string{"team", "project", "committee", "meeting", "vote", "survey", "b2b_org", "project_application"} {
		assert.True(t, byType[typ], "expected a marker for %s", typ)
	}
	for _, typ := range []string{"mentorship_approver_team", "user"} {
		assert.False(t, byType[typ], "did not expect a marker for %s", typ)
	}
}

func participantsOf(object string, n int) []tupleRef {
	refs := make([]tupleRef, 0, n)
	for i := 0; i < n; i++ {
		refs = append(refs, tupleRef{user: fmt.Sprintf("user:u%d", i), relation: "participant", object: object})
	}
	return refs
}

func TestPlanInvalidation_PlatformModel(t *testing.T) {
	g := platformGraph(t)

	tests := []struct {
		name   string
		tuples []tupleRef
		// want is compared exactly unless assertPlan is set, which is used
		// for closures too large to list.
		want       invalidationPlan
		assertPlan func(t *testing.T, got invalidationPlan)
	}{
		{
			name:   "user subject scopes to that user on the affected types",
			tuples: []tupleRef{{user: "user:a", relation: "participant", object: "meeting:m1"}},
			want: invalidationPlan{users: []userMarker{
				{typ: "meeting", user: "user:a"},
				{typ: "meeting_attachment", user: "user:a"},
			}},
		},
		{
			name:   "a delete of the same tuple plans identically",
			tuples: []tupleRef{{user: "user:a", relation: "participant", object: "meeting:m9"}},
			want: invalidationPlan{users: []userMarker{
				{typ: "meeting", user: "user:a"},
				{typ: "meeting_attachment", user: "user:a"},
			}},
		},
		{
			name:   "vote participant never touches meetings",
			tuples: []tupleRef{{user: "user:a", relation: "participant", object: "vote:v1"}},
			want:   invalidationPlan{users: []userMarker{{typ: "vote", user: "user:a"}}},
		},
		{
			name:   "wildcard subject scopes to types, not users",
			tuples: []tupleRef{{user: "user:*", relation: "viewer", object: "meeting:m1"}},
			want:   invalidationPlan{types: []string{"meeting"}},
		},
		{
			name:   "object subject (parent link) scopes to types",
			tuples: []tupleRef{{user: "project:p1", relation: "parent", object: "project:p2"}},
			assertPlan: func(t *testing.T, got invalidationPlan) {
				assert.False(t, got.global)
				assert.Empty(t, got.users)
				assert.Contains(t, got.types, "project")
				assert.Contains(t, got.types, "meeting")
				assert.Contains(t, got.types, "mentorship_task")
				assert.NotContains(t, got.types, "team")
				assert.NotContains(t, got.types, "b2b_org")
			},
		},
		{
			name:   "userset subject scopes to types",
			tuples: []tupleRef{{user: "team:t1#member", relation: "auditor", object: "project:p1"}},
			assertPlan: func(t *testing.T, got invalidationPlan) {
				assert.False(t, got.global)
				assert.Empty(t, got.users)
				assert.Contains(t, got.types, "project")
				assert.Contains(t, got.types, "committee")
				assert.Contains(t, got.types, "vote")
				assert.NotContains(t, got.types, "b2b_org")
				assert.NotContains(t, got.types, "team")
			},
		},
		{
			name:       "user added to a team reaches every type granting to team members",
			tuples:     []tupleRef{{user: "user:a", relation: "member", object: "team:t1"}},
			assertPlan: assertTeamMemberPlan,
		},
		{
			name:   "committee writer removal reaches inheriting types for that user only",
			tuples: []tupleRef{{user: "user:a", relation: "writer", object: "committee:c1"}},
			want: invalidationPlan{users: usersFor("user:a",
				"committee", "committee_application", "committee_invite", "groupsio_mailing_list",
				"meeting", "meeting_attachment", "past_meeting", "past_meeting_attachment",
				"survey", "survey_response", "v1_meeting", "v1_past_meeting", "vote", "vote_response")},
		},
		{
			name: "a type marker from one tuple covers user markers for that type from another",
			tuples: []tupleRef{
				{user: "user:a", relation: "participant", object: "meeting:m1"},
				{user: "user:*", relation: "viewer", object: "meeting:m1"},
			},
			want: invalidationPlan{
				types: []string{"meeting"},
				users: []userMarker{{typ: "meeting_attachment", user: "user:a"}},
			},
		},
		{
			name: "the same user and relation on many objects collapses to one marker set",
			tuples: []tupleRef{
				{user: "user:a", relation: "participant", object: "meeting:m1"},
				{user: "user:a", relation: "participant", object: "meeting:m2"},
				{user: "user:a", relation: "participant", object: "meeting:m3"},
			},
			want: invalidationPlan{users: []userMarker{
				{typ: "meeting", user: "user:a"},
				{typ: "meeting_attachment", user: "user:a"},
			}},
		},
		{
			name: "different users get their own markers",
			tuples: []tupleRef{
				{user: "user:b", relation: "participant", object: "vote:v1"},
				{user: "user:a", relation: "participant", object: "vote:v1"},
			},
			want: invalidationPlan{users: []userMarker{
				{typ: "vote", user: "user:a"},
				{typ: "vote", user: "user:b"},
			}},
		},
		{
			// 16 users x 2 types = 32 markers.
			name:   "user markers right at the cap stay scoped",
			tuples: participantsOf("meeting:m1", 16),
			want: invalidationPlan{users: func() []userMarker {
				var out []userMarker
				for _, typ := range []string{"meeting", "meeting_attachment"} {
					for i := 0; i < 16; i++ {
						out = append(out, userMarker{typ: typ, user: fmt.Sprintf("user:u%d", i)})
					}
				}
				return sortedUserMarkers(out)
			}()},
		},
		{
			name:   "user markers over the cap fold into type markers",
			tuples: participantsOf("meeting:m1", 17), // 34 markers
			want:   invalidationPlan{types: []string{"meeting", "meeting_attachment"}},
		},
		{
			name:   "a large batch folds into the same type markers",
			tuples: participantsOf("meeting:m1", 100),
			want:   invalidationPlan{types: []string{"meeting", "meeting_attachment"}},
		},
		{name: "no tuples is global", tuples: nil, want: globalPlan()},
		{
			name:   "unknown object type is global",
			tuples: []tupleRef{{user: "user:a", relation: "viewer", object: "widget:w1"}},
			want:   globalPlan(),
		},
		{
			name:   "unknown relation is global",
			tuples: []tupleRef{{user: "user:a", relation: "no_such_relation", object: "meeting:m1"}},
			want:   globalPlan(),
		},
		{
			name:   "malformed object is global",
			tuples: []tupleRef{{user: "user:a", relation: "viewer", object: "meeting"}},
			want:   globalPlan(),
		},
		{
			name:   "unsafe object type is global",
			tuples: []tupleRef{{user: "user:a", relation: "viewer", object: "mee.ting:1"}},
			want:   globalPlan(),
		},
		{
			name:   "conditioned tuple is global",
			tuples: []tupleRef{{user: "user:a", relation: "participant", object: "meeting:m1", conditioned: true}},
			want:   globalPlan(),
		},
		{
			name: "one bad tuple makes the whole batch global",
			tuples: []tupleRef{
				{user: "user:a", relation: "participant", object: "meeting:m1"},
				{user: "user:a", relation: "viewer", object: "widget:w1"},
			},
			want: globalPlan(),
		},
		{
			name: "one conditioned tuple makes the whole batch global",
			tuples: []tupleRef{
				{user: "user:a", relation: "participant", object: "meeting:m1"},
				{user: "user:b", relation: "participant", object: "meeting:m1", conditioned: true},
			},
			want: globalPlan(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := g.planInvalidation(tt.tuples)
			if tt.assertPlan != nil {
				tt.assertPlan(t, got)
				return
			}
			assert.Equal(t, tt.want.global, got.global)
			assert.Equal(t, tt.want.types, got.types)
			assert.Equal(t, tt.want.users, got.users)
		})
	}
}

// A nil graph needs no model, so this runs even before the graph builds.
func TestPlanInvalidation_NoGraphIsGlobal(t *testing.T) {
	var g *modelGraph
	plan := g.planInvalidation(participantsOf("meeting:m1", 1))
	assert.True(t, plan.global)
	assert.Equal(t, globalReasonNoGraph, plan.reason)
}

func TestPlanInvalidation_ReportsGlobalReason(t *testing.T) {
	g := platformGraph(t)
	user := "user:a"

	tests := []struct {
		name       string
		tuples     []tupleRef
		wantReason string
	}{
		{name: "no tuples", tuples: nil, wantReason: globalReasonNoTuples},
		{
			name: "conditioned tuple", wantReason: globalReasonConditionedTuple,
			tuples: []tupleRef{{user: user, relation: "participant", object: "meeting:m1", conditioned: true}},
		},
		{
			name: "malformed object", wantReason: globalReasonMalformedObject,
			tuples: []tupleRef{{user: user, relation: "participant", object: "meeting"}},
		},
		{
			name: "unknown relation", wantReason: globalReasonUnknownRelation,
			tuples: []tupleRef{{user: user, relation: "no_such_relation", object: "meeting:m1"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := g.planInvalidation(tt.tuples)
			assert.True(t, plan.global)
			assert.Equal(t, tt.wantReason, plan.reason)
		})
	}

	t.Run("a scoped plan has no reason", func(t *testing.T) {
		plan := g.planInvalidation([]tupleRef{{user: user, relation: "participant", object: "meeting:m1"}})
		assert.False(t, plan.global)
		assert.Empty(t, plan.reason)
	})
}

// A tuple on a tupleset relation (the owner_user in "friend from owner_user")
// names the object being traversed, so a concrete user there must widen to
// type markers, while a tuple that grants a user access stays scoped to them.
func TestPlanInvalidation_TuplesetSubjects(t *testing.T) {
	g := graphFromDSL(t, `model
  schema 1.1
type user
  relations
    define friend: [user]
type doc
  relations
    define owner_user: [user]
    define direct: [user]
    define viewer: friend from owner_user or direct
`)

	tests := []struct {
		name  string
		tuple tupleRef
		want  invalidationPlan
	}{
		{
			name:  "concrete user on a tupleset relation widens to the type",
			tuple: tupleRef{user: "user:a", relation: "owner_user", object: "doc:1"},
			want:  invalidationPlan{types: []string{"doc"}},
		},
		{
			name:  "concrete user on a plain grant relation stays scoped to the user",
			tuple: tupleRef{user: "user:a", relation: "direct", object: "doc:1"},
			want:  invalidationPlan{users: []userMarker{{typ: "doc", user: "user:a"}}},
		},
		{
			name:  "concrete user on the traversed relation stays scoped to the user",
			tuple: tupleRef{user: "user:b", relation: "friend", object: "user:a"},
			want: invalidationPlan{users: []userMarker{
				{typ: "doc", user: "user:b"},
				{typ: "user", user: "user:b"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, g.planInvalidation([]tupleRef{tt.tuple}))
		})
	}

	t.Run("the platform model has no tupleset that takes a concrete user", func(t *testing.T) {
		platform := platformGraph(t)
		assert.True(t, platform.isTupleset("meeting", "committee"))
		assert.False(t, platform.isTupleset("meeting", "participant"))
	})
}

// ── Model graph ──────────────────────────────────────────────────────────────

func TestModelGraph_PlatformClosures(t *testing.T) {
	g := platformGraph(t)

	tests := []struct {
		name      string
		typ       string
		rel       string
		wantExact []string
		contains  []string
		absent    []string
	}{
		{
			name: "meeting participant reaches meeting and attachments only",
			typ:  "meeting", rel: "participant",
			wantExact: []string{"meeting", "meeting_attachment"},
		},
		{
			name: "vote participant stays inside vote",
			typ:  "vote", rel: "participant",
			wantExact: []string{"vote"},
		},
		{
			name: "committee writer passes through to inheriting types",
			typ:  "committee", rel: "writer",
			contains: []string{
				"committee", "committee_application", "committee_invite",
				"groupsio_mailing_list",
				"meeting", "meeting_attachment",
				"past_meeting", "past_meeting_attachment",
				"v1_meeting", "v1_past_meeting",
				"vote", "vote_response",
				"survey", "survey_response",
			},
			absent: []string{"project", "team", "b2b_org", "mentorship_program", "project_application"},
		},
		{
			name: "meeting committee link reaches the meeting chain",
			typ:  "meeting", rel: "committee",
			wantExact: []string{"meeting", "meeting_attachment", "past_meeting", "past_meeting_attachment"},
		},
		{
			name: "survey result access link stays inside survey",
			typ:  "survey", rel: "survey_for_participant_result_access",
			wantExact: []string{"survey"},
		},
		{
			name: "project parent link reaches every project-inheriting type",
			typ:  "project", rel: "parent",
			contains: []string{
				"project", "committee", "meeting", "past_meeting", "v1_meeting", "vote", "survey",
				"groupsio_service", "groupsio_mailing_list", "crowdfunding_initiative", "project_membership",
				"mentorship_program", "mentorship_application", "mentorship_task",
			},
			absent: []string{"team", "b2b_org", "project_application", "mentorship_approver_team"},
		},
		{
			name: "project writer reaches the same closure as the parent link",
			typ:  "project", rel: "writer",
			contains: []string{
				"project", "committee", "meeting", "vote", "survey", "mentorship_task", "project_membership",
			},
			absent: []string{"team", "b2b_org", "project_application"},
		},
		{
			name: "team member reaches types granting to team members",
			typ:  "team", rel: "member",
			contains: []string{
				"team", "project", "committee", "b2b_org", "project_application",
				"meeting", "vote", "survey", "crowdfunding_initiative", "project_membership",
			},
			absent: []string{"mentorship_approver_team", "user"},
		},
		{
			name: "mentorship approver team reaches only the program",
			typ:  "mentorship_approver_team", rel: "member",
			wantExact: []string{"mentorship_approver_team", "mentorship_program"},
		},
		{
			name: "b2b org parent link follows the recursion",
			typ:  "b2b_org", rel: "parent",
			wantExact: []string{"b2b_org", "crowdfunding_initiative", "project_membership"},
		},
		{
			name: "membership key contact reaches the org",
			typ:  "project_membership", rel: "key_contact",
			wantExact: []string{"b2b_org", "project_membership"},
		},
		{
			name: "committee invite invitee stays inside the invite",
			typ:  "committee_invite", rel: "invitee",
			wantExact: []string{"committee_invite"},
		},
		{
			name: "committee member reaches committee only",
			typ:  "committee", rel: "member",
			wantExact: []string{"committee"},
		},
		{
			name: "v1 past meeting host stays inside the type",
			typ:  "v1_past_meeting", rel: "host",
			wantExact: []string{"v1_past_meeting"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := g.affectedTypes(tt.typ, tt.rel)
			require.True(t, ok, "%s#%s must be defined", tt.typ, tt.rel)
			if tt.wantExact != nil {
				assert.Equal(t, tt.wantExact, got)
			}
			for _, want := range tt.contains {
				assert.Contains(t, got, want)
			}
			for _, unwanted := range tt.absent {
				assert.NotContains(t, got, unwanted)
			}
		})
	}
}

func TestModelGraph_PlatformInvariants(t *testing.T) {
	g := platformGraph(t)
	require.NotEmpty(t, g.defined)

	types := make(map[string]struct{})
	for node := range g.defined {
		types[node.typ] = struct{}{}
	}
	for node := range g.defined {
		got, ok := g.affectedTypes(node.typ, node.rel)
		require.True(t, ok, "%s#%s", node.typ, node.rel)
		assert.Contains(t, got, node.typ, "closure of %s#%s must include its own type", node.typ, node.rel)
		assert.True(t, sort.StringsAreSorted(got), "closure of %s#%s must be sorted", node.typ, node.rel)
		for _, typ := range got {
			assert.Contains(t, types, typ)
		}
	}

	for _, c := range [][2]string{
		{"meeting", "no_such_relation"},
		{"no_such_type", "viewer"},
		{"user", "viewer"},
		{"", ""},
	} {
		_, ok := g.affectedTypes(c[0], c[1])
		assert.False(t, ok, "%v", c)
	}
}

// These cover rewrite shapes the platform model does not use today
// (intersection, exclusion, several parent types). The graph must stay
// correct, or refuse the model, rather than drop a dependency.
func TestModelGraph_SyntheticModels(t *testing.T) {
	tests := []struct {
		name string
		dsl  string
		typ  string
		rel  string
		want []string
	}{
		{
			name: "computed userset within a type",
			dsl:  "model\n  schema 1.1\ntype user\ntype doc\n  relations\n    define owner: [user]\n    define viewer: owner\n",
			typ:  "doc", rel: "owner",
			want: []string{"doc"},
		},
		{
			name: "tuple to userset inherits from one parent type",
			dsl: `model
  schema 1.1
type user
type folder
  relations
    define viewer: [user]
type doc
  relations
    define parent: [folder]
    define viewer: viewer from parent
`,
			typ: "folder", rel: "viewer",
			want: []string{"doc", "folder"},
		},
		{
			name: "tuple to userset with several parent types",
			dsl: `model
  schema 1.1
type user
type folder
  relations
    define viewer: [user]
type drive
  relations
    define viewer: [user]
type doc
  relations
    define parent: [folder, drive]
    define viewer: viewer from parent
`,
			typ: "drive", rel: "viewer",
			want: []string{"doc", "drive"},
		},
		{
			name: "changing the parent link itself invalidates inherited access",
			dsl: `model
  schema 1.1
type user
type folder
  relations
    define viewer: [user]
type doc
  relations
    define parent: [folder]
    define viewer: viewer from parent
`,
			typ: "doc", rel: "parent",
			want: []string{"doc"},
		},
		{
			name: "parent type that lacks the computed relation contributes nothing",
			dsl: `model
  schema 1.1
type user
type folder
  relations
    define viewer: [user]
type vault
  relations
    define keeper: [user]
type doc
  relations
    define parent: [folder, vault]
    define viewer: viewer from parent
`,
			typ: "vault", rel: "keeper",
			want: []string{"vault"},
		},
		{
			name: "direct userset subject links the group to the object",
			dsl: `model
  schema 1.1
type user
type group
  relations
    define member: [user]
type doc
  relations
    define viewer: [group#member]
`,
			typ: "group", rel: "member",
			want: []string{"doc", "group"},
		},
		{
			name: "wildcard grants add no edge",
			dsl:  "model\n  schema 1.1\ntype user\ntype doc\n  relations\n    define viewer: [user:*]\n",
			typ:  "doc", rel: "viewer",
			want: []string{"doc"},
		},
		{
			name: "intersection depends on both operands",
			dsl: `model
  schema 1.1
type user
type doc
  relations
    define member: [user]
    define active: [user]
    define viewer: member and active
`,
			typ: "doc", rel: "active",
			want: []string{"doc"},
		},
		{
			name: "exclusion depends on the subtracted operand too",
			dsl: `model
  schema 1.1
type user
type team
  relations
    define blocked: [user]
type doc
  relations
    define team: [team]
    define member: [user]
    define viewer: member but not blocked from team
`,
			typ: "team", rel: "blocked",
			want: []string{"doc", "team"},
		},
		{
			name: "mutual recursion terminates and covers the cycle",
			dsl: `model
  schema 1.1
type user
type a
  relations
    define link: [b]
    define viewer: [user] or viewer from link
type b
  relations
    define link: [a]
    define viewer: [user] or viewer from link
`,
			typ: "a", rel: "viewer",
			want: []string{"a", "b"},
		},
		{
			name: "three hop chain reaches the far end",
			dsl: `model
  schema 1.1
type user
type one
  relations
    define viewer: [user]
type two
  relations
    define up: [one]
    define viewer: viewer from up
type three
  relations
    define up: [two]
    define viewer: viewer from up
`,
			typ: "one", rel: "viewer",
			want: []string{"one", "three", "two"},
		},
		{
			name: "unrelated type is not in the closure",
			dsl:  "model\n  schema 1.1\ntype user\ntype doc\n  relations\n    define viewer: [user]\ntype note\n  relations\n    define viewer: [user]\n",
			typ:  "doc", rel: "viewer",
			want: []string{"doc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := graphFromDSL(t, tt.dsl).affectedTypes(tt.typ, tt.rel)
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewModelGraph_RejectsUnusableModels(t *testing.T) {
	str := func(s string) *string { return &s }
	emptyMap := map[string]interface{}{}
	singleType := func(typ string, relations map[string]openfga.Userset) *openfga.AuthorizationModel {
		return &openfga.AuthorizationModel{
			SchemaVersion:   modelSchemaVersion,
			TypeDefinitions: []openfga.TypeDefinition{{Type: typ, Relations: &relations}},
		}
	}

	tests := []struct {
		name    string
		model   *openfga.AuthorizationModel
		wantErr string
	}{
		{name: "nil model", model: nil, wantErr: "nil"},
		{
			name: "type name that cannot appear in a marker key",
			model: &openfga.AuthorizationModel{
				SchemaVersion: modelSchemaVersion,
				TypeDefinitions: []openfga.TypeDefinition{
					{Type: "folder", Relations: &map[string]openfga.Userset{"viewer": {This: &emptyMap}}},
					{Type: "doc.v1", Relations: &map[string]openfga.Userset{
						"viewer": {ComputedUserset: &openfga.ObjectRelation{Relation: str("viewer")}},
					}},
				},
			},
			wantErr: "cannot be used in a cache marker key",
		},
		{
			name:    "schema version 1.0",
			model:   &openfga.AuthorizationModel{SchemaVersion: "1.0"},
			wantErr: "schema version",
		},
		{
			name:    "userset with no rewrite",
			model:   singleType("doc", map[string]openfga.Userset{"viewer": {}}),
			wantErr: "no recognized rewrite",
		},
		{
			name: "computed userset referencing an undefined relation",
			model: singleType("doc", map[string]openfga.Userset{
				"viewer": {ComputedUserset: &openfga.ObjectRelation{Relation: str("missing")}},
			}),
			wantErr: "undefined relation doc#missing",
		},
		{
			name:    "computed userset with no relation",
			model:   singleType("doc", map[string]openfga.Userset{"viewer": {ComputedUserset: &openfga.ObjectRelation{}}}),
			wantErr: "no relation",
		},
		{
			name:    "tuple to userset missing a relation",
			model:   singleType("doc", map[string]openfga.Userset{"viewer": {TupleToUserset: &openfga.TupleToUserset{}}}),
			wantErr: "missing a relation",
		},
		{
			name: "tupleset referencing an undefined relation",
			model: singleType("doc", map[string]openfga.Userset{
				"viewer": {TupleToUserset: &openfga.TupleToUserset{
					Tupleset:        openfga.ObjectRelation{Relation: str("parent")},
					ComputedUserset: openfga.ObjectRelation{Relation: str("viewer")},
				}},
			}),
			wantErr: "undefined relation doc#parent",
		},
		{
			name: "direct userset referencing an undefined relation",
			model: &openfga.AuthorizationModel{
				SchemaVersion: modelSchemaVersion,
				TypeDefinitions: []openfga.TypeDefinition{{
					Type:      "doc",
					Relations: &map[string]openfga.Userset{"viewer": {This: &emptyMap}},
					Metadata: &openfga.Metadata{Relations: &map[string]openfga.RelationMetadata{
						"viewer": {DirectlyRelatedUserTypes: &[]openfga.RelationReference{
							{Type: "group", Relation: str("member")},
						}},
					}},
				}},
			},
			wantErr: "undefined relation group#member",
		},
		{
			name: "unsupported rewrite nested inside a union",
			model: singleType("doc", map[string]openfga.Userset{
				"viewer": {Union: &openfga.Usersets{Child: []openfga.Userset{{}}}},
			}),
			wantErr: "no recognized rewrite",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, err := newModelGraph(tt.model)
			require.Error(t, err)
			assert.Nil(t, g)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestNewModelGraph_IgnoresTypesWithoutRelations(t *testing.T) {
	g := graphFromDSL(t, "model\n  schema 1.1\ntype user\ntype doc\n  relations\n    define viewer: [user]\n")
	_, ok := g.affectedTypes("user", "anything")
	assert.False(t, ok)
	got, ok := g.affectedTypes("doc", "viewer")
	require.True(t, ok)
	assert.Equal(t, []string{"doc"}, got)
}

// ── Marker writes ────────────────────────────────────────────────────────────

func TestNATSKV_ApplyInvalidation(t *testing.T) {
	t.Run("a global plan writes only inv", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		require.NoError(t, applyPlan(testContext(t), c, globalPlan()))
		assert.Equal(t, []string{InvalidationKey}, w.writtenKeys())
	})

	t.Run("a scoped plan writes exactly its markers and not inv", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		plan := invalidationPlan{
			types: []string{"vote"},
			users: []userMarker{{typ: "meeting", user: "user:a"}, {typ: "meeting_attachment", user: "user:a"}},
		}
		require.NoError(t, applyPlan(testContext(t), c, plan))
		want := []string{
			TypeMarkerKey("vote"),
			UserMarkerKey("meeting", "user:a"),
			UserMarkerKey("meeting_attachment", "user:a"),
		}
		sort.Strings(want)
		assert.Equal(t, want, w.writtenKeys())
		assert.False(t, w.written(InvalidationKey))
	})

	t.Run("an empty non-global plan degrades to global rather than doing nothing", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		require.NoError(t, applyPlan(testContext(t), c, invalidationPlan{}))
		assert.Equal(t, []string{InvalidationKey}, w.writtenKeys())
	})

	t.Run("a failed marker write falls back to inv", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		w.failPut = func(key string) error {
			if key == TypeMarkerKey("vote") {
				return errors.New("kv unavailable")
			}
			return nil
		}
		require.NoError(t, applyPlan(testContext(t), c, invalidationPlan{types: []string{"meeting", "vote"}}))
		assert.True(t, w.written(InvalidationKey), "the fallback must write inv")
	})

	t.Run("an error is returned when the fallback fails too", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		boom := errors.New("kv down")
		w.failPut = func(string) error { return boom }
		err := applyPlan(testContext(t), c, invalidationPlan{types: []string{"vote"}})
		require.ErrorIs(t, err, boom)
	})

	t.Run("a large scoped plan writes every marker", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		plan := invalidationPlan{}
		for i := 0; i < maxScopedUserMarkers; i++ {
			plan.users = append(plan.users, userMarker{typ: "meeting", user: fmt.Sprintf("user:u%d", i)})
		}
		require.NoError(t, applyPlan(testContext(t), c, plan))
		assert.Len(t, w.writtenKeys(), maxScopedUserMarkers)
	})
}

// Scoped writes that use up the caller's deadline must not also cost the
// fallback its deadline, or a revoked grant stays cached.
func TestNATSKV_ApplyInvalidationFallbackSurvivesAnExhaustedDeadline(t *testing.T) {
	c, w := newScopedWriteStore(t, testModelA)
	w.hangPut = func(key string) bool { return key != InvalidationKey }

	ctx, cancel := context.WithTimeout(testContext(t), 50*time.Millisecond)
	defer cancel()
	require.NoError(t, applyPlan(ctx, c, invalidationPlan{types: []string{"vote"}}))
	assert.True(t, w.written(InvalidationKey), "inv must be written after the scoped writes time out")
}

// ── Model marker ─────────────────────────────────────────────────────────────

func TestCheckModelMarker(t *testing.T) {
	tests := []struct {
		name       string
		modelID    string
		marker     string // empty means inv.model does not exist
		getErr     error
		wantReason string
		wantGets   int64
	}{
		{name: "no model ID skips the check", modelID: "", marker: testModelA, wantReason: "", wantGets: 0},
		{name: "missing marker is a match", modelID: testModelB, wantReason: "", wantGets: 1},
		{name: "matching marker", modelID: testModelB, marker: testModelB, wantReason: "", wantGets: 1},
		{name: "different model announced", modelID: testModelA, marker: testModelB, wantReason: globalReasonModelMismatch, wantGets: 1},
		{
			name: "marker read failure", modelID: testModelB, getErr: errors.New("kv down"),
			wantReason: globalReasonModelCheckFailed, wantGets: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, w := newScopedWriteStore(t, testModelA)
			if tt.marker != "" {
				setModelMarker(t, w, tt.marker)
			}
			if tt.getErr != nil {
				w.failGet = func(string) error { return tt.getErr }
			}
			assert.Equal(t, tt.wantReason, checkModelMarker(testContext(t), w, tt.modelID))
			assert.Equal(t, tt.wantGets, w.gets.Load())
		})
	}
}

func TestNATSKV_ApplyInvalidationModelGuard(t *testing.T) {
	scopedPlan := invalidationPlan{types: []string{"meeting"}, modelID: testModelA}

	t.Run("a different announced model makes the write global", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		setModelMarker(t, w, testModelB)
		require.NoError(t, applyPlan(testContext(t), c, scopedPlan))
		assert.True(t, w.written(InvalidationKey))
		assert.False(t, w.written(TypeMarkerKey("meeting")), "no scoped marker from an outdated graph")
	})

	t.Run("a matching model stays scoped", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		setModelMarker(t, w, testModelA)
		require.NoError(t, applyPlan(testContext(t), c, scopedPlan))
		assert.True(t, w.written(TypeMarkerKey("meeting")))
		assert.False(t, w.written(InvalidationKey))
	})

	t.Run("an unreadable marker makes the write global", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		w.failGet = func(key string) error {
			if key == ModelMarkerKey {
				return errors.New("kv down")
			}
			return nil
		}
		require.NoError(t, applyPlan(testContext(t), c, scopedPlan))
		assert.True(t, w.written(InvalidationKey))
		assert.False(t, w.written(TypeMarkerKey("meeting")))
	})

	t.Run("a marker read that exhausts the deadline still invalidates globally", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		w.hangGet = func(key string) bool { return key == ModelMarkerKey }
		ctx, cancel := context.WithTimeout(testContext(t), 50*time.Millisecond)
		defer cancel()
		require.NoError(t, applyPlan(ctx, c, scopedPlan))
		assert.True(t, w.written(InvalidationKey), "the fallback runs on its own deadline")
		assert.False(t, w.written(TypeMarkerKey("meeting")))
	})

	t.Run("a global plan never reads the model marker", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		require.NoError(t, applyPlan(testContext(t), c, globalPlanFor(globalReasonNoGraph)))
		assert.True(t, w.written(InvalidationKey))
		assert.False(t, w.readKey(ModelMarkerKey))
	})
}

func TestNATSKV_AnnounceModel(t *testing.T) {
	t.Run("flushes, then writes the marker", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.True(t, flushed)
		assert.Equal(t, []string{InvalidationKey, ModelMarkerKey}, w.writeOrder(),
			"the marker goes last, so it only ever means the flush completed")
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
	})

	t.Run("an older marker is replaced and the cache flushed", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.True(t, flushed)
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
		assert.True(t, w.written(InvalidationKey))
	})

	t.Run("the same model only refreshes the marker", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelB)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.False(t, flushed, "a pod restart must not flush the whole cache")
		assert.False(t, w.written(InvalidationKey))
		assert.True(t, w.written(ModelMarkerKey), "the refresh keeps the marker from expiring")
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
	})

	t.Run("a newer marker is left alone", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		setModelMarker(t, w, testModelB)
		flushed, err := c.announceModel(testContext(t), testModelA)
		require.ErrorIs(t, err, errOutdatedModel)
		assert.False(t, flushed)
		assert.Equal(t, testModelB, modelMarkerValue(t, w), "an outdated replica must not take the marker back")
		assert.False(t, w.written(InvalidationKey))
	})

	t.Run("an unreadable marker is an error and writes nothing", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		w.failGet = func(string) error { return errors.New("kv down") }
		_, err := c.announceModel(testContext(t), testModelB)
		require.ErrorContains(t, err, "reading model marker")
		assert.Empty(t, w.writeOrder())
	})

	t.Run("flushes and reports a marker write failure", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		w.failPut = func(key string) error {
			if key == ModelMarkerKey {
				return errors.New("kv down")
			}
			return nil
		}
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.ErrorContains(t, err, "writing model marker")
		assert.True(t, flushed)
		assert.True(t, w.written(InvalidationKey), "the flush still runs")
	})

	// racing lands another replica's marker write between the announcement's
	// read and its conditional write, after the nth read of inv.model.
	racing := func(t *testing.T, w *scopedWriteKV, writes ...string) {
		var reads atomic.Int64
		w.afterGet = func(key string) {
			if key != ModelMarkerKey {
				return
			}
			if n := int(reads.Add(1)); n <= len(writes) {
				_, err := w.KeyValue.Put(testContext(t), ModelMarkerKey, []byte(writes[n-1]))
				require.NoError(t, err)
			}
		}
	}
	// newerThanB sorts after testModelB, as a later ULID does.
	const newerThanB = "01CZZZZZZZZZZZZZZZZZZZZZZZ"

	t.Run("a newer announcement landing after a missing-marker read is not overwritten", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		racing(t, w, newerThanB)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.ErrorIs(t, err, errOutdatedModel)
		assert.False(t, flushed)
		assert.Equal(t, newerThanB, modelMarkerValue(t, w), "the flush made before losing the race is harmless")
	})

	t.Run("a newer announcement landing after an older-marker read is not overwritten", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		racing(t, w, newerThanB)
		_, err := c.announceModel(testContext(t), testModelB)
		require.ErrorIs(t, err, errOutdatedModel)
		assert.Equal(t, newerThanB, modelMarkerValue(t, w))
	})

	t.Run("a newer announcement landing after a same-model read is not overwritten by the refresh", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelB)
		racing(t, w, newerThanB)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.ErrorIs(t, err, errOutdatedModel)
		assert.False(t, flushed)
		assert.Equal(t, newerThanB, modelMarkerValue(t, w))
	})

	t.Run("an older announcement landing first is replaced after re-reading", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		racing(t, w, testModelA)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.True(t, flushed)
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
		assert.True(t, w.written(InvalidationKey))
	})

	t.Run("gives up when the marker keeps changing", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		writes := make([]string, modelMarkerWriteAttempts)
		for i := range writes {
			writes[i] = testModelA
		}
		racing(t, w, writes...)
		_, err := c.announceModel(testContext(t), testModelB)
		require.ErrorContains(t, err, "kept changing")
	})

	t.Run("a failed flush leaves nothing announced", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		w.failPut = func(key string) error {
			if key == InvalidationKey {
				return errors.New("kv down")
			}
			return nil
		}
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.ErrorContains(t, err, "flushing the cache")
		assert.False(t, flushed)
		assert.False(t, w.written(ModelMarkerKey), "a marker without its flush would let later replicas skip it")
	})

	t.Run("a conflict on a replicated bucket is read again", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		w.failPut = loseFirstMarkerUpdate(t, w, testModelA)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.True(t, flushed)
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
	})

	t.Run("a flush before losing the marker to the same model is still reported", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		w.failPut = loseFirstMarkerUpdate(t, w, testModelB)
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.NoError(t, err)
		assert.True(t, flushed, "the caller schedules the follow-up flush only when one was reported")
		assert.True(t, w.written(InvalidationKey))
		assert.Equal(t, testModelB, modelMarkerValue(t, w))
	})

	t.Run("a flush before a failed marker read is still reported", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		w.failPut = loseFirstMarkerUpdate(t, w, testModelA)
		var reads atomic.Int64
		w.failGet = func(key string) error {
			if key == ModelMarkerKey && reads.Add(1) > 1 {
				return errors.New("kv down")
			}
			return nil
		}
		flushed, err := c.announceModel(testContext(t), testModelB)
		require.ErrorContains(t, err, "reading model marker")
		assert.True(t, flushed, "the caller schedules the follow-up flush only when one was reported")
	})
}

// errReplicatedConflict is the error nats.go returns for a lost Update on a
// bucket with more than one replica: it does not match ErrKeyExists.
var errReplicatedConflict = fmt.Errorf("nats: API error: code=400 err_code=10164: %w", jetstream.ErrKeyRevisionMismatch)

// loseFirstMarkerUpdate makes the first inv.model write lose to another
// replica that writes winner, as on a replicated bucket.
func loseFirstMarkerUpdate(t *testing.T, w *scopedWriteKV, winner string) func(string) error {
	var lost atomic.Bool
	return func(key string) error {
		if key != ModelMarkerKey || !lost.CompareAndSwap(false, true) {
			return nil
		}
		_, err := w.KeyValue.Put(testContext(t), ModelMarkerKey, []byte(winner))
		require.NoError(t, err)
		return errReplicatedConflict
	}
}

func TestNATSKV_RenewModelMarker(t *testing.T) {
	require.False(t, errors.Is(errReplicatedConflict, jetstream.ErrKeyExists), "the fixture must not match ErrKeyExists")

	t.Run("renews its own marker", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelB)
		w.resetWrites()
		require.NoError(t, c.renewModelMarker(testContext(t)))
		assert.True(t, w.written(ModelMarkerKey))
	})

	t.Run("a conflict on a replicated bucket is not an error", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelB)
		w.failPut = loseFirstMarkerUpdate(t, w, testModelB)
		require.NoError(t, c.renewModelMarker(testContext(t)))
	})

	t.Run("an unreadable marker is reported", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelB)
		w.resetWrites()
		w.failGet = func(string) error { return errors.New("kv down") }
		require.ErrorContains(t, c.renewModelMarker(testContext(t)), "reading model marker")
		assert.Empty(t, w.writeOrder())
	})

	t.Run("a missing marker is left alone", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		require.NoError(t, c.renewModelMarker(testContext(t)))
		assert.Empty(t, w.writeOrder())
	})

	t.Run("another model's marker is left alone", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelB)
		setModelMarker(t, w, testModelA)
		w.resetWrites()
		require.NoError(t, c.renewModelMarker(testContext(t)))
		assert.Empty(t, w.writeOrder())
		assert.Equal(t, testModelA, modelMarkerValue(t, w))
	})
}

// ── Round trip through the read path ─────────────────────────────────────────

const roundTripModel = `model
  schema 1.1
type user
type project
  relations
    define writer: [user, user:*]
`

// A marker the write side produces must be one Get honors: it hides the
// entries it covers and nothing else.
func TestNATSKV_ScopedWriteIsHonoredByGet(t *testing.T) {
	otherKey := RelationKey("project:p1", "writer", "user:someone-else")
	otherType := RelationKey("team:t1", "member", "user:example-user")

	t.Run("a user scoped write hides only that user's entry", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		putEntry(t, w.KeyValue, scopedKey, true)
		putEntry(t, w.KeyValue, otherKey, true)

		tuples := []tupleRef{{user: "user:example-user", relation: "writer", object: "project:p1"}}
		require.NoError(t, invalidateRefs(testContext(t), c, graphFromDSL(t, roundTripModel), tuples))

		assert.Equal(t, []string{UserMarkerKey("project", "user:example-user")}, w.writtenKeys())
		assert.Empty(t, getOne(t, c, scopedKey), "the revoked user's entry must not be served")
		assert.Equal(t, map[string]bool{otherKey: true}, getOne(t, c, otherKey))
	})

	t.Run("a type scoped write hides every entry of that type only", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		putEntry(t, w.KeyValue, scopedKey, true)
		putEntry(t, w.KeyValue, otherKey, true)
		putEntry(t, w.KeyValue, otherType, true)

		tuples := []tupleRef{{user: "user:*", relation: "writer", object: "project:p1"}}
		require.NoError(t, invalidateRefs(testContext(t), c, graphFromDSL(t, roundTripModel), tuples))

		assert.Equal(t, []string{TypeMarkerKey("project")}, w.writtenKeys())
		assert.Empty(t, getOne(t, c, scopedKey))
		assert.Empty(t, getOne(t, c, otherKey))
		assert.Equal(t, map[string]bool{otherType: true}, getOne(t, c, otherType))
	})

	t.Run("a replica outdated by a newer model invalidates globally", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		setModelMarker(t, w, testModelB)
		_, err := c.announceModel(testContext(t), testModelA)
		require.ErrorIs(t, err, errOutdatedModel)
		w.resetWrites()

		tuples := []tupleRef{{user: "user:example-user", relation: "writer", object: "project:p1"}}
		require.NoError(t, invalidateRefs(testContext(t), c, graphFromDSL(t, roundTripModel), tuples))
		assert.Equal(t, []string{InvalidationKey}, w.writtenKeys())
	})

	t.Run("an announced model is the one Get keeps serving", func(t *testing.T) {
		c, w := newScopedWriteStore(t, testModelA)
		putEntry(t, w.KeyValue, scopedKey, true)

		flushed, err := c.announceModel(testContext(t), testModelA)
		require.NoError(t, err)
		require.True(t, flushed)
		assert.Empty(t, getOne(t, c, scopedKey), "the announcement flushed entries written before it")

		putEntry(t, w.KeyValue, scopedKey, false)
		assert.Equal(t, map[string]bool{scopedKey: false}, getOne(t, c, scopedKey),
			"the replica's own marker must not switch its reads off")
	})
}
