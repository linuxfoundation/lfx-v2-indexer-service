// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package config provides configuration management for the LFX indexer service.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// ackWaitSafetyMargin is added on top of OpenSearch.Timeout + OpenSearch.BatchMaxWait
// both when deriving the default NATS AckWait and when validating an
// explicitly-set one, so the two stay consistent with each other.
const ackWaitSafetyMargin = 10 * time.Second

// Concurrent first deliveries can create/verify the receipt (2 requests), find
// history absent (1), race its create/verify (2), then update current state (1).
// Attribution's independent I/O budget is added by auditProcessingBudget.
const auditMaxOpenSearchRequests = 6

// drainTimeoutSafetyMargin is added on top of OpenSearch.Timeout +
// OpenSearch.BatchMaxWait when validating NATS.DrainTimeout, so a detached
// BatchIndexer flush that's already dispatched when shutdown begins has time
// to finish (and publish its domain event / Ack) before the NATS connection
// drains and closes out from under it.
const drainTimeoutSafetyMargin = 5 * time.Second

// fgaCallTimeout bounds one OpenFGA write on the request/reply path, the same
// HTTP timeout lfx-v2-fga-sync uses. The request timeout adds it to the ack
// wait derivation because the FGA half runs alongside the index half.
const fgaCallTimeout = 8 * time.Second

// AppConfig represents the application configuration
type AppConfig struct {
	Server      ServerConfig      `json:"server"`
	NATS        NATSConfig        `json:"nats"`
	OpenSearch  OpenSearchConfig  `json:"opensearch"`
	JWT         JWTConfig         `json:"jwt"`
	Logging     LoggingConfig     `json:"logging"`
	Janitor     JanitorConfig     `json:"janitor"`
	Health      HealthConfig      `json:"health"`
	Audit       AuditConfig       `json:"audit"`
	Cache       CacheConfig       `json:"cache"`
	AccessCheck AccessCheckConfig `json:"access_check"`
	// LegacyAccessMutation is read from LEGACY_ACCESS_MUTATION_ENABLED.
	LegacyAccessMutation LegacyAccessMutationConfig `json:"legacy_access_mutation"`
	// FGASyncRetired is read from FGA_SYNC_RETIRED. Set it only once
	// lfx-v2-fga-sync answers no access checks and writes no tuples in this
	// environment: fga-sync invalidates only its NATS KV bucket, so until then
	// the indexer must not cache in Valkey.
	FGASyncRetired bool `json:"fga_sync_retired"`
}

// LegacyAccessMutationConfig controls whether this replica consumes the
// fga-sync-events stream through lfx-v2-fga-sync's durable consumer. It
// defaults off: turning it on while fga-sync also consumes shares the
// messages between the two, which is the handover step.
type LegacyAccessMutationConfig struct {
	Enabled bool `json:"enabled"`
}

// AccessCheckConfig controls whether this replica answers the access-check
// subjects. It defaults off: turning it on while fga-sync also subscribes
// shares the traffic between the two, which is the cutover step.
type AccessCheckConfig struct {
	Enabled bool `json:"enabled"`
}

// AuditConfig controls opt-in v2 ingestion. Empty policies never grant access.
type AuditConfig struct {
	Enabled       bool     `json:"enabled"`
	PolicyFile    string   `json:"policy_file"`
	RequiredTypes []string `json:"required_types"`
}

// ServerConfig contains minimal server configuration for health checks
type ServerConfig struct {
	Port            int           `json:"port"`
	ReadTimeout     time.Duration `json:"read_timeout"`
	WriteTimeout    time.Duration `json:"write_timeout"`
	ShutdownTimeout time.Duration `json:"shutdown_timeout"`
}

