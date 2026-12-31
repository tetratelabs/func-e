// Copyright func-e contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const readyPath = "/ready"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func setupTestServer(t *testing.T, handler http.Handler) *adminClient {
	t.Helper()
	client, err := NewAdminClientForURL("http://"+ServerAddr, httptest.NewTestServer(t, handler).Client())
	require.NoError(t, err)
	require.IsType(t, (*adminClient)(nil), client)
	return client.(*adminClient)
}

func TestPollEnvoyPidAndAdminAddressPathForPort(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(t *testing.T, path string)
		ctx          func(t *testing.T) context.Context
		expectedPort int
		expectedErr  string
	}{
		{
			name: "file appears after delay",
			setup: func(t *testing.T, path string) {
				t.Helper()
				go func() {
					time.Sleep(100 * time.Millisecond)
					os.WriteFile(path, []byte("127.0.0.1:9901\n"), 0o600)
				}()
			},
			ctx:          func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			expectedPort: 9901,
		},
		{
			name: "timeout when file never appears",
			setup: func(t *testing.T, _ string) {
				t.Helper()
			},
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			expectedErr: "timeout waiting for Envoy admin address file: open $ADMIN_ADDRESS_PATH: no such file or directory",
		},
		{
			name: "extracts port from address with any hostname",
			setup: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("localhost:9901"), 0o600))
			},
			ctx:          func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			expectedPort: 9901,
		},
		{
			name: "invalid address format",
			setup: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("invalid-address"), 0o600))
			},
			ctx:         func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			expectedErr: "failed to parse Envoy's admin address: address invalid-address: missing port in address",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				adminPath := filepath.Join(t.TempDir(), "admin-address.txt")
				tt.setup(t, adminPath)
				actualPort, err := pollAdminAddressPathForPort(tt.ctx(t), adminPath)
				if tt.expectedErr != "" {
					expectedErr := strings.ReplaceAll(tt.expectedErr, "$ADMIN_ADDRESS_PATH", adminPath)
					require.EqualError(t, err, expectedErr)
				} else {
					require.NoError(t, err)
					require.Equal(t, tt.expectedPort, actualPort)
				}
			})
		})
	}
}

func TestPollAdminAddressPathForPort_PollsOnTickerBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adminPath := filepath.Join(t.TempDir(), "admin-address.txt")
		resultCh := make(chan struct {
			port int
			err  error
		}, 1)

		go func() {
			port, err := pollAdminAddressPathForPort(t.Context(), adminPath)
			resultCh <- struct {
				port int
				err  error
			}{port: port, err: err}
		}()

		synctest.Wait()
		select {
		case res := <-resultCh:
			t.Fatalf("poll returned too early: port=%d err=%v", res.port, res.err)
		default:
		}

		time.Sleep(49 * time.Millisecond)
		synctest.Wait()
		select {
		case res := <-resultCh:
			t.Fatalf("poll returned before first tick: port=%d err=%v", res.port, res.err)
		default:
		}

		require.NoError(t, os.WriteFile(adminPath, []byte("127.0.0.1:9901\n"), 0o600))
		synctest.Wait()
		select {
		case res := <-resultCh:
			t.Fatalf("poll observed file before next tick: port=%d err=%v", res.port, res.err)
		default:
		}

		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		res := <-resultCh
		require.NoError(t, res.err)
		require.Equal(t, 9901, res.port)
	})
}

func TestParseAdminPort(t *testing.T) {
	tests := []struct {
		name        string
		address     string
		expected    int
		expectedErr string
	}{
		{"ipv4", "127.0.0.1:9901", 9901, ""},
		{"hostname", "localhost:9901", 9901, ""},
		{"ipv6", "[::1]:9901", 9901, ""},
		{"missing port", "invalid-address", 0, "failed to parse Envoy's admin address: address invalid-address: missing port in address"},
		{"invalid port", "127.0.0.1:not-a-number", 0, "failed to parse Envoy's admin port: strconv.Atoi: parsing \"not-a-number\": invalid syntax"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := parseAdminPort(tt.address)
			if tt.expectedErr != "" {
				require.EqualError(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, actual)
		})
	}
}

