# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

> **Central LFX skills:**
> - Start with `/lfx-skills:lfx` for cross-repo tasks, "where does X live" questions, owner/peer repo routing, or missing checkouts.
> - Use `/lfx-skills:lfx-platform-architecture` after routing when you need platform composition, V2 service classes, write/read/access-check/indexing flows, NATS/KV ownership, or handoff points across FGA, indexer, query, Heimdall, OpenFGA, Helm, or ArgoCD.
> - The repo-local `indexer-service-dev` skill auto-attaches on Go paths (`cmd/`, `internal/`, `pkg/`, `**/*.go`, `Makefile`, `go.mod`, `go.sum`). It owns the layer boundaries, logging wrapper, NATS subscriber pattern, OpenSearch storage pattern, mocks layout, layer-specific test targets, errors, formatting, lint, and license headers for this repo.
> - This repo OWNS the indexer event contract. Other V2 services route here to publish index events. The authoritative contract lives in `docs/indexer-contract.md`; the publisher workflow is the local `.claude/skills/indexer-publishing/` skill; contract-sensitive paths are covered by the local `.claude/rules/indexer-contract.md` rule.
> - Repo-owned docs under `docs/` are canonical for the generic indexer contract and caller examples.
> - If the plugin is missing, install with `/plugin marketplace add linuxfoundation/lfx-skills` then `/plugin install lfx-skills@lfx-skills`.

## Essential Commands

### Development Workflow

```bash
# Setup and build
make setup                    # Download dependencies and setup environment
make build-local             # Build for local development
make run                     # Run service locally with environment setup

# Code quality (run before committing)
make lint                    # Run golangci-lint (install if needed)
make test                    # Run all tests with race detection and coverage
make quality                 # Run fmt, vet, lint, and test together

# Layer-specific testing
make test-domain             # Test business logic only
make test-infrastructure     # Test external integrations
make test-application        # Test workflow coordination
make test-presentation       # Test message handlers

# Production builds
make build                   # Build for Linux deployment (Docker)
make docker-build           # Build container image
make helm-install           # Deploy using Helm chart
```

### Debugging and Health Checks

```bash
# Configuration validation
./bin/lfx-indexer -check-config

# Health endpoints
curl http://localhost:8080/livez    # Kubernetes liveness probe
curl http://localhost:8080/readyz   # Kubernetes readiness probe
curl http://localhost:8080/health   # General health status

# Debug logging
LOG_LEVEL=debug make run
```

## Architecture Overview

This is a **Clean Architecture** implementation processing platform V2 NATS messages (`lfx.index.>`) into OpenSearch documents with queue group load balancing. Unversioned current writes and opt-in audit envelopes share the supported subject namespace.

## Agent Guidance

Repo-owned guidance is split between contract docs and the local skills:

- `docs/indexer-contract.md`: authoritative event contract (envelope, `IndexingConfig`, OpenSearch document fields, schema evolution policy). Other V2 services link here rather than copy.
- `docs/client-guide.md`: publisher-facing usage walkthrough (for publishers in other services).
- `docs/audit-v2-contract.md`: audit envelope version 2 types, strict preflight
  validation, and fail-closed runtime admission. Audited history processing is
  opt-in and disabled by default.
- `docs/audit-history-design.md`: implemented storage/recovery behavior, validation
  coverage, and remaining production rollout gates.
- `docs/audit-rollout.md`: publisher policy, provisioning, coexistence,
  reconciliation, and erasure runbook.
- `docs/publisher-compatibility.md`: source-only legacy publisher inventory and
  staging/canary checks before deploying the discriminator reservation.
- `.claude/skills/indexer-service-dev/`: repo-local Go conventions (auto-attaches on Go paths).
- `.claude/skills/indexer-publishing/`: workflow for any change on the indexer write path (both indexer-internal and publishers in other repos).
- `.claude/rules/indexer-contract.md`: enforced policy on contract-sensitive paths (action constants, additive envelope changes, no new top-level OpenSearch fields without coordination).

Read the contract doc before changing index message handling or advising resource services on indexer publishing.

## Consumed Cross-Repo Contracts

This repo depends on contracts owned elsewhere. Do not copy or infer them from
local examples. Read the owner file before changing access coordination, query
coordination, or publisher guidance.

- Generic FGA envelope and access-check contract:
  `lfx-v2-fga-sync/docs/fga-sync-contract.md`
- Query-service read behavior over indexed documents:
  `lfx-v2-query-service/docs/query-service-contract.md`
- Per-resource indexer emission contracts:
  `<resource-service>/docs/indexer-contract.md`

