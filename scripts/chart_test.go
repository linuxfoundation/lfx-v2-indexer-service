// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package scripts

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
)

// renderIndexerChart exercises real Helm rather than reproducing template math.
// CI installs a pinned binary; local contributors can provide HELM_BINARY.
func renderIndexerChart(t *testing.T, audited bool, overrides ...string) (string, error) {
	t.Helper()
	var args []string
	if audited {
		for _, value := range []string{
			"audit.enabled=true", "audit.requiredTypes[0]=fixture_resource", "audit.policyConfigMap=fixture-policy",
			"opensearch.auth.enabled=true", "opensearch.auth.existingSecret=fixture-runtime", "opensearch.auth.provisioningSecret=fixture-provisioner",
			"opensearch.history.indexingJob.enabled=true", "opensearch.auditDelivery.indexingJob.enabled=true", "opensearch.auditProjectionMappingJob.enabled=true",
		} {
			args = append(args, "--set", value)
		}
	}
	for _, value := range overrides {
		args = append(args, "--set-string", value)
	}
	return renderIndexerChartArgs(t, args...)
}

// renderIndexerChartArgs passes Helm flags through unchanged, for values that
// --set-string would turn into strings, such as booleans and null.
func renderIndexerChartArgs(t *testing.T, flags ...string) (string, error) {
	t.Helper()
	binary := os.Getenv("HELM_BINARY")
	if binary == "" {
		var err error
		binary, err = exec.LookPath("helm")
		if err != nil {
			t.Skip("requires helm or HELM_BINARY")
		}
	}
	args := append([]string{"template", "fixture", "../charts/lfx-v2-indexer-service"}, flags...)
	output, err := exec.Command(binary, args...).CombinedOutput()
	return string(output), err
}

// TestAuditChartTiming rejects settings the application would reject, preserving
// automatic ACK derivation and exact millisecond/grace boundaries.
func TestAuditChartTiming(t *testing.T) {
	for _, tt := range []struct {
		name      string
		values    []string
		wantError string
	}{
		{"defaults need audit timings", nil, "audit.enabled requires nats.ackWait"},
		{"drain also required", []string{"nats.ackWait=235s"}, "audit.enabled requires nats.drainTimeout"},
		{"exact audited bounds", []string{"nats.ackWait=235s", "nats.drainTimeout=230s", "app.terminationGracePeriodSeconds=235"}, ""},
		{"old five-request bound", []string{"nats.ackWait=160s", "nats.drainTimeout=155s", "app.terminationGracePeriodSeconds=160"}, "nats.ackWait >= 235000ms"},
		{"six requests without attribution", []string{"nats.ackWait=190s", "nats.drainTimeout=185s", "app.terminationGracePeriodSeconds=190"}, "nats.ackWait >= 235000ms"},
		{"compound durations", []string{"nats.ackWait=3m55s", "nats.drainTimeout=3m50s", "app.terminationGracePeriodSeconds=235"}, ""},
		{"automatic ack", []string{"nats.ackWait=0s", "nats.drainTimeout=230s", "app.terminationGracePeriodSeconds=235"}, ""},
		{"empty automatic ack", []string{"nats.ackWait=", "nats.drainTimeout=230s", "app.terminationGracePeriodSeconds=235"}, ""},
		{"legacy bound dominates", []string{"opensearch.timeout=1s", "opensearch.batchMaxWait=60s", "nats.ackWait=71s", "nats.drainTimeout=66s", "app.terminationGracePeriodSeconds=71"}, ""},
		{"legacy ack under budget", []string{"opensearch.timeout=1s", "opensearch.batchMaxWait=60s", "nats.ackWait=70s", "nats.drainTimeout=66s", "app.terminationGracePeriodSeconds=71"}, "nats.ackWait >= 71000ms"},
		{"legacy drain under budget", []string{"opensearch.timeout=1s", "opensearch.batchMaxWait=60s", "nats.ackWait=71s", "nats.drainTimeout=65s", "app.terminationGracePeriodSeconds=71"}, "nats.drainTimeout >= 66000ms"},
		{"millisecond bounds", []string{"opensearch.timeout=1500ms", "opensearch.batchMaxWait=500ms", "nats.ackWait=64000ms", "nats.drainTimeout=59000ms", "app.terminationGracePeriodSeconds=64"}, ""},
		{"grace rounds up", []string{"opensearch.timeout=1501ms", "opensearch.batchMaxWait=500ms", "nats.ackWait=64006ms", "nats.drainTimeout=59006ms", "app.terminationGracePeriodSeconds=64"}, "terminationGracePeriodSeconds"},
		{"negative ack", []string{"nats.ackWait=-1s"}, "nats.ackWait must use integer"},
		{"duration overflow", []string{"nats.ackWait=99999999h"}, "exceeds Go's duration range"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChart(t, true, tt.values...)
			if tt.wantError == "" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err)
				require.Contains(t, output, tt.wantError)
			}
		})
	}
	t.Run("legacy defaults", func(t *testing.T) { output, err := renderIndexerChart(t, false); require.NoError(t, err, "%s", output) })
	t.Run("legacy fractional grace", func(t *testing.T) {
		output, err := renderIndexerChart(t, false, "nats.drainTimeout=55s1ms", "app.terminationGracePeriodSeconds=60")
		require.Error(t, err)
		require.Contains(t, output, "terminationGracePeriodSeconds")
	})
}

