<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Audit adoption guide

This guide is for a service owner moving a publisher onto the audit envelope
version 2, so the indexer keeps append-only history for its resources. It puts
the steps in order and links to the documents that own each rule. When this
guide and a linked document disagree, the linked document wins.

## Build and send the envelope

- Build the event with the public Go library in `pkg/types`: `types.NewMessageV2`
  with `MessageV2Options` and your approved `AuditContentValidator`, and
  `NewAuditAttribution` for actors. See
  [Public Go construction library](audit-v2-contract.md#public-go-construction-library)
  and the runnable example in [`examples/audit-v2`](../examples/audit-v2/main.go).
- Send it in the combined request/reply envelope on
  `lfx.indexer.index.{object_type}`, so the index write, the FGA operation and
  the audit event land together, and keep your outbox row until the reply says
  so. A `historical_import` request must omit `fga`; the indexer rejects it
  otherwise. See [Request/reply delivery](indexer-contract.md#requestreply-delivery-lfxindexerindexobject_type)
  and its [reference helper](indexer-contract.md#reference-helper).
- Freeze the event where your data is authoritative. If the data lives in an
  external system of record rather than your own database, follow the publisher
  source classes being added to [audit-v2-contract.md](audit-v2-contract.md) by
  [indexer PR #113](https://github.com/linuxfoundation/lfx-v2-indexer-service/pull/113).

## Choose the origin

An audited `mutation` adds a history revision and updates the search
projection. `reindex`, `backfill` and `sync_echo` update the projection without
adding history. `historical_import` adds history and never touches the
projection.

| Change | `origin` | `content` | `resource_revision` |
| --- | --- | --- | --- |
| A real business change, even when a system or sync job makes it | `mutation` | before/after snapshots | the new source revision |
| A computed, derived or shadowed refresh (counts, aggregates, copied profile fields, a re-index) | `reindex` | omitted | copied unchanged from the authoritative resource |
| Seeding existing resources before audited mutations start, or repairing the projection | `backfill` | omitted | the current source revision |

Emit exactly one audited mutation per source business change. Do not raise the
revision or invent a mutation to refresh the projection, and do not let a
request field or header choose a projection origin. `historical_import` and
`sync_echo` are covered in
[Non-mutation operations](audit-v2-contract.md#non-mutation-operations) and
[Historical imports](audit-v2-contract.md#historical-imports).

## The requiredTypes fence

`audit.requiredTypes` lists the object types that are audit-only. For a listed
type the indexer refuses legacy (unversioned) mutations, so an old publish path
cannot overwrite a revision-guarded document; unlisted types keep their legacy
behavior. To add a type, follow
[Provisioning and rollout](audit-rollout.md#provisioning-and-rollout):

1. Get the type's content schema approved in the publisher policy, with
   `mutation` and `backfill` allowed, plus `reindex` and `sync_echo` if the
   service sends them (step 4).
2. Add the type to `audit.requiredTypes`, with legacy and audited dispatch for
   it paused, and wait until every indexer replica runs the new configuration
   (step 4).
3. Send `backfill` events for existing resources (step 5).
4. Turn on audited mutation dispatch for a canary, then for all mutations, and
   record the actual coverage start date (step 6).

## History authorization

Every audited (version 2) message, including deletes, must carry history
authorization metadata. Set `HistoryCheckObject` and `HistoryCheckRelation` in
`IndexingConfig` (for example `vote:<uid>` and `auditor`). History records keep
them as `history_check_object` and `history_check_relation`; the
current-resource document also gets the derived `history_check_query`.
query-service checks every history event against them, using current grants,
on `GET /query/resources/history`; see its
[history query contract](https://github.com/linuxfoundation/lfx-v2-query-service/blob/0acaf4b7/docs/audit-history-query.md).
That check does not special-case deleted resources, so a separate history-read
policy must still govern deleted resources and former, private or
cross-project states. See [Required: `IndexingConfig`](indexer-contract.md#required-indexingconfig)
and [Scope, deletion, and current-resource data](audit-v2-contract.md#scope-deletion-and-current-resource-data).

## Attribution

Send `attribution.actor_ref` (who initiated the change) and
`attribution.effective_actor_ref` (on whose behalf), as `user:<principal>` or
`service:<client name>`, with the caller's token as optional evidence. Never
send names, emails or profiles; the indexer verifies the evidence and keeps the
identity itself. See
[Attribution and authentication](audit-v2-contract.md#attribution-and-authentication).
The remaining attribution work is tracked in
[ops#1527](https://github.com/linuxfoundation/lfx-self-serve-ops/issues/1527).

## Worked example: committee-service

committee-service is the first adopter (`lfx-v2-committee-service` at
`4234f062`). Its
[`docs/committee-audit.md`](https://github.com/linuxfoundation/lfx-v2-committee-service/blob/4234f062/docs/committee-audit.md)
lists every source operation and its origin in "Coverage and non-mutation
classification". In code:

- `internal/infrastructure/postgres/audit_outbox.go:59` writes the outbox event
  as a `mutation` in the same transaction as the change.
- `internal/infrastructure/postgres/audit_capture.go:165-168` selects `reindex`
  instead of `mutation` for derived-field refreshes.
- `internal/infrastructure/postgres/audit_bootstrap.go:84` seeds existing
  resources with `backfill`.

## Publishers that mislabel origin today

These paths refresh the index with an ordinary `created` or `updated` message.
Moved to the audit envelope as they are, each would record a false `mutation`.
Each should use `reindex` (or `backfill` for seeding) when the service adopts
the audit envelope. Source read at each repository's `main` on 2026-12-09.

| Service (commit) | Path |
| --- | --- |
| campaign (`54cff194`) | `internal/infrastructure/postgres/reindex_repo.go:88` |
| committee (`4234f062`) | `cmd/committee-cli/commands/sync/reindex_settings.go:145` |
| project (`47836ce`) | `cmd/project-cli/commands/sync/reindex_projects_runner.go:258-261` |
| meeting (`2a8dea3`) | `scripts/reindex_meetings/main.go` re-puts KV entries; the consumer sets the action at `cmd/meeting-api/eventing/meeting_event_handler.go:664-667` |
| mailing-list (`7c04bc1`) | `scripts/reindex_mailing_lists/main.go` re-puts KV entries; the consumer sets the action at `internal/domain/port/mapping_store.go:44-48` |
| voting (`ff3b448`) | `scripts/reindex-vote-responses/reindex.go` re-puts KV entries; the consumer sets the action at `internal/service/eventsync/resource.go:104-108` |
| member (`159786d`) | `internal/service/backfill_runner.go:402` |