// NATSConfig contains NATS configuration
type NATSConfig struct {
	URL               string        `json:"url"`
	MaxReconnects     int           `json:"max_reconnects"`
	ReconnectWait     time.Duration `json:"reconnect_wait"`
	ConnectionTimeout time.Duration `json:"connection_timeout"`
	IndexingSubject   string        `json:"indexing_subject"`
	Queue             string        `json:"queue"`
	DrainTimeout      time.Duration `json:"drain_timeout"`
	PendingMsgLimit   int           `json:"pending_msg_limit"`
	PendingBytesLimit int           `json:"pending_bytes_limit"`
	WorkerCount       int           `json:"worker_count"`
	// AckWait is the JetStream consumer AckWait. It must exceed OpenSearch.Timeout
	// (plus margin) so a slow-but-in-flight OpenSearch call can't be redelivered
	// mid-flight; see NATS_ACK_WAIT.
	AckWait time.Duration `json:"ack_wait"`
	// MaxAckPending bounds the JetStream consumer's MaxAckPending, a
	// durable-consumer-wide (cluster-wide) limit shared across every pod
	// running this deployment. Kept decoupled from WorkerCount (per-pod)
	// so multi-replica deployments can size it to aggregate worker
	// capacity; see NATS_MAX_ACK_PENDING.
	MaxAckPending int `json:"max_ack_pending"`
	// IndexerIndexSubject is the core-NATS request/reply subject; see
	// NATS_INDEXER_INDEX_SUBJECT. It must not overlap IndexingSubject.
	IndexerIndexSubject string `json:"indexer_index_subject"`
	// RequestTimeout bounds one request/reply delivery before it replies a
	// transient timeout; see INDEXER_REQUEST_TIMEOUT.
	RequestTimeout time.Duration `json:"request_timeout"`
}

// OpenSearchConfig contains OpenSearch configuration
type OpenSearchConfig struct {
	URL      string        `json:"url"`
	Username string        `json:"username"`
	Password string        `json:"password"` // #nosec G101 - This is a configuration field, not a hardcoded password
	Index    string        `json:"index"`
	Timeout  time.Duration `json:"timeout"`
	// AWSSigV4 signs requests with the AWS credentials from the default chain
	// (IRSA in EKS), for Amazon OpenSearch Service domains with fine-grained
	// access control. Mutually exclusive with Username/Password.
	AWSSigV4 bool `json:"aws_sigv4"`
	// AWSRegion overrides the region from the default chain when signing.
	AWSRegion string `json:"aws_region"`
	// BatchMaxSize and BatchMaxWait bound the BatchIndexer that coalesces
	// concurrent single-document Index calls into OpenSearch bulk requests.
	BatchMaxSize int           `json:"batch_max_size"`
	BatchMaxWait time.Duration `json:"batch_max_wait"`
}

// JWTConfig contains JWT configuration
type JWTConfig struct {
	Issuer    string   `json:"issuer"`
	Audiences []string `json:"audiences"` // Multiple audiences
	// ActorAudiences are the audiences accepted for audited actor evidence: the
	// API audiences of audited publishers, whose callers' tokens are forwarded as
	// evidence. Empty means actor evidence uses Audiences. Publisher
	// authentication always uses Audiences.
	ActorAudiences []string      `json:"actor_audiences"`
	JWKSURL        string        `json:"jwks_url"`   // Configurable JWKS URL
	ClockSkew      time.Duration `json:"clock_skew"` // Configurable clock skew
}

// LoggingConfig contains logging configuration
type LoggingConfig struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// JanitorConfig contains janitor configuration
type JanitorConfig struct {
	Enabled bool `json:"enabled"`
}

// HealthConfig contains health check configuration
type HealthConfig struct {
	CheckTimeout           time.Duration `json:"check_timeout"`
	CacheDuration          time.Duration `json:"cache_duration"`
	EnableDetailedResponse bool          `json:"enable_detailed_response"`
}

