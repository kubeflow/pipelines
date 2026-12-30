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
	"slices"
	"strings"
)

// The KFP runtime executes pipelines with the local user's privileges and has
// no authentication. It only accepts loopback connections, and rejects
// cross-site browser requests.

// isLoopbackHost reports whether host can only mean this machine.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireLoopbackListener rejects addresses other machines could reach.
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

// runtimeAllowedOrigins is a comma-separated list of loopback origins whose
// pages may call this server, such as http://127.0.0.1:3000.
const runtimeAllowedOrigins = "Runtime.AllowedOrigins"

// parseAllowedOrigins returns the normalized origins in a
// Runtime.AllowedOrigins value.
func parseAllowedOrigins(value string) ([]string, error) {
	var origins []string
	for _, listed := range strings.Split(value, ",") {
		listed = strings.TrimSpace(listed)
		if listed == "" {
			continue
		}
		parsed, err := url.Parse(listed)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return nil, fmt.Errorf("%s lists %q, which is not an origin; write it as a browser sends it, such as http://127.0.0.1:3000", runtimeAllowedOrigins, listed)
		}
		if !isLoopbackHost(parsed.Hostname()) {
			return nil, fmt.Errorf("%s lists %q, a page that is not served on this host, which could then run code here as the local user; list only origins on localhost", runtimeAllowedOrigins, listed)
		}
		origin := strings.ToLower(listed)
		// Browsers omit the scheme's default port.
		if parsed.Scheme == "http" {
			origin = strings.TrimSuffix(origin, ":80")
		} else {
			origin = strings.TrimSuffix(origin, ":443")
		}
		origins = append(origins, origin)
	}
	return origins, nil
}

// loopbackRequestsOnly rejects requests from other hosts, and from browser
// pages outside this server's origin and allowedOrigins.
//
// The Host check defeats DNS rebinding. The Origin check stops other sites and
// other local applications from using the API through a browser. Clients
// without an Origin, such as the SDK, are unaffected.
func loopbackRequestsOnly(next http.Handler, allowedOrigins []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(hostname(r.Host)) {
			http.Error(w, fmt.Sprintf("Host %q is not allowed: this server only answers requests addressed to localhost.", r.Host), http.StatusForbidden)
			return
		}
		if origin := strings.ToLower(r.Header.Get("Origin")); origin != "" {
			own := strings.ToLower(r.Host)
			if origin != "http://"+own && origin != "https://"+own && !slices.Contains(allowedOrigins, origin) {
				http.Error(w, fmt.Sprintf("Origin %q is not allowed: this server only accepts browser requests from its own pages and from the origins that %s lists.", r.Header.Get("Origin"), runtimeAllowedOrigins), http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
