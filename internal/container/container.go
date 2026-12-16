// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection and service container functionality.
package container

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	opensearchgo "github.com/opensearch-project/opensearch-go/v2"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/application"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/contracts"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/domain/services"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/awssigner"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/cleanup"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fga"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/fgacache"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/identity"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/messaging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/storage"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/presentation/handlers"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/logging"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// Container holds all dependencies
type Container struct {
	// Configuration
	Config *config.AppConfig

	// Logging
	Logger *slog.Logger

	// Infrastructure
	NATSConnection   *natsgo.Conn
	OpenSearchClient *opensearchgo.Client
	// AuditOpenSearchClient deliberately emits no HTTP spans containing private
	// publisher/event IDs or resource references in request URLs.
	AuditOpenSearchClient *opensearchgo.Client
	// FGACache is never part of health or readiness: the indexer must run
	// without it.
	FGACache *fgacache.Cache

	// Repositories
	StorageRepository   contracts.StorageRepository
	MessagingRepository contracts.MessagingRepository
	AuthRepository      contracts.AuthRepository
	CleanupRepository   contracts.CleanupRepository

	// Services (consolidated)
	IndexerService *services.IndexerService

	// Application Layer (consolidated)
	MessageProcessor *application.MessageProcessor
	// FGAWriter applies the FGA half of request/reply deliveries.
	FGAWriter contracts.FGAWriter
	// fgaWriter is the OpenFGA writer behind FGAWriter, when configured, kept
	// to stop its background store lookup on shutdown.
	fgaWriter *fga.Writer
	// DeliveryDispatcher orders request/reply deliveries per object.
	DeliveryDispatcher *application.OrderedDispatcher
	// deliveryHandler is the handler behind DeliveryDispatcher.
	deliveryHandler *application.DeliveryHandler
	// LegacyAccessHandler and LegacyAccessAdvisoryHandler serve
	// lfx-v2-fga-sync's fga-sync-events stream when
	// LEGACY_ACCESS_MUTATION_ENABLED is set, and are nil otherwise.
	LegacyAccessHandler         *application.LegacyAccessHandler
	LegacyAccessAdvisoryHandler *application.LegacyAccessAdvisoryHandler

	// Handlers (consolidated)
	HealthHandler          *handlers.HealthHandler
	IndexingMessageHandler *handlers.IndexingMessageHandler // routes JetStream messages to MessageProcessor
}

// NewContainer creates a new dependency injection container with CLI overrides
func NewContainer(logger *slog.Logger, cliConfig *config.CLIConfig) (*Container, error) {
	// Validate required parameters
	if logger == nil {
		return nil, fmt.Errorf("logger cannot be nil")
	}

	// Load base configuration
	config, err := config.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Apply CLI overrides to configuration
	if cliConfig != nil {
		if cliConfig.Port != "" {
			port, err := strconv.Atoi(cliConfig.Port)
			if err != nil {
				return nil, fmt.Errorf("invalid port value from CLI: %s - %w", cliConfig.Port, err)
			}
			config.Server.Port = port
			logger.Info("Port overridden by CLI flag", "port", port)
		}

		if cliConfig.NoJanitor {
			config.Janitor.Enabled = false
			logger.Info("Cleanup disabled by CLI flag")
		}

		if cliConfig.Debug {
			config.Logging.Level = "debug"
			logger.Info("Debug logging enabled by CLI flag")
		}

		if cliConfig.SimpleHealth {
			config.Health.EnableDetailedResponse = false
			logger.Info("Simple health responses enabled by CLI flag")
		}

		// Note: bind address is handled at HTTP server level, not in config
		if cliConfig.Bind != "*" && cliConfig.Bind != "" {
			logger.Info("Bind address set by CLI flag", "bind", cliConfig.Bind)
		}

		if cliConfig.NATSPendingMsgLimit != 0 {
			config.NATS.PendingMsgLimit = cliConfig.NATSPendingMsgLimit
			logger.Info("NATS pending message limit overridden by CLI flag", "pending_msg_limit", cliConfig.NATSPendingMsgLimit)
		}

		if cliConfig.NATSPendingBytesLimit != 0 {
			config.NATS.PendingBytesLimit = cliConfig.NATSPendingBytesLimit
			logger.Info("NATS pending bytes limit overridden by CLI flag", "pending_bytes_limit", cliConfig.NATSPendingBytesLimit)
		}

		if cliConfig.NATSWorkerCount != 0 {
			config.NATS.WorkerCount = cliConfig.NATSWorkerCount
			logger.Info("NATS worker count overridden by CLI flag", "worker_count", cliConfig.NATSWorkerCount)
		}
	}

	// Validate configuration
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	container := &Container{
		Config: config,
		Logger: logger, // Use provided logger from main.go
	}

	// Initialize dependencies in order (skip logger initialization)
	if err := container.initializeInfrastructure(); err != nil {
		return nil, fmt.Errorf("failed to initialize infrastructure: %w", err)
	}

	if err := container.initializeRepositories(); err != nil {
		return nil, fmt.Errorf("failed to initialize repositories: %w", err)
	}

	if err := container.initializeServices(); err != nil {
		return nil, fmt.Errorf("failed to initialize services: %w", err)
	}

	if err := container.initializeApplication(); err != nil {
		return nil, fmt.Errorf("failed to initialize application layer: %w", err)
	}

	if err := container.initializeHandlers(); err != nil {
		return nil, fmt.Errorf("failed to initialize handlers: %w", err)
	}

	container.Logger.Info("Container initialized successfully")
	return container, nil
}

