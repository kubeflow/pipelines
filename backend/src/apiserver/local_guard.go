// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// A server on the KFP runtime (KEP-15214) executes submitted pipelines with
// the privileges of the local user, and it has no authentication. It is
// therefore reachable from this host only, and its HTTP API additionally
// refuses requests that a web page on another site could cause a local
// browser to send.

// isLoopbackHost reports whether a host name or IP literal can only refer to
// this machine.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireLoopbackListener rejects a listen address that other machines could
// reach.
func requireLoopbackListener(flagName, listenAddress string) error {
	host, _, err := net.SplitHostPort(listenAddress)
	if err != nil {
		return fmt.Errorf("--%s=%q is not a listen address; use host:port: %w", flagName, listenAddress, err)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("--%s=%q would expose the KFP runtime, which runs submitted code as the local user, beyond this host; use 127.0.0.1:<port>", flagName, listenAddress)
	}
	return nil
}

// hostname returns the host of a Host header or URL authority, without port.
func hostname(authority string) string {
	if host, _, err := net.SplitHostPort(authority); err == nil {
		return host
	}
	return strings.Trim(authority, "[]")
}

// loopbackRequestsOnly rejects requests that did not originate on this host.
//
// The Host check defeats DNS rebinding, where a remote name resolves to
// 127.0.0.1. The Origin check stops a page from another site from driving the
// API through the user's browser. Clients that send no Origin, such as the
// SDK, are unaffected.
func loopbackRequestsOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(hostname(r.Host)) {
			http.Error(w, fmt.Sprintf("Host %q is not allowed: this server only answers requests addressed to localhost.", r.Host), http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			parsed, err := url.Parse(origin)
			if err != nil || !isLoopbackHost(parsed.Hostname()) {
				http.Error(w, fmt.Sprintf("Origin %q is not allowed: this server only accepts browser requests from pages served on localhost.", origin), http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