// TestAuditChartHookSettings checks shared Job settings and decoded private-index
// bodies, without changing the pure JSON fixtures consumed by storage tests.
func TestAuditChartHookSettings(t *testing.T) {
	output, err := renderIndexerChart(t, true, "nats.ackWait=235s", "nats.drainTimeout=230s", "app.terminationGracePeriodSeconds=235",
		"opensearch.indexingJob.enabled=true", "opensearch.indexingJob.restartPolicy=Never", "opensearch.indexingJob.numberOfShards=3", "opensearch.indexingJob.numberOfReplicas=0")
	require.NoError(t, err, "%s", output)
	for _, file := range []string{"job.yaml", "history-index-job.yaml", "audit-deliveries-job.yaml", "audit-projection-mapping-job.yaml"} {
		t.Run(file, func(t *testing.T) {
			var document string
			for _, part := range strings.Split(output, "\n# Source:") {
				if strings.Contains(part, "/templates/"+file+"\n") && strings.Contains(part, "kind: Job") {
					document = part
					break
				}
			}
			require.NotEmpty(t, document)
			require.Contains(t, document, "restartPolicy: Never")
			if file == "audit-projection-mapping-job.yaml" {
				return
			}
			match := regexp.MustCompile(`echo ["']([A-Za-z0-9+/=]+)["'] \| base64 -d`).FindStringSubmatch(document)
			require.Len(t, match, 2)
			decoded, err := base64.StdEncoding.DecodeString(match[1])
			require.NoError(t, err)
			var body struct {
				Settings struct {
					Index struct {
						Shards   int `json:"number_of_shards"`
						Replicas int `json:"number_of_replicas"`
					} `json:"index"`
				} `json:"settings"`
			}
			require.NoError(t, json.Unmarshal(decoded, &body))
			require.Equal(t, 3, body.Settings.Index.Shards)
			require.Zero(t, body.Settings.Index.Replicas)
			if file == "job.yaml" {
				var mapping struct {
					Mappings struct {
						Properties map[string]json.RawMessage `json:"properties"`
					} `json:"mappings"`
				}
				require.NoError(t, json.Unmarshal(decoded, &mapping))
				for _, action := range []string{"created", "updated", "deleted"} {
					require.Contains(t, mapping.Mappings.Properties, action+"_at")
					for _, suffix := range []string{"_by", "_by_principals", "_by_emails"} {
						require.NotContains(t, mapping.Mappings.Properties, action+suffix)
					}
				}
			}
		})
	}
}

// TestAuditChartOpenSearchCredentials keeps OpenSearch credentials optional for
// audit, as for current-resource indexing, while auth-enabled deployments still
// need a provisioning Secret and can read every pair from one Secret by key.
func TestAuditChartOpenSearchCredentials(t *testing.T) {
	audited := []string{
		"--set", "audit.enabled=true", "--set", "audit.requiredTypes[0]=fixture_resource", "--set", "audit.policyConfigMap=fixture-policy",
		"--set", "opensearch.history.indexingJob.enabled=true", "--set", "opensearch.auditDelivery.indexingJob.enabled=true",
		"--set", "opensearch.auditProjectionMappingJob.enabled=true", "--set", "opensearch.indexingJob.enabled=true",
		"--set-string", "nats.ackWait=235s", "--set-string", "nats.drainTimeout=230s", "--set", "app.terminationGracePeriodSeconds=235",
	}

	t.Run("without credentials", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(audited, "--set", "opensearch.auth.enabled=false")...)
		require.NoError(t, err, "%s", output)
		require.Contains(t, output, "name: AUDIT_ENABLED")
		require.NotContains(t, output, "OPENSEARCH_USERNAME")
		require.NotContains(t, output, "OPENSEARCH_PASSWORD")
		require.Equal(t, 4, strings.Count(output, "kind: Job"), "all setup Jobs still render")
	})

	t.Run("auth requires a provisioning Secret", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(audited, "--set", "opensearch.auth.enabled=true", "--set", "opensearch.auth.existingSecret=fixture-runtime")...)
		require.Error(t, err)
		require.Contains(t, output, "provisioningSecret")
	})

	t.Run("one Secret with configurable keys", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(audited, "--set", "opensearch.auth.enabled=true",
			"--set", "opensearch.auth.existingSecret=fixture-shared", "--set", "opensearch.auth.provisioningSecret=fixture-shared",
			"--set", "opensearch.auth.usernameKey=runtime_user", "--set", "opensearch.auth.passwordKey=runtime_pass",
			"--set", "opensearch.auth.provisioningUsernameKey=provisioning_user", "--set", "opensearch.auth.provisioningPasswordKey=provisioning_pass")...)
		require.NoError(t, err, "%s", output)
		keys := regexp.MustCompile(`name: fixture-shared\n\s+key: "?([^"\s]+)"?`)
		for _, part := range strings.Split(output, "\n# Source:") {
			found := keys.FindAllStringSubmatch(part, -1)
			if len(found) == 0 {
				continue
			}
			got := []string{found[0][1], found[1][1]}
			if strings.Contains(part, "kind: Deployment") {
				require.Equal(t, []string{"runtime_user", "runtime_pass"}, got)
			} else {
				require.Contains(t, part, "kind: Job")
				require.Equal(t, []string{"provisioning_user", "provisioning_pass"}, got)
			}
		}
		require.Equal(t, 5, strings.Count(output, "name: fixture-shared\n")/2, "the Deployment and four Jobs read the shared Secret")
	})

	t.Run("numeric-looking keys stay strings", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(audited, "--set", "opensearch.auth.enabled=true",
			"--set", "opensearch.auth.existingSecret=fixture-runtime", "--set", "opensearch.auth.provisioningSecret=fixture-provisioner",
			"--set-string", "opensearch.auth.usernameKey=123", "--set-string", "opensearch.auth.passwordKey=true",
			"--set-string", "opensearch.auth.provisioningUsernameKey=456", "--set-string", "opensearch.auth.provisioningPasswordKey=false")...)
		require.NoError(t, err, "%s", output)
		require.Regexp(t, `key: "123"\n`, output)
		require.Regexp(t, `key: "true"\n`, output)
		require.Equal(t, 4, strings.Count(output, "key: \"456\"\n"), "every setup Job quotes the provisioning key")
		require.Equal(t, 4, strings.Count(output, "key: \"false\"\n"))
		require.NotRegexp(t, `key: (123|true|456|false)\n`, output)
	})
}