// initializeInfrastructure initializes infrastructure layer
func (c *Container) initializeInfrastructure() error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)

	// Initialize NATS connection
	if err := validateNATSURL(c.Config.NATS.URL); err != nil {
		logger.Error("Invalid NATS URL", "url", c.Config.NATS.URL, "error", err.Error())
		return fmt.Errorf("failed to connect to NATS: %w", err)
	}

	// Create error handler for NATS connection issues
	errorHandler := func(conn *natsgo.Conn, sub *natsgo.Subscription, err error) {
		if sub != nil {
			logger.Error("NATS subscription error",
				"error", err.Error(),
				"subject", sub.Subject,
				"queue", sub.Queue)
		} else {
			logger.Error("NATS connection error",
				"error", err.Error(),
				"status", conn.Status())
		}
	}

	// Create closed handler for connection recovery
	closedHandler := func(conn *natsgo.Conn) {
		status := conn.Status()
		if status == natsgo.CLOSED {
			logger.Error("NATS connection permanently closed - max reconnects exhausted")
		}
	}

	// Create reconnect handler
	reconnectedHandler := func(conn *natsgo.Conn) {
		logger.Info("NATS reconnected successfully", "url", conn.ConnectedUrl())
	}

	natsOptions := []natsgo.Option{
		natsgo.MaxReconnects(c.Config.NATS.MaxReconnects),
		natsgo.ReconnectWait(c.Config.NATS.ReconnectWait),
		natsgo.Timeout(c.Config.NATS.ConnectionTimeout),
		natsgo.DrainTimeout(c.Config.NATS.DrainTimeout),
		natsgo.ErrorHandler(errorHandler),
		natsgo.ClosedHandler(closedHandler),
		natsgo.ReconnectHandler(reconnectedHandler),
		natsgo.RetryOnFailedConnect(true),
	}

	natsConn, err := natsgo.Connect(c.Config.NATS.URL, natsOptions...)
	if err != nil {
		logger.Error("Failed to connect to NATS", "url", c.Config.NATS.URL, "error", err.Error())
		return fmt.Errorf("failed to connect to NATS: %w", err)
	}
	c.NATSConnection = natsConn
	logger.Info("NATS connection established", "url", c.Config.NATS.URL)

	c.FGACache = fgacache.New(c.Config.Cache, natsConn, logging.WithComponent(c.Logger, "fga_cache"))
	logger.Info("FGA cache backend selected", "backend", c.FGACache.Backend)

	if err := c.initializeOpenSearchClients(); err != nil {
		c.FGACache.Close()
		return err
	}
	return nil
}

// initializeOpenSearchClients keeps ordinary indexing instrumentation while
// isolating audit and audit-enabled janitor requests from URL-bearing HTTP spans.
func (c *Container) initializeOpenSearchClients() error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)
	// Initialize OpenSearch client
	if err := validateOpenSearchURL(c.Config.OpenSearch.URL); err != nil {
		logger.Error("Invalid OpenSearch URL", "url", c.Config.OpenSearch.URL, "error", err.Error())
		return fmt.Errorf("failed to create OpenSearch client: %w", err)
	}

	opensearchConfig := opensearchgo.Config{
		Addresses: []string{c.Config.OpenSearch.URL},
		Transport: newOpenSearchTransport(c.Config.OpenSearch.Timeout),
		Username:  c.Config.OpenSearch.Username,
		Password:  c.Config.OpenSearch.Password,
	}
	if c.Config.OpenSearch.AWSSigV4 {
		// The audit client copies this config, so both clients share the signer
		// and its credentials cache.
		requestSigner, err := awssigner.New(context.Background(), c.Config.OpenSearch.AWSRegion)
		if err != nil {
			return fmt.Errorf("failed to create OpenSearch signer: %w", err)
		}
		opensearchConfig.Signer = requestSigner
	}
	opensearchClient, err := opensearchgo.NewClient(opensearchConfig)
	if err != nil {
		logger.Error("Failed to create OpenSearch client", "url", c.Config.OpenSearch.URL, "error", err.Error())
		return fmt.Errorf("failed to create OpenSearch client: %w", err)
	}
	c.OpenSearchClient = opensearchClient
	logger.Info("OpenSearch client created", "url", c.Config.OpenSearch.URL, "aws_sigv4", c.Config.OpenSearch.AWSSigV4)
	if c.Config.Audit.Enabled {
		auditConfig := opensearchConfig
		auditConfig.Transport = newOpenSearchHTTPTransport(c.Config.OpenSearch.Timeout)
		c.AuditOpenSearchClient, err = opensearchgo.NewClient(auditConfig)
		if err != nil {
			// Do not surface transport/config errors that can include URL data.
			return fmt.Errorf("failed to create private audit OpenSearch client")
		}
		logger.Info("Private audit OpenSearch client created without HTTP tracing")
	}

	return nil
}

