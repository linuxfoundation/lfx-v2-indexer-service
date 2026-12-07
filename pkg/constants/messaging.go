// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package constants provides shared constants used throughout the LFX indexer service.
package constants

import "time"

// NATS subject prefixes (preserved from existing)
// These constants define the protocol format for NATS message subjects
const (
	IndexPrefix        = "lfx.index." // V2 message prefix
	EventSubjectPrefix = "lfx."       // Post-indexing domain event prefix: lfx.{object_type}.{action}
	// IndexerIndexPrefix is the core-NATS request/reply prefix:
	// lfx.indexer.index.{object_type}. It is not matched by IndexPrefix + ">",
	// so the index-events stream never captures it.
	IndexerIndexPrefix = "lfx.indexer.index."
)

// BuildEventSubject constructs the NATS subject for a post-indexing domain event.
// Format: lfx.{object_type}.{action} (e.g., "lfx.project.created", "lfx.committee.deleted").
func BuildEventSubject(objectType string, action MessageAction) string {
	return EventSubjectPrefix + objectType + "." + string(action)
}

// NATS subjects (professional expansion)
const (
	ProjectSubject  = IndexPrefix + "project" // V2 project messages
	MeetingSubject  = IndexPrefix + "meeting" // V2 meeting messages
	SubjectIndexing = IndexPrefix + "index"   // V2 indexing messages
	AllSubjects     = IndexPrefix + ">"       // All V2 subjects
	// AllIndexerIndexSubjects is every request/reply indexing subject.
	AllIndexerIndexSubjects = IndexerIndexPrefix + ">"
)

// Access-check subjects, answered today by lfx-v2-fga-sync. Callers already
// send to these names, so they must not change while either service answers.
const (
	AccessCheckSubject = "lfx.access_check.request"
	ReadTuplesSubject  = "lfx.access_check.read_tuples"
	// AccessCheckQueue is fga-sync's queue group. Joining it makes NATS
	// deliver each request to exactly one of the two services; any other
	// group name would deliver it to both.
	AccessCheckQueue = "lfx.fga-sync.queue"
	// AccessCheckConcurrency matches fga-sync's per-pod handler limit, shared
	// by both subjects, so OpenFGA sees the same per-pod load from either.
	AccessCheckConcurrency = 16
)

// Legacy access-mutation stream, created and consumed today by
// lfx-v2-fga-sync. The indexer attaches to the same durable consumer, so every
// name must equal fga-sync's (pkg/constants/nats.go:33-36 there); a different
// consumer name would deliver each message to both services.
const (
	// LegacyAccessStream is fga-sync's FgaSyncStreamName.
	LegacyAccessStream = "fga-sync-events"
	// LegacyAccessConsumer is fga-sync's FgaSyncAccessMutationConsumerName.
	LegacyAccessConsumer = "fga-sync-access-mutation-consumer"
	// LegacyUpdateAccessSubject is fga-sync's GenericUpdateAccessSubject.
	LegacyUpdateAccessSubject = "lfx.fga-sync.update_access"
	// LegacyDeleteAccessSubject is fga-sync's GenericDeleteAccessSubject.
	LegacyDeleteAccessSubject = "lfx.fga-sync.delete_access"
	// LegacyMemberPutSubject is fga-sync's GenericMemberPutSubject.
	LegacyMemberPutSubject = "lfx.fga-sync.member_put"
	// LegacyMemberRemoveSubject is fga-sync's GenericMemberRemoveSubject.
	LegacyMemberRemoveSubject = "lfx.fga-sync.member_remove"
	// LegacyAccessMaxDeliveryAdvisorySubject is fga-sync's
	// FgaSyncMaxDeliveryAdvisorySubject.
	LegacyAccessMaxDeliveryAdvisorySubject = "$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES." +
		LegacyAccessStream + "." + LegacyAccessConsumer
	// LegacyAccessAdvisoryQueue is fga-sync's FgaSyncQueue, so one replica of
	// either service handles each advisory.
	LegacyAccessAdvisoryQueue = AccessCheckQueue
	// SharedFGACacheBucket is fga-sync's KVBucketNameSyncCache
	// (pkg/constants/nats.go:10 there). A tuple write must invalidate this
	// bucket, because fga-sync answers access checks from it.
	SharedFGACacheBucket = "fga-sync-cache"
)

// MessageAction represents the type of indexing operation to perform.
type MessageAction string

const (
	// ActionCreated indicates a resource was created
	ActionCreated MessageAction = "created"
	// ActionUpdated indicates a resource was updated
	ActionUpdated MessageAction = "updated"
	// ActionDeleted indicates a resource was deleted
	ActionDeleted MessageAction = "deleted"
)

// Message processing constants
const (
	DefaultQueue = "lfx.indexer.queue"
	RefreshTrue  = "true" // OpenSearch refresh parameter — forces immediate segment refresh; use sparingly (high write latency)
	// RefreshFalse defers refresh to the next scheduled interval (default 1s).
	// Documents written with this setting are not immediately searchable — a
	// subsequent read within ~1s may not return the new document. This is the
	// preferred setting for high-throughput writes where eventual consistency
	// within 1s is acceptable.
	RefreshFalse = "false"
	// RefreshWaitFor blocks until the next refresh cycle completes before
	// returning, making the document immediately searchable without forcing an
	// extra segment flush. Used by the reindex CLI path where the caller
	// explicitly requests synchronous indexing. Not used in the JetStream
	// consumer path — request/reply is not supported with JetStream consumers.
	RefreshWaitFor = "wait_for"
	ReplyTimeout   = 5 * time.Second
)

// JetStream resource names for the index events stream.
const (
	StreamNameIndexEvents = "index-events"
	ConsumerNameIndexer   = "indexer-consumer"
)

// NATS pending buffer and concurrency defaults.
//
// These pending limits are per subscription, not process-wide. In deployments
// with multiple subscriptions in the same process, the allowed in-memory
// backlog grows proportionally
// across each subscription during downstream slowness.
//
// Treat these values as upper bounds that should be tuned to the memory
// capacity and throughput characteristics of each deployment rather than as
// universally safe defaults.
const (
	DefaultPendingMsgLimit   = 1_000_000         // Maximum pending messages per subscription; tune down for memory-constrained deployments.
	DefaultPendingBytesLimit = 512 * 1024 * 1024 // Maximum pending bytes per subscription (512 MiB); tune based on aggregate process memory budget.
	DefaultWorkerCount       = 100               // concurrent message handlers
	// DefaultAckWait is a fallback only, used when a caller constructs the
	// messaging repository directly with a non-positive ackWait, bypassing
	// config.LoadConfig's validated derivation. It must stay >= the default
	// OpenSearch.Timeout (30s) + OpenSearch.BatchMaxWait (200ms) +
	// ackWaitSafetyMargin (10s) = 40.2s that LoadConfig enforces, plus
	// headroom so a future bump to those defaults doesn't silently put this
	// fallback back below the validated floor.
	DefaultAckWait = 45 * time.Second
)
