# LFX V2 Indexer Service

A high-performance, indexer service for the LFX V2 platform that processes resource transactions into OpenSearch with comprehensive NATS message processing and queue group load balancing.

> Agents working in this repo should start with [`CLAUDE.md`](CLAUDE.md).
> The authoritative generic indexer event contract lives in
> [`docs/indexer-contract.md`](docs/indexer-contract.md). Caller examples live
> in [`docs/client-guide.md`](docs/client-guide.md).
> FGA-protected object types are listed in [`docs/fga-protected-types.md`](docs/fga-protected-types.md).

> **Audit envelope version 2:** public types and preflight validators are defined
> in [`docs/audit-v2-contract.md`](docs/audit-v2-contract.md). Processing is
> disabled by default; versioned messages are rejected until the strict
> publisher policy, private index, and guarded projection are explicitly
> enabled. See the [audit rollout guide](docs/audit-rollout.md). Existing
> unversioned platform V2 messages retain current behavior by default.
> The indexer verifies optional actor JWT evidence and retains only username/email
> in private history. JWTs are stripped before persistence; name/avatar belong to
> live query-service enrichment. Coordinated read-side rollout remains required.

## 📋 Overview

The LFX V2 Indexer Service is responsible for:

- **Message Processing**: NATS stream processing with queue group load balancing across multiple instances
- **Transaction Enrichment**: data validation for unversioned messages; publisher JWT authentication and actor verification for audited (version 2) messages, separate from current documents
- **Search Indexing**: OpenSearch document writes under the `object_ref` document ID
- **Data Consistency**: Event-driven janitor service for conflict resolution
- **Envelope Support**: Existing unversioned V2 messages and opt-in audit envelopes, both using past-tense actions
- **Health Monitoring**: Kubernetes-ready health check endpoints

## 🚀 Quick Start

### Prerequisites

- **Go 1.26.12** for builds (pin in `.go-version`; Make targets select it
  automatically even if your installed Go bootstrap is newer)
- **NATS Server** (message streaming)
- **OpenSearch/Elasticsearch** (document indexing)
- **Heimdall JWT Service** (authentication)

### Environment Setup

```bash
# Core Services (Required)
export NATS_URL=nats://nats:4222
export OPENSEARCH_URL=http://localhost:9200
export JWKS_URL=http://localhost:4457/.well-known/jwks

# Message Processing
export NATS_QUEUE=lfx.indexer.queue
export OPENSEARCH_INDEX=resources

# Optional Configuration
export LOG_LEVEL=info
export PORT=8080
```

### Install & Run

The `go` directive remains at 1.26.3 for MegaLinter's bundled compiler, but
release/PR builds use the patched toolchain in `.go-version`. OSV scans that
build version via `GoVersionOverride`, not the lint-only minimum. Run
`make check-toolchain` to verify the pins and exact compiler version; build/test
targets, image publishing, and Docker builds enforce this check. Make targets
and Docker explicitly select the pinned compiler through `GOTOOLCHAIN`; for
direct Go commands, use `export GOTOOLCHAIN="go$(cat .go-version)"` first.
When updating the build
patch version, update all three pins together and remove fixed OSV exceptions.
Do not use a different compiler with the fixed OSV build-version override.

```bash
# Install dependencies
go mod download

# Development mode
make run

# Build and run
make build-local
./bin/lfx-indexer

# Direct Go commands
go run ./cmd/lfx-indexer
go build -o bin/lfx-indexer ./cmd/lfx-indexer

# Command-line options
./bin/lfx-indexer -help
./bin/lfx-indexer -check-config
```

### CLI Flags

```bash
# Service configuration
./bin/lfx-indexer -p 9090              # Custom health check port
./bin/lfx-indexer --bind 0.0.0.0       # Bind to all interfaces
./bin/lfx-indexer -d                   # Enable debug logging

# Feature toggles
./bin/lfx-indexer --nojanitor          # Disable janitor service (overrides JANITOR_ENABLED)
./bin/lfx-indexer --simple-health      # Use simple 'OK' health responses

# Utilities
./bin/lfx-indexer --help              # Show help message
```

**Note**: CLI flags have highest precedence: `CLI flags > Environment variables > Defaults`

### Health Check

```bash
# Kubernetes probes
curl http://localhost:8080/livez    # Liveness probe
curl http://localhost:8080/readyz   # Readiness probe
curl http://localhost:8080/health   # General health
```

## 🏗️ Architecture Overview