// newOpenSearchTransport returns an instrumented HTTP transport with the given
// ResponseHeaderTimeout applied on top of http.DefaultTransport settings.
func newOpenSearchTransport(timeout time.Duration) http.RoundTripper {
	return otelhttp.NewTransport(newOpenSearchHTTPTransport(timeout))
}

// newOpenSearchHTTPTransport preserves connection, TLS and timeout defaults
// without attaching telemetry that could export sensitive document-ID paths.
func newOpenSearchHTTPTransport(timeout time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = timeout
	return t
}

// initializeRepositories initializes repository layer with consolidated interfaces
func (c *Container) initializeRepositories() error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)
	if c.Config.Audit.Enabled && c.AuditOpenSearchClient == nil {
		return fmt.Errorf("audit OpenSearch client is not initialized")
	}

	// Initialize auth repository first (needed by messaging repository)
	authRepo, err := auth.NewAuthRepository(
		c.Config.JWT.Issuer,
		c.Config.JWT.Audiences,
		c.Config.JWT.JWKSURL,
		c.Config.JWT.ClockSkew,
		logger,
		auth.WithActorAudiences(c.Config.JWT.ActorAudiences),
	)
	if err != nil {
		logger.Error("Failed to create auth repository", "error", err.Error())
		return fmt.Errorf("failed to create auth repository: %w", err)
	}
	c.AuthRepository = authRepo

	// Initialize storage repository
	c.StorageRepository = storage.NewStorageRepository(c.OpenSearchClient, c.Logger)

	// Initialize messaging repository
	c.MessagingRepository = messaging.NewMessagingRepository(
		c.NATSConnection,
		c.AuthRepository,
		c.Logger,
		c.Config.NATS.DrainTimeout,
		c.Config.NATS.PendingMsgLimit,
		c.Config.NATS.PendingBytesLimit,
		c.Config.NATS.WorkerCount,
		c.Config.NATS.AckWait,
		c.Config.NATS.MaxAckPending,
	)

	// Initialize cleanup repository (background operations)
	cleanupStorage := c.StorageRepository
	if c.Config.Audit.Enabled {
		// Audited cleanup updates include resource/document IDs in their URLs.
		// Keep the shared janitor off HTTP tracing in audit-enabled deployments.
		cleanupStorage = storage.NewStorageRepository(c.AuditOpenSearchClient, c.Logger)
	}
	c.CleanupRepository = cleanup.NewCleanupRepository(
		cleanupStorage,
		c.Logger,
		c.Config.OpenSearch.Index,
	)

	return nil
}

// initializeServices initializes service layer
func (c *Container) initializeServices() error {
	// Initialize indexer service
	c.IndexerService = services.NewIndexerService(
		c.StorageRepository,
		c.MessagingRepository,
		c.Logger,
	)

	// Coalesce concurrent single-document Index calls into OpenSearch bulk
	// requests. workerCount concurrent NATS handlers can otherwise each pay
	// for their own OpenSearch round trip; batching lets them share one.
	c.IndexerService.SetDocIndexer(storage.NewBatchIndexer(
		c.StorageRepository,
		c.Logger,
		c.Config.OpenSearch.BatchMaxSize,
		c.Config.OpenSearch.BatchMaxWait,
		c.Config.OpenSearch.Timeout,
	))

	return nil
}

