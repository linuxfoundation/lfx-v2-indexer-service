// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package fgacache

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	openfga "github.com/openfga/go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// platformModel is testdata/model.fga as the SDK model OpenFGA returns.
func platformModel(t *testing.T) *openfga.AuthorizationModel {
	t.Helper()
	data, err := os.ReadFile("testdata/model.fga")
	require.NoError(t, err)
	return parseModelDSL(t, string(data))
}

// fakeModelReader returns a fixed model or error, and records whether the
// loader bounded the read.
type fakeModelReader struct {
	model       *openfga.AuthorizationModel
	err         error
	hadDeadline bool
}

func (f *fakeModelReader) ReadAuthorizationModel(ctx context.Context) (*openfga.AuthorizationModel, error) {
	_, f.hadDeadline = ctx.Deadline()
	return f.model, f.err
}

func TestLoadModelGraph(t *testing.T) {
	t.Run("builds the graph from the model OpenFGA returns", func(t *testing.T) {
		reader := &fakeModelReader{model: platformModel(t)}

		g, err := loadModelGraph(context.Background(), reader)
		require.NoError(t, err)
		got, ok := g.affectedTypes("meeting", "participant")
		require.True(t, ok)
		assert.Equal(t, []string{"meeting", "meeting_attachment"}, got)
		assert.True(t, reader.hadDeadline, "the read must be bounded")
	})

	t.Run("a read error is returned wrapped", func(t *testing.T) {
		boom := errors.New("openfga down")
		g, err := loadModelGraph(context.Background(), &fakeModelReader{err: boom})
		require.ErrorIs(t, err, boom)
		assert.Nil(t, g)
	})

	t.Run("an uninterpretable model is an error", func(t *testing.T) {
		reader := &fakeModelReader{model: &openfga.AuthorizationModel{SchemaVersion: "1.0"}}
		g, err := loadModelGraph(context.Background(), reader)
		require.Error(t, err)
		assert.Nil(t, g)
	})
}

// ── Soundness against a reference evaluator ──────────────────────────────────

// refTuple is one stored relationship, in OpenFGA's subject notation:
// "user:a", "user:*", "team:t1#member" or "project:1".
type refTuple struct {
	object   string
	relation string
	subject  string
}

// refEvaluator is a small, independent implementation of OpenFGA check
// semantics for models made of this, computed, tuple-to-userset, union,
// intersection and exclusion rewrites. It exists only to test the
// invalidation graph: the graph is sound if no check result ever changes
// outside the scope the graph predicts for the tuple that changed.
type refEvaluator struct {
	model  map[string]map[string]openfga.Userset
	tuples map[refTuple]struct{}
}

func newRefEvaluator(model *openfga.AuthorizationModel) *refEvaluator {
	defs := make(map[string]map[string]openfga.Userset)
	for _, td := range model.TypeDefinitions {
		if td.Relations != nil {
			defs[td.Type] = *td.Relations
		}
	}
	return &refEvaluator{model: defs, tuples: make(map[refTuple]struct{})}
}

func splitObjectRef(object string) (typ, id string) {
	typ, id, _ = strings.Cut(object, ":")
	return typ, id
}

// check reports whether user has relation on object. visiting breaks cycles,
// which gives the least fixpoint OpenFGA also computes for these models.
func (e *refEvaluator) check(object, relation, user string, visiting map[string]bool) bool {
	key := object + "#" + relation + "@" + user
	if visiting[key] {
		return false
	}
	visiting[key] = true
	defer delete(visiting, key)

	typ, _ := splitObjectRef(object)
	userset, ok := e.model[typ][relation]
	if !ok {
		return false
	}
	return e.eval(userset, object, relation, user, visiting)
}

