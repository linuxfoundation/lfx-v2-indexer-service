// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"io"
	"log/slog"
	"testing"

	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-indexer-service/internal/infrastructure/config"
	"github.com/stretchr/testify/require"
)

// TestInitializeRepositories_ActorAudiences wires JWT actor audiences into the
// auth repository without changing the publisher audiences.
func TestInitializeRepositories_ActorAudiences(t *testing.T) {
	for _, tt := range []struct {
		name           string
		actorAudiences []string
		wantActor      []string
	}{
		{name: "configured", actorAudiences: []string{"lfx-v2-committee-service"}, wantActor: []string{"lfx-v2-committee-service"}},
		{name: "unset", wantActor: []string{"projects-api"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Container{Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), Config: &config.AppConfig{
				JWT: config.JWTConfig{
					Issuer: "https://issuer.invalid/", Audiences: []string{"projects-api"},
					ActorAudiences: tt.actorAudiences, JWKSURL: "https://issuer.invalid/jwks",
				},
			}}
			require.NoError(t, c.initializeRepositories())
			repository, ok := c.AuthRepository.(*auth.AuthRepository)
			require.True(t, ok)
			require.Equal(t, []string{"projects-api"}, repository.GetAudiences())
			require.Equal(t, tt.wantActor, repository.GetActorAudiences())
		})
	}
}
