// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package awssigner signs OpenSearch requests with AWS SigV4 for Amazon
// OpenSearch Service domains with fine-grained access control.
package awssigner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/opensearch-project/opensearch-go/v2/signer"
)

// service is the SigV4 service name for Amazon OpenSearch Service.
const service = "es"

// Signer signs OpenSearch requests with AWS SigV4. It replaces opensearch-go's
// signer/awsv2, which retrieves credentials with context.Background(): a slow
// IRSA token exchange there would ignore the request's deadline, and the
// transport timeouts only start after signing.
type Signer struct {
	credentials aws.CredentialsProvider
	region      string
	signer      *v4.Signer
}

var _ signer.Signer = (*Signer)(nil)

// New returns a Signer using the default AWS credential chain, which picks up
// the IRSA web identity token in EKS. LoadDefaultConfig wraps the provider in
// a cache, so credentials are reused until they near expiry. region overrides
// the region from the default chain when set.
func New(ctx context.Context, region string) (*Signer, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for OpenSearch signing: %w", err)
	}
	if awsCfg.Region == "" {
		return nil, fmt.Errorf("an AWS region is required for OpenSearch signing")
	}

	return &Signer{
		credentials: awsCfg.Credentials,
		region:      awsCfg.Region,
		signer:      v4.NewSigner(),
	}, nil
}

// SignRequest signs r in place, bounded by r's context.
func (s *Signer) SignRequest(r *http.Request) error {
	ctx := r.Context()

	creds, err := s.credentials.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("failed to retrieve AWS credentials for OpenSearch signing: %w", err)
	}

	payloadHash, err := hashRequestBody(r)
	if err != nil {
		return err
	}
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)

	return s.signer.SignHTTP(ctx, creds, r, payloadHash, service, s.region, time.Now())
}

// hashRequestBody returns the hex SHA-256 of r's body, restoring the body so
// it can still be sent.
func hashRequestBody(r *http.Request) (string, error) {
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			return "", fmt.Errorf("failed to read OpenSearch request body for signing: %w", err)
		}
		if err := r.Body.Close(); err != nil {
			return "", fmt.Errorf("failed to close OpenSearch request body for signing: %w", err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}
