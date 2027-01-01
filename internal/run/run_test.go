// Copyright func-e contributors
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tetratelabs/func-e/api"
	"github.com/tetratelabs/func-e/internal/test"
	"github.com/tetratelabs/func-e/internal/version"
)

func TestInitOpts_EnvoyVersion(t *testing.T) {
	versionsServer := test.RequireEnvoyVersionsTestServer(t, version.LastKnownEnvoy)

	tests := []struct {
		name         string
		envoyVersion string
		expected     version.PatchVersion
	}{
		{
			name:         "minor resolves to its latest patch",
			envoyVersion: version.LastKnownEnvoyMinor.String(),
			expected:     version.LastKnownEnvoy,
		},
		{
			name:         "patch",
			envoyVersion: version.LastKnownEnvoy.String(),
			expected:     version.LastKnownEnvoy,
		},
		{
			name:         "dev",
			envoyVersion: version.Dev.String(),
			expected:     version.Dev,
		},
		{
			name:         "dev-latest",
			envoyVersion: version.DevLatest.String(),
			expected:     version.DevLatest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, err := initOpts(t.Context(),
				api.HomeDir(t.TempDir()),
				api.EnvoyVersionsURL(versionsServer.URL+"/envoy-versions.json"),
				api.EnvoyVersion(tc.envoyVersion),
				api.Out(io.Discard))
			require.NoError(t, err)
			require.Equal(t, tc.expected, o.EnvoyVersion)
		})
	}
}