// initializeApplication initializes application layer
func (c *Container) initializeApplication() error {
	// Initialize message processor
	c.MessageProcessor = application.NewMessageProcessor(
		c.IndexerService,
		c.MessagingRepository,
		c.CleanupRepository,
		c.Logger,
	)
	c.MessageProcessor.Configure(
		c.Config.OpenSearch.Index,
		c.Config.NATS.Queue,
		c.Config.NATS.IndexingSubject,
	)
	if c.Config.Audit.Enabled {
		if c.Config.OpenSearch.Username == "" && !c.Config.OpenSearch.AWSSigV4 && c.Logger != nil {
			c.Logger.Warn("audited ingestion is running without OpenSearch credentials; the private history and audit delivery indexes are protected only by network access")
		}
		if err := storage.VerifyAuditMappings(context.Background(), c.AuditOpenSearchClient, c.Config.OpenSearch.Index, c.Config.OpenSearch.Timeout); err != nil {
			return fmt.Errorf("audited index mappings not ready: %w", err)
		}
		info, err := os.Stat(c.Config.Audit.PolicyFile)
		if err != nil || info.Size() > types.MaxAuditEnvelopeBytes {
			return fmt.Errorf("audited publisher policy is unavailable or too large")
		}
		policy, err := os.ReadFile(c.Config.Audit.PolicyFile)
		if err != nil {
			// The path is operator-controlled but may still contain sensitive
			// deployment details. Never log the path or file contents.
			return fmt.Errorf("read audited publisher policy: failed")
		}
		policies, err := services.DecodeAuditPolicies(policy)
		if err != nil {
			return fmt.Errorf("invalid audited publisher policy: %w", err)
		}
		if err := validateAuditPolicyCoverage(policies, c.Config.Audit.RequiredTypes); err != nil {
			return err
		}
		admission, err := services.NewAuditAdmission(c.AuthRepository, policies)
		if err != nil {
			return fmt.Errorf("invalid audited publisher policy: %w", err)
		}
		workflow, err := application.NewAuditWorkflow(
			admission, storage.NewHistoryRepositoryWithTimeout(c.AuditOpenSearchClient, c.Config.OpenSearch.Timeout),
			storage.NewAuditDeliveryReceiptRepository(c.AuditOpenSearchClient, c.Config.OpenSearch.Timeout),
			storage.NewAuditProjectionRepositoryWithTimeout(c.AuditOpenSearchClient, c.Config.OpenSearch.Index, c.Config.OpenSearch.Timeout),
			c.MessagingRepository, c.CleanupRepository,
		)
		if err != nil {
			return fmt.Errorf("initialize audited processing: %w", err)
		}
		directory, err := identity.NewDirectory(c.NATSConnection, constants.AuditIdentityLookupTimeout)
		if err != nil {
			return fmt.Errorf("initialize audited identity: %w", err)
		}
		var identityCache contracts.IdentityCache
		if c.FGACache != nil {
			identityCache = c.FGACache
		}
		identities, err := services.NewAuditIdentityResolver(directory, identityCache)
		if err != nil {
			return err
		}
		attribution, err := services.NewAuditAttributionService(c.AuthRepository, identities, c.Logger)
		if err != nil {
			return err
		}
		workflow.SetAttributionService(attribution)
		if err := c.MessageProcessor.SetAuditWorkflow(workflow, c.Config.Audit.RequiredTypes); err != nil {
			return err
		}
	}

	c.initializeDelivery()
	if err := c.initializeAccessCheck(); err != nil {
		return err
	}
	if err := c.initializeLegacyAccessMutation(); err != nil {
		return err
	}
	if c.Config.Cache.ScopedInvalidation && c.fgaWriter != nil {
		c.enableScopedInvalidation(c.fgaWriter)
	}
	return nil
}

// enableScopedInvalidation makes legacy stream FGA writes invalidate only the
// NATS KV cache markers their tuples can affect, when switched on. Any failure
// leaves every write invalidating globally; none stops startup.
func (c *Container) enableScopedInvalidation(reader fgacache.AuthorizationModelReader) {
	if !c.Config.Cache.ScopedInvalidation || c.FGACache == nil {
		return
	}
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)
	if c.FGACache.Backend != config.CacheBackendNATSKV {
		logger.Warn("scoped FGA cache invalidation needs the natskv cache backend; invalidating globally",
			"backend", c.FGACache.Backend)
		return
	}
	if !c.FGACache.EnableScopedInvalidation(context.Background(), reader) {
		return
	}
	// Request/reply writes keep invalidating globally. When an attempt writes
	// some batches and then fails before invalidating, the producer's retry
	// changes only the tuples still missing, so a scoped retry would never
	// write the markers for the tuples the failed attempt already changed.
	// The legacy stream flushes globally on redelivery, so it can stay scoped.
	if c.LegacyAccessHandler != nil {
		c.LegacyAccessHandler.EnableScopedInvalidation()
	}
}

