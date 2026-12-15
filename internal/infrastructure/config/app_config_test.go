// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func baseValidConfig() *AppConfig {
	return &AppConfig{
		Server: ServerConfig{
			Port:            8080,
			ReadTimeout:     5 * time.Second,
			WriteTimeout:    5 * time.Second,
			ShutdownTimeout: 10 * time.Second,
		},
		NATS: NATSConfig{
			URL:               "nats://nats:4222",
			MaxReconnects:     -1,
			ReconnectWait:     2 * time.Second,
			ConnectionTimeout: 10 * time.Second,
			IndexingSubject:   "lfx.index.>",
			Queue:             "lfx.indexer.queue",
			DrainTimeout:      55 * time.Second,
			PendingMsgLimit:   1024,
			PendingBytesLimit: 1024 * 1024,
			WorkerCount:       10,
			// Must exceed OpenSearch.Timeout (30s) + OpenSearch.BatchMaxWait
			// (200ms) + ackWaitSafetyMargin (10s) = 40.2s.
			AckWait:             45 * time.Second,
			MaxAckPending:       10,
			IndexerIndexSubject: "lfx.indexer.index.>",
			RequestTimeout:      30*time.Second + 200*time.Millisecond + 10*time.Second + 8*time.Second,
		},
		OpenSearch: OpenSearchConfig{
			URL:          "http://opensearch:9200",
			Index:        "resources",
			Timeout:      30 * time.Second,
			BatchMaxSize: 50,
			BatchMaxWait: 200 * time.Millisecond,
		},
		JWT: JWTConfig{
			Issuer:    "heimdall",
			Audiences: []string{"projects-api"},
			JWKSURL:   "http://heimdall:4457/.well-known/jwks",
			ClockSkew: 6 * time.Hour,
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "json",
		},
		Janitor: JanitorConfig{Enabled: true},
		Health: HealthConfig{
			CheckTimeout:  5 * time.Second,
			CacheDuration: 5 * time.Second,
		},
	}
}