func TestAdminClient_get(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		ctx         func(t *testing.T) context.Context
		path        string
		expected    []byte
		expectedErr string
	}{
		{
			name: "returns body on 200 status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("response body"))
			},
			ctx:      func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			path:     "/test",
			expected: []byte("response body"),
		},
		{
			name: "returns error on non-200 status code",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte("not ready"))
			},
			ctx:         func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			path:        "/test",
			expectedErr: `error Envoy admin URL $URL/test: status_code=503,body:not ready`,
		},
		{
			name: "respects context cancellation",
			handler: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				w.WriteHeader(http.StatusOK)
			},
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			path:        "/test",
			expectedErr: `error Envoy admin URL $URL/test: Get "$URL/test": context deadline exceeded`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualMethod := ""
			actualPath := ""
			client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				actualMethod = r.Method
				actualPath = r.URL.Path
				tt.handler(w, r)
			}))
			actual, err := client.Get(tt.ctx(t), tt.path)
			if tt.expectedErr != "" {
				expectedErr := strings.ReplaceAll(tt.expectedErr, "$URL", client.baseURL)
				require.EqualError(t, err, expectedErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, actual)
				require.Equal(t, http.MethodGet, actualMethod)
				require.Equal(t, tt.path, actualPath)
			}
		})
	}

	t.Run("returns error on connection failure", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		client := newAdminClient(&http.Client{Transport: transport}, "http://127.0.0.1:1", 1)
		_, err := client.Get(t.Context(), "/test")
		require.EqualError(t, err, "error Envoy admin URL http://127.0.0.1:1/test: Get \"http://127.0.0.1:1/test\": connection refused")
	})
}

func TestAdminClient_IsReady(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		expectedErr string
	}{
		{
			name: "returns nil when body is live",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(live))
			},
		},
		{
			name: "returns error when body is not live",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("something else"))
			},
			expectedErr: "unexpected /ready response body: \"something else\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualPath := ""
			client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				actualPath = r.URL.Path
				tt.handler(w, r)
			}))
			err := client.IsReady(t.Context())
			if tt.expectedErr != "" {
				require.EqualError(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, readyPath, actualPath)
		})
	}
}

func TestAdminClient_NewListenerRequest(t *testing.T) {
	tests := []struct {
		name           string
		listenerName   string
		method         string
		path           string
		body           string
		expectedPort   int
		expectedMethod string
		expectedErr    string
	}{
		{
			name: "creates request when listener exists",
			body: `{
                    "listener_statuses": [
                        {"name": "main", "local_address": {"socket_address": {"port_value": 8080}}},
                        {"name": "admin", "local_address": {"socket_address": {"port_value": 9901}}}
                    ]
                }`,
			listenerName:   "main",
			method:         http.MethodGet,
			path:           "/path?query=value#fragment",
			expectedPort:   8080,
			expectedMethod: http.MethodGet,
		},
		{
			name: "returns error when listener not found",
			body: `{
                    "listener_statuses": [
                        {"name": "admin", "local_address": {"socket_address": {"port_value": 9901}}}
                    ]
                }`,
			listenerName: "nonexistent",
			method:       http.MethodGet,
			path:         "/",
			expectedErr:  "listener \"nonexistent\" not found",
		},
		{
			name:         "returns error on invalid JSON response",
			body:         "not valid json",
			listenerName: "main",
			method:       http.MethodPost,
			path:         "/api/data",
			expectedErr:  "failed to parse Envoy listeners: invalid character 'o' in literal null (expecting 'u')",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualMethod := ""
			actualPath := ""
			actualFormat := ""
			client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				actualMethod = r.Method
				actualPath = r.URL.Path
				actualFormat = r.URL.Query().Get("format")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(tt.body))
			}))

			req, err := client.NewListenerRequest(t.Context(), tt.listenerName, tt.method, tt.path, http.NoBody)
			if tt.expectedErr != "" {
				require.EqualError(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, "http://127.0.0.1:"+strconv.Itoa(tt.expectedPort)+tt.path, req.URL.String())
				require.Equal(t, tt.expectedMethod, req.Method)
			}
			require.Equal(t, http.MethodGet, actualMethod)
			require.Equal(t, "/listeners", actualPath)
			require.Equal(t, "json", actualFormat)
		})
	}
}