// TestCacheChartSettings checks that each cache backend renders only its own
// settings and that Valkey credentials arrive as mounted files.
func TestCacheChartSettings(t *testing.T) {
	valkey := []string{"cache.backend=valkey", "cache.valkey.addr=valkey.example.test:6379"}
	withSecret := append(append([]string{}, valkey...), "cache.valkey.existingSecret=example-valkey")
	for _, tt := range []struct {
		name    string
		audited bool
		values  []string
		want    []string
		absent  []string
	}{
		{"default is off", false, nil,
			[]string{"name: CACHE_BACKEND\n              value: \"none\""},
			[]string{"CACHE_BUCKET", "VALKEY_", "valkey-auth", "INVALIDATION_MODE"}},
		{"natskv", false, []string{"cache.backend=natskv"},
			[]string{"name: CACHE_BUCKET\n              value: \"fga-sync-cache\"", "name: INVALIDATION_MODE\n              value: \"global\""},
			[]string{"CACHE_TTL", "VALKEY_", "valkey-auth"}},
		{"natskv scoped", false, []string{"cache.backend=natskv", "cache.invalidationMode=scoped"},
			[]string{"name: INVALIDATION_MODE\n              value: \"scoped\""},
			nil},
		{"valkey without auth", false, valkey,
			[]string{"name: VALKEY_ADDR\n              value: \"valkey.example.test:6379\"", "name: VALKEY_TLS\n              value: \"true\"", "name: CACHE_TTL\n              value: \"3h\""},
			[]string{"CACHE_BUCKET", "VALKEY_USERNAME_FILE", "VALKEY_PASSWORD_FILE", "valkey-auth", "INVALIDATION_MODE"}},
		{"valkey with auth", false, withSecret,
			[]string{"value: \"/etc/valkey-auth/username\"", "value: \"/etc/valkey-auth/password\"", "mountPath: /etc/valkey-auth", "secretName: example-valkey\n            optional: true"},
			nil},
		{"valkey password only", false, append(append([]string{}, withSecret...), "cache.valkey.usernameKey="),
			[]string{"value: \"/etc/valkey-auth/password\""},
			[]string{"VALKEY_USERNAME_FILE"}},
		{"valkey auth alongside audit", true, append(append([]string{}, withSecret...), "nats.ackWait=235s", "nats.drainTimeout=230s", "app.terminationGracePeriodSeconds=235"),
			[]string{"mountPath: /etc/indexer\n", "mountPath: /etc/valkey-auth", "name: audit-policy", "secretName: example-valkey"},
			nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChart(t, tt.audited, tt.values...)
			require.NoError(t, err, "%s", output)
			for _, want := range tt.want {
				require.Contains(t, output, want)
			}
			for _, absent := range tt.absent {
				require.NotContains(t, output, absent)
			}
		})
	}
}

func TestFGAChartSettings(t *testing.T) {
	lockEnv := "name: OPENFGA_LOCK_BUCKET\n              value: \"indexer-fga-locks\""
	for _, tt := range []struct {
		name    string
		flags   []string
		wantErr string
		want    []string
		absent  []string
	}{
		{"defaults create the lock bucket", nil, "",
			[]string{"kind: KeyValue", "bucket: indexer-fga-locks", "ttl: 60s", lockEnv,
				"name: OPENFGA_API_URL\n              value: \"http://lfx-platform-openfga.lfx.svc.cluster.local:8080\"",
				"rollingUpdate:\n      maxSurge: 25%\n      maxUnavailable: 25%"},
			[]string{"OPENFGA_STORE_ID", "OPENFGA_AUTH_MODEL_ID", "maxSurge: 0"}},
		{"no api url creates no bucket", []string{"--set-string", "openfga.apiUrl="}, "",
			[]string{"name: OPENFGA_API_URL\n              value: \"\""},
			[]string{"kind: KeyValue"}},
		{"existing bucket", []string{"--set", "openfga.lockBucket.creation=false"}, "",
			[]string{lockEnv},
			[]string{"kind: KeyValue"}},
		{"pinned store and model without the operator label", []string{"--set", "deployment.labels=null", "--set-string", "openfga.storeId=store-1", "--set-string", "openfga.authModelId=model-1"}, "",
			[]string{"name: OPENFGA_STORE_ID\n              value: \"store-1\"", "name: OPENFGA_AUTH_MODEL_ID\n              value: \"model-1\""},
			[]string{"openfga-store:"}},
		{"operator label leaves the store and model to fga-operator", []string{"--set-string", "openfga.storeId=store-1", "--set-string", "openfga.authModelId=model-1"}, "",
			[]string{"  labels:\n    app.kubernetes.io/name: lfx-v2-indexer-service\n    openfga-store: lfx-core\nspec:"},
			[]string{"OPENFGA_STORE_ID", "OPENFGA_AUTH_MODEL_ID"}},
		{"empty ttl", []string{"--set-string", "openfga.lockBucket.ttl="}, "openfga.lockBucket.ttl is required", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChartArgs(t, tt.flags...)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, output, tt.wantErr)
				return
			}
			require.NoError(t, err, "%s", output)
			for _, want := range tt.want {
				require.Contains(t, output, want)
			}
			for _, absent := range tt.absent {
				require.NotContains(t, output, absent)
			}
		})
	}
}

// LEGACY_ACCESS_MUTATION_ENABLED is rendered off by default, so the indexer
// leaves fga-sync's stream to fga-sync until an environment turns it on.
func TestLegacyAccessMutationChartSetting(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"default is off", nil, "false"},
		{"on", []string{"--set", "legacyAccessMutation.enabled=true"}, "true"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChartArgs(t, tt.flags...)
			require.NoError(t, err, "%s", output)
			require.Contains(t, output, "name: LEGACY_ACCESS_MUTATION_ENABLED\n              value: \""+tt.want+"\"")
		})
	}
}