// initializeAccessCheck wires the lfx.access_check.* handlers when
// ACCESS_CHECK_ENABLED is set. Unlike delivery, a missing OpenFGA connection
// fails startup: a replica in fga-sync's queue group that cannot answer would
// fail every check routed to it.
func (c *Container) initializeAccessCheck() error {
	if !c.Config.AccessCheck.Enabled {
		return nil
	}
	if c.fgaWriter == nil {
		return fmt.Errorf("ACCESS_CHECK_ENABLED requires the FGA writer: set OPENFGA_API_URL and connect to NATS")
	}
	// Without a store ID the writer looks the store up by name in the
	// background, and every check routed here fails until it is found.
	// Without a model ID checks use the latest model, which can differ from
	// fga-sync's, and NATS KV write-backs skip the model fence.
	// lfx-v2-fga-sync refuses to start without either.
	fgaCfg := fga.ConfigFromEnv()
	if fgaCfg.StoreID == "" {
		return fmt.Errorf("ACCESS_CHECK_ENABLED requires OPENFGA_STORE_ID")
	}
	if fgaCfg.AuthModelID == "" {
		return fmt.Errorf("ACCESS_CHECK_ENABLED requires OPENFGA_AUTH_MODEL_ID")
	}
	// fga-sync invalidates only the NATS KV cache, so a Valkey cache would keep
	// serving answers its tuple writes have revoked.
	if c.FGACache != nil && c.FGACache.Backend == config.CacheBackendValkey && !c.Config.FGASyncRetired {
		return fmt.Errorf("ACCESS_CHECK_ENABLED requires CACHE_BACKEND natskv or none while lfx-v2-fga-sync writes tuples; " +
			"set FGA_SYNC_RETIRED=true once it does not")
	}
	checker, err := c.fgaWriter.Checker()
	if err != nil {
		return fmt.Errorf("ACCESS_CHECK_ENABLED requires the FGA writer: %w", err)
	}
	c.MessageProcessor.ConfigureAccessCheck(
		application.NewAccessCheckHandler(checker, c.checkCache(), c.Logger),
		application.NewReadTuplesHandler(checker, c.Logger),
	)
	logging.WithComponent(c.Logger, constants.ComponentContainer).Info("Access check handlers configured",
		"subjects", []string{constants.AccessCheckSubject, constants.ReadTuplesSubject},
		"queue", constants.AccessCheckQueue)
	return nil
}

// legacyAccessStartupTimeout bounds the bucket checks at startup.
const legacyAccessStartupTimeout = 5 * time.Second

// initializeLegacyAccessMutation builds the fga-sync-events handlers when
// LEGACY_ACCESS_MUTATION_ENABLED is set. It refuses to start with
// LEGACY_ACCESS_MUTATION_ENABLED when a tuple write could not land or could
// leave a cached answer live. The consumer shares fga-sync's durable consumer,
// so a replica that fails every message holds each one through its whole
// retry budget, and with one message in flight fga-sync waits on it too.
func (c *Container) initializeLegacyAccessMutation() error {
	if !c.Config.LegacyAccessMutation.Enabled {
		return nil
	}
	if c.fgaWriter == nil {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires the FGA writer: set OPENFGA_API_URL and connect to NATS")
	}
	// A setting the OpenFGA SDK refuses leaves a non-nil writer that fails
	// every Apply, so each message would exhaust its deliveries unapplied.
	if _, err := c.fgaWriter.Checker(); err != nil {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires the FGA writer: %w", err)
	}
	// Without a store ID every write fails until the background lookup finds
	// the store; without a model ID writes can use another model than
	// fga-sync's. lfx-v2-fga-sync refuses to start without either.
	fgaCfg := fga.ConfigFromEnv()
	if fgaCfg.StoreID == "" {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires OPENFGA_STORE_ID")
	}
	if fgaCfg.AuthModelID == "" {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires OPENFGA_AUTH_MODEL_ID")
	}
	// fga-sync answers access checks from its NATS KV bucket until it is
	// retired, so writes must invalidate that bucket and no other. Once it is
	// retired, the indexer's Valkey cache is the only one answering checks.
	valkeyAfterFGASync := c.Config.FGASyncRetired && c.checkCache() != nil &&
		c.FGACache.Backend == config.CacheBackendValkey
	if !valkeyAfterFGASync {
		if c.checkCache() == nil || c.FGACache.Backend != config.CacheBackendNATSKV {
			return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BACKEND natskv with a usable cache, " +
				"or valkey with FGA_SYNC_RETIRED=true; " +
				"a natskv cache with an invalid setting is turned off with an earlier warning")
		}
		if c.Config.Cache.Bucket != constants.SharedFGACacheBucket {
			return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires CACHE_BUCKET %s", constants.SharedFGACacheBucket)
		}
	}
	// Both buckets bind lazily on first use; check them now. The lease bucket
	// gets the rule each write applies. A missing cache bucket would fail
	// every invalidation, and so every message.
	js, err := jetstream.New(c.NATSConnection)
	if err != nil {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires JetStream: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), legacyAccessStartupTimeout)
	defer cancel()
	if err := fga.CheckLeaseBucket(ctx, js, fga.ConfigFromEnv().LockBucket); err != nil {
		return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires the FGA lock bucket: %w", err)
	}
	if !valkeyAfterFGASync {
		if _, err := js.KeyValue(ctx, constants.SharedFGACacheBucket); err != nil {
			return fmt.Errorf("LEGACY_ACCESS_MUTATION_ENABLED requires the KV bucket %s: %w", constants.SharedFGACacheBucket, err)
		}
	}
	c.LegacyAccessHandler = application.NewLegacyAccessHandler(c.FGAWriter, c.checkCache(), c.Logger)
	c.LegacyAccessAdvisoryHandler = application.NewLegacyAccessAdvisoryHandler(c.MessagingRepository, c.Logger)
	return nil
}

