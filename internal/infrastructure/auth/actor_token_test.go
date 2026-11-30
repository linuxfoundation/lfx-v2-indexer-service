// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func signedActorToken(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"PS256","kid":"fixture-key","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256})
	require.NoError(t, err)
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestAuthRepository_ValidateActorToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "alg": "PS256", "use": "sig", "kid": "fixture-key",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
		}}})
	}))
	defer server.Close()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	repository, err := NewAuthRepository(testIssuer, []string{testAudience}, server.URL, time.Minute, logger)
	require.NoError(t, err)
	for _, tt := range []struct {
		name     string
		change   func(map[string]any)
		wrongKey bool
		prefix   string
		valid    bool
	}{
		{name: "valid", valid: true},
		{name: "bearer", prefix: "bEaReR ", valid: true},
		{name: "within configured skew", change: func(c map[string]any) { c["exp"] = time.Now().Add(-30 * time.Second).Unix() }, valid: true},
		{name: "expired beyond skew", change: func(c map[string]any) { c["exp"] = time.Now().Add(-2 * time.Hour).Unix() }},
		{name: "not yet valid", change: func(c map[string]any) { c["nbf"] = time.Now().Add(2 * time.Hour).Unix() }},
		{name: "wrong issuer", change: func(c map[string]any) { c["iss"] = "https://other.invalid/" }},
		{name: "wrong audience", change: func(c map[string]any) { c["aud"] = "other-audience" }},
		{name: "wrong signature", wrongKey: true},
		{name: "sub cannot replace principal", change: func(c map[string]any) { delete(c, "principal"); c["sub"] = "testuser01" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claims := map[string]any{
				"iss": testIssuer, "aud": testAudience, "exp": time.Now().Add(5 * time.Minute).Unix(),
				"principal": "testuser01", "sub": "fixture-subject", "email": "user-1@example.com",
				"name": "Private Display Marker", "picture": "https://example.com/private-avatar-marker",
			}
			if tt.change != nil {
				tt.change(claims)
			}
			signer := key
			if tt.wrongKey {
				signer = otherKey
			}
			token := signedActorToken(t, signer, claims)
			got, err := repository.ValidateActorToken(context.Background(), tt.prefix+token)
			if tt.valid {
				require.NoError(t, err)
				require.Equal(t, "testuser01", got.Principal)
				require.Equal(t, "user-1@example.com", got.Email)
			} else {
				require.EqualError(t, err, "invalid actor evidence")
				require.Nil(t, got)
			}
			for _, secret := range []string{token, "testuser01", "user-1@example.com", "Private Display Marker", "private-avatar-marker"} {
				require.NotContains(t, logs.String(), secret)
			}
		})
	}
	for _, token := range []string{"", "Bearer ", "invalid.jwt.token", strings.Repeat("x", 100)} {
		_, err := repository.ValidateActorToken(context.Background(), token)
		require.EqualError(t, err, "invalid actor evidence")
	}
}