// LoadConfig loads configuration from environment variables with comprehensive logging
func LoadConfig() (*AppConfig, error) {
	// Create a basic logger for configuration loading
	logger := slog.Default()
	logger.Info("Configuration loading started")

	// Track which values come from environment vs defaults
	envVarsUsed := make(map[string]bool)
	defaultsUsed := make(map[string]bool)

	config := &AppConfig{
		Server: ServerConfig{
			Port:            getEnvIntWithLogging("PORT", 8080, envVarsUsed, defaultsUsed, logger),
			ReadTimeout:     getEnvDurationWithLogging("READ_TIMEOUT", 5*time.Second, envVarsUsed, defaultsUsed, logger),
			WriteTimeout:    getEnvDurationWithLogging("WRITE_TIMEOUT", 5*time.Second, envVarsUsed, defaultsUsed, logger),
			ShutdownTimeout: getEnvDurationWithLogging("SHUTDOWN_TIMEOUT", 10*time.Second, envVarsUsed, defaultsUsed, logger),
		},
		NATS: NATSConfig{
			URL:               getEnvStringWithLogging("NATS_URL", "nats://nats:4222", envVarsUsed, defaultsUsed, logger),
			MaxReconnects:     getEnvIntWithLogging("NATS_MAX_RECONNECTS", -1, envVarsUsed, defaultsUsed, logger),
			ReconnectWait:     getEnvDurationWithLogging("NATS_RECONNECT_WAIT", 2*time.Second, envVarsUsed, defaultsUsed, logger),
			ConnectionTimeout: getEnvDurationWithLogging("NATS_CONNECTION_TIMEOUT", 10*time.Second, envVarsUsed, defaultsUsed, logger),
			IndexingSubject:   getEnvStringWithLogging("NATS_INDEXING_SUBJECT", "lfx.index.>", envVarsUsed, defaultsUsed, logger),
			Queue:             getEnvStringWithLogging("NATS_QUEUE", "lfx.indexer.queue", envVarsUsed, defaultsUsed, logger),
			DrainTimeout:      getEnvDurationWithLogging("NATS_DRAIN_TIMEOUT", 55*time.Second, envVarsUsed, defaultsUsed, logger),
			PendingMsgLimit:   getEnvIntWithLogging("NATS_PENDING_MSG_LIMIT", constants.DefaultPendingMsgLimit, envVarsUsed, defaultsUsed, logger),
			PendingBytesLimit: getEnvIntWithLogging("NATS_PENDING_BYTES_LIMIT", constants.DefaultPendingBytesLimit, envVarsUsed, defaultsUsed, logger),
			WorkerCount:       getEnvIntWithLogging("NATS_WORKER_COUNT", constants.DefaultWorkerCount, envVarsUsed, defaultsUsed, logger),
			// AckWait default is resolved below, once OpenSearch.Timeout is known.
			AckWait: getEnvDurationWithLogging("NATS_ACK_WAIT", 0, envVarsUsed, defaultsUsed, logger),
			// MaxAckPending default is resolved below, once WorkerCount is known.
			MaxAckPending:       getEnvIntWithLogging("NATS_MAX_ACK_PENDING", 0, envVarsUsed, defaultsUsed, logger),
			IndexerIndexSubject: getEnvStringWithLogging("NATS_INDEXER_INDEX_SUBJECT", constants.AllIndexerIndexSubjects, envVarsUsed, defaultsUsed, logger),
			// RequestTimeout default is resolved below, once AckWait's inputs are known.
			RequestTimeout: getEnvDurationWithLogging("INDEXER_REQUEST_TIMEOUT", 0, envVarsUsed, defaultsUsed, logger),
		},
		OpenSearch: OpenSearchConfig{
			URL:          getEnvStringWithLogging("OPENSEARCH_URL", "http://localhost:9200", envVarsUsed, defaultsUsed, logger),
			Username:     getEnvStringWithLogging("OPENSEARCH_USERNAME", "", envVarsUsed, defaultsUsed, logger),
			Password:     getEnvStringWithLogging("OPENSEARCH_PASSWORD", "", envVarsUsed, defaultsUsed, logger),
			Index:        getEnvStringWithLogging("OPENSEARCH_INDEX", "resources", envVarsUsed, defaultsUsed, logger),
			Timeout:      getEnvDurationWithLogging("OPENSEARCH_TIMEOUT", 30*time.Second, envVarsUsed, defaultsUsed, logger),
			BatchMaxSize: getEnvIntWithLogging("OPENSEARCH_BATCH_MAX_SIZE", 50, envVarsUsed, defaultsUsed, logger),
			BatchMaxWait: getEnvDurationWithLogging("OPENSEARCH_BATCH_MAX_WAIT", 200*time.Millisecond, envVarsUsed, defaultsUsed, logger),
			AWSRegion:    getEnvStringWithLogging("OPENSEARCH_AWS_REGION", "", envVarsUsed, defaultsUsed, logger),
		},
		JWT: JWTConfig{
			Issuer: getEnvStringWithLogging("JWT_ISSUER", "heimdall", envVarsUsed, defaultsUsed, logger),
			Audiences: func() []string {
				envValue := getEnvStringWithLogging("JWT_AUDIENCES", "", envVarsUsed, defaultsUsed, logger)
				if envValue != "" {
					audiences := strings.Split(envValue, ",")
					logger.Info("JWT audiences parsed from environment",
						"raw_value", envValue,
						"parsed_count", len(audiences),
						"audiences", audiences)
					return audiences
				}
				// Default to projects-api
				defaultAudiences := []string{"projects-api"}
				defaultsUsed["JWT_AUDIENCES"] = true
				logger.Info("Using default JWT audiences",
					"audiences", defaultAudiences)
				return defaultAudiences
			}(),
			ActorAudiences: parseAudienceList(getEnvStringWithLogging("JWT_ACTOR_AUDIENCES", "", envVarsUsed, defaultsUsed, logger)),
			JWKSURL:        getEnvStringWithLogging("JWKS_URL", "http://heimdall:4457/.well-known/jwks", envVarsUsed, defaultsUsed, logger),
			ClockSkew:      getEnvDurationWithLogging("JWT_CLOCK_SKEW", 6*time.Hour, envVarsUsed, defaultsUsed, logger),
		},
		Logging: LoggingConfig{
			Level:  getEnvStringWithLogging("LOG_LEVEL", "info", envVarsUsed, defaultsUsed, logger),
			Format: getEnvStringWithLogging("LOG_FORMAT", "json", envVarsUsed, defaultsUsed, logger),
		},
		Janitor: JanitorConfig{
			Enabled: getEnvBoolWithLogging("JANITOR_ENABLED", true, envVarsUsed, defaultsUsed, logger),
		},
		Health: HealthConfig{
			CheckTimeout:           getEnvDurationWithLogging("HEALTH_CHECK_TIMEOUT", 5*time.Second, envVarsUsed, defaultsUsed, logger),
			CacheDuration:          getEnvDurationWithLogging("HEALTH_CACHE_DURATION", 5*time.Second, envVarsUsed, defaultsUsed, logger),
			EnableDetailedResponse: getEnvBoolWithLogging("HEALTH_DETAILED_RESPONSE", true, envVarsUsed, defaultsUsed, logger),
		},
		Audit: AuditConfig{
			Enabled:    getEnvBoolWithLogging("AUDIT_ENABLED", false, envVarsUsed, defaultsUsed, logger),
			PolicyFile: getEnvStringWithLogging("AUDIT_POLICY_FILE", "", envVarsUsed, defaultsUsed, logger),
			RequiredTypes: func() []string {
				value := getEnvStringWithLogging("AUDIT_REQUIRED_TYPES", "", envVarsUsed, defaultsUsed, logger)
				if value == "" {
					return nil
				}
				return strings.Split(value, ",")
			}(),
		},
		Cache: loadCacheConfig(logger),
		AccessCheck: AccessCheckConfig{
			Enabled: getEnvBoolWithLogging("ACCESS_CHECK_ENABLED", false, envVarsUsed, defaultsUsed, logger),
		},
		LegacyAccessMutation: LegacyAccessMutationConfig{
			Enabled: getEnvBoolWithLogging("LEGACY_ACCESS_MUTATION_ENABLED", false, envVarsUsed, defaultsUsed, logger),
		},
		FGASyncRetired: getEnvBoolWithLogging("FGA_SYNC_RETIRED", false, envVarsUsed, defaultsUsed, logger),
	}

	// AckWait must exceed the worst-case time a message can spend in flight:
	// queued in the BatchIndexer for up to BatchMaxWait, then the bulk flush
	// itself for up to OpenSearch.Timeout. Otherwise JetStream can redeliver
	// the message out from under a still-in-flight OpenSearch call. An
	// unset/zero NATS_ACK_WAIT derives the default from that worst case plus
	// ackWaitSafetyMargin, decoupling the two instead of hardcoding both to
	// 30s. A negative value is rejected outright rather than silently
	// defaulted, since that would mask an operator misconfiguration.
	switch {
	case config.NATS.AckWait < 0:
		return nil, fmt.Errorf("NATS_ACK_WAIT must not be negative, got: %v", config.NATS.AckWait)
	case config.NATS.AckWait == 0:
		config.NATS.AckWait = config.minimumAckWait()
		defaultsUsed["NATS_ACK_WAIT"] = true
	}

	// MaxAckPending is a durable-consumer-wide (cluster-wide) limit, unlike
	// WorkerCount which only bounds one pod. An unset/zero NATS_MAX_ACK_PENDING
	// defaults to WorkerCount, preserving the single-pod-equivalent behavior
	// this knob replaced; multi-replica deployments should set it explicitly
	// (e.g. WorkerCount * replica count) via the Helm chart. A negative value
	// is rejected outright rather than silently defaulted.
	switch {
	case config.NATS.MaxAckPending < 0:
		return nil, fmt.Errorf("NATS_MAX_ACK_PENDING must not be negative, got: %d", config.NATS.MaxAckPending)
	case config.NATS.MaxAckPending == 0:
		config.NATS.MaxAckPending = config.NATS.WorkerCount
		defaultsUsed["NATS_MAX_ACK_PENDING"] = true
	}

	switch {
	case config.NATS.RequestTimeout < 0:
		return nil, fmt.Errorf("INDEXER_REQUEST_TIMEOUT must not be negative, got: %v", config.NATS.RequestTimeout)
	case config.NATS.RequestTimeout == 0:
		config.NATS.RequestTimeout = config.minimumRequestTimeout()
		defaultsUsed["INDEXER_REQUEST_TIMEOUT"] = true
	}

	// Log configuration summary
	logger.Info("Configuration loading completed",
		"env_vars_used", len(envVarsUsed),
		"defaults_used", len(defaultsUsed))

	// Parsed strictly: a typo must not silently leave requests unsigned.
	if raw, ok := os.LookupEnv("OPENSEARCH_AWS_SIGV4"); ok {
		awsSigV4, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid OPENSEARCH_AWS_SIGV4 value %q: %w", raw, err)
		}
		config.OpenSearch.AWSSigV4 = awsSigV4
		envVarsUsed["OPENSEARCH_AWS_SIGV4"] = true
	}

	return config, nil
}