func TestScanFlag(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		flag           string
		afterEnvoyArgs bool
		expected       string
	}{
		{"admin address path", []string{"envoy", AddressPathFlag, "/tmp/admin.txt"}, AddressPathFlag, false, "/tmp/admin.txt"},
		{"admin address path equals form", []string{"envoy", AddressPathFlag + "=/tmp/admin.txt"}, AddressPathFlag, false, "/tmp/admin.txt"},
		{"admin address path with other flags", []string{"envoy", "-c", "envoy.yaml", AddressPathFlag, "/tmp/admin.txt", "--log-level", "info"}, AddressPathFlag, false, "/tmp/admin.txt"},
		{"empty value is not matched", []string{"envoy", AddressPathFlag, ""}, AddressPathFlag, false, ""},
		{"empty equals value is not matched", []string{"envoy", AddressPathFlag + "="}, AddressPathFlag, false, ""},
		{"flag not present", []string{"envoy", "-c", "envoy.yaml"}, AddressPathFlag, false, ""},
		{"empty args", []string{}, AddressPathFlag, false, ""},
		{"last-wins", []string{"envoy", AddressPathFlag, "/first", AddressPathFlag, "/second"}, AddressPathFlag, false, "/second"},
		{"admin path hidden after marker", []string{"envoy", AddressPathFlag, "/tmp/admin.txt", "--", AddressPathFlag, "/hidden"}, AddressPathFlag, false, "/tmp/admin.txt"},
		{"no admin path before marker", []string{"envoy", "-c", "envoy.yaml", "--", AddressPathFlag, "/hidden"}, AddressPathFlag, false, ""},
		{"run-id after marker", []string{"envoy", "-c", "envoy.yaml", "--", runIDFlag, "run-1"}, runIDFlag, true, "run-1"},
		{"run-id before marker is ignored", []string{"envoy", runIDFlag, "before", "--", runIDFlag, "after"}, runIDFlag, true, "after"},
		{"no marker scans everything for envoy flags", []string{"envoy", AddressPathFlag, "/tmp/admin.txt"}, AddressPathFlag, false, "/tmp/admin.txt"},
		{"no marker means nothing is after it", []string{"envoy", runIDFlag, "run-1"}, runIDFlag, true, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, scanFlag(tt.args, tt.flag, tt.afterEnvoyArgs))
		})
	}
}

func TestFlagValue(t *testing.T) {
	tests := []struct {
		name           string
		cmdline        []string
		flag           string
		afterEnvoyArgs bool
		expected       string
		expectedErr    string
	}{
		{"direct args", []string{"envoy", "--flag", "val"}, "--flag", false, "val", ""},
		{"shell-wrapped value form", []string{"sh", "-c", "envoy --flag val"}, "--flag", false, "val", ""},
		{"shell-wrapped equals form", []string{"sh", "-c", "envoy --flag=val"}, "--flag", false, "val", ""},
		{"shell-wrapped respects sentinel", []string{"sh", "-c", "envoy -- --flag hidden"}, "--flag", false, "", "--flag not found in command line"},
		{"shell-wrapped after sentinel", []string{"sh", "-c", "envoy -- --flag val"}, "--flag", true, "val", ""},
		{"prefers direct args over shell fallback", []string{"envoy", "--flag", "direct"}, "--flag", false, "direct", ""},
		{"not found", []string{"envoy"}, "--flag", false, "", "--flag not found in command line"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := flagValue(tt.cmdline, tt.flag, tt.afterEnvoyArgs)
			if tt.expectedErr != "" {
				require.EqualError(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, actual)
			}
		})
	}
}

func TestExtractAdminAddressPath(t *testing.T) {
	adminPath, err := extractAdminAddressPath([]string{"envoy", AddressPathFlag, "/tmp/admin.txt", "--", runIDFlag, "run-1"})
	require.NoError(t, err)
	require.Equal(t, "/tmp/admin.txt", adminPath)

	_, err = extractAdminAddressPath([]string{"envoy", "--", AddressPathFlag, "/tmp/admin.txt"})
	require.EqualError(t, err, AddressPathFlag+" not found in command line")
}