```
┌─────────────────────────────────────────────────────────────────┐
│                    LFX Indexer Service                         │
├─────────────────────────────────────────────────────────────────┤
│  Entry Points (cmd/ - Standard Go Layout)                      │
│  └─ cmd/lfx-indexer/main.go - Pure dependency injection       │
├─────────────────────────────────────────────────────────────────┤
│  Presentation Layer (NATS Protocol + Health Checks)            │
│  ├─ IndexingMessageHandler - Platform V2 message processing   │
│  └─ HealthHandler - Kubernetes health probes                  │
├─────────────────────────────────────────────────────────────────┤
│  Application Layer (Orchestration)                             │
│  └─ MessageProcessor - Complete workflow coordination          │
├─────────────────────────────────────────────────────────────────┤
│  Domain Layer (Business Logic)                                 │
│  ├─ IndexerService - Consolidated transaction + health logic  │
│  ├─ Contracts Package - Pure domain interfaces & entities    │
│  └─ Repository Interfaces - Clean abstractions                │
├─────────────────────────────────────────────────────────────────┤
│  Infrastructure Layer (External Services)                      │
│  ├─ MessagingRepository - NATS client with queue groups       │
│  ├─ StorageRepository - OpenSearch client                     │
│  ├─ AuthRepository - JWT validation (Heimdall integration)    │
│  ├─ CleanupRepository - Background cleanup operations         │
│  └─ Container - Pure dependency injection                     │
└─────────────────────────────────────────────────────────────────┘
                                 │
                    ┌─────────────▼──────────────┐
                    │   External Dependencies    │
                    │                           │
                    │  NATS ←→ OpenSearch ←→ JWT │
                    │                           │
                    └───────────────────────────┘
```

## 📊 Data Flow Architecture

```mermaid
graph TB
    %% External message sources
    V2_APPS["V2 Applications<br/>(Projects API, Orgs API, etc.)"]

    %% NATS Infrastructure
    NATS_SERVER["NATS Server<br/>nats://nats:4222"]
    V2_SUBJECT["V2 Subject: lfx.index.><br/>(lfx.index.project, lfx.index.organization)"]
    QUEUE_GROUP["Queue Group: lfx.indexer.queue<br/>(Load Balancing)"]

    %% Service Instances
    INSTANCE1["LFX Indexer Instance 1"]
    INSTANCE2["LFX Indexer Instance 2"]
    INSTANCE3["LFX Indexer Instance N..."]

    %% Clean Architecture Layers
    MAIN_GO["cmd/lfx-indexer/main.go<br/>(Entry Point & DI)"]
    CONTAINER["Container<br/>(Dependency Injection)"]
    MSG_REPO["MessagingRepository<br/>(NATS Wrapper)"]

    %% Presentation Layer
    UNIFIED_HANDLER["IndexingMessageHandler<br/>(Platform V2 Messages)"]
    HEALTH_HANDLER["HealthHandler<br/>(Kubernetes Probes)"]

    %% Application Layer
    MESSAGE_PROCESSOR["MessageProcessor<br/>(Workflow Coordination)"]

    %% Domain Layer
    INDEXER_SVC["IndexerService<br/>(Business Logic + Health + Action Validation)"]
    CONTRACTS_PKG["Contracts Package<br/>(Pure Domain Interfaces & Entities)"]
    TRANSACTION_ENTITY["LFXTransaction Entity<br/>(Pure Data Structure)"]

    %% Infrastructure Layer
    STORAGE_REPO["StorageRepository<br/>(OpenSearch Client)"]
    AUTH_REPO["AuthRepository<br/>(JWT Validation)"]
    OPENSEARCH["OpenSearch Cluster<br/>resources index"]

    %% Cleanup System
    CLEANUP_REPO["CleanupRepository<br/>(Background Cleanup)"]

    %% External Services
    JWT_SERVICE["Heimdall JWT Service<br/>(Token Validation)"]

    %% Message Flow
    V2_APPS -->|"Publish V2 Messages"| V2_SUBJECT

    V2_SUBJECT --> NATS_SERVER

    NATS_SERVER -->|"Queue Group Distribution"| QUEUE_GROUP
    QUEUE_GROUP --> INSTANCE1
    QUEUE_GROUP --> INSTANCE2
    QUEUE_GROUP --> INSTANCE3

    %% Service Architecture Flow
    INSTANCE1 --> MAIN_GO
    MAIN_GO --> CONTAINER
    CONTAINER --> MSG_REPO
    CONTAINER --> HEALTH_HANDLER

    MSG_REPO -->|"Platform V2"| UNIFIED_HANDLER

    %% Processing Flow
    UNIFIED_HANDLER --> MESSAGE_PROCESSOR
    MESSAGE_PROCESSOR --> INDEXER_SVC
    MESSAGE_PROCESSOR --> CLEANUP_REPO

    INDEXER_SVC --> CONTRACTS_PKG
    INDEXER_SVC --> TRANSACTION_ENTITY
    INDEXER_SVC --> AUTH_REPO
    INDEXER_SVC --> STORAGE_REPO

    CONTRACTS_PKG --> TRANSACTION_ENTITY

    STORAGE_REPO --> OPENSEARCH
    AUTH_REPO --> JWT_SERVICE

    %% Styling
    classDef application fill:#e3f2fd,stroke:#1976d2,stroke-width:2px
    classDef domain fill:#f3e5f5,stroke:#7b1fa2,stroke-width:2px
    classDef infrastructure fill:#e8f5e8,stroke:#388e3c,stroke-width:2px
    classDef external fill:#fff3e0,stroke:#f57c00,stroke-width:2px

    class MESSAGE_PROCESSOR,UNIFIED_HANDLER application
    class INDEXER_SVC,CONTRACTS_PKG,TRANSACTION_ENTITY domain
    class CONTAINER,MSG_REPO,STORAGE_REPO,AUTH_REPO,CLEANUP_REPO infrastructure
    class V2_APPS,JWT_SERVICE,OPENSEARCH,NATS_SERVER external
```