// TestJWTChartActorAudiences renders actor-evidence audiences only when set,
// leaves the publisher audiences unchanged, and checks the application parses
// the rendered value back to the same list.
func TestJWTChartActorAudiences(t *testing.T) {
	publisher := "name: JWT_AUDIENCES\n              value: projects-api\n"
	output, err := renderIndexerChartArgs(t)
	require.NoError(t, err, "%s", output)
	require.Contains(t, output, publisher)
	require.NotContains(t, output, "JWT_ACTOR_AUDIENCES")

	output, err = renderIndexerChartArgs(t, "--set", "jwt.actorAudiences={lfx-v2-committee-service,fixture-api}")
	require.NoError(t, err, "%s", output)
	require.Contains(t, output, publisher, "actor audiences must not change the publisher audiences")
	const rendered = "lfx-v2-committee-service,fixture-api"
	require.Contains(t, output, "name: JWT_ACTOR_AUDIENCES\n              value: \""+rendered+"\"\n")

	t.Setenv("JWT_AUDIENCES", "projects-api")
	t.Setenv("JWT_ACTOR_AUDIENCES", rendered)
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	require.Equal(t, []string{"lfx-v2-committee-service", "fixture-api"}, cfg.JWT.ActorAudiences)
	require.Equal(t, []string{"projects-api"}, cfg.JWT.Audiences)
}

// TestNetworkPolicyChartPorts rejects ports that are not 1-65535, because a
// blank or null-like port renders as unspecified and allows all TCP egress.
func TestNetworkPolicyChartPorts(t *testing.T) {
	defaults := []string{"53/UDP 53/TCP", "4222/TCP", "443/TCP 9200/TCP", "4457/TCP", "8080/TCP", "4317/TCP 4318/TCP", "6379/TCP"}
	for _, tt := range []struct {
		name      string
		flags     []string
		wantError string
		want      []string
	}{
		{"defaults", nil, "", defaults},
		{"valid overrides", []string{"--set", "networkPolicy.opensearchPorts={9201}", "--set", "networkPolicy.natsPort=4223", "--set-string", "networkPolicy.valkeyPort=65535", "--set", "networkPolicy.openfgaPort=8081"}, "",
			[]string{"53/UDP 53/TCP", "4223/TCP", "9201/TCP", "4457/TCP", "8081/TCP", "4317/TCP 4318/TCP", "65535/TCP"}},
		{"empty list", []string{"--set-json", "networkPolicy.opensearchPorts=[]"}, "networkPolicy.opensearchPorts must not be empty", nil},
		{"blank list entry", []string{"--set-json", `networkPolicy.opensearchPorts=[443,""]`}, "networkPolicy.opensearchPorts[1] must be a port", nil},
		{"whitespace list entry", []string{"--set-json", `networkPolicy.opensearchPorts=[" "]`}, "networkPolicy.opensearchPorts[0] must be a port", nil},
		{"null list entry", []string{"--set-json", "networkPolicy.opensearchPorts=[null]"}, "networkPolicy.opensearchPorts[0] must be a port", nil},
		{"tilde list entry", []string{"--set-json", `networkPolicy.opensearchPorts=["~"]`}, "networkPolicy.opensearchPorts[0] must be a port", nil},
		{"blank nats port", []string{"--set-string", "networkPolicy.natsPort="}, "networkPolicy.natsPort must be a port", nil},
		{"null string nats port", []string{"--set-string", "networkPolicy.natsPort=null"}, "networkPolicy.natsPort must be a port", nil},
		{"blank heimdall port", []string{"--set-string", "networkPolicy.heimdallJWKSPort="}, "networkPolicy.heimdallJWKSPort must be a port", nil},
		{"blank openfga port", []string{"--set-string", "networkPolicy.openfgaPort="}, "networkPolicy.openfgaPort must be a port", nil},
		{"blank otel grpc port", []string{"--set-string", "networkPolicy.otelGRPCPort="}, "networkPolicy.otelGRPCPort must be a port", nil},
		{"blank otel http port", []string{"--set-string", "networkPolicy.otelHTTPPort="}, "networkPolicy.otelHTTPPort must be a port", nil},
		{"null valkey port", []string{"--set", "networkPolicy.valkeyPort=null"}, "networkPolicy.valkeyPort must be a port", nil},
		{"uppercase null valkey port", []string{"--set-string", "networkPolicy.valkeyPort=NULL"}, "networkPolicy.valkeyPort must be a port", nil},
		{"zero port", []string{"--set", "networkPolicy.natsPort=0"}, "networkPolicy.natsPort must be a port", nil},
		{"port above range", []string{"--set", "networkPolicy.natsPort=70000"}, "networkPolicy.natsPort must be a port", nil},
		{"leading zero port", []string{"--set-string", "networkPolicy.natsPort=04222"}, "networkPolicy.natsPort must be a port", nil},
		{"named port", []string{"--set-string", "networkPolicy.natsPort=nats"}, "networkPolicy.natsPort must be a port", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChartArgs(t, append([]string{"--show-only", "templates/networkpolicy.yaml"}, tt.flags...)...)
			if tt.wantError != "" {
				require.Error(t, err)
				require.Contains(t, output, tt.wantError)
				return
			}
			require.NoError(t, err, "%s", output)
			require.Equal(t, tt.want, networkPolicyEgress(t, output))
		})
	}
	t.Run("disabled ignores blank ports", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, "--set", "networkPolicy.enabled=false", "--set", "networkPolicy.natsPort=null",
			"--set-json", `networkPolicy.opensearchPorts=[""]`)
		require.NoError(t, err, "%s", output)
		require.NotContains(t, output, "kind: NetworkPolicy")
	})
}