func TestExtractRunID(t *testing.T) {
	id, err := extractRunID([]string{"envoy", "--", runIDFlag, "run-1"})
	require.NoError(t, err)
	require.Equal(t, "run-1", id)

	_, err = extractRunID([]string{"envoy", runIDFlag, "before-sentinel"})
	require.EqualError(t, err, runIDFlag+" not found in command line")
}

func TestSelectEnvoyProcess(t *testing.T) {
	tests := []struct {
		name         string
		candidates   []envoyProcessCandidate
		runID        string
		expectedPID  int
		expectedPath string
		expectedErr  string
	}{
		{
			name: "explicit run id selects the matching func-e-launched Envoy",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-1.txt", "--", runIDFlag, "run-1"}},
				{pid: 2, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-2.txt", "--", runIDFlag, "run-2"}},
			},
			runID:        "run-2",
			expectedPID:  2,
			expectedPath: "/tmp/admin-2.txt",
		},
		{
			name: "explicit run id does not trust Envoy flags hidden behind ignore-rest",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", "--", AddressPathFlag, "/tmp/admin-1.txt", runIDFlag, "run-1"}},
			},
			runID:       "run-1",
			expectedErr: AddressPathFlag + " not found in command line",
		},
		{
			name: "fallback skips BOE ext_proc sibling because it has no func-e marker",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"/var/boe/data/extensions/extproc/example-ext-proc/0.1.0/ext_proc-server", "--port", "50051"}},
				{pid: 2, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-2.txt", "--", runIDFlag, "run-2"}},
			},
			expectedPID:  2,
			expectedPath: "/tmp/admin-2.txt",
		},
		{
			name: "fallback does not identify Envoy by admin flag alone",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-1.txt"}},
			},
			expectedErr: "no child with " + runIDFlag,
		},
		{
			name: "fallback refuses to guess between multiple func-e-launched Envoys",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-1.txt", "--", runIDFlag, "run-1"}},
				{pid: 2, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-2.txt", "--", runIDFlag, "run-2"}},
			},
			expectedErr: errMultipleEnvoyProcesses.Error(),
		},
		{
			name: "fallback still applies Envoy ignore-rest before reading admin path",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", "--", AddressPathFlag, "/tmp/ignored.txt", runIDFlag, "run-1"}},
			},
			expectedErr: "no child with " + AddressPathFlag,
		},
		{
			name: "explicit run id fails when no child has the matching marker",
			candidates: []envoyProcessCandidate{
				{pid: 1, cmdline: []string{"envoy", AddressPathFlag, "/tmp/admin-1.txt", "--", runIDFlag, "run-1"}},
			},
			runID:       "run-2",
			expectedErr: "no child with " + runIDFlag + " run-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualPID, actualPath, err := selectEnvoyProcess(tt.candidates, tt.runID)
			if tt.expectedErr != "" {
				require.EqualError(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectedPID, actualPID)
			require.Equal(t, tt.expectedPath, actualPath)
		})
	}
}