// TestAuthRepository_ActorAudiences keeps actor evidence and publisher
// authentication on separate audience sets: a caller's request token issued for
// an audited publisher's API verifies as actor evidence only, and the
// publisher audience stays the only one accepted for publisher authentication.
func TestAuthRepository_ActorAudiences(t *testing.T) {
	const publisherAPIAudience = "fixture-publisher-api"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "alg": "PS256", "use": "sig", "kid": "fixture-key",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
		}}})
	}))
	defer server.Close()
	token := func(t *testing.T, signer *rsa.PrivateKey, audience string, change func(map[string]any)) string {
		claims := map[string]any{
			"iss": testIssuer, "aud": audience, "exp": time.Now().Add(5 * time.Minute).Unix(),
			"principal": "testuser01", "sub": "fixture-subject", "email": "user-1@example.com",
		}
		if change != nil {
			change(claims)
		}
		return "Bearer " + signedActorToken(t, signer, claims)
	}

	t.Run("separate audience sets", func(t *testing.T) {
		repository, err := NewAuthRepository(testIssuer, []string{testAudience}, server.URL, time.Minute, setupTestLogger(),
			WithActorAudiences([]string{publisherAPIAudience, "fixture-other-api"}))
		require.NoError(t, err)
		require.Equal(t, []string{testAudience}, repository.GetAudiences())
		require.Equal(t, []string{publisherAPIAudience, "fixture-other-api"}, repository.GetActorAudiences())

		for _, audience := range []string{publisherAPIAudience, "fixture-other-api"} {
			evidence := token(t, key, audience, nil)
			got, err := repository.ValidateActorToken(context.Background(), evidence)
			require.NoError(t, err, audience)
			require.Equal(t, "testuser01", got.Principal)
			require.Equal(t, "user-1@example.com", got.Email)

			publisher, err := repository.ValidateToken(context.Background(), evidence)
			require.Error(t, err, "an actor-evidence audience must not authenticate a publisher")
			require.Nil(t, publisher)
		}

		publisherToken := token(t, key, testAudience, nil)
		publisher, err := repository.ValidateToken(context.Background(), publisherToken)
		require.NoError(t, err)
		require.Equal(t, "testuser01", publisher.Principal)
		got, err := repository.ValidateActorToken(context.Background(), publisherToken)
		require.EqualError(t, err, "invalid actor evidence", "actor audiences replace, not extend, the publisher audiences")
		require.Nil(t, got)
	})

	t.Run("actor validation keeps issuer, signature, time and principal rules", func(t *testing.T) {
		repository, err := NewAuthRepository(testIssuer, []string{testAudience}, server.URL, time.Minute, setupTestLogger(),
			WithActorAudiences([]string{publisherAPIAudience}))
		require.NoError(t, err)
		for name, evidence := range map[string]string{
			"wrong issuer":      token(t, key, publisherAPIAudience, func(c map[string]any) { c["iss"] = "https://other.invalid/" }),
			"wrong signature":   token(t, otherKey, publisherAPIAudience, nil),
			"expired":           token(t, key, publisherAPIAudience, func(c map[string]any) { c["exp"] = time.Now().Add(-2 * time.Hour).Unix() }),
			"not yet valid":     token(t, key, publisherAPIAudience, func(c map[string]any) { c["nbf"] = time.Now().Add(2 * time.Hour).Unix() }),
			"missing principal": token(t, key, publisherAPIAudience, func(c map[string]any) { delete(c, "principal") }),
			"other audience":    token(t, key, "other-audience", nil),
		} {
			got, err := repository.ValidateActorToken(context.Background(), evidence)
			require.EqualError(t, err, "invalid actor evidence", name)
			require.Nil(t, got, name)
		}
	})

	t.Run("unset keeps the publisher audiences", func(t *testing.T) {
		for _, opts := range [][]AuthRepositoryOption{nil, {WithActorAudiences(nil)}, {WithActorAudiences([]string{})}} {
			repository, err := NewAuthRepository(testIssuer, []string{testAudience}, server.URL, time.Minute, setupTestLogger(), opts...)
			require.NoError(t, err)
			require.Equal(t, []string{testAudience}, repository.GetActorAudiences())
			got, err := repository.ValidateActorToken(context.Background(), token(t, key, testAudience, nil))
			require.NoError(t, err)
			require.Equal(t, "testuser01", got.Principal)
			_, err = repository.ValidateActorToken(context.Background(), token(t, key, publisherAPIAudience, nil))
			require.EqualError(t, err, "invalid actor evidence")
		}
	})

	t.Run("nil actor validator fails closed", func(t *testing.T) {
		repository := &AuthRepository{logger: setupTestLogger()}
		got, err := repository.ValidateActorToken(context.Background(), token(t, key, publisherAPIAudience, nil))
		require.EqualError(t, err, "invalid actor evidence")
		require.Nil(t, got)
	})
}