## 🔄 Message Processing Sequence

```mermaid
sequenceDiagram
    participant NATS as NATS Server
    participant MR as MessagingRepository
    participant UH as IndexingMessageHandler
    participant MP as MessageProcessor
    participant AA as AuditAdmission
    participant IS as IndexerService
    participant AR as AuthRepository
    participant JWT as JWT Service
    participant TE as LFXTransaction
    participant SR as StorageRepository
    participant OS as OpenSearch
    participant CR as CleanupRepository

    Note over NATS,CR: Message Processing Flow

    %% Message Arrival & Presentation Layer
    NATS->>MR: NATS Message arrives<br/>Subject: lfx.index.project<br/>Queue: lfx.indexer.queue

    MR->>UH: HandleWithReply(ctx, data, subject, reply)
    Note over UH: Platform V2 only<br/>Audit admission remains in MessageProcessor

    %% Application Layer Coordination
    UH->>MP: ProcessIndexingMessage(ctx, data, subject)
    Note over MP: Generate messageID<br/>Log reception metrics

    %% Audit admission (audited version 2 messages only)
    opt Audited (version 2) message
        MP->>AA: Admit(ctx, payload, objectType) via audit workflow
        AA->>AR: ValidateToken(ctx, authorization)
        AR->>JWT: ValidateToken(ctx, token)
        JWT-->>AR: Principal{Principal, Email}
        AR-->>AA: Principal (must match the publisher's audit policy)
        AA-->>MP: Admitted (audit workflow writes history, then the current document)
    end
    Note over MP: Unversioned messages continue below.<br/>The authorization header must be present<br/>but is not validated

    %% Transaction Creation & Validation
    MP->>TE: createTransaction(data, subject)
    TE->>TE: Parse message format<br/>Extract object type from subject<br/>Validate required fields (pure data)
    TE-->>MP: LFXTransaction entity (clean data structure)

    %% Domain Layer Business Logic
    MP->>IS: ProcessTransaction(ctx, transaction, index)

    Note over IS: Consolidated processing:<br/>• EnrichTransaction() with action validation<br/>• GenerateTransactionBody()<br/>• Index document<br/>(Action helpers moved to service layer)

    %% Validation & Body Generation
    IS->>IS: EnrichTransaction()<br/>ValidateObjectType()<br/>GenerateTransactionBody()

    %% Document Indexing
    IS->>SR: Index(ctx, index, object_ref, body)
    SR->>OS: PUT /resources/_doc/{object_ref}

    alt Successful Index
        OS-->>SR: 201 Created
        SR-->>IS: Success with DocumentID

        %% Background Conflict Resolution
        IS-->>MP: ProcessingResult{Success: true, DocumentID}
        MP->>CR: CheckItem(documentID)
        Note over CR: Background cleanup<br/>Event-driven processing

    else Index Conflict/Error
        OS-->>SR: 409 Conflict / 4xx Error
        SR-->>IS: Error with details
        IS-->>MP: ProcessingResult{Success: false, Error}
    end

    %% Response Handling
    MP-->>UH: Processing result

    alt Success
        UH->>UH: reply([]byte("OK"))
        Note over UH: Log success metrics
    else Error
        UH->>UH: reply([]byte("ERROR: ..."))
        Note over UH: Generic NACK reply<br/>Log error details with context
    end

    UH-->>MR: Acknowledge message
    MR-->>NATS: Message processed
```

## 🔧 Configuration & Environment

### Core Environment Variables