Use `/lfx-skills:lfx` if an owner repo is missing locally, the path has moved,
or the task needs additional peer repos.

### Layer Boundaries (Dependency Rule: Inner layers cannot depend on outer layers)

1. **Domain Layer** (`internal/domain/`): Pure business logic and interfaces
   - `contracts/`: Core entities (`LFXTransaction`, `TransactionBody`) and repository interfaces
   - `services/indexer_service.go`: Central business logic (1100+ lines)

2. **Application Layer** (`internal/application/`): Use case orchestration
   - `message_processor.go`: Coordinates current-resource and audited V2 workflows
   - `audit_workflow.go`: Opt-in publisher admission, delivery reservation,
     history-first persistence and guarded current projection through domain ports

3. **Infrastructure Layer** (`internal/infrastructure/`): External service adapters
   - `messaging/`: NATS client with queue group support
   - `storage/`: OpenSearch document indexing
   - `auth/`: JWT validation against Heimdall service
   - `cleanup/`: Background conflict resolution

4. **Presentation Layer** (`internal/presentation/handlers/`): Protocol concerns
   - `indexing_message_handler.go`: NATS message handling
   - `health_handler.go`: Kubernetes health endpoints

### Message Processing Flow

```
NATS → MessagingRepository → IndexingMessageHandler → MessageProcessor
  ├─ legacy → IndexerService → current-resource bulk writes → best-effort event
  └─ audit v2 (opt-in) → AuditWorkflow
       → admission → private delivery receipt
       ├─ historical_import → append/verify history → return (no projection, cleanup or event)
       └─ mutation/reindex/backfill/sync_echo
            → append/verify history (mutation only)
            → guarded current projection → audited cleanup
            → best-effort event only after an actual current-body replacement
```

### Domain Events (Outbound)

Legacy current writes attempt a NATS event on `lfx.{object_type}.{action}`.
Audited processing publishes only after an actual current-body replacement:
receipt/history appends, guarded no-ops, metadata-only updates and replay that
only restores history do not publish. Delivery remains best-effort, not a
durable/exactly-once notification guarantee. Envelope shape, `IndexingEvent` payload, wildcard
subscriptions, and failure semantics are documented in the authoritative
`docs/indexer-contract.md`. Cross-service topology lives in the
central `/lfx-skills:lfx-platform-architecture` skill.

### Critical Patterns

**Message Routing**: Only the platform V2 subject prefix (`lfx.index.`) is supported. Resource names such as `v1_meeting` are unaffected; audit-envelope versioning is independent.

**Authentication**:

- Unversioned (legacy) messages: the lower-case `authorization` header key in the NATS JSON envelope is required but **not validated**; existing publishers send service-identity strings, not JWTs. Do not add authentication to this path without migrating every publisher first.
- Audited (version 2) messages: a Heimdall JWT validated by the audit workflow against the publisher's policy principal.
- Current writes do not collect `x-on-behalf-of` identities or populate attribution fields. Delegated actor evidence belongs in `audit.attribution` under the audited workflow's separate verification policy.

**Configuration**: CLI flags > Environment variables > Defaults

## Required Environment Variables

```bash
# Core services (required)
NATS_URL=nats://nats:4222
OPENSEARCH_URL=http://localhost:9200
JWKS_URL=http://localhost:4457/.well-known/jwks

# Message processing
NATS_QUEUE=lfx.indexer.queue
NATS_MAX_RECONNECTS=-1          # -1 = infinite reconnects (recommended for production)
OPENSEARCH_INDEX=resources
OPENSEARCH_TIMEOUT=30s          # ResponseHeaderTimeout for direct (non-batched) calls: bounds first-byte wait, body reads are not bounded there. BatchIndexer flushes apply it as an end-to-end deadline covering the whole bulk request, body reads included
NATS_INDEXING_SUBJECT=lfx.index.>

# Optional configuration
PORT=8080
LOG_LEVEL=info
JANITOR_ENABLED=true
CACHE_BACKEND=none              # FGA check cache: natskv, valkey or none; LEGACY_ACCESS_MUTATION_ENABLED=true needs natskv with CACHE_BUCKET=fga-sync-cache, or valkey with FGA_SYNC_RETIRED=true
```

## Development Guidelines

Layer boundaries, NATS handler patterns, OpenSearch storage patterns, logging, errors, tests, formatter, lint, and license headers are all owned by `.claude/skills/indexer-service-dev/SKILL.md` (auto-attaches on Go paths).

### Go Toolchain Version

