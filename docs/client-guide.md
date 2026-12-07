<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Client Guide: Indexing Resources in LFX

This guide explains how to send messages to the LFX Indexer Service to index your resources in OpenSearch.
It is a caller-facing walkthrough. The authoritative generic envelope,
`IndexingConfig`, OpenSearch document fields, event semantics, and schema
evolution policy live in [`docs/indexer-contract.md`](indexer-contract.md).

Existing unversioned publishers remain supported. Public audit envelope version
2 builders/types/validators are available, but **the consumer rejects version 2 before
writing anything**. Do not start audited outbox delivery yet. The full contract
and enablement requirements live in [audit-v2-contract.md](audit-v2-contract.md).
Before deploying the discriminator reservation, follow the bounded source
inventory and staging checks in [publisher-compatibility.md](publisher-compatibility.md).

## Table of Contents

- [Overview](#overview)
- [Message Format](#message-format)
- [Audit Envelope Version 2](#audit-envelope-version-2)
- [Using indexing_config](#using-indexing_config)
- [Literal Values](#literal-values-in-indexing_config)
- [Field Reference](#field-reference)
- [Examples](#examples)
- [Best Practices](#best-practices)

## Overview

The LFX Indexer Service processes messages from NATS and indexes resources into OpenSearch for search and discovery. Clients should provide complete indexing metadata via the `indexing_config` field to ensure proper access control and search behavior.

## Message Format

Existing platform V2 messages use `IndexerMessageEnvelope` without setting the
new version/audit fields. Platform V2 (`lfx.index.*`) is not the same thing as
audit envelope version 2 (`schema_version: 2`).

```go
type IndexerMessageEnvelope struct {
    SchemaVersion  int                     `json:"schema_version,omitempty"` // Omit for existing messages; processing disabled
    Audit          *AuditEvent             `json:"audit,omitempty"`          // Required by envelope version 2
    Action         constants.MessageAction `json:"action"`                   // ActionCreated, ActionUpdated, or ActionDeleted
    Headers        map[string]string       `json:"headers"`                  // Authentication headers
    Data           any                     `json:"data"`                     // Object, or UID string for deletes
    Tags           []string                `json:"tags,omitempty"`           // Optional exact tags
    IndexingConfig *IndexingConfig         `json:"indexing_config,omitempty"` // Required for create/update; optional on legacy delete
}
```

### Publishing Messages

Publish to NATS subjects:

- **Object-specific**: `lfx.index.<object_type>` (e.g., `lfx.index.project`)

Do not add a version token to the resource subject suffix. A mixed-version
consumer fleet needs coordinated rollout or a separately provisioned isolated
audit stream; no new audited subject/subscription is provisioned in this release.

## Audit Envelope Version 2

This example shows the versioned **wire** format, not a message the current
consumer will process. `fixture.audit.v1` is illustrative/test-only, not an
approved production snapshot schema or authorization policy.

```json
{
  "schema_version": 2,
  "action": "updated",
  "headers": {
    "authorization": "Bearer <fresh-service-token>"
  },
  "data": {
    "uid": "fixture-resource",
    "name": "Updated Fixture"
  },
  "indexing_config": {
    "object_id": "fixture-resource",
    "access_check_object": "fixture_resource:fixture-resource",
    "access_check_relation": "viewer",
    "history_check_object": "project:fixture-project",
    "history_check_relation": "auditor"
  },
  "audit": {
    "event_id": "fixture-event-1",
    "publisher": "test-publisher",
    "occurred_at": "2026-10-29T16:00:00Z",
    "resource_revision": 42,
    "origin": "mutation",
    "attribution": {
      "actor_ref": "user:testuser01",
      "effective_actor_ref": "user:testuser01"
    },
    "scope": {
      "before": ["project:fixture-project"],
      "after": ["project:fixture-project"]
    },
    "content": {
      "schema": "fixture.audit.v1",
      "representation": "snapshots",
      "before": {"name": "Previous Fixture"},
      "after": {"name": "Updated Fixture"}
    }
  }
}
```

- Freeze the immutable event at your publisher class's freeze point. Platform-owned
  data commits the event and the resource mutation in one PostgreSQL transaction.
  An external system of record inserts it into the outbox from CDC, or emits a
  monitored error log. See
  [publisher source classes](audit-v2-contract.md#publisher-source-classes).
  Do not persist the example's `headers` in the outbox; attach fresh
  service authentication when the relay dispatches it.
- Preserve event identity, source occurrence time/revision, attribution, scope,
  and approved snapshots on every retry. A new processing attempt is not a new
  business mutation.
- Supply explicit actor refs and optional `actor_jwt`/`effective_actor_jwt` evidence.
  The indexer checks matching signed principals, then strips JWTs. Missing/expired
  evidence is unverified, not rejected. Evidence tokens are issued for your API's
  audience, so the indexer must list that audience in `JWT_ACTOR_AUDIENCES`
  (chart `jwt.actorAudiences`); otherwise every actor is stored unverified. Publishers must not send profiles,
  identities or verification flags, even as null/false. The indexer retains only
  username/email; history readers resolve name/avatar live. See the actor rules in
  [the audit contract](audit-v2-contract.md#attribution-and-authentication).
- Retained identity is private audit data, never public search data or log context.
  History authorization, retention and erasure/replay controls must cover it.
- Creates require after scope/snapshot only; updates require both sides; deletes
  require before scope/snapshot only and matching UID/config identity. All audited
  deletes require complete concrete `IndexingConfig`; no legacy mismatch fallback.
- Use `types.DecodeV2Envelope` for untrusted JSON and `envelope.ValidateV2` for
  typed preflight, supplying an `AuditContentValidator` enforcing the registered
  schema's publisher/resource ownership and exact permitted fields. Nil validators
  reject mutations; no production registry is supplied here. Never use a permit-all
  callback or a sensitive-field denylist as a substitute.
- Structural preflight does not authenticate a publisher, authorize delegation or
  origin suppression, or enable storage. Current runtime admission rejects even
  a valid preflight result; do not treat it as a rollout-ready capability.
- Version 2 strings are literal, like every `indexing_config` string. Materialize
  intended values before committing the outbox event. Free text/profile strings
  containing `{{ ... }}` remain valid prose; ID/auth references must be concrete.
- Projection-only origins (`reindex`, `backfill`, `sync_echo`) omit content and
  need explicit producer authorization. System-driven domain changes still use
  `mutation`. None of these versioned origins are processed yet.

The [owner contract](audit-v2-contract.md) defines strict parsing, numeric bounds,
snapshot rules, trust boundaries, deduplication, ordering, and rollout obligations.

## Using indexing_config

Create and update messages must include `indexing_config`. Legacy deletes may
omit it or supply complete deletion scope/history context: only matching config
context is retained, and a mismatched ID warns and falls back to the legacy
tombstone. Deletes replace the current document with a tombstone; they do not
remove a retained history record or create revision history. Audited deletes
have stricter requirements in the version 2 contract.

**Benefits:**

- Full control over indexing behavior
- Explicit access control configuration
- Works for any object type
- Consistent indexing across all clients

**Example:**

```json
{
  "action": "created",
  "headers": {
    "authorization": "Bearer <token>"
  },
  "data": {
    "uid": "proj-123",
    "name": "My Project",
    "slug": "my-project",
    "description": "A sample project"
  },
  "indexing_config": {
    "object_id": "proj-123",
    "public": true,
    "access_check_object": "project:proj-123",
    "access_check_relation": "viewer",
    "history_check_object": "project:proj-123",
    "history_check_relation": "historian",
    "sort_name": "my project",
    "name_and_aliases": ["My Project", "my-project"],
    "parent_refs": ["org:org-456"],
    "tags": ["uid:proj-123", "slug:my-project", "featured", "active"],
    "fulltext": "My Project - A sample project for demonstration"
  }
}
```

The server will:

- Use the provided config directly
- Set server-side fields: `latest` and action timestamps (not attribution)
- Index the document with your exact specifications

### Literal Values in `indexing_config`

Every `indexing_config` value is stored exactly as sent. The indexer does not expand `{{ ... }}` template references (removed in lfx-self-serve-ops#1367), so send concrete values built from your resource:

- Search fields (`sort_name`, `name_and_aliases`, `fulltext`, `tags`, `contacts`) may contain any text, including end-user text that looks like `{{ ... }}`; it is indexed unchanged. A backslash is not an escape: `\{{` is stored as `\{{`.
- Identity and authorization fields (`object_id`, `access_check_object`, `access_check_relation`, `history_check_object`, `history_check_relation`, and each `parent_refs` entry) must not contain `{{`. A message with a template reference in any of them is rejected, so a publisher that still sends templates fails loudly instead of indexing every resource under the same literal ID.

## Field Reference

### Required Fields (All Messages)

| Field | Type | Description |
|-------|------|-------------|
| `action` | string | Operation type: `"created"`, `"updated"`, or `"deleted"` |
| `headers` | object | Authentication headers (must include `authorization` for V2) |
| `data` | object/string | Resource data (object for create/update, string ID for delete) |

### Top-Level Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `tags` | array | No | Optional exact tags merged with `indexing_config.tags`. Prefer `indexing_config.tags` for new publishers. |
| `indexing_config` | object | Yes (create/update) | Indexing metadata controlling access control, search, and sort behavior. Not required for delete. |
| `schema_version` | integer | Omit for legacy | Explicit audit envelope version; only version 2 is defined, and runtime processing is disabled. |
| `audit` | object | Version 2 only | Immutable source event metadata and approved content; never silently downgraded or stored in current `data`. |

### IndexingConfig Fields

#### Required `indexing_config` Fields

| Field | Type | Description | Example |
|-------|------|-------------|---------|
| `object_id` | string | Unique identifier for the resource | `"proj-123"` |
| `access_check_object` | string | FGA object for access checks | `"project:proj-123"` |
| `access_check_relation` | string | FGA relation for access checks | `"viewer"` |
| `history_check_object` | string | FGA object for history checks | `"project:proj-123"` |
| `history_check_relation` | string | FGA relation for history checks | `"historian"` |

#### Optional `indexing_config` Fields

| Field | Type | Description | Example |
|-------|------|-------------|---------|
| `public` | boolean | Whether resource is publicly accessible | `true` |
| `sort_name` | string | Normalized name for sorting | `"my project"` |
| `name_and_aliases` | array | Names and aliases for search | `["My Project", "MP"]` |
| `parent_refs` | array | References to parent resources | `["org:org-456"]` |
| `tags` | array | Exact-match tags for filtering | `["uid:proj-123", "status:active"]` |
| `fulltext` | string | Full-text search content | `"searchable content"` |
| `contacts` | array | Contact information for the resource (see Contact structure below) | See example below |

#### Contact Structure

Each contact in the `contacts` array supports the following fields:

| Field | Type | Description | Example |
|-------|------|-------------|---------|
| `lfx_principal` | string | LFX principal ID for the contact | `"user:user-123"` |
| `name` | string | Display name of the contact | `"Test User 1"` |
| `emails` | array | Email addresses for the contact | `["user-1@example.com"]` |
| `bot` | boolean | Whether the contact is a bot account | `false` |
| `profile` | object | Additional profile information | `{"title": "Developer"}` |

**Example contacts array:**

```json
{
  "contacts": [
    {
      "lfx_principal": "user:user-123",
      "name": "Test User 1",
      "emails": ["user-1@example.com", "user-1-alt@example.com"],
      "bot": false,
      "profile": {
        "title": "Project Lead",
        "organization": "ACME Corp"
      }
    },
    {
      "name": "Test User 2",
      "emails": ["user-2@example.com"]
    }
  ]
}
```

### Server-Side Fields (Automatically Set)

These fields are **always set by the server** and should **not** be included in your message:

| Field | Description | Set By |
|-------|-------------|--------|
| `latest` | Boolean flag (always `true`) | Server |
| `created_at` | Timestamp for create actions | Server (from message timestamp) |
| `updated_at` | Timestamp for update actions | Server (from message timestamp) |
| `deleted_at` | Timestamp for delete actions | Server (from message timestamp) |

## Examples

### Example 1: Create Resource

**NATS Subject:** `lfx.index.project`

```json
{
  "action": "created",
  "headers": {
    "authorization": "Bearer eyJhbGc..."
  },
  "data": {
    "uid": "proj-123",
    "name": "My Project",
    "slug": "my-project",
    "parent_id": "org-456"
  },
  "indexing_config": {
    "object_id": "proj-123",
    "public": true,
    "access_check_object": "project:proj-123",
    "access_check_relation": "viewer",
    "history_check_object": "project:proj-123",
    "history_check_relation": "historian",
    "sort_name": "my project",
    "name_and_aliases": ["My Project", "my-project"],
    "parent_refs": ["org:org-456"],
    "tags": ["uid:proj-123", "slug:my-project", "featured"],
    "fulltext": "My Project - A sample project"
  }
}
```

### Example 2: Update Resource

**NATS Subject:** `lfx.index.project`

```json
{
  "action": "updated",
  "headers": {
    "authorization": "Bearer eyJhbGc..."
  },
  "data": {
    "uid": "proj-123",
    "name": "Updated Project Name",
    "slug": "my-project"
  },
  "indexing_config": {
    "object_id": "proj-123",
    "public": false,
    "access_check_object": "project:proj-123",
    "access_check_relation": "viewer",
    "history_check_object": "project:proj-123",
    "history_check_relation": "historian",
    "sort_name": "updated project name",
    "name_and_aliases": ["Updated Project Name"]
  }
}
```

### Example 3: Delete Resource

**NATS Subject:** `lfx.index.project`

```json
{
  "action": "deleted",
  "headers": {
    "authorization": "Bearer eyJhbGc..."
  },
  "data": "proj-123"
}
```

For legacy deletes, `indexing_config` is optional. Providing a complete config
preserves matching scope/history context, but still does not create append-only
history. Top-level legacy tags remain unchanged; do not
reuse those payloads as approved version 2 snapshots.

## Best Practices

### Access Control

1. **FGA Pattern**: Use the pattern `<type>:<id>#<relation>` for FGA queries
   - Example: `project:proj-123#viewer`

2. **Access vs History**: Distinguish between access and history permissions
   - `access_check_*`: Who can view the current state
   - `history_check_*`: Metadata for separately authorized history reads; no history endpoint or append-only store is currently implemented

3. **Public Flag**: Set appropriately to enable/disable public access
   - `true`: Resource is publicly searchable
   - `false`: Resource requires authorization

### Search Optimization

1. **sort_name**: Normalize for consistent sorting
   - Lowercase
   - Remove special characters
   - Example: "My Project!" → "my project"

2. **name_and_aliases**: Include all searchable variations
   - Full name
   - Short name
   - Common abbreviations
   - Slug/URL-friendly name

3. **parent_refs**: Maintain resource hierarchy
   - Use format: `<type>:<id>`
   - Example: `["org:org-456", "team:team-789"]`

4. **tags**: Add categorical tags
   - Keep tags concise
   - Use consistent naming conventions
   - Example: `["uid:proj-123", "status:active", "featured"]`

5. **fulltext**: Construct comprehensive search text
   - Include name, description, and other searchable content
   - Keep it concise but complete

### Authentication

1. **V2 Messages**: Always include `authorization` header

   ```json
   "headers": {
     "authorization": "Bearer <jwt-token>"
   }
   ```

2. **Token Requirements**:
   - Unversioned messages: the header must be present and non-empty but is **not
     validated**, as before audit; existing publishers send service-identity
     strings (for example `Bearer lfx-v2-committee-service`) rather than JWTs.
   - Audited (version 2) messages: must carry a valid Heimdall JWT whose principal
     matches the publisher's audit policy; invalid or expired credentials reject
     processing (see the audit contract).
   - Neither populates top-level current-document attribution; audit identity is
     retained only in private history through the separate audit workflow

### Error Handling

The deployed JetStream consumer does **not** return application `OK`/`ERROR`
results to publishers. Core `conn.Request()` on a captured subject can receive
a JetStream persistence acknowledgment, not a processing result. A durable
outbox relay on this path uses JetStream publish and waits for `PubAck`, which
confirms broker storage only: mark the row broker-delivered but do not clear it.
Processing failures are NAKed/retried independently; monitor exhausted
deliveries and reconcile from the retained outbox rows. For an application
result, use request/reply on `lfx.indexer.index.<object_type>` (see
[indexer-contract.md](indexer-contract.md#requestreply-delivery-lfxindexerindexobject_type)).
Do not publish version 2
yet: its admission rejection exhausts the existing bounded retry budget.

Common errors:

- Missing required `indexing_config` fields
- Invalid action type
- Missing authorization header
- Malformed FGA queries
- Reserved audit/version fields on a legacy message
- Unsupported version or version 2 processing not enabled

### Performance Considerations

1. **Message Size**: `indexing_config` increases payload size
   - Average overhead: ~500-1000 bytes
   - Consider compression for high-volume scenarios

2. **Processing Speed**: `indexing_config` is required and drives all indexing decisions
   - Reduced server CPU usage

3. **Batch Operations**: Use NATS queue groups for load balancing
   - Service uses queue group: `lfx.indexer.queue`
   - Messages distributed across instances

## Go Client Example

Use the importable `pkg/types` library, not a local copy of the envelope types.
The runnable, compile-tested [version 2 example](../examples/audit-v2/main.go)
constructs the nested metadata, validates, freezes/restores outbox data, attaches
fresh dispatch authentication, marshals, and waits for a JetStream `PubAck`.
Run its **offline-only default** with:

```bash
go run ./examples/audit-v2
```

It uses a closed **test-only** snapshot schema, not a production registry. It
does not print event payloads, profiles, credentials, or raw transport errors.

### Build once at the source operation

All helpers are in `github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types`:

| Helper | Purpose |
| --- | --- |
| `NewAuditAttribution(actor, effective)` | Capture refs and optional actor JWT evidence; nil effective means the same actor |
| `NewAuditSnapshots(schema, before, after)` | Copy raw object snapshots and set the snapshots representation; nil means an absent side |
| `NewMessageV2(objectType, MessageV2Options, validator)` | Construct, fully preflight, and freeze a header-free version 2 event |
| `RestoreMessageV2(payload, objectType, validator)` | Strictly validate frozen outbox JSON, rejecting transport headers |
| `event.Envelope(freshAuthorization, validator)` | Return an independent dispatch envelope with fresh lowercase authorization |

For example, after capturing the initiating actor and optional signed evidence:

```go
attribution, err := types.NewAuditAttribution(types.AuditActor{
    Ref: initiatingActorRef, JWT: actorJWT, // optional; never the relay credential
}, nil) // For delegation, supply a separately captured effective AuditActor.
if err != nil {
    return err
}
content, err := types.NewAuditSnapshots(approvedSchema, beforeJSON, afterJSON)
if err != nil {
    return err
}
event, err := types.NewMessageV2(objectType, types.MessageV2Options{
    Action: action, Data: sanitizedIndexData, IndexingConfig: concreteConfig,
    Audit: types.AuditEvent{
        EventID: sourceEventID, Publisher: publisher,
        OccurredAt: sourceOccurredAt, ResourceRevision: sourceRevision,
        Origin: types.AuditOriginMutation, Attribution: attribution,
        Scope: types.AuditScope{Before: beforeScope, After: afterScope},
        Content: content,
    },
}, approvedSchemaValidator)
if err != nil {
    return err
}
outboxJSON, err := json.Marshal(event)
if err != nil {
    return err
}
// Persist outboxJSON and objectType once at your freeze point: atomically with
// the mutation (platform-owned) or at the CDC outbox insert (external source).
// Neither the options nor frozen event accepts transport authentication.
```

The names above represent values captured at the freeze point, not relay
lookups. For a change a platform service initiates in an external system of
record, capture the initiating principal and optional actor JWT at the source
write instead, because the CDC event may not carry them (see
[external system-of-record attribution](audit-v2-contract.md#external-system-of-record-attribution)).
Helpers never generate event IDs, revisions, timestamps, actors or user
attributes, and never fetch profiles or publish messages. They copy their inputs;
later changes to caller data or returned dispatch envelopes cannot change the
frozen event. Reconstruct retries with `RestoreMessageV2`, not a fresh source read.
Persist only the sanitized index projection and approved snapshots/attribution;
the library cannot identify secrets hidden in arbitrary top-level resource data.

- **Create:** `ActionCreated`, object data, after scope/snapshot only.
- **Update:** `ActionUpdated`, object data, both before and after scope/snapshots.
- **Delete:** `ActionDeleted`, bare UID data matching `IndexingConfig.ObjectID`,
  before scope/snapshot only. Complete config is still required.
- **Projection:** choose `AuditOriginReindex`, `AuditOriginBackfill`, or
  `AuditOriginSyncEcho` explicitly and leave `Content` nil. Identity/time/revision,
  attribution, action-specific scope, data, and config remain required. Do not
  use projection origins to suppress a real mutation's audit requirement.
- **Unsigned user:** keep the explicit user ref and omit JWT evidence. The indexer
  retains username and resolves primary email, retrying transient lookup failures.
- **Service actor:** use an explicit `service:` ref; never infer
  a service actor from missing request authentication.

Snapshot construction checks JSON object shape; **only complete message
construction/restore/dispatch validates schema ownership and its allowlist**.
Every mutation requires an `AuditContentValidator`; nil fails closed. Use a
deterministic, side-effect-free approved registry, never a permit-all callback.
All errors from the schema callback are replaced with a privacy-safe rejection.

### Dispatch only after audited-delivery rollout

The offline builder is **not** an enablement switch. Before actual audited
delivery, complete every [rollout prerequisite](audit-v2-contract.md#rollout-coexistence-and-rollback):
history storage/recovery, trusted publisher/actor/origin admission, approved
schemas, history authorization, retention/erasure/replay fences, revision guards,
operational monitoring, and a fully compatible consumer fleet (or a separately
provisioned isolated audited stream). Current consumers reject all origins.

The example's send path requires `AUDIT_V2_EXAMPLE_SEND=isolated-test-only`, an
explicit `NATS_URL`, and fresh `INDEXER_AUTHORIZATION`. Use it **only on a separately
provisioned isolated test broker/compatible consumer**, not shared indexing
subjects in an existing environment. The test fixture schema is never production
approval. No production audited enablement flag is introduced here.

At dispatch, restore the immutable event, call `event.Envelope` with fresh service
authorization, then validate/marshal and use JetStream synchronous publish as in
the example. Never persist that dispatch envelope, dispatch credentials, raw
headers or directory profiles in an outbox. Optional actor JWT evidence remains
in the frozen source payload until outbox retention prunes it. Protect that store
and do not log its contents. The library stores frozen JSON with
null headers; it is deliberately not directly dispatchable. Retain the resource
type alongside it because the subject is not encoded in the envelope.

A `PubAck` means **broker persistence only**, not successful indexing or history
storage. Timeout/unknown outcome means retry the same event; preserve its original
identity and captured attribution. JetStream message-ID deduplication is bounded by
the broker's deduplication window and is not audit idempotency. Retain the repair
source for the recovery window and monitor exhausted consumer deliveries.

### Existing unversioned callers

Continue using `types.IndexerMessageEnvelope` without `SchemaVersion` or `Audit`.
The existing wire format and admission behavior are unchanged. Do not adopt the
version 2 builders merely to send today's current-resource messages. For reliable
legacy delivery, marshal with error handling and use JetStream publishing with a
`PubAck` rather than the old fire-and-forget example; it still does not confirm
consumer processing.

## Troubleshooting

### Issue: Document missing server-side fields

**Problem**: `latest` or timestamp fields are missing in OpenSearch.

**Solution**: Confirm successful processing in the consumer's operational evidence
and the indexed result; a publish acknowledgment is not processing confirmation.
Create/update documents get `created_at` or `updated_at`; delete documents get
`deleted_at`. Top-level attribution fields (`created_by*`, `updated_by*`, and
`deleted_by*`) are intentionally absent from current documents and event bodies.
Unversioned messages need a non-empty lower-case `authorization` header, but it is
not validated; only audited (version 2) messages are JWT-authenticated.
Only the platform V2 protocol and past-tense actions are supported.

### Issue: "indexing_config is required" error

**Problem**: Sending create/update messages without an `indexing_config` block.

**Solution**: Add `indexing_config` to your message. The indexer is data-agnostic and requires clients to provide complete indexing metadata.

### Issue: Access control not working

**Problem**: Users can't access indexed resources.

**Solution**: Verify FGA configuration:

- Check `access_check_object` matches your FGA object pattern
- Verify `access_check_relation` is configured in FGA
- Ensure `public` flag is set correctly

### Issue: Search not finding resources

**Problem**: Resources don't appear in search results.

**Solution**: Improve searchability fields:

- Add comprehensive `name_and_aliases`
- Set meaningful `fulltext` content
- Add relevant `tags`
- Verify `public` flag for public searches

## Additional Resources

- [Architecture Overview](../CLAUDE.md) - System architecture and design patterns
- [README](../README.md) - Project overview and setup instructions
- [Audit envelope version 2](audit-v2-contract.md) - Public contract, current rejection, and enablement requirements
- [History storage design](audit-history-design.md) - Remaining persistence/recovery work
- [OpenFGA Documentation](https://openfga.dev/) - Fine-Grained Authorization reference