func TestValidateNATS_MaxReconnects(t *testing.T) {
	cases := []struct {
		name      string
		value     int
		wantError bool
	}{
		{"below sentinel is rejected", -2, true},
		{"sentinel -1 (infinite) is allowed", -1, false},
		{"zero is allowed", 0, false},
		{"positive is allowed", 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.NATS.MaxReconnects = tc.value
			err := cfg.validateNATS()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateNATS_AckWait(t *testing.T) {
	cases := []struct {
		name      string
		ackWait   time.Duration
		wantError bool
	}{
		{"ack wait below opensearch timeout is rejected", 20 * time.Second, true},
		{"ack wait equal to opensearch timeout is rejected", 30 * time.Second, true},
		{"ack wait above timeout but within safety margin is rejected", 40 * time.Second, true},
		{"ack wait exactly at the minimum is allowed", 30*time.Second + 200*time.Millisecond + 10*time.Second, false},
		{"ack wait above timeout plus safety margin is allowed", 41 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.NATS.AckWait = tc.ackWait
			err := cfg.validateNATS()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateNATS_AckWait_AccountsForBatchMaxWait(t *testing.T) {
	// baseValidConfig has OpenSearch.Timeout=30s; with BatchMaxWait raised
	// to 5s, an AckWait of 34s clears the old Timeout-only bound but not
	// the combined Timeout+BatchMaxWait bound, and must still be rejected.
	cfg := baseValidConfig()
	cfg.OpenSearch.BatchMaxWait = 5 * time.Second
	cfg.NATS.AckWait = 34 * time.Second

	err := cfg.validateNATS()
	assert.Error(t, err, "ack wait must exceed OpenSearch timeout plus batch max wait, not just the timeout")

	// 44s clears Timeout+BatchMaxWait (35s) but not the +10s safety margin
	// the derived default also applies (45s) — must still be rejected.
	cfg.NATS.AckWait = 44 * time.Second
	assert.Error(t, cfg.validateNATS(), "ack wait must also clear the safety margin used by the derived default")

	cfg.NATS.AckWait = 46 * time.Second
	assert.NoError(t, cfg.validateNATS())
}

func TestValidateNATS_DrainTimeout(t *testing.T) {
	cases := []struct {
		name         string
		drainTimeout time.Duration
		wantError    bool
	}{
		{"drain timeout below opensearch timeout is rejected", 20 * time.Second, true},
		{"drain timeout equal to opensearch timeout is rejected", 30 * time.Second, true},
		{"drain timeout above timeout but within safety margin is rejected", 33 * time.Second, true},
		{"drain timeout exactly at the minimum is allowed", 30*time.Second + 200*time.Millisecond + 5*time.Second, false},
		{"drain timeout above timeout plus safety margin is allowed", 55 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.NATS.DrainTimeout = tc.drainTimeout
			err := cfg.validateNATS()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateNATS_DrainTimeout_AccountsForBatchMaxWait(t *testing.T) {
	// baseValidConfig has OpenSearch.Timeout=30s; with BatchMaxWait raised
	// to 5s, a DrainTimeout of 34s clears the old Timeout-only bound but not
	// the combined Timeout+BatchMaxWait bound, and must still be rejected.
	cfg := baseValidConfig()
	cfg.OpenSearch.BatchMaxWait = 5 * time.Second
	cfg.NATS.DrainTimeout = 34 * time.Second

	err := cfg.validateNATS()
	assert.Error(t, err, "drain timeout must exceed OpenSearch timeout plus batch max wait, not just the timeout")

	// 39s clears Timeout+BatchMaxWait (35s) but not the +5s safety margin —
	// must still be rejected.
	cfg.NATS.DrainTimeout = 39 * time.Second
	assert.Error(t, cfg.validateNATS(), "drain timeout must also clear the safety margin")

	cfg.NATS.DrainTimeout = 41 * time.Second
	assert.NoError(t, cfg.validateNATS())
}

func TestValidateNATS_MaxAckPending(t *testing.T) {
	cases := []struct {
		name          string
		maxAckPending int
		wantError     bool
	}{
		{"zero is rejected", 0, true},
		{"negative is rejected", -1, true},
		{"positive is allowed", 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.NATS.MaxAckPending = tc.maxAckPending
			err := cfg.validateNATS()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestLoadConfig_MaxAckPendingDefaultsToWorkerCount(t *testing.T) {
	t.Setenv("NATS_MAX_ACK_PENDING", "")
	t.Setenv("NATS_WORKER_COUNT", "25")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, 25, cfg.NATS.MaxAckPending,
		"default max ack pending should fall back to worker count")
}

func TestLoadConfig_NegativeMaxAckPendingIsRejected(t *testing.T) {
	t.Setenv("NATS_MAX_ACK_PENDING", "-1")

	_, err := LoadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "NATS_MAX_ACK_PENDING")
}

func TestValidateOpenSearch_Timeout(t *testing.T) {
	cases := []struct {
		name      string
		value     time.Duration
		wantError bool
	}{
		{"zero timeout is rejected", 0, true},
		{"negative timeout is rejected", -1 * time.Second, true},
		{"positive timeout is allowed", 30 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.OpenSearch.Timeout = tc.value
			err := cfg.validateOpenSearch()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateOpenSearch_BatchMaxSize(t *testing.T) {
	cases := []struct {
		name      string
		value     int
		wantError bool
	}{
		{"zero is rejected", 0, true},
		{"negative is rejected", -1, true},
		{"positive is allowed", 50, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.OpenSearch.BatchMaxSize = tc.value
			err := cfg.validateOpenSearch()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateOpenSearch_BatchMaxWait(t *testing.T) {
	cases := []struct {
		name      string
		value     time.Duration
		wantError bool
	}{
		{"zero is rejected", 0, true},
		{"negative is rejected", -1 * time.Millisecond, true},
		{"positive is allowed", 200 * time.Millisecond, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.OpenSearch.BatchMaxWait = tc.value
			err := cfg.validateOpenSearch()
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidate_FullConfig(t *testing.T) {
	cfg := baseValidConfig()
	require.NoError(t, cfg.Validate(), "base valid config should pass full validation")
}

func TestLoadConfig_NATSMaxReconnectsDefault(t *testing.T) {
	t.Setenv("NATS_MAX_RECONNECTS", "")
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, -1, cfg.NATS.MaxReconnects,
		"NATS_MAX_RECONNECTS should default to -1 (infinite) when unset")
}

func TestLoadConfig_AckWaitDefaultIncludesBatchMaxWait(t *testing.T) {
	t.Setenv("NATS_ACK_WAIT", "")
	t.Setenv("OPENSEARCH_TIMEOUT", "30s")
	t.Setenv("OPENSEARCH_BATCH_MAX_WAIT", "5s")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, cfg.NATS.AckWait,
		"default ack wait should be OpenSearch.Timeout + BatchMaxWait + 10s margin")
}

func TestLoadConfig_DefaultAckWaitPassesValidation(t *testing.T) {
	// NewContainer calls Validate immediately after LoadConfig. The derived
	// default is exactly OpenSearch.Timeout + BatchMaxWait + ackWaitSafetyMargin,
	// so validateNATS's minimum bound must accept that exact value — any
	// deployment leaving NATS_ACK_WAIT unset must be able to start.
	t.Setenv("NATS_ACK_WAIT", "")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.NoError(t, cfg.Validate(), "the derived default AckWait must pass validation")
}

func TestLoadConfig_NegativeAckWaitIsRejected(t *testing.T) {
	// An operator-supplied negative NATS_ACK_WAIT must produce a config
	// error rather than being silently replaced by the derived default.
	t.Setenv("NATS_ACK_WAIT", "-1s")

	_, err := LoadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "NATS_ACK_WAIT")
}

func TestLoadConfig_IndexerIndexDefaults(t *testing.T) {
	t.Setenv("NATS_INDEXER_INDEX_SUBJECT", "")
	t.Setenv("INDEXER_REQUEST_TIMEOUT", "")
	t.Setenv("OPENSEARCH_TIMEOUT", "")
	t.Setenv("OPENSEARCH_BATCH_MAX_WAIT", "")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "lfx.indexer.index.>", cfg.NATS.IndexerIndexSubject)
	assert.Equal(t, 48*time.Second+200*time.Millisecond, cfg.NATS.RequestTimeout,
		"default request timeout should be the ack wait derivation plus the 8s FGA call timeout")
	require.NoError(t, cfg.Validate())
}

func TestLoadConfig_AccessCheckEnabled(t *testing.T) {
	// Anything but an explicit true must leave access checks off, so a typo in
	// the deployment values cannot start answering authorization requests.
	tests := map[string]bool{
		"":      false,
		"false": false,
		"yes!":  false,
		"true":  true,
	}
	for value, want := range tests {
		t.Run(value, func(t *testing.T) {
			t.Setenv("ACCESS_CHECK_ENABLED", value)
			cfg, err := LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, want, cfg.AccessCheck.Enabled)
		})
	}
}

func TestLoadConfig_LegacyAccessMutationEnabled(t *testing.T) {
	// Anything but an explicit true must leave the consumer off, so a typo in
	// the deployment values cannot start writing tuples.
	tests := map[string]bool{
		"":      false,
		"false": false,
		"yes!":  false,
		"true":  true,
	}
	for value, want := range tests {
		t.Run(value, func(t *testing.T) {
			t.Setenv("LEGACY_ACCESS_MUTATION_ENABLED", value)
			cfg, err := LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, want, cfg.LegacyAccessMutation.Enabled)
		})
	}
}

func TestLoadConfig_NegativeRequestTimeoutIsRejected(t *testing.T) {
	t.Setenv("INDEXER_REQUEST_TIMEOUT", "-1s")

	_, err := LoadConfig()
	require.ErrorContains(t, err, "INDEXER_REQUEST_TIMEOUT")
}

func TestValidateIndexerIndex(t *testing.T) {
	cases := []struct {
		name            string
		subject         string
		indexingSubject string
		timeout         time.Duration
		wantError       string
	}{
		{"default subject", "lfx.indexer.index.>", "lfx.index.>", 48200 * time.Millisecond, ""},
		{"one object type", "lfx.indexer.index.committee", "lfx.index.>", 48200 * time.Millisecond, ""},
		{"empty subject", "", "lfx.index.>", 48200 * time.Millisecond, "must start with"},
		{"jetstream subject", "lfx.index.>", "lfx.index.>", 48200 * time.Millisecond, "must start with"},
		{"overlaps a wildcard indexing subject", "lfx.indexer.index.>", "lfx.>", 48200 * time.Millisecond, "must not overlap"},
		{"overlaps a token wildcard", "lfx.indexer.index.committee", "lfx.*.index.committee", 48200 * time.Millisecond, "must not overlap"},
		{"timeout below the derived minimum", "lfx.indexer.index.>", "lfx.index.>", 48 * time.Second, "request timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.NATS.IndexerIndexSubject = tc.subject
			cfg.NATS.IndexingSubject = tc.indexingSubject
			cfg.NATS.RequestTimeout = tc.timeout
			err := cfg.validateIndexerIndex()
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestSubjectsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"lfx.indexer.index.>", "lfx.index.>", false},
		{"lfx.indexer.index.>", "lfx.>", true},
		{"lfx.indexer.index.>", ">", true},
		{"lfx.indexer.index.a", "lfx.indexer.*.a", true},
		{"lfx.indexer.index.a", "lfx.indexer.index.b", false},
		{"lfx.indexer.index", "lfx.indexer.index.>", false},
		{"lfx.indexer.index.a", "lfx.indexer.index.a.b", false},
	}
	for _, tc := range cases {
		t.Run(tc.a+" vs "+tc.b, func(t *testing.T) {
			assert.Equal(t, tc.want, subjectsOverlap(tc.a, tc.b))
			assert.Equal(t, tc.want, subjectsOverlap(tc.b, tc.a))
		})
	}
}

func TestLoadConfig_JWTActorAudiences(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
		want  []string
	}{
		{name: "unset", value: "", want: nil},
		{name: "single", value: "lfx-v2-committee-service", want: []string{"lfx-v2-committee-service"}},
		{name: "trims and drops empty entries", value: " api-a , ,api-b,", want: []string{"api-a", "api-b"}},
		{name: "only separators", value: " , ", want: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JWT_AUDIENCES", "projects-api")
			t.Setenv("JWT_ACTOR_AUDIENCES", tt.value)
			cfg, err := LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.JWT.ActorAudiences)
			assert.Equal(t, []string{"projects-api"}, cfg.JWT.Audiences,
				"actor audiences must not change the publisher audiences")
		})
	}
}

func TestLoadConfig_OpenSearchAWSSigV4(t *testing.T) {
	// Unset leaves signing off; any set value must parse as a boolean, so a
	// typo in the deployment values fails startup instead of leaving requests
	// unsigned.
	t.Run("unset", func(t *testing.T) {
		unsetEnv(t, "OPENSEARCH_AWS_SIGV4")
		cfg, err := LoadConfig()
		require.NoError(t, err)
		assert.False(t, cfg.OpenSearch.AWSSigV4)
	})

	for value, want := range map[string]bool{"true": true, "1": true, "false": false, " TRUE ": true} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OPENSEARCH_AWS_SIGV4", value)
			t.Setenv("OPENSEARCH_AWS_REGION", "us-west-2")
			cfg, err := LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, want, cfg.OpenSearch.AWSSigV4)
			assert.Equal(t, "us-west-2", cfg.OpenSearch.AWSRegion)
		})
	}

	for _, value := range []string{"", "ture", "yes"} {
		t.Run("invalid "+value, func(t *testing.T) {
			t.Setenv("OPENSEARCH_AWS_SIGV4", value)
			_, err := LoadConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "OPENSEARCH_AWS_SIGV4")
		})
	}
}

func TestValidateOpenSearch_AWSSigV4ExcludesBasicAuth(t *testing.T) {
	cfg := baseValidConfig()
	cfg.OpenSearch.AWSSigV4 = true
	require.NoError(t, cfg.validateOpenSearch())

	for name, creds := range map[string][2]string{"both": {"user", "pass"}, "username only": {"user", ""}, "password only": {"", "pass"}} {
		t.Run(name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.OpenSearch.AWSSigV4 = true
			cfg.OpenSearch.Username, cfg.OpenSearch.Password = creds[0], creds[1]
			err := cfg.validateOpenSearch()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "mutually exclusive")
		})
	}
}

// unsetEnv removes key for the test and restores its previous value or absence.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	previous, set := os.LookupEnv(key)
	require.NoError(t, os.Unsetenv(key))
	t.Cleanup(func() {
		if set {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}