func TestPollEnvoyPidAndAdminAddressPath(t *testing.T) {
	t.Run("uses run id to choose between live child processes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		path1 := path.Join(t.TempDir(), "admin-1.txt")
		path2 := path.Join(t.TempDir(), "admin-2.txt")

		cmd1 := exec.CommandContext(ctx, "sh", "-c",
			fmt.Sprintf("sleep 30 && echo %s %s -- --run-id run-1", AddressPathFlag, path1))
		cmd2 := exec.CommandContext(ctx, "sh", "-c",
			fmt.Sprintf("sleep 30 && echo %s %s -- --run-id run-2", AddressPathFlag, path2))
		require.NoError(t, cmd1.Start())
		require.NoError(t, cmd2.Start())
		t.Cleanup(func() {
			cmd1.Process.Kill()
			cmd1.Process.Wait()
			cmd2.Process.Kill()
			cmd2.Process.Wait()
		})

		time.Sleep(100 * time.Millisecond)

		tests := []struct {
			name        string
			runID       string
			expectedPID int
			expected    string
			expectedErr string
		}{
			{"selects first marked Envoy", "run-1", cmd1.Process.Pid, path1, ""},
			{"selects second marked Envoy", "run-2", cmd2.Process.Pid, path2, ""},
			{"requires run id when multiple marked Envoys are live", "", 0, "", "multiple Envoy processes found; set --run-id to disambiguate"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				actualEnvoyPid, actualAdminAddressPath, err := PollEnvoyPidAndAdminAddressPath(t.Context(), os.Getpid(), tt.runID)
				if tt.expectedErr != "" {
					require.EqualError(t, err, tt.expectedErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tt.expectedPID, actualEnvoyPid)
				require.Equal(t, tt.expected, actualAdminAddressPath)
			})
		}
	})

	t.Run("fallback selects the only marked live Envoy", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		adminAddressPath := path.Join(t.TempDir(), "admin.txt")
		cmd := exec.CommandContext(ctx, "sh", "-c",
			fmt.Sprintf("sleep 30 && echo %s %s -- --run-id ignored", AddressPathFlag, adminAddressPath))
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Process.Wait()
		})

		time.Sleep(100 * time.Millisecond)

		actualEnvoyPid, actualAdminAddressPath, err := PollEnvoyPidAndAdminAddressPath(t.Context(), os.Getpid(), "")
		require.NoError(t, err)
		require.Equal(t, cmd.Process.Pid, actualEnvoyPid)
		require.Equal(t, adminAddressPath, actualAdminAddressPath)
	})

	t.Run("times out when no child process is available", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		t.Cleanup(cancel)

		_, _, err := PollEnvoyPidAndAdminAddressPath(ctx, os.Getpid(), "")
		require.EqualError(t, err, "timeout waiting for Envoy process: no Envoy process found")
	})
}

func TestNewAdminClient(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(t *testing.T, adminAddressPath string)
		ctx          func(t *testing.T) context.Context
		expectedErr  string
		expectedPort int
	}{
		{
			name: "success - polls for admin port",
			setup: func(t *testing.T, adminAddressPath string) {
				t.Helper()
				go func() {
					time.Sleep(100 * time.Millisecond)
					os.WriteFile(adminAddressPath, []byte(ServerAddr), 0o600)
				}()
			},
			ctx:          func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			expectedPort: 9901,
		},
		{
			name: "returns error when --admin-address-path has invalid content",
			setup: func(t *testing.T, adminAddressPath string) {
				t.Helper()
				require.NoError(t, os.WriteFile(adminAddressPath, []byte("not-a-number"), 0o600))
			},
			ctx:         func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			expectedErr: "failed to parse Envoy's admin address: address not-a-number: missing port in address",
		},
		{
			name: "returns error when admin address file never appears",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			expectedErr: "timeout waiting for Envoy admin address file: open $ADMIN_ADDRESS_PATH: no such file or directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				adminAddressPath := filepath.Join(t.TempDir(), "admin-address.txt")
				if tt.setup != nil {
					tt.setup(t, adminAddressPath)
				}
				client, err := NewAdminClient(tt.ctx(t), httptest.NewTestServer(t, http.NotFoundHandler()).Client(), adminAddressPath)
				if tt.expectedErr != "" {
					expectedErr := strings.ReplaceAll(tt.expectedErr, "$ADMIN_ADDRESS_PATH", adminAddressPath)
					require.EqualError(t, err, expectedErr)
				} else {
					require.NoError(t, err)
					require.Equal(t, tt.expectedPort, client.Port())
				}
			})
		})
	}
}