// networkPolicyEgress decodes the rendered policy and returns each egress rule
// as "port/protocol" entries, failing on any rule or port that is unrestricted.
func networkPolicyEgress(t *testing.T, output string) []string {
	t.Helper()
	var policy struct {
		Kind string `yaml:"kind"`
		Spec struct {
			PodSelector struct {
				MatchLabels map[string]string `yaml:"matchLabels"`
			} `yaml:"podSelector"`
			PolicyTypes []string `yaml:"policyTypes"`
			Egress      []struct {
				To    []any `yaml:"to"`
				Ports []struct {
					Port     *int   `yaml:"port"`
					Protocol string `yaml:"protocol"`
				} `yaml:"ports"`
			} `yaml:"egress"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(output), &policy))
	require.Equal(t, "NetworkPolicy", policy.Kind)
	require.Equal(t, map[string]string{"app": "lfx-v2-indexer-service"}, policy.Spec.PodSelector.MatchLabels)
	require.Equal(t, []string{"Egress"}, policy.Spec.PolicyTypes)
	rules := make([]string, 0, len(policy.Spec.Egress))
	for _, rule := range policy.Spec.Egress {
		require.Empty(t, rule.To)
		require.NotEmpty(t, rule.Ports)
		entries := make([]string, 0, len(rule.Ports))
		for _, port := range rule.Ports {
			require.NotNil(t, port.Port, "%s", output)
			entries = append(entries, strconv.Itoa(*port.Port)+"/"+port.Protocol)
		}
		rules = append(rules, strings.Join(entries, " "))
	}
	return rules
}

func TestAuditChartTiming_RuntimeParity(t *testing.T) {
	for _, tt := range []struct{ timeout, batch string }{
		{"30s", "200ms"}, {"1501ms", "500ms"}, {"1s", "60s"},
	} {
		t.Run(tt.timeout+"/"+tt.batch, func(t *testing.T) {
			t.Setenv("AUDIT_ENABLED", "true")
			t.Setenv("NATS_ACK_WAIT", "0s")
			t.Setenv("OPENSEARCH_TIMEOUT", tt.timeout)
			t.Setenv("OPENSEARCH_BATCH_MAX_WAIT", tt.batch)
			cfg, err := config.LoadConfig()
			require.NoError(t, err)
			// ACK safety is 10s; drain safety is 5s. Kubernetes adds 5s
			// after draining, rounding its grace period up to whole seconds.
			drain := cfg.NATS.AckWait - 5*time.Second
			grace := (cfg.NATS.AckWait + time.Second - 1) / time.Second
			values := []string{"opensearch.timeout=" + tt.timeout, "opensearch.batchMaxWait=" + tt.batch,
				"nats.ackWait=" + cfg.NATS.AckWait.String(), "nats.drainTimeout=" + drain.String(),
				"app.terminationGracePeriodSeconds=" + strconv.FormatInt(int64(grace), 10)}
			// Use integer milliseconds: Go's Duration.String can print fractional
			// seconds, whereas chart timing inputs use integer components.
			values[2] = "nats.ackWait=" + strconv.FormatInt(cfg.NATS.AckWait.Milliseconds(), 10) + "ms"
			values[3] = "nats.drainTimeout=" + strconv.FormatInt(drain.Milliseconds(), 10) + "ms"
			output, err := renderIndexerChart(t, true, values...)
			require.NoError(t, err, "%s", output)
			output, err = renderIndexerChart(t, true, append(values, "nats.ackWait="+strconv.FormatInt(cfg.NATS.AckWait.Milliseconds()-1, 10)+"ms")...)
			require.Error(t, err)
			require.Contains(t, output, "nats.ackWait >=")
			output, err = renderIndexerChart(t, true, append(values, "nats.drainTimeout="+strconv.FormatInt(drain.Milliseconds()-1, 10)+"ms")...)
			require.Error(t, err)
			require.Contains(t, output, "nats.drainTimeout >=")
		})
	}
}

// TestAuditRunbookTimingExample validates the actual documented example even
// when Helm is unavailable, rather than maintaining another detached fixture.
func TestAuditRunbookTimingExample(t *testing.T) {
	document, err := os.ReadFile("../docs/audit-rollout.md")
	require.NoError(t, err)
	match := regexp.MustCompile(`For example, a ([0-9]+)s OpenSearch timeout and ([0-9]+)s batch wait require at least ([0-9]+)s\s+ACK wait and ([0-9]+)s drain`).FindStringSubmatch(string(document))
	require.Len(t, match, 5)
	t.Setenv("AUDIT_ENABLED", "true")
	t.Setenv("NATS_ACK_WAIT", "0s")
	t.Setenv("OPENSEARCH_TIMEOUT", match[1]+"s")
	t.Setenv("OPENSEARCH_BATCH_MAX_WAIT", match[2]+"s")
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	ack, err := time.ParseDuration(match[3] + "s")
	require.NoError(t, err)
	drain, err := time.ParseDuration(match[4] + "s")
	require.NoError(t, err)
	require.Equal(t, cfg.NATS.AckWait, ack)
	require.Equal(t, cfg.NATS.AckWait-5*time.Second, drain)
}

func TestAuditRunbookAttributionMapping(t *testing.T) {
	document, err := os.ReadFile("../docs/audit-rollout.md")
	require.NoError(t, err)
	match := regexp.MustCompile("(?s)```http\\s+PUT /resource-history-v1/_mapping\\s+Content-Type: application/json\\s+(.*?)\\s+```").FindStringSubmatch(string(document))
	require.Len(t, match, 2)
	var update map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(match[1]), &update))
	require.Len(t, update, 1, "mapping update must not change dynamic, _source or other settings")
	require.Len(t, update["properties"], 4)
	fixture, err := os.ReadFile("../charts/lfx-v2-indexer-service/files/opensearch-resource-history-v1.json")
	require.NoError(t, err)
	var provisioned struct {
		Mappings struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"mappings"`
	}
	require.NoError(t, json.Unmarshal(fixture, &provisioned))
	for _, field := range []string{"actor_ref", "effective_actor_ref", "actor_verified", "effective_actor_verified"} {
		require.JSONEq(t, string(provisioned.Mappings.Properties[field]), string(update["properties"][field]), field)
	}
}

func TestChart_IndexingSubjectOnly(t *testing.T) {
	for _, subject := range []string{"lfx.index.>", "lfx.index.v1_meeting"} {
		t.Run(subject, func(t *testing.T) {
			output, err := renderIndexerChart(t, false, "nats.indexingSubject="+subject)
			require.NoError(t, err, "%s", output)
			require.NotContains(t, output, "NATS_V1_INDEXING_SUBJECT")
			require.NotContains(t, output, "v1_data")
			require.NotContains(t, output, "lfx.v1.index.")
			decoder := yaml.NewDecoder(strings.NewReader(output))
			found := false
			for {
				var document struct {
					Kind string `yaml:"kind"`
					Spec struct {
						Name     string   `yaml:"name"`
						Subjects []string `yaml:"subjects"`
					} `yaml:"spec"`
				}
				err := decoder.Decode(&document)
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				if document.Kind == "Stream" && document.Spec.Name == "index-events" {
					found = true
					require.Equal(t, []string{subject}, document.Spec.Subjects)
				}
			}
			require.True(t, found, "the chart must provision the supported stream subject")
		})
	}
}

// TestServiceAccountChart renders the Deployment's service account. Only the
// Deployment uses it: the hook Jobs run before regular resources exist.
func TestServiceAccountChart(t *testing.T) {
	const role = "arn:aws:iam::123456789012:role/lfx-v2-indexer-service"
	for _, tt := range []struct {
		name      string
		flags     []string
		wantSA    bool
		wantName  string
		wantAnnot bool
	}{
		{"default creates it", nil, true, "lfx-v2-indexer-service", false},
		{"irsa annotation", []string{"--set-string", `serviceAccount.annotations.eks\.amazonaws\.com/role-arn=` + role}, true, "lfx-v2-indexer-service", true},
		{"custom name", []string{"--set", "serviceAccount.name=fixture-sa"}, true, "fixture-sa", false},
		{"create disabled", []string{"--set", "serviceAccount.create=false"}, false, "default", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := renderIndexerChartArgs(t, tt.flags...)
			require.NoError(t, err, "%s", output)
			require.Equal(t, tt.wantSA, strings.Contains(output, "kind: ServiceAccount\n"))
			require.Equal(t, 1, strings.Count(output, "serviceAccountName:"), "only the Deployment sets a service account")
			require.Contains(t, output, "serviceAccountName: "+tt.wantName+"\n")
			require.Equal(t, tt.wantAnnot, strings.Contains(output, "eks.amazonaws.com/role-arn: "+role))
		})
	}
}