// startLegacyAccessMutation subscribes to max-delivery advisories, then
// attaches to fga-sync's durable consumer, in fga-sync's order. A failure of
// either stops startup, as it does in fga-sync.
func (c *Container) startLegacyAccessMutation(ctx context.Context) error {
	if c.LegacyAccessHandler == nil {
		return nil
	}
	if err := c.MessagingRepository.SubscribeLegacyAccessAdvisory(ctx, c.LegacyAccessAdvisoryHandler.Handle); err != nil {
		return fmt.Errorf("failed to start max-delivery advisory subscription: %w", err)
	}
	if err := c.MessagingRepository.ConsumeLegacyAccess(ctx, c.LegacyAccessHandler.Process); err != nil {
		return fmt.Errorf("failed to start legacy access mutation consumer: %w", err)
	}
	return nil
}

// initializeDelivery wires the lfx.indexer.index.* handler. Without an OpenFGA
// connection the FGA half replies transient, so index-only requests still work.
func (c *Container) initializeDelivery() {
	if c.FGAWriter == nil {
		c.FGAWriter = c.newFGAWriter()
	}
	// Without the shared cache a tuple write leaves fga-sync's cached answers
	// live for up to its 3h TTL, so the FGA half replies transient until the
	// cache is configured. c.FGAWriter itself stays, because access checks
	// are allowed without a cache.
	writer := c.FGAWriter
	cache := c.checkCache()
	if cache == nil {
		writer = notConfiguredFGAWriter{}
		logging.WithComponent(c.Logger, constants.ComponentContainer).Info(
			"No FGA cache backend; request/reply FGA operations reply transient")
	}
	handler := application.NewDeliveryHandler(c.MessageProcessor, writer, cache, c.Config.NATS.RequestTimeout, c.Logger)
	c.deliveryHandler = handler
	c.DeliveryDispatcher = application.NewOrderedDispatcher(handler, c.Config.NATS.WorkerCount)
	c.MessageProcessor.ConfigureDelivery(c.Config.NATS.IndexerIndexSubject, c.DeliveryDispatcher.Dispatch)
}

// checkCache returns the FGA check cache, or nil when CACHE_BACKEND is none.
func (c *Container) checkCache() contracts.FGACache {
	if c.FGACache == nil || c.FGACache.Backend == config.CacheBackendNone {
		return nil
	}
	return c.FGACache
}

// newFGAWriter builds the OpenFGA writer when OPENFGA_API_URL is set.
func (c *Container) newFGAWriter() contracts.FGAWriter {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)
	cfg := fga.ConfigFromEnv()
	if !cfg.Enabled() {
		logger.Info("OPENFGA_API_URL is not set; FGA operations reply transient")
		return notConfiguredFGAWriter{}
	}
	if c.NATSConnection == nil {
		logger.Warn("FGA writer turned off: no NATS connection for write leases")
		return notConfiguredFGAWriter{}
	}
	js, err := jetstream.New(c.NATSConnection)
	if err != nil {
		logger.Warn("FGA writer turned off: JetStream unavailable for write leases", "error", err.Error())
		return notConfiguredFGAWriter{}
	}
	logger.Info("FGA writer enabled", "store_name", cfg.StoreName, "store_id_set", cfg.StoreID != "",
		"auth_model_pinned", cfg.AuthModelID != "", "lock_bucket", cfg.LockBucket)
	lease := fga.NewKVLease(js, cfg.LockBucket, logging.WithComponent(c.Logger, "fga_writer"))
	c.fgaWriter = fga.New(cfg, lease, c.Logger)
	return c.fgaWriter
}

// notConfiguredFGAWriter answers every FGA operation with ErrFGANotConfigured.
type notConfiguredFGAWriter struct{}

func (notConfiguredFGAWriter) Apply(context.Context, string, json.RawMessage) (contracts.FGAWriteResult, error) {
	return contracts.FGAWriteResult{}, contracts.ErrFGANotConfigured
}