```bash
# Required Services
NATS_URL=nats://nats:4222                    # NATS server URL
OPENSEARCH_URL=http://localhost:9200         # OpenSearch endpoint
JWKS_URL=http://localhost:4457/.well-known/jwks  # JWT validation endpoint

# Message Processing
NATS_INDEXING_SUBJECT=lfx.index.>           # V2 subject pattern
NATS_INDEXER_INDEX_SUBJECT=lfx.indexer.index.>  # Request/reply subject; must not overlap NATS_INDEXING_SUBJECT
INDEXER_REQUEST_TIMEOUT=                    # Unset derives 48.2s at defaults; lower values are rejected
NATS_QUEUE=lfx.indexer.queue                # Queue group name
OPENSEARCH_INDEX=resources                   # OpenSearch index name

# NATS Connection Settings
NATS_MAX_RECONNECTS=-1                       # Max reconnection attempts (-1 = infinite, recommended for production)
NATS_RECONNECT_WAIT=2s                       # Wait time between reconnects
NATS_CONNECTION_TIMEOUT=10s                  # Initial connection timeout
NATS_DRAIN_TIMEOUT=55s                       # Legacy minimum: timeout + batch wait + 5s. Audit: max(6*timeout + 45s, timeout + batch wait) + 5s (230s at default audit settings)

# NATS Consumer/Worker Settings
NATS_ACK_WAIT=45s                            # Chart default; unset/0 derives the minimum. Legacy: timeout + batch wait + 10s. Audit: max(6*timeout + 45s, timeout + batch wait) + 10s (235s at defaults)
NATS_WORKER_COUNT=100                        # Concurrent message handlers per pod
NATS_MAX_ACK_PENDING=100                     # JetStream consumer's MaxAckPending (cluster-wide, shared across replicas); size to aggregate worker capacity, e.g. NATS_WORKER_COUNT * replica count
NATS_PENDING_MSG_LIMIT=1000000               # Max pending messages buffered per subscription
NATS_PENDING_BYTES_LIMIT=536870912           # Max pending bytes buffered per subscription (512 MiB)

# OpenSearch Connection Settings
OPENSEARCH_TIMEOUT=30s                       # Response header timeout for direct (non-batched) calls — body reads are not bounded there. Batch flushes (BatchIndexer) apply it as an end-to-end deadline covering the whole bulk request, body reads included
OPENSEARCH_BATCH_MAX_SIZE=50                 # Max documents buffered before a bulk flush
OPENSEARCH_BATCH_MAX_WAIT=200ms              # Max time to wait before flushing a partial batch
# Optional for all OpenSearch traffic, including AUDIT_ENABLED=true (without them the
# private audit indexes are protected only by network access; see docs/audit-rollout.md).
# Set both or neither. Supply OPENSEARCH_USERNAME / OPENSEARCH_PASSWORD from a secret,
# not source control.
OPENSEARCH_AWS_SIGV4=false                   # Sign requests with the pod's IRSA role (Amazon OpenSearch Service with fine-grained access control); excludes basic auth; any value that isn't a boolean fails startup
OPENSEARCH_AWS_REGION=                       # Region to sign for; defaults to AWS_REGION from the default credential chain

# Audited history (disabled by default; see docs/audit-rollout.md)
AUDIT_ENABLED=false
# When enabled: AUDIT_POLICY_FILE=/etc/indexer/audit-policy.json
# When enabled: AUDIT_REQUIRED_TYPES=committee,committee_member

# JWT Configuration
JWT_ISSUER=heimdall                          # JWT issuer validation
JWT_AUDIENCES=["audience1","audience2"]      # Allowed audiences (JSON array)
JWT_ACTOR_AUDIENCES=api-a,api-b              # Audit actor-evidence audiences (default: JWT_AUDIENCES)
JWT_CLOCK_SKEW=6h                           # Clock skew tolerance

# Server Configuration
PORT=8080                                    # Health check server port
LOG_LEVEL=info                               # Logging level (debug,info,warn,error)
LOG_FORMAT=text                              # Log format (text,json)

# Cleanup Service (Background Cleanup)
JANITOR_ENABLED=true                         # Enable cleanup service (default: true)

# OpenFGA writes for the fga half of lfx.indexer.index.* (off when the URL is unset)
OPENFGA_API_URL=                             # e.g. http://localhost:8080; unset, or CACHE_BACKEND=none, makes FGA requests reply transient
OPENFGA_STORE_NAME=lfx-core                  # Store looked up by name when OPENFGA_STORE_ID is unset
OPENFGA_STORE_ID=                            # Optional; skips the lookup
OPENFGA_AUTH_MODEL_ID=                       # Optional; pins writes to this model (default: the store's latest); the FGA cache reads and writes entries only when set to a well-formed model ID
OPENFGA_LOCK_BUCKET=indexer-fga-locks        # NATS KV bucket with a TTL of at least 60s, for per-object write leases

# Answer lfx.access_check.request and lfx.access_check.read_tuples (off by default; requires OPENFGA_API_URL, OPENFGA_STORE_ID, OPENFGA_AUTH_MODEL_ID, and CACHE_BACKEND natskv or none, or valkey with FGA_SYNC_RETIRED=true)
ACCESS_CHECK_ENABLED=false

# Consume lfx-v2-fga-sync's fga-sync-events stream through its durable consumer (off by default; requires OPENFGA_API_URL, OPENFGA_STORE_ID, OPENFGA_AUTH_MODEL_ID, OPENFGA_LOCK_BUCKET with a TTL of at least 60s, CACHE_BACKEND natskv and CACHE_BUCKET fga-sync-cache, and that KV bucket must exist; or CACHE_BACKEND valkey with FGA_SYNC_RETIRED=true)
LEGACY_ACCESS_MUTATION_ENABLED=false

# Set only once lfx-v2-fga-sync answers no access checks and writes no tuples here; lets the two settings above use CACHE_BACKEND valkey (fga-sync invalidates only its NATS KV bucket). After switching a running deployment from natskv to valkey, delete the Valkey "inv" key once no old replica is left
FGA_SYNC_RETIRED=false

# FGA check cache (off by default; run.sh sets natskv, so set it yourself with make run)
CACHE_BACKEND=none                           # natskv, valkey or none
CACHE_BUCKET=fga-sync-cache                  # NATS KV bucket, shared with lfx-v2-fga-sync (natskv)
INVALIDATION_MODE=global                     # global or scoped (natskv): scoped makes legacy stream writes invalidate only the type and user markers they can change; request/reply writes stay global
CACHE_TIMEOUT=5s                             # Limit for each cache call
CACHE_RETRY_INTERVAL=30s                     # How often a failed cache is retried
CACHE_TTL=3h                                 # Lifetime of each cached result (valkey)
VALKEY_ADDR=                                 # host:port, or a redis:// or rediss:// URL matching VALKEY_TLS; required for valkey
VALKEY_TLS=true                              # Connect to Valkey over TLS
VALKEY_USERNAME_FILE=                        # Optional file holding the ACL username
VALKEY_PASSWORD_FILE=                        # Optional file holding the password; no AUTH when unset
```