// Validate validates the configuration
func (c *AppConfig) Validate() error {
	logger := slog.Default()
	logger.Info("Configuration validation started")

	// Validate each configuration domain
	validationSteps := []struct {
		name string
		fn   func() error
	}{
		{"server", c.validateServer},
		{"nats", c.validateNATS},
		{"indexer index", c.validateIndexerIndex},
		{"opensearch", c.validateOpenSearch},
		{"jwt", c.validateJWT},
		{"logging", c.validateLogging},
		{"janitor", c.validateJanitor},
		{"health", c.validateHealth},
		{"audit", c.validateAudit},
	}

	for _, step := range validationSteps {
		if err := step.fn(); err != nil {
			logger.Error("Configuration validation failed",
				"section", step.name,
				"error", err.Error())
			return fmt.Errorf("%s configuration: %w", step.name, err)
		}
	}

	logger.Info("Configuration validation completed successfully")
	return nil
}

// validateAudit requires explicit policy and adopted resource types when
// audited ingestion is enabled. OpenSearch credentials are optional: a domain
// without access control is used unauthenticated, as for current-resource
// indexing, and then the private history and delivery-receipt indexes are only
// as protected as the network (see docs/audit-rollout.md). A partial credential
// pair is always rejected.
func (c *AppConfig) validateAudit() error {
	if !c.Audit.Enabled {
		return nil
	}
	if c.Audit.PolicyFile == "" || len(c.Audit.RequiredTypes) == 0 {
		return fmt.Errorf("AUDIT_POLICY_FILE and AUDIT_REQUIRED_TYPES are required when AUDIT_ENABLED=true")
	}
	if (c.OpenSearch.Username == "") != (c.OpenSearch.Password == "") {
		return fmt.Errorf("OpenSearch username and password must be set together")
	}
	for _, resource := range c.Audit.RequiredTypes {
		if !types.ValidAuditObjectType(resource) {
			return fmt.Errorf("invalid AUDIT_REQUIRED_TYPES entry")
		}
	}
	return nil
}