// validateAuditPolicyCoverage fences all revision-dependent origins and requires
// an approved mutation schema for adopted types. Backfill-only preparation and
// history-only imports do not adopt current state or establish live coverage.
func validateAuditPolicyCoverage(policies []services.AuditPublisherPolicy, requiredTypes []string) error {
	required := make(map[string]bool, len(requiredTypes))
	for _, resource := range requiredTypes {
		required[resource] = true
	}
	for _, publisher := range policies {
		for resource, resourcePolicy := range publisher.Resources {
			for origin, enabled := range resourcePolicy.Origins {
				if enabled && origin.RequiresLegacyFence() && !required[resource] {
					return fmt.Errorf("mutation/reindex/sync audit policy resource must be audit-required")
				}
			}
		}
	}
	for _, resource := range requiredTypes {
		approved := false
		for _, policy := range policies {
			resourcePolicy, found := policy.Resources[resource]
			if found && resourcePolicy.Origins[types.AuditOriginMutation] && len(resourcePolicy.Schemas) > 0 {
				approved = true
			}
		}
		if !approved {
			return fmt.Errorf("audit-required resource type lacks an approved mutation schema")
		}
	}
	return nil
}

// initializeHandlers initializes presentation layer
func (c *Container) initializeHandlers() error {
	// Check for required dependencies
	if c.IndexerService == nil {
		return fmt.Errorf("indexer service is not initialized")
	}
	if c.MessageProcessor == nil {
		return fmt.Errorf("message processor is not initialized")
	}

	// Initialize health handler with indexer service
	simpleResponse := !c.Config.Health.EnableDetailedResponse
	c.HealthHandler = handlers.NewHealthHandler(c.IndexerService, simpleResponse)

	// Wire the presentation handler as the JetStream callback. The processor
	// validates supported subjects and performs current/audited admission.
	c.IndexingMessageHandler = handlers.NewIndexingMessageHandler(c.MessageProcessor)

	return nil
}

// StartServices starts all background services
func (c *Container) StartServices(ctx context.Context) error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)

	// Check for required components
	if c.Config == nil {
		return fmt.Errorf("container config is not initialized")
	}

	// Setup NATS subscriptions
	if err := c.SetupNATSSubscriptions(ctx); err != nil {
		return fmt.Errorf("failed to setup NATS subscriptions: %w", err)
	}

	// Start production cleanup service
	if c.Config.Janitor.Enabled && c.CleanupRepository != nil {
		c.CleanupRepository.StartItemLoop(ctx)
		logger.Info("Cleanup started")
	}

	logger.Info("NATS message processing services started")
	return nil
}

// StartServicesWithWaitGroup starts all background services with WaitGroup coordination
func (c *Container) StartServicesWithWaitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)

	// Check for required components
	if c.Config == nil {
		return fmt.Errorf("container config is not initialized")
	}

	// Setup NATS subscriptions
	if err := c.SetupNATSSubscriptions(ctx); err != nil {
		return fmt.Errorf("failed to setup NATS subscriptions: %w", err)
	}

	// Add NATS to WaitGroup for shutdown coordination
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done() // Wait for shutdown signal

		// Drain NATS connections
		if c.MessagingRepository != nil {
			if err := c.MessagingRepository.DrainWithTimeout(); err != nil {
				logger.Error("Failed to drain NATS connections", "error", err.Error())
			}
		}
	}()

	// Start production cleanup service with WaitGroup coordination
	if c.Config.Janitor.Enabled && c.CleanupRepository != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ctx.Done() // Wait for shutdown signal
			c.CleanupRepository.Shutdown()
		}()

		c.CleanupRepository.StartItemLoop(ctx)
		logger.Info("Cleanup started")
	}

	logger.Info("NATS message processing services started")
	return nil
}

// SetupNATSSubscriptions sets up all NATS message subscriptions
func (c *Container) SetupNATSSubscriptions(ctx context.Context) error {
	// Check for required components
	if c.Config == nil {
		return fmt.Errorf("container config is not initialized")
	}

	if c.MessagingRepository == nil {
		return fmt.Errorf("failed to subscribe - messaging repository is not initialized")
	}

	if c.MessageProcessor == nil {
		return fmt.Errorf("message processor is not initialized")
	}

	if c.IndexingMessageHandler == nil {
		return fmt.Errorf("indexing message handler is not initialized")
	}

	// Delegate subject routing to the presentation-layer handler so the logic
	// lives in one place (IndexingMessageHandler.Handle) rather than being
	// duplicated inline here.
	if err := c.MessagingRepository.ConsumeWithJetStream(
		ctx,
		constants.StreamNameIndexEvents,
		[]string{c.Config.NATS.IndexingSubject},
		c.IndexingMessageHandler.Handle,
	); err != nil {
		return fmt.Errorf("failed to start JetStream index consumer: %w", err)
	}

	if err := c.MessageProcessor.StartDeliverySubscription(ctx); err != nil {
		return fmt.Errorf("failed to start request/reply index subscription: %w", err)
	}

	if err := c.MessageProcessor.StartAccessCheckSubscriptions(ctx); err != nil {
		return fmt.Errorf("failed to start access check subscriptions: %w", err)
	}

	return c.startLegacyAccessMutation(ctx)
}

