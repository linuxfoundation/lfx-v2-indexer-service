// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package awssigner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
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