The cache is not required to start, except with
`LEGACY_ACCESS_MUTATION_ENABLED=true`. Access checks and index-only requests
work without it. With `CACHE_BACKEND=none`, or a cache turned off by an
invalid setting, an FGA write on `lfx.indexer.index.*` replies transient and
writes nothing, because it could not invalidate lfx-v2-fga-sync's cached
answers. With a cache that is set up but unreachable, the tuples are written
and the reply stays transient until an invalidation succeeds
([contract](docs/indexer-contract.md#cache-invalidation)). If the store is
missing or unreachable, or a cache setting is invalid, the indexer logs a warning (at most one per retry interval),
answers without the cache, and keeps running. Invalid settings include an
unknown `CACHE_BACKEND`, `valkey` without `VALKEY_ADDR`, a duration or boolean
that does not parse, a non-positive duration, and a credential file that cannot
be read; each turns the cache off with one warning naming the setting.

While the cache is unavailable, every call skips it immediately, except
invalidations, which are always attempted because the store is shared with
lfx-v2-fga-sync. Each call is bounded by `CACHE_TIMEOUT`.

On Valkey, results are stored with `CACHE_TTL` (at least 1ms) and the
invalidation marker (`inv`, a random generation and a counter) never expires.
Run Valkey as a single node with `noeviction` and no snapshots or append-only
file. A result is fresh only while its stored generation and counter equal
`inv`, so a restore that rolls `inv` back to an earlier counter would make
results cached before a later revocation look fresh again. Losing `inv`, or
the contents entirely, is safe: a missing `inv` starts a new random
generation, so no result computed before the loss can match it, and results
are written only while `inv` exists. A Valkey user restricted by ACL needs the `@connection` commands
plus `HMGET`, `HSET`, `HINCRBY`, `MGET`, `SET`, `EVAL` and `EVALSHA`.

The cache exports these OpenTelemetry counters:

| Counter | Counts |
| --- | --- |
| `fga_cache.hits` | Relation keys answered from the cache |
| `fga_cache.misses` | Relation keys absent or stale in the cache |
| `fga_cache.errors` | Calls that failed in the store; the cache is then bypassed until it recovers |
| `fga_cache.bypasses` | Calls that skipped the store because the cache was down or saturated |
| `fga_cache.invalidations_overtaken` | Invalidations that could not show they were the only one since the write's marker read (another invalidation landed, or the conditional write failed); their seeds are skipped. Also counts `natskv` seeds skipped or removed because a scoped fga-sync marker for their keys moved, or `inv.model` names another model than the pinned one (or is missing after it did, until it names the pinned model again or the indexer restarts). Seeds skipped after a failed marker read are usually counted here too |

The legacy stream consumer exports `indexer_legacy_access.acknowledged`,
`indexer_legacy_access.transient`, `indexer_legacy_access.terminated` and
`indexer_legacy_access.max_deliveries_exhausted`.

In the Helm chart, set `cache.backend` (default `none`) and the other `cache.*`
values. A local Helm install that should use the cache sets
`cache.backend: natskv`. For Valkey AUTH, put the credentials in a secret and
name it in `cache.valkey.existingSecret`; it is mounted as files.

To run the Valkey tests locally:

```bash
docker run -d --rm --name valkey-test -p 6379:6379 valkey/valkey:8
TEST_VALKEY_ADDR=127.0.0.1:6379 go test ./internal/infrastructure/fgacache/...
docker stop valkey-test
```

The tests flush the server's current database, so point them only at a
disposable instance.

With audit enabled and the default 30s OpenSearch timeout, configure at least
235s ACK wait, 230s drain and 235s pod termination grace; larger legacy batching
budgets can raise these minimums. An unset/zero ACK wait derives its valid bound.
Helm rejects insufficient audit timings before deployment, including the grace
period's drain-plus-5s headroom. Chart timing guards support integer h/m/s/ms
components (for example `3m55s` or `1500ms`). The audit budget includes six
OpenSearch requests and 45s for publisher/actor key fetches and identity lookup/cache
work. Identity-cache operations are capped at 5s each (or a shorter configured
cache timeout), preserving a separate auth-service fallback window.
See [audit rollout](docs/audit-rollout.md)
for the formulas and first-type bootstrap sequence.

### NATS Subject Patterns & Load Balancing

| Subject Pattern | Purpose | Example | Load Balancing |
|----------------|---------|---------|----------------|
| `lfx.index.>` | V2 resource indexing | `lfx.index.project`, `lfx.index.organization` | Queue group distribution |
| `lfx.indexer.index.>` | Combined index and FGA request/reply ([contract](docs/indexer-contract.md)) | `lfx.indexer.index.committee` | Queue group distribution |
| `lfx.access_check.request` | Batch authorization check, when `ACCESS_CHECK_ENABLED=true` | `project:proj-123#viewer@user:alice` | `lfx.fga-sync.queue` |
| `lfx.access_check.read_tuples` | Direct tuples for a user and object type, when `ACCESS_CHECK_ENABLED=true` | `{"user":"user:alice","object_type":"project"}` | `lfx.fga-sync.queue` |
| `lfx.fga-sync.update_access`, `delete_access`, `member_put`, `member_remove` | Legacy FGA operations from the `fga-sync-events` stream, when `LEGACY_ACCESS_MUTATION_ENABLED=true` ([contract](docs/indexer-contract.md#consuming-the-legacy-stream)) | `{"object_type":"committee","operation":"delete_access","data":{"uid":"c1"}}` | fga-sync's durable consumer `fga-sync-access-mutation-consumer` |

**Queue Group**: `lfx.indexer.queue`, except the two access-check subjects
and the legacy FGA subjects

The access-check subjects join lfx-v2-fga-sync's queue group, so while both
services subscribe each request is answered by one replica of either. Requests
and replies follow lfx-v2-fga-sync's
[contract](https://github.com/linuxfoundation/lfx-v2-fga-sync/blob/main/docs/fga-sync-contract.md).
Check results are read from and written to the FGA check cache when
`CACHE_BACKEND` is set; a result that failed is never cached.

- **Load Balancing**: Automatic distribution across service instances
- **Durability**: Messages processed exactly once per queue group
- **Fault Tolerance**: Failed instances don't lose messages

## 📁 Project Structure

```
├── cmd/                           # Application entry points (Standard Go Layout)
│   └── lfx-indexer/              # Main indexer service
│       ├── main.go               # Service entry point & dependency injection
│       ├── cli.go                # CLI command handling
│       └── server.go             # HTTP server setup
├── internal/                      # Private application code
│   ├── application/              # Application layer (use cases)
│   │   ├── message_processor.go  # Message processing coordination
│   │   └── message_processor_test.go # Application layer tests
│   ├── domain/                   # Domain layer (business logic)
│   │   ├── contracts/            # Domain contracts/interfaces & entities
│   │   │   ├── auth.go           # Auth repository interface
│   │   │   ├── cleanup.go        # Cleanup repository interface
│   │   │   ├── messaging.go      # Messaging repository interface
│   │   │   ├── storage.go        # Storage repository interface
│   │   │   └── transaction.go    # Transaction interfaces & entity types (pure data)
│   │   └── services/             # Domain services
│   │       ├── indexer_service.go # Core indexer business logic + action validation
│   │       └── indexer_service_test.go # Domain service tests
│   ├── infrastructure/           # Infrastructure layer
│   │   ├── auth/                 # Authentication
│   │   │   ├── auth_repository.go # JWT validation implementation
│   │   │   └── auth_repository_test.go # Auth tests
│   │   ├── config/               # Configuration management
│   │   │   ├── app_config.go     # Application configuration
│   │   │   ├── cache_config.go   # FGA cache configuration
│   │   │   └── cli_config.go     # CLI configuration
│   │   ├── fgacache/             # FGA check cache backends (NATS KV, Valkey, none)
│   │   ├── cleanup/               # Background cleanup operations
│   │   │   ├── cleanup_repository.go # Background cleanup repository
│   │   │   └── cleanup_repository_test.go # Cleanup tests
│   │   ├── messaging/            # NATS messaging
│   │   │   ├── messaging_repository.go # NATS client wrapper
│   │   │   └── messaging_repository_test.go # Messaging tests
│   │   └── storage/              # OpenSearch storage
│   │       ├── storage_repository.go # OpenSearch client wrapper
│   │       └── storage_repository_test.go # Storage tests
│   ├── presentation/             # Presentation layer
│   │   └── handlers/             # Message and HTTP handlers
│   │       ├── health_handler.go # Kubernetes health check endpoints
│   │       ├── health_handler_test.go # Health handler tests
│   │       ├── indexing_message_handler.go # NATS message handler
│   │       └── indexing_message_handler_test.go # Handler tests
│   ├── container/                # Dependency injection
│   │   ├── container.go          # DI container implementation
│   │   └── container_test.go     # Container tests
│   └── mocks/                    # Mock implementations
│       └── repositories.go       # Repository mocks for testing
├── pkg/                          # Public packages (reusable)
│   ├── constants/                # Shared constants
│   │   ├── app.go                # Application constants
│   │   ├── auth.go               # Authentication constants
│   │   ├── errors.go             # Error constants
│   │   ├── health.go             # Health check constants
│   │   └── messaging.go          # Messaging constants
│   └── logging/                  # Logging utilities
│       ├── logger.go             # Logger implementation
│       ├── logger_test.go        # Logger tests
│       └── testing.go            # Test logging utilities
├── charts/                       # Helm chart for Kubernetes deployment
│   └── lfx-v2-indexer-service/   # Chart templates and values
├── Dockerfile                    # Container definition
├── Makefile                      # Build automation
├── go.mod                        # Go module definition
├── go.sum                        # Go module checksums
├── run.sh                        # Development run script
└── README.md                     # This file
```

### Layer Responsibilities

| Layer | Components | Responsibilities |
|-------|------------|-----------------|
| **Entry Point** | `cmd/lfx-indexer/main.go` | Pure application startup and dependency injection |
| **Presentation** | `IndexingMessageHandler`, `HealthHandler` | NATS protocol concerns, message parsing, response handling, health checks |
| **Application** | `MessageProcessor` | Workflow coordination, use case orchestration |
| **Domain** | `IndexerService`, `Contracts Package`, `LFXTransaction Entity` | Business logic, action validation, pure domain data structures, repository interfaces |
| **Infrastructure** | `Container`, `MessagingRepository`, `StorageRepository`, `AuthRepository`, `CleanupRepository` | External service integration, data persistence, event-driven processing |

## 📚 Client Integration

### Indexing Your Resources

The LFX V2 Indexer Service is **data-agnostic** — it accepts any `object_type` the publisher sends and uses the `indexing_config` block to shape the indexed document. No server-side resource knowledge is needed.

For detailed guidance on integrating with the indexer service, see the **[Client Guide](docs/client-guide.md)**:

- **Message Format**: Learn the `IndexerMessageEnvelope` structure
- **Field Reference**: Complete reference of all available fields
- **Examples**: Real-world examples for create, update, and delete operations
- **Best Practices**: Tips for optimal search performance and access control
- **Go Client Integration**: Using the public `pkg/types` package

Quick example:

```json
{
  "action": "created",
  "headers": {
    "authorization": "Bearer <token>"
  },
  "data": {
    "id": "proj-123",
    "name": "My Project"
  },
  "indexing_config": {
    "object_id": "proj-123",
    "public": true,
    "access_check_object": "project:proj-123",
    "access_check_relation": "viewer",
    "history_check_object": "project:proj-123",
    "history_check_relation": "historian",
    "sort_name": "my project",
    "name_and_aliases": ["My Project"],
    "tags": ["featured"]
  }
}
```

**Key Benefits of `indexing_config`:**
- ✅ Full control over indexing behavior and access control
- ✅ No server-side resource knowledge required — any `object_type` is accepted
- ✅ Server automatically sets timestamps; attribution stays in private audit history

See the **[Client Guide](docs/client-guide.md)** for complete documentation.

## 🧑‍💻 Development

### Build Targets

```bash
# Local development
make build-local                    # Build for current OS
make run                           # Run with environment setup
make fmt                           # Format code
make lint                          # Run linters
make test                          # Run tests

# Production build
make build                         # Build for Linux (deployment)
make docker-build                  # Build container image
make docker-push                   # Push to registry

# Testing by layer
make test-domain                   # Domain layer tests
make test-application              # Application layer tests
make test-infrastructure          # Infrastructure layer tests
make test-presentation             # Presentation layer tests
make coverage                      # Generate coverage report
```

### Testing Message Processing

These are legacy publish smoke tests, not processing confirmations. A durable
outbox relay uses JetStream publish acknowledgment as described in the client
guide. Audit envelope version 2 is not yet admitted by the consumer.

```bash
# Smoke-test an unversioned platform V2 publish (not a processing acknowledgment)
nats pub lfx.index.project '{
  "action": "created",
  "headers": {"authorization": "Bearer <token>"},
  "data": {
    "id": "test-project-123",
    "uid": "test-project-123",
    "name": "Test Project",
    "slug": "test-project",
    "public": true
  },
  "indexing_config": {
    "object_id": "test-project-123",
    "public": true,
    "access_check_object": "project:test-project-123",
    "access_check_relation": "viewer",
    "history_check_object": "project:test-project-123",
    "history_check_relation": "historian",
    "sort_name": "test project",
    "name_and_aliases": ["Test Project"],
    "tags": ["slug:test-project"]
  }
}' --server nats://your-nats-server:4222

# Monitor emitted post-index events for this resource type
nats sub "lfx.project.*" --server nats://your-nats-server:4222
```

## 🚨 Troubleshooting

### Common Issues

**1. NATS Connection Failures**

```bash
# Check NATS connectivity
nats server check --server $NATS_URL

# Verify queue configuration
nats consumer info lfx.indexer.queue --server $NATS_URL

# Test basic pub/sub
nats pub test.subject "hello" --server $NATS_URL
nats sub test.subject --server $NATS_URL
```

**2. OpenSearch Issues**

```bash
# Check OpenSearch health
curl $OPENSEARCH_URL/_cluster/health

# Verify index exists
curl $OPENSEARCH_URL/resources/_mapping

# Check recent documents
curl $OPENSEARCH_URL/resources/_search?size=5&sort=@timestamp:desc
```

**3. JWT Validation Failures (audited version 2 messages)**

Unversioned messages are not JWT-validated, so these failures only affect audited
delivery.

```bash
# Check Heimdall connectivity
curl $JWKS_URL

# Enable debug logging for auth details
LOG_LEVEL=debug ./bin/lfx-indexer
```

### Performance Monitoring

**Health Endpoints:**

```bash
curl http://localhost:8080/livez    # Kubernetes liveness
curl http://localhost:8080/readyz   # Kubernetes readiness
curl http://localhost:8080/health   # General health status
```

**Debug Configuration:**

```bash
# Enable comprehensive debugging
export LOG_LEVEL=debug
export LOG_FORMAT=json

# Monitor message processing
LOG_LEVEL=debug make run
```

## 🔒 Security

**JWT Authentication:**

- **Heimdall Integration**: Audited (version 2) messages validated against JWT service
- **Multiple Audiences**: Configurable audience validation
- **Authentication**: Audited messages require a signed `authorization` JWT matching the publisher's audit policy; delegated actor verification belongs to the audit-history workflow. Unversioned (legacy) messages require a non-empty `authorization` header but it is **not validated**, because existing publishers send service-identity strings rather than JWTs
- **Machine User Detection**: `@clients` suffix identification

**Input Validation:**

- **Domain Validation**: LFXTransaction entity validates all inputs
- **Subject Format Validation**: String prefix validation with enhanced error messages
- **Data Structure Validation**: Comprehensive JSON schema validation

**Error Handling:**

- **Safe Error Messages**: No sensitive data leakage
- **Structured Logging**: Detailed error context for debugging
- **Graceful Degradation**: Continue processing on non-critical failures

## 🐳 Deployment

### Helm Chart

```bash

# Install with Make
make helm-install

# Uninstall with Make
make helm-uninstall

# Manual installation with custom namespace/values
helm install lfx-indexer ./charts/lfx-v2-indexer-service \
  --namespace lfx \
  --create-namespace \
  --values custom-values.yaml


# Manual upgrade
helm upgrade lfx-indexer ./charts/lfx-v2-indexer-service \
  --namespace lfx
```

### Docker

```bash
# Build container
make docker-build

# Run container
docker run -p 8080:8080 \
  -e NATS_URL=nats://nats:4222 \
  -e OPENSEARCH_URL=http://opensearch:9200 \
  -e JWKS_URL=http://heimdall:4457/.well-known/jwks \
  lfx-v2-indexer-service:latest
```

## 📄 License

This project uses dual licensing to cover different types of content:

### Software License (MIT)

The source code in this project is licensed under the **MIT License**. See the [LICENSE](LICENSE) file for the complete license text.

**Copyright**: The Linux Foundation and each contributor to LFX.

### Documentation License (Creative Commons)

The documentation in this project is licensed under the **Creative Commons Attribution 4.0 International License**. See the [LICENSE-docs](LICENSE-docs) file for the complete license text.

### Security Policy

For information about reporting security vulnerabilities, please see our [SECURITY.md](SECURITY.md) file.

### Code Ownership

Code review and maintenance responsibilities are defined in the [CODEOWNERS](CODEOWNERS) file.

---