func TestAdminClient_AwaitReady(t *testing.T) {
	tests := []struct {
		name          string
		body          func(callCount int) string
		statusCode    func(callCount int) int
		ctx           func(t *testing.T) context.Context
		interval      time.Duration
		expectedErr   string
		expectedCalls int
	}{
		{
			name: "returns nil when admin becomes ready after polling",
			body: func(callCount int) string {
				if callCount < 3 {
					return "not ready"
				}
				return live
			},
			statusCode: func(callCount int) int {
				if callCount < 3 {
					return http.StatusServiceUnavailable
				}
				return http.StatusOK
			},
			ctx:           func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			interval:      10 * time.Millisecond,
			expectedCalls: 3,
		},
		{
			name: "returns context error when no IsReady calls made",
			body: func(int) string { return live },
			statusCode: func(int) int {
				return http.StatusOK
			},
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			interval:    100 * time.Millisecond,
			expectedErr: "context deadline exceeded",
		},
		{
			name: "returns immediately when already ready",
			body: func(int) string { return live },
			statusCode: func(int) int {
				return http.StatusOK
			},
			ctx:           func(t *testing.T) context.Context { t.Helper(); return t.Context() },
			interval:      10 * time.Millisecond,
			expectedCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				callCount := 0
				methods := []string{}
				paths := []string{}
				client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					callCount++
					methods = append(methods, r.Method)
					paths = append(paths, r.URL.Path)
					w.WriteHeader(tt.statusCode(callCount))
					w.Write([]byte(tt.body(callCount)))
				}))

				err := client.AwaitReady(tt.ctx(t), tt.interval)
				if tt.expectedErr != "" {
					require.EqualError(t, err, tt.expectedErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tt.expectedCalls, callCount)
				require.Len(t, methods, callCount)
				require.Len(t, paths, callCount)
				for i := range methods {
					require.Equal(t, http.MethodGet, methods[i])
					require.Equal(t, readyPath, paths[i])
				}
			})
		})
	}
}

func TestAdminClient_AwaitReady_ReturnsLastErrorOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		callCount := 0
		methods := []string{}
		paths := []string{}
		client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 2 {
				cancel()
			}
			methods = append(methods, r.Method)
			paths = append(paths, r.URL.Path)
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("still not ready"))
		}))

		err := client.AwaitReady(ctx, 100*time.Millisecond)
		synctest.Wait()
		expectedErr := fmt.Sprintf("error Envoy admin URL %s/ready: status_code=503,body:still not ready", client.baseURL)
		require.EqualError(t, err, expectedErr)
		require.Equal(t, 2, callCount)
		require.Len(t, methods, 2)
		require.Len(t, paths, 2)
		for i := range methods {
			require.Equal(t, http.MethodGet, methods[i])
			require.Equal(t, readyPath, paths[i])
		}
	})
}

func TestAdminClient_AwaitReady_FirstPollOnFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callCount atomic.Int32
		actualMethod := ""
		actualPath := ""
		client := setupTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount.Add(1)
			actualMethod = r.Method
			actualPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(live))
		}))

		errCh := make(chan error, 1)
		go func() {
			errCh <- client.AwaitReady(t.Context(), time.Second)
		}()

		synctest.Wait()
		require.Zero(t, callCount.Load())
		select {
		case err := <-errCh:
			t.Fatalf("AwaitReady returned before first tick: %v", err)
		default:
		}

		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, callCount.Load())
		select {
		case err := <-errCh:
			t.Fatalf("AwaitReady returned before first tick: %v", err)
		default:
		}

		time.Sleep(1 * time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 1, callCount.Load())
		require.NoError(t, <-errCh)
		require.Equal(t, http.MethodGet, actualMethod)
		require.Equal(t, readyPath, actualPath)
	})
}

func TestAdminClient_AwaitReady_ContextDoneDuringFirstPoll(t *testing.T) {
	tests := []struct {
		name        string
		expectedErr error
		newCtx      func(t *testing.T) (context.Context, func())
	}{
		{
			name:        "returns context.Canceled when canceled during first poll",
			expectedErr: context.Canceled,
			newCtx: func(t *testing.T) (context.Context, func()) {
				t.Helper()
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				return ctx, cancel
			},
		},
		{
			name:        "returns context.DeadlineExceeded when deadline expires during first poll",
			expectedErr: context.DeadlineExceeded,
			newCtx: func(t *testing.T) (context.Context, func()) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
				t.Cleanup(cancel)
				return ctx, func() {
					time.Sleep(10 * time.Millisecond)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, trigger := tt.newCtx(t)
				client := setupTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					trigger()
					<-r.Context().Done()
				}))

				err := client.AwaitReady(ctx, 10*time.Millisecond)
				require.ErrorIs(t, err, tt.expectedErr)
			})
		})
	}
}