// validateServer validates server configuration
func (c *AppConfig) validateServer() error {
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port: %d, must be between 1 and 65535", c.Server.Port)
	}

	if c.Server.ReadTimeout <= 0 {
		return fmt.Errorf("read timeout must be positive, got: %v", c.Server.ReadTimeout)
	}

	if c.Server.WriteTimeout <= 0 {
		return fmt.Errorf("write timeout must be positive, got: %v", c.Server.WriteTimeout)
	}

	if c.Server.ShutdownTimeout <= 0 {
		return fmt.Errorf("shutdown timeout must be positive, got: %v", c.Server.ShutdownTimeout)
	}

	return nil
}

// validateNATS validates NATS configuration
func (c *AppConfig) validateNATS() error {
	if c.NATS.URL == "" {
		return fmt.Errorf("NATS URL is required")
	}

	if c.NATS.Queue == "" {
		return fmt.Errorf("NATS queue is required")
	}

	if c.NATS.IndexingSubject == "" {
		return fmt.Errorf("NATS indexing subject is required")
	}

	// Negative values signal infinite reconnects to the nats.go library; -1 is the idiomatic sentinel.
	// Reject anything below -1 as it is almost certainly a misconfiguration.
	if c.NATS.MaxReconnects < -1 {
		return fmt.Errorf("NATS max reconnects must be -1 (infinite) or a non-negative integer, got: %d", c.NATS.MaxReconnects)
	}

	if c.NATS.ReconnectWait <= 0 {
		return fmt.Errorf("NATS reconnect wait must be positive, got: %v", c.NATS.ReconnectWait)
	}

	if c.NATS.ConnectionTimeout <= 0 {
		return fmt.Errorf("NATS connection timeout must be positive, got: %v", c.NATS.ConnectionTimeout)
	}

	if c.NATS.PendingMsgLimit <= 0 {
		return fmt.Errorf("NATS pending message limit must be positive, got: %d", c.NATS.PendingMsgLimit)
	}

	if c.NATS.PendingBytesLimit <= 0 {
		return fmt.Errorf("NATS pending bytes limit must be positive, got: %d", c.NATS.PendingBytesLimit)
	}

	if c.NATS.WorkerCount <= 0 {
		return fmt.Errorf("NATS worker count must be positive, got: %d", c.NATS.WorkerCount)
	}

	if c.NATS.MaxAckPending <= 0 {
		return fmt.Errorf("NATS max ack pending must be positive, got: %d", c.NATS.MaxAckPending)
	}

	// A message can wait up to BatchMaxWait queued in the BatchIndexer before
	// its flush even starts, then up to OpenSearch.Timeout for the flush
	// itself — AckWait must be at least that combined worst case plus
	// ackWaitSafetyMargin, the same margin the derived default applies, so
	// an explicitly-set AckWait can't pass validation with a margin thinner
	// than what LoadConfig would have chosen itself.
	// The derived default (LoadConfig, above) is exactly this sum, so the
	// comparison must allow equality — only reject values strictly below
	// the minimum, or every deployment relying on the default would fail
	// this check immediately after LoadConfig sets it.
	minAckWait := c.minimumAckWait()
	if c.NATS.AckWait < minAckWait {
		if c.Audit.Enabled {
			return fmt.Errorf("NATS ack wait (%v) must cover six OpenSearch requests plus attribution (%v), or legacy batching if larger, plus safety margin (%v)", c.NATS.AckWait, constants.AuditAttributionBudget, minAckWait)
		}
		return fmt.Errorf("NATS ack wait (%v) must be at least OpenSearch timeout plus batch max wait plus safety margin (%v)", c.NATS.AckWait, minAckWait)
	}

	// On shutdown, DrainWithTimeout stops new deliveries and waits up to
	// DrainTimeout for in-flight message handlers to finish. A handler can
	// be blocked in a BatchIndexer flush for up to OpenSearch.Timeout after
	// queuing for up to BatchMaxWait. If DrainTimeout is too short for that,
	// drain returns (and the connection closes) while the flush is still
	// running: a write that goes on to succeed afterward can no longer
	// publish its domain event or Ack the message.
	minDrainTimeout := c.OpenSearch.Timeout + c.OpenSearch.BatchMaxWait + drainTimeoutSafetyMargin
	if c.Audit.Enabled {
		minDrainTimeout = max(minDrainTimeout, c.auditProcessingBudget()+drainTimeoutSafetyMargin)
	}
	if c.NATS.DrainTimeout < minDrainTimeout {
		if c.Audit.Enabled {
			return fmt.Errorf("NATS drain timeout (%v) must cover six OpenSearch requests plus attribution (%v), or legacy batching if larger, plus safety margin (%v)", c.NATS.DrainTimeout, constants.AuditAttributionBudget, minDrainTimeout)
		}
		return fmt.Errorf("NATS drain timeout (%v) must be at least OpenSearch timeout plus batch max wait plus safety margin (%v)", c.NATS.DrainTimeout, minDrainTimeout)
	}

	return nil
}