// HealthCheck performs a comprehensive health check on all services using the health service
func (c *Container) HealthCheck(ctx context.Context) error {
	if c.IndexerService == nil {
		return fmt.Errorf("indexer service is not initialized")
	}

	status := c.IndexerService.CheckReadiness(ctx)

	if status.Status == "unhealthy" {
		var errors []string
		for name, check := range status.Checks {
			if check.Status == "unhealthy" {
				errors = append(errors, fmt.Sprintf("%s: %s", name, check.Error))
			}
		}
		return fmt.Errorf("health check failed: %s", strings.Join(errors, "; "))
	}

	return nil
}

// GracefulShutdown performs graceful shutdown with NATS drain
func (c *Container) GracefulShutdown() error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)

	var errors []error

	// First, drain NATS connections gracefully
	if c.MessagingRepository != nil {
		if err := c.MessagingRepository.DrainWithTimeout(); err != nil {
			logger.Error("Failed to drain NATS connections", "error", err.Error())
			errors = append(errors, fmt.Errorf("failed to drain NATS: %w", err))
		}
	}

	// Stop cleanup service
	if c.CleanupRepository != nil {
		c.CleanupRepository.Shutdown()
	}

	// Finally, close all remaining resources
	if err := c.Shutdown(context.Background()); err != nil {
		errors = append(errors, err)
	}

	if len(errors) > 0 {
		return fmt.Errorf("graceful shutdown completed with errors: %v", errors)
	}

	return nil
}

// Shutdown gracefully shuts down all services and connections
func (c *Container) Shutdown(ctx context.Context) error {
	logger := logging.WithComponent(c.Logger, constants.ComponentContainer)
	logger.InfoContext(ctx, "Initiating container shutdown sequence")

	// Stop cleanup service first
	if c.CleanupRepository != nil {
		logger.DebugContext(ctx, "Shutting down cleanup repository")
		c.CleanupRepository.Shutdown()
	}

	// Drain and close NATS connections
	if c.MessagingRepository != nil {
		if err := c.MessagingRepository.DrainWithTimeout(); err != nil {
			logger.Error("Failed to drain NATS connections during shutdown", "error", err.Error())
		}

		if err := c.MessagingRepository.Close(); err != nil {
			logger.Error("Failed to close NATS connections during shutdown", "error", err.Error())
		}
	}

	if c.fgaWriter != nil {
		c.fgaWriter.Close()
	}

	// The drain waits for in-flight requests, whose cache invalidation must
	// finish before the cache closes.
	if c.FGACache != nil {
		c.FGACache.Close()
	}

	return nil
}

// validateNATSURL validates the NATS URL format and scheme
func validateNATSURL(natsURL string) error {
	if natsURL == "" {
		return fmt.Errorf("NATS URL cannot be empty")
	}

	u, err := url.Parse(natsURL)
	if err != nil {
		return fmt.Errorf("invalid URL format: %w", err)
	}

	if u.Scheme == "" {
		return fmt.Errorf("URL missing scheme (expected: nats://)")
	}

	// Validate NATS-specific schemes
	validSchemes := []string{"nats", "nats+tls", "ws", "wss"}
	schemeValid := false
	for _, validScheme := range validSchemes {
		if u.Scheme == validScheme {
			schemeValid = true
			break
		}
	}

	if !schemeValid {
		return fmt.Errorf("invalid URL scheme '%s' (expected: nats://, nats+tls://, ws://, or wss://)", u.Scheme)
	}

	if u.Host == "" {
		return fmt.Errorf("URL missing host")
	}

	return nil
}

// validateOpenSearchURL validates the OpenSearch URL format
func validateOpenSearchURL(opensearchURL string) error {
	if opensearchURL == "" {
		return fmt.Errorf("OpenSearch URL cannot be empty")
	}

	u, err := url.Parse(opensearchURL)
	if err != nil {
		return fmt.Errorf("invalid URL format: %w", err)
	}

	if u.Scheme == "" {
		return fmt.Errorf("URL missing scheme (expected: http:// or https://)")
	}

	// Validate OpenSearch-specific schemes
	validSchemes := []string{"http", "https"}
	schemeValid := false
	for _, validScheme := range validSchemes {
		if u.Scheme == validScheme {
			schemeValid = true
			break
		}
	}

	if !schemeValid {
		return fmt.Errorf("invalid URL scheme '%s' (expected: http:// or https://)", u.Scheme)
	}

	if u.Host == "" {
		return fmt.Errorf("URL missing host")
	}

	return nil
}
