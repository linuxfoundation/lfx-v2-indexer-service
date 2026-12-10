<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Audited indexer rollout and recovery (schema version 2)

**Default: disabled.** Do not enable an audited publisher until three things are
true. First, the producer has adopted an approved immutable outbox handoff
(#4615): a PostgreSQL mutation/outbox transaction for platform-owned data, or a
CDC outbox insert with a monitored error log for an external system of record
(see [publisher source classes](audit-v2-contract.md#publisher-source-classes)).
Second, its approved snapshot schema has been reviewed. Third, every indexer
replica understands version 2. The history-query endpoint (#4618) has its own
authorization rollout.

## Publisher policy

The operator supplies an existing ConfigMap with a `policy.json` key; it is
mounted read-only. Policies must be reviewed together with the publisher-owned
snapshot schema. No publisher is trusted by default. This is a **shape-only
fixture**, not approval to enable a real publisher:

```json
{
  "publishers": [{
    "publisher": "test-publisher",
    "principal": "fixture@clients",
    "can_attest_actors": true,
    "resources": {
      "fixture_resource": {
        "origins": ["mutation", "backfill", "reindex"],
        "schemas": {
          "fixture.audit.v1": {
            "fields": {
              "name": {"type": "string", "required": true},
              "count": {"type": "integer"}
            }
          }
        }
      }
    }
  }]
}
```

Each snapshot is a closed object: unknown fields, wrong types, missing required
fields, and disallowed credential-related field names fail. Objects and arrays
must declare their nested fields/items; `nullable` must be explicit. Snapshot
values may be at most 16 levels below the root object, counting each object
field and array item as one level. Policy loading rejects schemas that describe
values beyond the same runtime limit. The policy
binds a validated service principal to a publisher namespace, resource types,
origins and versioned snapshot schemas. A source must capture and attest both
historical actor references and may include JWT evidence for each role. The
indexer verifies matching signed principal claims and stores verification flags;
missing/invalid evidence is unverified, not rejected. Add each audited
publisher's API audience to `jwt.actorAudiences` before enabling it, or its
actors are all stored unverified; history is immutable, so this cannot be
repaired afterwards. Do not add those audiences to `jwt.audiences`, which
authenticates publishers. Publishers must not send
profiles, identities or flags. The indexer retains only username/email for users;
service actors have no identity record. See the [actor contract](audit-v2-contract.md#attribution-and-authentication).
Only admit publisher/resource combinations whose source-owned field allowlist
has been approved. Never put tokens, raw headers or user values in this file.

Publisher/event identity is distinct from revision authority. If more than one
publisher can address the same resource identity, all must use one coordinated
authoritative source revision sequence; projection workers copy it unchanged.
Do not register independent revision counters on overlapping resources. Startup
does not infer this coordination. Reindex/sync-echo policies, like mutations,
must target legacy-fenced required types. A backfill-only policy may prepare
an unfenced type, without claiming history coverage; legacy writes may erase
that preparatory guard until the type is fenced and rechecked/rebootstrapped.
Historical-import-only policies also need no current projection fence: they
cannot touch current state and do not establish live audit coverage.

## Historical imports

The [historical import contract](audit-v2-contract.md#historical-imports) is opt-in
under the existing audited runtime. There is no separate unauthenticated import
endpoint or direct-OpenSearch script path. Before granting an import policy:

1. Upgrade every consumer sharing the indexing subjects to understand
   `historical_import`; older consumers reject the origin. Keep dispatch paused
   during rollout and preserve the immutable import manifest/events.
2. Satisfy the existing private-index/mapping/credential/startup requirements
   below. This change does not relax the global nonempty `AUDIT_REQUIRED_TYPES`
   requirement or its approved live-mutation schema coverage; an additional
   historical-only type need not be in that list. Do not list a type as adopted
   merely to import its history.
3. Bind a dedicated import publisher principal/namespace to only the approved
   resource types, `origins: ["historical_import"]`, and reviewed versioned
   snapshot schemas. Do not reuse the broad live publisher grant by default.
   Agree on source occurrence timestamps, stable environment/table/source-row IDs,
   missing mappings, revision semantics, scope/authorization and erasure handling.
4. Deploy the companion query-service reader for unresolved `legacy:` actors
   before dispatch. The agreed [historical attribution mapping](audit-v2-contract.md#historical-attribution-mapping)
   uses current display enrichment for known usernames, service refs for known
   M2M clients, and source-qualified legacy refs with null identity for unresolved
   actors. Do not mint actor JWTs, substitute the importer for an unknown actor,
   or persist display defaults as identity. Current email resolution is not
   historical evidence. Freeze trustworthy identity mappings before building
   immutable events; retain unresolved source IDs and report mapping gaps.
5. Rehearse a bounded dry run in the source tool, then import into an isolated
   test environment. Verify history action/time/snapshots/authorization and
   immutable identity, absence of duplicate appends, byte-unchanged current
   documents/tombstones/revision metadata, and no cleanup or downstream events.
6. Reconcile each source-derived ID/fingerprint against private history using a
   separately approved verification role/tool. A delivery receipt proves identity
   reservation, not completion; PubAck proves broker persistence only. An erased
   ID is a disposition to report, never a reason to mint a replacement event ID.
   No new reconciliation API or import CLI is provided here.

On errors or a safe stop, pause the importer and revoke/pause its origin grant
if necessary. Preserve original bytes, checkpoints and failed-event ownership;
resume with the same IDs/content after repair. Existing handler failures retain
the deployed JetStream retry/NAK behavior. Do not switch failed imports to
`mutation`/`backfill`, truncate snapshots or alter identities to force acceptance.
Rollback pauses dispatch and preserves valid history/receipts/fences; it does not
bulk-delete imported history. Erasure remains a separately authorized operation
coordinated with source exports, manifests, outboxes and backups.

## Provisioning and rollout

1. Provision the private `resource-history-v1` index and the separate private
   `resource-audit-deliveries-v1` identity-receipts index from their opt-in
   chart hooks. Neither has an age-based purge. Apply the chart's opt-in audited
   projection mapping to the existing current-resource index. Verify actual
   mappings on indices that predate these hooks; an existing history index is
   not automatically remapped by the create-only hook. The indexer refuses
   audited startup if either private index does not retain full `_source` or
   enforce all required field types (including nested scope and erasure-fence
   fields) and strict/unindexed private fields, or if any current-index backing
   mapping lacks the unindexed internal ordering fields or its own `_source`.
   `audit_source_revision` must retain doc values for janitor sorting (omitted
   uses OpenSearch's enabled default); an explicit `doc_values:false` is rejected.
   History, receipts, and current-resource targets must each resolve to exactly
   one concrete index. Multi-index current aliases are rejected even with a
   designated write index: revision guards cannot compare documents across
   backing indices. Do not roll over or retarget aliases during audited delivery;
   pause dispatch, preserve/bootstrap revision metadata, and revalidate the
   target before resuming.

   For an existing history index created before the retained-identity revision,
   pause audited dispatch and apply this **additive** mapping update using the
   provisioning role before restarting an audit-enabled indexer with this code
   or setting `audit.enabled=true`:

   ```http
   PUT /resource-history-v1/_mapping
   Content-Type: application/json

   {
     "properties": {
       "actor_ref": { "type": "keyword" },
       "effective_actor_ref": { "type": "keyword" },
       "actor_verified": { "type": "boolean" },
       "effective_actor_verified": { "type": "boolean" }
     }
   }
   ```

   Read back `GET /resource-history-v1/_mapping` and verify all four fields as
   well as the existing `dynamic: strict`, disabled `audit` object and full
   `_source`. Each actor field must be indexed: an omitted `index` uses the
   OpenSearch default `true`; explicit `index: false` is rejected at startup.
   Do not change existing field types, delete/recreate the index or
   overwrite existing history documents. If a target is an alias, perform and
   verify the update on its single concrete history index; repeat per environment.
   An existing incompatible field type or disabled indexing requires a separate
   migration decision, not coercion or disabling strictness. The create-only Helm hook does not
   perform this upgrade, and startup verification deliberately fails until it is
   complete. The additive update does not populate actor fields on older records.
2. Configure OpenSearch roles **outside this chart**. The runtime indexer needs:
   - Create and read access to `resource-history-v1`, including immutable-event
     verification on duplicate delivery; targeted erasure needs its separately
     approved overwrite permission if that primitive is exercised.
   - Create and read access to `resource-audit-deliveries-v1`, including receipt
     read-back for duplicate/identity verification before any history/current write.
   - Current-resource read/write/update access for guarded projections and janitor
     reconciliation, plus mapping metadata reads for startup verification.

   Private history queries require the separately authorized history-query
   service; indexer verification access is not permission to expose history to
   generic/current-resource readers. Those readers must not be granted history
   or delivery-receipt access. Set `opensearch.auth.existingSecret` for the restricted
   indexer runtime role, and `opensearch.auth.provisioningSecret` separately
   for the chart's short-lived mapping Jobs. Helm's auth flag alone does not
   create roles or protect an open cluster. One Secret per namespace can hold
   both credential pairs: set `opensearch.auth.usernameKey`/`passwordKey` and
   `provisioningUsernameKey`/`provisioningPasswordKey` (default `username`/`password`).

   **Credentials are optional.** On a domain that does not enforce access control
   yet, audit can run with `opensearch.auth.enabled=false`: the indexer and setup
   Jobs use the domain unauthenticated, exactly as current-resource indexing does,
   and the indexer logs a startup warning. The private history and delivery-receipt
   indexes are then **protected only by network access**: any client that can reach
   the domain can read them, bypassing the history query service's authorization.
   Use this only where that exposure is accepted (for example, a development
   environment with the same reach as its current-resource index), and do not
   enable audit in an environment whose history must be private until its domain
   enforces access control and the restricted roles above are in place. A partial
   credential pair (username without password, or the reverse) is still rejected.
   Audit mapping checks, history/receipt operations, audited projections, and
   the shared janitor in audit-enabled deployments use a separate HTTP client
   without tracing instrumentation. It preserves the same runtime credentials,
   TLS/connection defaults and timeout settings; this prevents automatic HTTP
   spans from exporting document-ID paths and transport-error details.
   Ordinary indexing retains its existing instrumentation. This is not transport
   encryption: verify HTTPS or an explicitly verified mesh/mTLS exception before rollout,
   because the chart's default OpenSearch URL is HTTP and credentials/audit data
   must be protected in transit.
3. Upgrade all consumers on the shared subjects while `audit.enabled=false`.
   Mixed-version consumers can ACK and discard audit requirements. Rollback
   across that version boundary requires pausing audited publisher dispatch
   and retaining the immutable source outbox for replay.
4. Agree on source revisions and the bootstrap coverage for existing resources.
   Pause **all legacy writes/indexing dispatch for the chosen types**, and verify
   already queued legacy deliveries have drained. Keep audited mutation/outbox
   dispatch paused as well. With approved schemas and issuer/subject permissions
   ready, configure `audit.enabled=true`, a nonempty `audit.requiredTypes`, and
   `audit.policyConfigMap`. The policy must approve mutation and `backfill` for
   each chosen type. Even the first type must be marked required at this stage:
   disabled audit processing cannot consume its backfill, and enabled startup
   requires at least one required type with an approved mutation schema.
   Enable all required private-index/projection-mapping hooks, and OpenSearch auth
   where the domain enforces access control (see step 2).
   Configure each timeout to cover the larger of its audited and legacy budgets:
   - ACK wait: `max(6 × OPENSEARCH_TIMEOUT + 45s, OPENSEARCH_TIMEOUT + OPENSEARCH_BATCH_MAX_WAIT) + 10s`.
   - Drain timeout: `max(6 × OPENSEARCH_TIMEOUT + 45s, OPENSEARCH_TIMEOUT + OPENSEARCH_BATCH_MAX_WAIT) + 5s`.
   - The attribution budget covers three 5s token key fetches and two users'
     5s cache get, 5s directory request and 5s cache set. Each cache operation is
     capped independently, even if `CACHE_TIMEOUT` is configured higher, so a
     cache miss/failure cannot consume the directory fallback's time budget.

   For example, a 1s OpenSearch timeout and 10s batch wait require at least 61s
   ACK wait and 56s drain: the audited budget is larger here. A 60s batch wait
   with the same 1s timeout instead makes legacy batching dominate, requiring
   71s ACK wait and 66s drain. Set the pod
   termination grace period above drain plus shutdown headroom. The chart's
   default 45s/55s/60s timings are deliberately insufficient for the default
   audited OpenSearch request budget.
   Wait until **every indexer replica** has the new configuration and is ready
   before dispatching any backfill; mixed settings can reject those deliveries.
5. While legacy and audited mutation dispatch remain paused, send authorized
   source-owned `backfill` events to initialize revision metadata without
   creating history. Ordinary audited mutations refuse legacy documents without
   this metadata. Resolve all bootstrap/metadata gaps and reconcile pre-existing
   `latest:true` duplicates before starting mutation delivery. Audited cleanup
   allows up to 12 delayed visibility retries for the guarded canonical document,
   then warns and stops if it is still not searchable. On visibility, cleanup
   prefers the guarded document over older legacy live documents or tombstones.
   Investigate/reconcile an exhausted visibility budget rather than relying on
   further automatic retries. This queue remains best-effort
   with overflow monitoring; it is not a replacement for adoption reconciliation.
6. Enable audited mutation dispatch for a canary, then resume supported source
   mutations only through their audited/outbox paths. The indexer refuses legacy
   mutations on `audit.requiredTypes`; unrelated legacy publishers continue
   unchanged. Record the **actual** coverage start date and any gaps for each
   resource type/publisher. No earlier revisions can be reconstructed from
   current search documents alone.

Operator-facing audit erasure/export entry points are deferred from the V2
launch scope; they are not prerequisites for this rollout. The internal erasure
adapter and replay-fence protections remain implemented and tested. This scope
decision does not constitute a privacy/legal sign-off for indefinite retention.

The internal ordering fields on current documents are unindexed and omitted
from query-service's explicit `SourceIncludes`. They do not grant history
access. For equal source revisions, an identical mutation is a no-op; a
different mutation is rejected. Authorized projection-only events may refresh
current state without appending history. A late mutation is kept in history
but cannot replace a newer or same-revision refreshed current projection. At
the same revision, it records/checks the mutation identity without replacing
the body or sending a replacement-body notification. Test these cases on a real
OpenSearch cluster before turning on publisher delivery.

## Monitoring, reconciliation, and erasure

- Alert on the indexer's `JetStream message exhausted delivery attempts —
  durable reconciliation required` log, grouped by stream, sequence, and
  subject. It is emitted only for handler errors at the final attempt, **not**
  every form of delivery exhaustion. A final delivery NAKed while waiting for
  a worker during shutdown can exhaust without that log. Configure independent
  JetStream exhaustion monitoring and periodic source-outbox reconciliation
  so these cases are detected even when no handler-error alert fires.
  The log is a detection signal, **not** a durable repair queue. The stream
  expires after 24h or 10 GiB; the publisher's PostgreSQL outbox must
  remain the original repair source, with no transport or dispatch
  credentials (frozen actor JWT evidence is allowed), preserving event ID,
  source revision, occurrence time and approved snapshots. A broker PubAck
  alone is not proof of successful history/current writes.
- For external system-of-record publishers, alert on the CDC ingester's
  outbox-insert error log and on its attribution-correlation fallback log. An
  outbox-insert failure blocks later changes to that resource. Repair it from the
  source's change feed/replay with the same deterministic event ID before that
  replay window expires, then release the held changes in source order. If it
  cannot be repaired, record the coverage gap. Then re-seed the resource's
  baseline at a recorded source revision or feed position, and resume CDC strictly
  after it. Finally, reconcile the current projection with a separately
  identified `reindex` event at the baseline revision, or a `deleted` tombstone
  if the resource is gone; this creates no history. Correlation fallback is not
  a gap; the change is recorded with the publisher's service actor.
- Alert on janitor warnings containing `visibility retries exhausted;
  reconciliation required`. They mean the canonical document was still missing
  from search after 12 delayed retries; inspect missing revision metadata,
  `latest:false` canonical copies, or a removed/rebuilt document and reconcile
  from the authoritative source. No further visibility retry is scheduled by
  that request.
- Reconcile against source outbox events, not current OpenSearch documents.
  Re-deliver the same immutable event with **fresh service authentication**;
  the indexer first creates/verifies history and then conditionally writes
  current state. This normal replay path also restores missing history when
  current state already exists; a guarded current no-op emits no new
  notification. No separate history-repair operator API is provided. Do not invent a fresh ID or
  actor identity on replay. Existing history is checked before any directory
  lookup and retains the first append's identity/verification.
- Terminal-error classification is a separate shared-consumer follow-up. The
  current consumer NAKs all handler errors up to its five-delivery limit,
  including deterministic admission, erasure-fence and identity/revision
  conflicts. Inspect the error category and reconcile configuration/source
  defects rather than blindly redelivering those permanent rejections. An
  exhausted-delivery signal is not proof of a transient outage or missing history.
- Approved audit data, including captured personal fields, has no age-based
  expiry. A targeted erasure overwrites the single publisher/event document
  with a permanent minimal fence. If this primitive is exercised, coordinate
  source outbox copies, identity-cache entries and backups;
  a fence in OpenSearch alone does not erase those copies. No age-based job
  purges the index or the fence. Deleted-committee history access fails closed
  when its committee FGA tuples are gone; public-resource grants never grant
  history access.
