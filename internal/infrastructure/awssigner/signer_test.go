// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package awssigner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	opensearchgo "github.com/opensearch-project/opensearch-go/v2"
	"github.com/opensearch-project/opensearch-go/v2/opensearchapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setStaticAWSEnv gives the default AWS credential chain static credentials
// and no region, profile or shared files, so tests never read the
// developer's AWS settings or reach the network.
func setStaticAWSEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "token")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/credentials")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_ROLE_ARN", "")
}

func TestNew(t *testing.T) {
	setStaticAWSEnv(t)

	_, err := New(context.Background(), "us-west-2")
	require.NoError(t, err)

	_, err = New(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "region is required")
}

func TestSignRequest(t *testing.T) {
	t.Run("signs with the default chain credentials and keeps the body", func(t *testing.T) {
		setStaticAWSEnv(t)
		s, err := New(context.Background(), "us-west-2")
		require.NoError(t, err)

		const payload = `{"size":0}`
		req, err := http.NewRequest(http.MethodPost, "https://example.com/resources/_search", strings.NewReader(payload))
		require.NoError(t, err)

		require.NoError(t, s.SignRequest(req))

		auth := req.Header.Get("Authorization")
		assert.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/"), auth)
		assert.Contains(t, auth, "/us-west-2/es/aws4_request")
		assert.Equal(t, "token", req.Header.Get("X-Amz-Security-Token"))
		sum := sha256.Sum256([]byte(payload))
		assert.Equal(t, hex.EncodeToString(sum[:]), req.Header.Get("X-Amz-Content-Sha256"))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, string(body))
	})

	t.Run("stops waiting for credentials when the request context ends", func(t *testing.T) {
		s := &Signer{
			credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
				<-ctx.Done()
				return aws.Credentials{}, ctx.Err()
			}),
			region: "us-west-2",
			signer: v4.NewSigner(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://example.com/", nil)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- s.SignRequest(req) }()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("SignRequest did not return after the request deadline")
		}
	})
}

func TestSignRequestRetry(t *testing.T) {
	// opensearch-go v2 signs a retry before it restores the body from
	// GetBody, so the payload hash must come from GetBody, not the consumed
	// r.Body. The server rejects the first attempt with 503 and records
	// whether each attempt's X-Amz-Content-Sha256 matches the body it sent.
	setStaticAWSEnv(t)
	s, err := New(context.Background(), "us-west-2")
	require.NoError(t, err)

	var mu sync.Mutex
	var matches []bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		mu.Lock()
		attempt := len(matches)
		matches = append(matches, len(body) > 0 && r.Header.Get("X-Amz-Content-Sha256") == hex.EncodeToString(sum[:]))
		mu.Unlock()
		if attempt == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"created"}`))
	}))
	t.Cleanup(server.Close)

	client, err := opensearchgo.NewClient(opensearchgo.Config{Addresses: []string{server.URL}, Signer: s})
	require.NoError(t, err)
	resp, err := opensearchapi.IndexRequest{Index: "resources", DocumentID: "fixture", Body: strings.NewReader(`{"a":1}`)}.Do(context.Background(), client)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []bool{true, true}, matches, "both attempts must be signed for the body they send")
}

func TestHashRequestBody(t *testing.T) {
	const payload = `{"size":0}`
	sum := sha256.Sum256([]byte(payload))
	want := hex.EncodeToString(sum[:])

	t.Run("prefers GetBody over a consumed body", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/", strings.NewReader(payload))
		require.NoError(t, err)
		_, _ = io.ReadAll(req.Body)

		got, err := hashRequestBody(req)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("restores a body without GetBody", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/", nil)
		require.NoError(t, err)
		req.Body = io.NopCloser(strings.NewReader(payload))

		got, err := hashRequestBody(req)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, string(body))
	})
}