Application builds use `.go-version` and the matching `go.mod` **toolchain**
directive; `osv-scanner.toml`'s `GoVersionOverride` must match that build patch.
`make check-toolchain` verifies all three pins and requires the exact actual
compiler version (ignoring experiment suffixes). Make targets and Docker builds
explicitly select that compiler via `GOTOOLCHAIN=go<.go-version>`; PR/release
workflows install it with `setup-go`. The
`go.mod` **go** directive remains the lower compatibility minimum for the
bundled MegaLinter compiler; the ceiling below still applies to that directive,
not the separate patched application-build toolchain. Do not remove the build
guard or override the scanner's version without aligning the actual builds.

Freely bump `go.mod`'s `go` directive to the latest available *patch*
release (e.g. `1.X.Y` → `1.X.{Y+1}`) to pick up security fixes. Do **not**
bump the *minor* version (e.g. `1.X.x` → `1.{X+1}.x`) unless the user
explicitly asks for it, **and** you've validated it against the Go version
MegaLinter itself bundles -- MegaLinter's `golangci-lint` binary is
statically compiled against a specific Go version and refuses to analyze a
module whose `go.mod` directive is newer than that. (This is a property of
`golangci-lint` itself, not of MegaLinter's `osv-scanner`-based
`REPOSITORY_OSV_SCANNER` check, which is a separate, unrelated linter.) A
`go.mod` directive newer than what `golangci-lint` was built with breaks it
outright. This is a hard ceiling with no environment-variable workaround --
`GOTOOLCHAIN: auto` only affects invocations of the `go` command itself
and does nothing for this precompiled binary's own internal version
checks (confirmed empirically: setting it in both the workflow and
`.mega-linter.yml` still failed).

To find MegaLinter's bundled Go version:

```bash
# 1. Find the MegaLinter flavor and pinned version tag used in CI.
grep -A1 'oxsecurity/megalinter' .github/workflows/*.yml
# e.g. "uses: oxsecurity/megalinter/flavors/<flavor>@<sha>  # <tag>"

# 2. Fetch that flavor's Dockerfile and read its GO_ALPINE_VERSION build
#    arg -- this is what the final image installs as `go`, not
#    GO_IMAGE_VERSION (which only applies to an intermediate builder
#    stage).
curl -s "https://raw.githubusercontent.com/oxsecurity/megalinter/<tag>/flavors/<flavor>/Dockerfile" \
  | grep -i 'GO_ALPINE_VERSION'
```

`go.mod`'s `go` directive must never exceed that bundled version. Note this
is a proxy for what `golangci-lint`'s own binary was built with, not a
guarantee -- if a MegaLinter run still fails after following this
procedure, check `golangci-lint --version` inside the pinned MegaLinter
image directly to see the Go version it actually reports. Staying
one minor version behind it (rather than matching its minor *and* patch
exactly) leaves room to always take the latest patch release for security
fixes without ever being blocked by MegaLinter's own bundled patch version
lagging a newly disclosed vulnerability.

There's no built-in `go` subcommand to look up the latest patch release for
a given minor version -- query the official `go.dev/dl` JSON feed instead:

```bash
# Find the latest patch release for the minor version pinned in go.mod.
MINOR=$(grep '^go ' go.mod | awk '{print $2}' | cut -d. -f1,2)
curl -s "https://go.dev/dl/?mode=json&include=all" \
  | jq -r --arg m "go${MINOR}." '.[].version | select(startswith($m))' \
  | sort -V | tail -1
```

### Adding New Object Types

No indexer changes are needed for new object types. The indexer is data-agnostic: publishers send messages with any non-empty `object_type` and a valid `indexing_config` block; the indexer stores and indexes the document without resource-specific logic. Domain events (`lfx.{object_type}.created/updated/deleted`) are emitted automatically.

Adding a new object type lives on the publisher side. See the `indexer-publishing` skill and `docs/indexer-contract.md`.

## Key Files for Understanding the System

- `README.md`: Full project-structure tree, mermaid sequence and data-flow diagrams, CLI flag reference, and troubleshooting guide. Read first when orienting in the repo.
- `internal/domain/services/indexer_service.go`: Core business logic
- `internal/application/message_processor.go`: Message workflow orchestration
- `internal/domain/contracts/transaction.go`: Core business entities (`LFXTransaction`, `TransactionBody`)
- `internal/domain/contracts/events.go`: `IndexingEvent`, the outbound domain event payload
- `pkg/types/indexing_config.go`: Public client surface (`IndexerMessageEnvelope`, `IndexingConfig`)
- `internal/infrastructure/config/app_config.go`: Configuration management
- `cmd/lfx-indexer/main.go`: Dependency injection and service startup