// TestOpenSearchAWSSigV4Chart signs the Deployment and every setup Job: the
// Jobs run as the IRSA service account and exchange its token through STS
// before signing curl, and SigV4 cannot be combined with basic auth.
func TestOpenSearchAWSSigV4Chart(t *testing.T) {
	jobs := []string{
		"--set", "opensearch.indexingJob.enabled=true",
		"--set", "opensearch.history.indexingJob.enabled=true",
		"--set", "opensearch.auditDelivery.indexingJob.enabled=true",
		"--set", "opensearch.auditProjectionMappingJob.enabled=true",
	}

	t.Run("off by default", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, jobs...)
		require.NoError(t, err, "%s", output)
		require.NotContains(t, output, "OPENSEARCH_AWS_SIGV4")
		require.NotContains(t, output, "--aws-sigv4")
		require.Equal(t, 1, strings.Count(output, "serviceAccountName:"), "only the Deployment sets a service account")
		require.Equal(t, 4, strings.Count(output, `oscurl() { curl "$@"; }`))
		require.Equal(t, 4, strings.Count(output, "activeDeadlineSeconds: 260\n"))
	})

	t.Run("enabled", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(jobs, "--set", "opensearch.awsSigV4.enabled=true", "--set", "opensearch.awsSigV4.region=us-west-2")...)
		require.NoError(t, err, "%s", output)
		require.Contains(t, output, "- name: OPENSEARCH_AWS_SIGV4\n              value: \"true\"")
		require.Contains(t, output, "- name: OPENSEARCH_AWS_REGION\n              value: \"us-west-2\"")
		require.Equal(t, 5, strings.Count(output, "serviceAccountName: lfx-v2-indexer-service\n"), "the Deployment and all four Jobs")
		require.Equal(t, 4, strings.Count(output, "Action=AssumeRoleWithWebIdentity"))
		require.Equal(t, 4, strings.Count(output, `--aws-sigv4 "aws:amz:${OS_REGION}:es"`))
		require.NotContains(t, output, "OPENSEARCH_USERNAME")
		require.Equal(t, 4, strings.Count(output, "activeDeadlineSeconds: 275\n"), "the deadline covers the STS exchange")
	})

	t.Run("excludes basic auth", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t,
			"--set", "opensearch.awsSigV4.enabled=true",
			"--set", "opensearch.auth.enabled=true",
			"--set", "opensearch.auth.existingSecret=fixture-runtime")
		require.Error(t, err)
		require.Contains(t, output, "mutually exclusive")
	})
}

// nameFoldingJobDocument returns the rendered manifest from one template file.
func nameFoldingJobDocument(t *testing.T, output, file string) string {
	t.Helper()
	for _, part := range strings.Split(output, "\n# Source:") {
		if strings.Contains(part, "/templates/"+file+"\n") && strings.Contains(part, "kind: Job") {
			return part
		}
	}
	return ""
}

// decodeEmbeddedJSON decodes every base64 body a setup Job echoes into a file.
func decodeEmbeddedJSON(t *testing.T, document string) []any {
	t.Helper()
	var bodies []any
	for _, match := range regexp.MustCompile(`echo ["']([A-Za-z0-9+/=]+)["'] \| base64 -d`).FindAllStringSubmatch(document, -1) {
		decoded, err := base64.StdEncoding.DecodeString(match[1])
		require.NoError(t, err)
		var body any
		require.NoError(t, json.Unmarshal(decoded, &body))
		bodies = append(bodies, body)
	}
	return bodies
}