func (e *refEvaluator) eval(u openfga.Userset, object, relation, user string, visiting map[string]bool) bool {
	switch {
	case u.This != nil:
		for tuple := range e.tuples {
			if tuple.object != object || tuple.relation != relation {
				continue
			}
			switch {
			case tuple.subject == user, tuple.subject == "user:*":
				return true
			case strings.Contains(tuple.subject, "#"):
				subjectObject, subjectRelation, _ := strings.Cut(tuple.subject, "#")
				if e.check(subjectObject, subjectRelation, user, visiting) {
					return true
				}
			}
		}
		return false
	case u.ComputedUserset != nil:
		return e.check(object, *u.ComputedUserset.Relation, user, visiting)
	case u.TupleToUserset != nil:
		tupleset := *u.TupleToUserset.Tupleset.Relation
		computed := *u.TupleToUserset.ComputedUserset.Relation
		for tuple := range e.tuples {
			if tuple.object != object || tuple.relation != tupleset || strings.Contains(tuple.subject, "#") {
				continue
			}
			if e.check(tuple.subject, computed, user, visiting) {
				return true
			}
		}
		return false
	case u.Union != nil:
		for _, child := range u.Union.Child {
			if e.eval(child, object, relation, user, visiting) {
				return true
			}
		}
		return false
	case u.Intersection != nil:
		for _, child := range u.Intersection.Child {
			if !e.eval(child, object, relation, user, visiting) {
				return false
			}
		}
		return true
	case u.Difference != nil:
		return e.eval(u.Difference.Base, object, relation, user, visiting) &&
			!e.eval(u.Difference.Subtract, object, relation, user, visiting)
	}
	return false
}

// refUniverse enumerates every check in a small closed world: each defined
// relation on each of a few object ids, for each of a few users.
type refUniverse struct {
	objectIDs []string
	users     []string
}

func (u refUniverse) snapshot(e *refEvaluator) map[string]bool {
	out := make(map[string]bool)
	for typ, relations := range e.model {
		for relation := range relations {
			for _, id := range u.objectIDs {
				object := typ + ":" + id
				for _, user := range u.users {
					out[object+"#"+relation+"@"+user] = e.check(object, relation, user, map[string]bool{})
				}
			}
		}
	}
	return out
}

