// Copyright func-e contributors
// SPDX-License-Identifier: Apache-2.0

package func_e_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	func_e "github.com/tetratelabs/func-e"
	"github.com/tetratelabs/func-e/api"
)

// TestRun shows func-e works inside synctest.Test without real network I/O.
func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var actualURL *url.URL
		ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actualURL = r.URL
			w.WriteHeader(http.StatusNotFound)
		}))

		// ts.URL is empty until Client() is called.
		client := ts.Client()
		versionsURL := ts.URL + "/envoy-versions.json"
		err := func_e.Run(t.Context(), []string{"--config-yaml", "foo"},
			api.HomeDir(t.TempDir()), api.EnvoyVersionsURL(versionsURL), api.HTTPTransport(client.Transport))
		require.Error(t, err)
		require.Equal(t, "/envoy-versions.json", actualURL.String())
	})
}
