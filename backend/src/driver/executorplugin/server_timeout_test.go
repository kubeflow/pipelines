// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package executorplugin

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

const pollPath = "/api/v1/template.execute"

func startPluginServer(t testing.TB, listener net.Listener, handler http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- serveHTTP(ctx, cancel, listener, handler, nil, time.Second) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-stopped)
	})
}

func TestPluginServerReadTimeout(t *testing.T) {
	for _, tc := range []struct {
		name        string
		delay       time.Duration
		wantTimeout bool
		closeUnread bool
	}{
		{"body after header timeout", 15 * time.Second, false, false},
		{"body past agent deadline", 31 * time.Second, true, false},
		{"cleanup of unread body", 31 * time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				result := make(chan error, 1)
				// In-memory connections let synctest advance the HTTP deadlines without wall-clock delays.
				listener := bufconn.Listen(16 << 10)
				transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return listener.DialContext(ctx) }}
				client := &http.Client{Transport: transport}
				defer client.CloseIdleConnections()
				startPluginServer(t, listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(entered)
					if tc.closeUnread {
						// Early returns can still read the body while closing it for reuse.
						result <- r.Body.Close()
					} else {
						_, err := io.Copy(io.Discard, r.Body)
						result <- err
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				reader, writer := io.Pipe()
				defer writer.Close()
				done := make(chan error, 1)
				go func() {
					resp, err := client.Post("http://plugin"+pollPath, "application/json", reader)
					if resp != nil {
						resp.Body.Close()
					}
					done <- err
				}()
				<-entered
				time.Sleep(tc.delay)
				synctest.Wait()
				if tc.wantTimeout {
					select {
					case err := <-result:
						var timeout net.Error
						require.ErrorAs(t, err, &timeout)
						require.True(t, timeout.Timeout())
					default:
						t.Error("body read still pending after the agent's request deadline")
					}
					writer.Close()
					<-done
					return
				}
				_, err := io.WriteString(writer, "{}")
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				require.NoError(t, <-result)
				require.NoError(t, <-done)
			})
		})
	}
}

func BenchmarkPluginHTTPPoll(b *testing.B) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(b, err)
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	url := "http://" + listener.Addr().String() + pollPath
	startPluginServer(b, listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "{}")
	}))
	const body = `{"template":{"plugin":{"other":{}}}}`
	b.ReportAllocs()
	for b.Loop() {
		response, err := client.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			b.Fatalf("poll failed, status %d, error %v", response.StatusCode, err)
		}
	}
}