// validateIndexerIndex keeps the request/reply subject parseable and out of
// the JetStream path, and its timeout no shorter than the derived default.
func (c *AppConfig) validateIndexerIndex() error {
	if !strings.HasPrefix(c.NATS.IndexerIndexSubject, constants.IndexerIndexPrefix) {
		return fmt.Errorf("NATS indexer index subject must start with %s, got: %q", constants.IndexerIndexPrefix, c.NATS.IndexerIndexSubject)
	}
	if subjectsOverlap(c.NATS.IndexerIndexSubject, c.NATS.IndexingSubject) {
		return fmt.Errorf("NATS indexer index subject %q must not overlap the indexing subject %q", c.NATS.IndexerIndexSubject, c.NATS.IndexingSubject)
	}
	if minimum := c.minimumRequestTimeout(); c.NATS.RequestTimeout < minimum {
		return fmt.Errorf("indexer request timeout (%v) must be at least the ack wait derivation plus the FGA call timeout (%v)", c.NATS.RequestTimeout, minimum)
	}
	return nil
}

// minimumRequestTimeout lets the index half use its whole ack-wait budget
// while the FGA half runs alongside it.
func (c *AppConfig) minimumRequestTimeout() time.Duration {
	return c.minimumAckWait() + fgaCallTimeout
}