func readChartJSON(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../charts/lfx-v2-indexer-service/files/" + name)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}

// nameFoldingAttemptSeconds adds up one attempt's readiness checks and request
// limits, leaving out the reopen trap, which runs in the termination grace period.
func nameFoldingAttemptSeconds(t *testing.T, document string) int {
	t.Helper()
	attempts := regexp.MustCompile(`seq 1 (\d+)`).FindStringSubmatch(document)
	require.Len(t, attempts, 2)
	total, err := strconv.Atoi(attempts[1])
	require.NoError(t, err)
	total *= 10 // --max-time 5 plus sleep 5
	for _, line := range strings.Split(document, "\n") {
		match := regexp.MustCompile(`--max-time (\d+)`).FindStringSubmatch(line)
		if match == nil || strings.Contains(line, "--head") || strings.Contains(line, "reopen()") {
			continue
		}
		seconds, err := strconv.Atoi(match[1])
		require.NoError(t, err)
		total += seconds
	}
	return total
}

// TestNameFoldingChart keeps the accent-folding migration Job opt-in, ordered
// after index creation and the audit mapping, on the setup Jobs' credentials,
// and in agreement with the create-index body new installs receive.
func TestNameFoldingChart(t *testing.T) {
	settings := readChartJSON(t, "opensearch-name-folding-settings.json")
	mapping := readChartJSON(t, "opensearch-name-folding-mapping.json")
	enabled := []string{"--set", "opensearch.indexingJob.enabled=true", "--set", "opensearch.nameFoldingMigrationJob.enabled=true"}

	t.Run("off by default", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, "--set", "opensearch.indexingJob.enabled=true")
		require.NoError(t, err, "%s", output)
		require.Empty(t, nameFoldingJobDocument(t, output, "name-folding-migration-job.yaml"))
		require.NotContains(t, output, "-name-folding")
	})

	t.Run("enabled", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(enabled, "--set", "opensearch.nameFoldingMigrationJob.backfillRequestsPerSecond=250")...)
		require.NoError(t, err, "%s", output)
		document := nameFoldingJobDocument(t, output, "name-folding-migration-job.yaml")
		require.NotEmpty(t, document)
		require.Contains(t, document, "name: fixture-name-folding\n")
		require.Contains(t, document, `"helm.sh/hook": pre-install,pre-upgrade`)
		require.Contains(t, document, `"helm.sh/hook-weight": "3"`)
		require.Contains(t, document, "\"helm.sh/hook-delete-policy\": before-hook-creation\n", "the finished Job keeps the task ID in its log")
		require.Contains(t, document, "ttlSecondsAfterFinished: 86400\n")
		require.Contains(t, document, "automountServiceAccountToken: false")
		require.Contains(t, document, "activeDeadlineSeconds: 260\n")
		require.Contains(t, document, `oscurl() { curl "$@"; }`)
		require.Contains(t, document, "terminationGracePeriodSeconds: 60\n")
		require.LessOrEqual(t, nameFoldingAttemptSeconds(t, document), 260, "one attempt fits activeDeadlineSeconds")
		require.Contains(t, document, "requests_per_second=250&")
		require.Contains(t, document, `"must_not":[{"exists":{"field":"name_and_aliases.folded"}}]`)
		require.Equal(t, []any{settings, mapping}, decodeEmbeddedJSON(t, document), "the Job applies the chart's settings and mapping files")
	})

	t.Run("create-index body matches the migration files", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, enabled...)
		require.NoError(t, err, "%s", output)
		bodies := decodeEmbeddedJSON(t, nameFoldingJobDocument(t, output, "job.yaml"))
		require.Len(t, bodies, 1)
		var create struct {
			Settings struct {
				Index struct {
					Analysis any `json:"analysis"`
				} `json:"index"`
			} `json:"settings"`
			Mappings struct {
				Properties map[string]any `json:"properties"`
			} `json:"mappings"`
		}
		raw, err := json.Marshal(bodies[0])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &create))
		require.Equal(t, settings["analysis"], create.Settings.Index.Analysis)
		require.Equal(t, mapping["properties"].(map[string]any)["name_and_aliases"], create.Mappings.Properties["name_and_aliases"])
	})

	t.Run("auth requires a provisioning Secret", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(enabled, "--set", "opensearch.auth.enabled=true", "--set", "opensearch.auth.existingSecret=fixture-runtime")...)
		require.Error(t, err)
		require.Contains(t, output, "provisioningSecret")

		output, err = renderIndexerChartArgs(t, append(enabled, "--set", "opensearch.auth.enabled=true",
			"--set", "opensearch.auth.existingSecret=fixture-runtime", "--set", "opensearch.auth.provisioningSecret=fixture-provisioner")...)
		require.NoError(t, err, "%s", output)
		document := nameFoldingJobDocument(t, output, "name-folding-migration-job.yaml")
		require.Equal(t, 2, strings.Count(document, "name: fixture-provisioner\n"))
		require.NotContains(t, document, "fixture-runtime")
	})

	t.Run("AWS SigV4", func(t *testing.T) {
		output, err := renderIndexerChartArgs(t, append(enabled, "--set", "opensearch.awsSigV4.enabled=true", "--set", "opensearch.awsSigV4.region=us-west-2")...)
		require.NoError(t, err, "%s", output)
		document := nameFoldingJobDocument(t, output, "name-folding-migration-job.yaml")
		require.Contains(t, document, "serviceAccountName: lfx-v2-indexer-service\n")
		require.Contains(t, document, `--aws-sigv4 "aws:amz:${OS_REGION}:es"`)
		require.Contains(t, document, "activeDeadlineSeconds: 275\n")
	})
}