// candidateTuples lists every tuple the model's type restrictions allow within
// the closed world.
func (u refUniverse) candidateTuples(model *openfga.AuthorizationModel) []refTuple {
	var out []refTuple
	for _, td := range model.TypeDefinitions {
		if td.Metadata == nil || td.Metadata.Relations == nil {
			continue
		}
		for relation, meta := range *td.Metadata.Relations {
			if meta.DirectlyRelatedUserTypes == nil {
				continue
			}
			for _, id := range u.objectIDs {
				object := td.Type + ":" + id
				for _, ref := range *meta.DirectlyRelatedUserTypes {
					switch {
					case ref.Wildcard != nil:
						out = append(out, refTuple{object, relation, ref.Type + ":*"})
					case ref.Relation != nil:
						for _, sid := range u.objectIDs {
							out = append(out, refTuple{object, relation, fmt.Sprintf("%s:%s#%s", ref.Type, sid, *ref.Relation)})
						}
					case ref.Type == "user":
						for _, user := range u.users {
							out = append(out, refTuple{object, relation, user})
						}
					default:
						for _, sid := range u.objectIDs {
							out = append(out, refTuple{object, relation, ref.Type + ":" + sid})
						}
					}
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.object+a.relation+a.subject < b.object+b.relation+b.subject
	})
	return out
}

// assertPlanCoversChanges is the soundness property: every check whose result
// differs between before and after must be covered by the plan, either
// because the plan is global, because its object type has a type marker, or
// because its (type, user) pair has a user marker.
func assertPlanCoversChanges(
	t *testing.T,
	plan invalidationPlan,
	before, after map[string]bool,
	change string,
) (changed int) {
	t.Helper()
	typeMarkers := make(map[string]bool)
	for _, typ := range plan.types {
		typeMarkers[typ] = true
	}
	userMarkers := make(map[userMarker]bool)
	for _, m := range plan.users {
		userMarkers[m] = true
	}

	for key, was := range before {
		if after[key] == was {
			continue
		}
		changed++
		if plan.global {
			continue
		}
		object, rest, _ := strings.Cut(key, "#")
		_, user, _ := strings.Cut(rest, "@")
		typ, _ := splitObjectRef(object)
		covered := typeMarkers[typ] || userMarkers[userMarker{typ: typ, user: user}]
		assert.True(t, covered,
			"%s changed %q (%v -> %v) but plan %+v does not cover it", change, key, was, after[key], plan)
	}
	return changed
}

// TestPlanInvalidation_IsSoundOnPlatformModel mutates a random but valid tuple
// set one tuple at a time and checks, with an independent evaluator, that
// every check result that flips is covered by the scoped plan. This is the
// property the whole optimization rests on: scoping is only allowed to leave
// a cache entry alone when its result provably cannot have changed.
func TestPlanInvalidation_IsSoundOnPlatformModel(t *testing.T) {
	model := platformModel(t)
	graph, err := newModelGraph(model)
	require.NoError(t, err)

	universe := refUniverse{
		objectIDs: []string{"1", "2"},
		users:     []string{"user:a", "user:b"},
	}
	candidates := universe.candidateTuples(model)
	require.NotEmpty(t, candidates)

	const (
		trials            = 12
		mutationsPerTrial = 25
		seedTuples        = 70
	)

	var scopedPlans, mutationsThatChangedSomething int
	for trial := 0; trial < trials; trial++ {
		rng := rand.New(rand.NewSource(int64(trial) + 1)) //nolint:gosec // deterministic test data
		e := newRefEvaluator(model)
		for i := 0; i < seedTuples; i++ {
			e.tuples[candidates[rng.Intn(len(candidates))]] = struct{}{}
		}

		for m := 0; m < mutationsPerTrial; m++ {
			tuple := candidates[rng.Intn(len(candidates))]
			_, present := e.tuples[tuple]
			before := universe.snapshot(e)

			ref := tupleRef{user: tuple.subject, relation: tuple.relation, object: tuple.object}
			plan := graph.planInvalidation([]tupleRef{ref})

			if present {
				delete(e.tuples, tuple)
			} else {
				e.tuples[tuple] = struct{}{}
			}
			after := universe.snapshot(e)

			op := "write"
			if present {
				op = "delete"
			}
			change := fmt.Sprintf("trial %d %s %s#%s@%s", trial, op, tuple.object, tuple.relation, tuple.subject)
			if assertPlanCoversChanges(t, plan, before, after, change) > 0 {
				mutationsThatChangedSomething++
			}
			if !plan.global {
				scopedPlans++
			}
		}
	}

	// Guard against a vacuous pass: the run must have exercised scoped plans
	// and real result flips.
	assert.Positive(t, scopedPlans)
	assert.Positive(t, mutationsThatChangedSomething)
}

// TestPlanInvalidation_IsSoundOnSyntheticModels runs the same property on
// models using intersection and exclusion, whose results can flip in either
// direction when a tuple is added.
func TestPlanInvalidation_IsSoundOnSyntheticModels(t *testing.T) {
	models := map[string]string{
		"exclusion": `model
  schema 1.1
type user
type team
  relations
    define member: [user]
    define blocked: [user, team#member]
type doc
  relations
    define team: [team]
    define editor: [user, team#member]
    define viewer: editor but not blocked from team
`,
		"intersection": `model
  schema 1.1
type user
type org
  relations
    define active: [user]
type doc
  relations
    define org: [org]
    define member: [user]
    define viewer: member and active from org
`,
		// A tuple on a tupleset relation names the object a rewrite traverses,
		// so a concrete-user subject there changes other users' checks. These
		// shapes are not in the platform model today but the graph is built
		// from whatever model is live.
		"user as tupleset subject": `model
  schema 1.1
type user
  relations
    define friend: [user]
type doc
  relations
    define owner_user: [user]
    define viewer: friend from owner_user
`,
		"user as inheritance parent": `model
  schema 1.1
type user
  relations
    define viewer: [user]
type doc
  relations
    define parent: [user]
    define viewer: viewer from parent
`,
		"recursive parents": `model
  schema 1.1
type user
type folder
  relations
    define parent: [folder]
    define viewer: [user, user:*] or viewer from parent
type doc
  relations
    define folder: [folder]
    define viewer: viewer from folder
`,
	}

	// Object ids overlap with user ids so that a user can also be the object
	// a tupleset points at.
	universe := refUniverse{objectIDs: []string{"a", "b", "c"}, users: []string{"user:a", "user:b", "user:c"}}

	for name, dsl := range models {
		t.Run(name, func(t *testing.T) {
			model := parseModelDSL(t, dsl)
			graph, err := newModelGraph(model)
			require.NoError(t, err)
			candidates := universe.candidateTuples(model)
			require.NotEmpty(t, candidates)

			var flips int
			for trial := 0; trial < 20; trial++ {
				rng := rand.New(rand.NewSource(int64(trial) + 100)) //nolint:gosec // deterministic test data
				e := newRefEvaluator(model)
				for i := 0; i < 8; i++ {
					e.tuples[candidates[rng.Intn(len(candidates))]] = struct{}{}
				}
				for m := 0; m < 20; m++ {
					tuple := candidates[rng.Intn(len(candidates))]
					_, present := e.tuples[tuple]
					before := universe.snapshot(e)
					plan := graph.planInvalidation([]tupleRef{{user: tuple.subject, relation: tuple.relation, object: tuple.object}})
					if present {
						delete(e.tuples, tuple)
					} else {
						e.tuples[tuple] = struct{}{}
					}
					flips += assertPlanCoversChanges(t, plan, before, universe.snapshot(e),
						fmt.Sprintf("%s trial %d tuple %+v", name, trial, tuple))
				}
			}
			assert.Positive(t, flips, "the random walk must flip at least one check result")
		})
	}
}

// reachableRelations returns every relation whose result can change when
// typ#rel changes, following the same edges affectedTypes uses.
func reachableRelations(g *modelGraph, typ, rel string) map[relNode]bool {
	start := relNode{typ: typ, rel: rel}
	seen := map[relNode]bool{start: true}
	queue := []relNode{start}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		for _, next := range g.dependents[node] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return seen
}

// TestModelGraph_RelationLevelDependencies pins the relation-level chains that
// cascading and cross-type cache invalidation must not miss. They are the
// scenarios that hand-maintained dependency maps have historically got wrong
// (guard relations that read a cascading relation, grants that feed a
// cascading relation on the same object, parent/child hierarchy edges,
// and the project_membership <-> b2b_org cycle). The graph is derived from
// the model, so each case checks the derivation rather than a copy of it.
func TestModelGraph_RelationLevelDependencies(t *testing.T) {
	g := platformGraph(t)

	tests := []struct {
		name    string
		typ     string
		rel     string
		reaches []relNode
		// notReaches lists relations the source must not feed.
		notReaches []relNode
	}{
		{
			name: "project owner reaches every guard and derived relation",
			typ:  "project", rel: "owner",
			reaches: []relNode{
				{"project", "writer"}, {"project", "auditor"},
				{"project", "writer_guard"}, {"project", "auditor_guard"},
				{"project", "viewer"}, {"project", "meetings_creator"},
				{"project", "mentorship_program_creator"},
			},
			notReaches: []relNode{{"project", "campaign_manager"}},
		},
		{
			name: "executive_director feeds auditor, marketing_auditor and campaign_manager",
			typ:  "project", rel: "executive_director",
			reaches: []relNode{
				{"project", "auditor"}, {"project", "marketing_auditor"},
				{"project", "auditor_guard"}, {"project", "viewer"},
				{"project", "campaign_manager"},
			},
		},
		{
			name: "global_marketing_ops feeds marketing_auditor and campaign_manager",
			typ:  "project", rel: "global_marketing_ops",
			reaches: []relNode{
				{"project", "marketing_auditor"}, {"project", "campaign_manager"},
			},
			notReaches: []relNode{{"project", "viewer"}, {"project", "writer"}},
		},
		{
			name: "marketing_ops cascades to marketing_auditor and campaign_manager",
			typ:  "project", rel: "marketing_ops",
			reaches: []relNode{
				{"project", "marketing_ops"}, {"project", "marketing_auditor"},
				{"project", "campaign_manager"},
			},
			notReaches: []relNode{{"project", "viewer"}, {"committee", "viewer"}},
		},
		{
			name: "project parent edge reaches cascading relations",
			typ:  "project", rel: "parent",
			reaches: []relNode{
				{"project", "writer"}, {"project", "auditor"},
				{"project", "marketing_ops"}, {"project", "campaign_manager"},
				{"project", "viewer"},
			},
		},
		{
			name: "project writer_guard reaches committee, meeting and vote relations",
			typ:  "project", rel: "writer_guard",
			reaches: []relNode{
				{"committee", "writer"}, {"meeting", "organizer"},
			},
		},
		{
			name: "b2b_org child edge reaches writer and auditor",
			typ:  "b2b_org", rel: "child",
			reaches: []relNode{{"b2b_org", "writer"}, {"b2b_org", "auditor"}},
		},
		{
			name: "b2b_org parent edge reaches writer and auditor",
			typ:  "b2b_org", rel: "parent",
			reaches: []relNode{{"b2b_org", "writer"}, {"b2b_org", "auditor"}},
		},
		{
			name: "project_membership key_contact reaches b2b_org auditor",
			typ:  "project_membership", rel: "key_contact",
			reaches: []relNode{{"b2b_org", "auditor"}, {"project_membership", "auditor"}},
		},
		{
			name: "b2b_org auditor reaches project_membership auditor (cycle back)",
			typ:  "b2b_org", rel: "auditor",
			reaches: []relNode{{"project_membership", "auditor"}, {"b2b_org", "auditor"}},
		},
		{
			name: "team member reaches direct userset consumers",
			typ:  "team", rel: "member",
			reaches: []relNode{
				{"project", "marketing_ops"}, {"project", "auditor"},
				{"committee", "auditor"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := reachableRelations(g, tt.typ, tt.rel)
			for _, want := range tt.reaches {
				assert.True(t, got[want], "%s#%s must reach %s#%s", tt.typ, tt.rel, want.typ, want.rel)
			}
			for _, no := range tt.notReaches {
				assert.False(t, got[no], "%s#%s must not reach %s#%s", tt.typ, tt.rel, no.typ, no.rel)
			}
		})
	}
}

// TestModelGraph_IrrelevantRelationsStayInOwnType covers relations that no
// other type reads: writing them must not invalidate any other type.
func TestModelGraph_IrrelevantRelationsStayInOwnType(t *testing.T) {
	g := platformGraph(t)

	for _, rel := range []string{"marketing_ops", "global_marketing_ops"} {
		t.Run("project#"+rel, func(t *testing.T) {
			types, ok := g.affectedTypes("project", rel)
			assert.True(t, ok)
			assert.Equal(t, []string{"project"}, types)
		})
	}

	t.Run("cycle types are kept and sorted", func(t *testing.T) {
		types, ok := g.affectedTypes("project_membership", "key_contact")
		assert.True(t, ok)
		assert.True(t, sort.StringsAreSorted(types))
		assert.Contains(t, types, "b2b_org")
		assert.Contains(t, types, "project_membership")
	})
}