// subjectsOverlap reports whether some subject matches both NATS patterns.
func subjectsOverlap(a, b string) bool {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(left) && i < len(right); i++ {
		if left[i] == ">" || right[i] == ">" {
			return true
		}
		if left[i] != "*" && right[i] != "*" && left[i] != right[i] {
			return false
		}
	}
	return len(left) == len(right)
}

// minimumAckWait covers the larger legacy-batch or audited multi-request budget
// so enabling audit cannot shorten the retry window for other publishers.
func (c *AppConfig) minimumAckWait() time.Duration {
	legacy := c.OpenSearch.Timeout + c.OpenSearch.BatchMaxWait + ackWaitSafetyMargin
	if c.Audit.Enabled {
		if audited := c.auditProcessingBudget() + ackWaitSafetyMargin; audited > legacy {
			return audited
		}
	}
	return legacy
}

// auditProcessingBudget includes all sequential external work before ACK,
// including optional identity-cache operations and authentication key fetches.
func (c *AppConfig) auditProcessingBudget() time.Duration {
	return auditMaxOpenSearchRequests*c.OpenSearch.Timeout + constants.AuditAttributionBudget
}

// validateOpenSearch validates OpenSearch configuration
func (c *AppConfig) validateOpenSearch() error {
	if c.OpenSearch.URL == "" {
		return fmt.Errorf("OpenSearch URL is required")
	}

	if c.OpenSearch.Index == "" {
		return fmt.Errorf("OpenSearch index is required")
	}

	if c.OpenSearch.Timeout <= 0 {
		return fmt.Errorf("OpenSearch timeout must be positive, got: %v", c.OpenSearch.Timeout)
	}

	if c.OpenSearch.BatchMaxSize <= 0 {
		return fmt.Errorf("OpenSearch batch max size must be positive, got: %d", c.OpenSearch.BatchMaxSize)
	}

	if c.OpenSearch.BatchMaxWait <= 0 {
		return fmt.Errorf("OpenSearch batch max wait must be positive, got: %v", c.OpenSearch.BatchMaxWait)
	}

	if c.OpenSearch.AWSSigV4 && (c.OpenSearch.Username != "" || c.OpenSearch.Password != "") {
		return fmt.Errorf("OpenSearch AWS SigV4 signing and basic authentication are mutually exclusive")
	}

	return nil
}

// parseAudienceList splits a comma-separated audience list, trimming spaces and
// dropping empty entries.
func parseAudienceList(value string) []string {
	var audiences []string
	for _, audience := range strings.Split(value, ",") {
		if audience = strings.TrimSpace(audience); audience != "" {
			audiences = append(audiences, audience)
		}
	}
	return audiences
}