// fakeNameFoldingIndex answers the migration script's requests for one index
// and records them, apart from the readiness checks.
type fakeNameFoldingIndex struct {
	mu           sync.Mutex
	closed       bool
	analyzer     bool
	failSettings bool
	backfillTag  string // X-Opaque-Id of the last backfill request
	runningTag   string // X-Opaque-Id of a running by-query task, if any
	onSettings   func()
	requests     []string
}

func (f *fakeNameFoldingIndex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		return
	}
	if r.URL.Path == "/fixture/_settings" && f.onSettings != nil {
		f.onSettings()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	body := "{}"
	switch r.URL.Path {
	case "/fixture":
		if f.analyzer {
			body = `{"fixture":{"settings":{"index":{"analysis":{"analyzer":{"name_folding":{}}}}}}}`
		}
	case "/fixture/_close":
		f.closed = true
	case "/fixture/_settings":
		if f.failSettings || !f.closed {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.analyzer = true
	case "/fixture/_open":
		f.closed = false
	case "/_tasks":
		if f.runningTag != "" {
			body = fmt.Sprintf(`{"nodes":{"n":{"tasks":{"n:1":{"headers":{"X-Opaque-Id":%q}}}}}}`, f.runningTag)
		}
	case "/fixture/_update_by_query":
		f.backfillTag = r.Header.Get("X-Opaque-Id")
	}
	_, _ = io.WriteString(w, body)
}

// observed returns the requests recorded since the last call and whether the
// index is closed. It locks because the script exiting does not order the
// server goroutines' writes before the test's reads.
func (f *fakeNameFoldingIndex) observed() ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests, f.closed
}

// TestNameFoldingMigrationScript runs the rendered Job script and checks that
// every way it can end leaves the index open, and that reruns never close it.
func TestNameFoldingMigrationScript(t *testing.T) {
	for _, tool := range []string{"sh", "curl", "base64"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}
	const (
		get, closeIndex, settings, open = "GET /fixture", "POST /fixture/_close", "PUT /fixture/_settings", "POST /fixture/_open"
		health, mapping                 = "GET /_cluster/health/fixture", "PUT /fixture/_mapping"
		tasks, backfill                 = "GET /_tasks", "POST /fixture/_update_by_query"
	)
	command := func(t *testing.T, index *fakeNameFoldingIndex) *exec.Cmd {
		t.Helper()
		server := httptest.NewServer(index)
		t.Cleanup(server.Close)
		output, err := renderIndexerChartArgs(t, "--set", "opensearch.nameFoldingMigrationJob.enabled=true",
			"--set", "opensearch.url="+server.URL, "--set", "opensearch.index=fixture")
		require.NoError(t, err, "%s", output)
		_, manifest, found := strings.Cut(nameFoldingJobDocument(t, output, "name-folding-migration-job.yaml"), "\n")
		require.True(t, found)
		var job struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Command []string `yaml:"command"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(manifest), &job))
		require.Len(t, job.Spec.Template.Spec.Containers, 1)
		args := job.Spec.Template.Spec.Containers[0].Command
		require.Len(t, args, 3)
		return exec.Command(args[0], args[1:]...)
	}

	t.Run("adds the analyzer, then reruns without closing", func(t *testing.T) {
		index := &fakeNameFoldingIndex{}
		output, err := command(t, index).CombinedOutput()
		require.NoError(t, err, "%s", output)
		requests, closed := index.observed()
		require.Equal(t, []string{get, closeIndex, settings, open, health, mapping, tasks, backfill}, requests)
		require.False(t, closed)

		output, err = command(t, index).CombinedOutput()
		require.NoError(t, err, "%s", output)
		requests, closed = index.observed()
		require.Equal(t, []string{get, open, health, mapping, tasks, backfill}, requests)
		require.False(t, closed)
	})

	t.Run("recovers an index left closed with the analyzer", func(t *testing.T) {
		index := &fakeNameFoldingIndex{closed: true, analyzer: true}
		output, err := command(t, index).CombinedOutput()
		require.NoError(t, err, "%s", output)
		requests, closed := index.observed()
		require.Equal(t, []string{get, open, health, mapping, tasks, backfill}, requests)
		require.False(t, closed)
	})

	t.Run("starts a backfill only when its own is not running", func(t *testing.T) {
		index := &fakeNameFoldingIndex{analyzer: true}
		output, err := command(t, index).CombinedOutput()
		require.NoError(t, err, "%s", output)
		index.mu.Lock()
		own := index.backfillTag
		index.mu.Unlock()
		require.Equal(t, "name-folding-backfill-fixture", own)

		for tag, want := range map[string][]string{
			own:              {get, open, health, mapping, tasks},
			own + "-other":   {get, open, health, mapping, tasks, backfill},
			"another-caller": {get, open, health, mapping, tasks, backfill},
		} {
			index := &fakeNameFoldingIndex{analyzer: true, runningTag: tag}
			output, err := command(t, index).CombinedOutput()
			require.NoError(t, err, "%s", output)
			requests, closed := index.observed()
			require.Equal(t, want, requests, tag)
			require.False(t, closed)
		}
	})

	t.Run("reopens after a failed settings update", func(t *testing.T) {
		index := &fakeNameFoldingIndex{failSettings: true}
		output, err := command(t, index).CombinedOutput()
		require.Error(t, err, "%s", output)
		requests, closed := index.observed()
		require.Equal(t, []string{get, closeIndex, settings, open}, requests)
		require.False(t, closed)
	})

	t.Run("reopens when terminated while closed", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		index := &fakeNameFoldingIndex{onSettings: func() { close(started); <-release }}
		cmd := command(t, index)
		require.NoError(t, cmd.Start())
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			close(release)
			_ = cmd.Process.Kill()
			t.Fatal("the script never updated the settings")
		}
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		close(release)
		require.Error(t, cmd.Wait())
		requests, closed := index.observed()
		require.Equal(t, []string{get, closeIndex, settings, open}, requests)
		require.False(t, closed)
	})
}