// validateJWT validates JWT configuration
func (c *AppConfig) validateJWT() error {
	if strings.TrimSpace(c.JWT.Issuer) == "" {
		return fmt.Errorf("JWT issuer is required")
	}

	// Validate that we have at least one audience
	if len(c.JWT.Audiences) == 0 {
		return fmt.Errorf("JWT audiences array is required")
	}

	// Validate JWKS URL if provided
	if strings.TrimSpace(c.JWT.JWKSURL) == "" {
		return fmt.Errorf("JWKS URL is required")
	}

	// Validate clock skew is reasonable (not negative)
	if c.JWT.ClockSkew < 0 {
		return fmt.Errorf("JWT clock skew cannot be negative, got: %v", c.JWT.ClockSkew)
	}

	return nil
}

// validateLogging validates logging configuration (PREVIOUSLY MISSING!)
func (c *AppConfig) validateLogging() error {
	validLevels := []string{"debug", "info", "warn", "error", "fatal", "panic"}
	if !slices.Contains(validLevels, c.Logging.Level) {
		return fmt.Errorf("invalid log level: %s, must be one of: %v", c.Logging.Level, validLevels)
	}

	validFormats := []string{"json", "text", "console"}
	if !slices.Contains(validFormats, c.Logging.Format) {
		return fmt.Errorf("invalid log format: %s, must be one of: %v", c.Logging.Format, validFormats)
	}

	return nil
}

// validateJanitor validates janitor configuration
func (c *AppConfig) validateJanitor() error {
	// No validation needed for boolean Enabled field
	return nil
}

// Environment variable helper functions

func getEnvStringWithLogging(key, defaultValue string, envVarsUsed, defaultsUsed map[string]bool, logger *slog.Logger) string {
	if value := os.Getenv(key); value != "" {
		logger.Debug("Using environment variable", "key", key, "value_set", true)
		envVarsUsed[key] = true
		return value
	}
	logger.Debug("Using default value for environment variable", "key", key, "default_value", defaultValue)
	defaultsUsed[key] = true
	return defaultValue
}

func getEnvIntWithLogging(key string, defaultValue int, envVarsUsed, defaultsUsed map[string]bool, logger *slog.Logger) int {
	if value := os.Getenv(key); value != "" {
		intValue, err := strconv.Atoi(value)
		if err == nil {
			envVarsUsed[key] = true
			return intValue
		}
		logger.Warn("Invalid integer in environment variable, using default",
			"key", key,
			"invalid_value", value,
			"error", err.Error(),
			"default_value", defaultValue)
	}
	defaultsUsed[key] = true
	return defaultValue
}

func getEnvBoolWithLogging(key string, defaultValue bool, envVarsUsed, defaultsUsed map[string]bool, logger *slog.Logger) bool {
	if value := os.Getenv(key); value != "" {
		boolValue, err := strconv.ParseBool(value)
		if err == nil {
			envVarsUsed[key] = true
			return boolValue
		}
		logger.Warn("Invalid boolean in environment variable, using default",
			"key", key,
			"invalid_value", value,
			"error", err.Error(),
			"default_value", defaultValue)
	}
	defaultsUsed[key] = true
	return defaultValue
}

func getEnvDurationWithLogging(key string, defaultValue time.Duration, envVarsUsed, defaultsUsed map[string]bool, logger *slog.Logger) time.Duration {
	if value := os.Getenv(key); value != "" {
		duration, err := time.ParseDuration(value)
		if err == nil {
			envVarsUsed[key] = true
			return duration
		}
		logger.Warn("Invalid duration in environment variable, using default",
			"key", key,
			"invalid_value", value,
			"error", err.Error(),
			"default_value", defaultValue)
	}
	defaultsUsed[key] = true
	return defaultValue
}

// validateHealth validates health configuration
func (c *AppConfig) validateHealth() error {
	if c.Health.CheckTimeout <= 0 {
		return fmt.Errorf("health check timeout must be positive, got: %v", c.Health.CheckTimeout)
	}

	if c.Health.CacheDuration < 0 {
		return fmt.Errorf("health cache duration must be non-negative, got: %v", c.Health.CacheDuration)
	}

	// Cache duration should typically be shorter than check timeout to be effective
	if c.Health.CacheDuration > c.Health.CheckTimeout {
		return fmt.Errorf("health cache duration (%v) should not exceed check timeout (%v)",
			c.Health.CacheDuration, c.Health.CheckTimeout)
	}

	return nil
}
