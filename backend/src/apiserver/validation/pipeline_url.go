// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"golang.org/x/net/idna"
	"google.golang.org/grpc/codes"
)

// Default allowed domains for pipeline URLs
var defaultAllowedDomains = []string{
	"storage.googleapis.com",
	"s3.amazonaws.com",
	"github.com",
	"raw.githubusercontent.com",
}

// Blocked CIDRs - private/loopback/link-local/metadata
var blockedCIDRs = []string{
	// Loopback
	"127.0.0.0/8",
	"::1/128",

	// Private
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"fc00::/7",

	// Link-local
	"169.254.0.0/16",
	"fe80::/10",

	// Metadata
	"169.254.169.254/32",
	"fd00:ec2::254/128",

	// Invalid
	"0.0.0.0/8",
	"::/128",
}

var defaultPorts = map[string]string{
	"https": "443",
	"http":  "80",
}

var (
	blockedNets    []*net.IPNet
	allowedNets    []*net.IPNet
	allowedDomains []*regexp.Regexp
	urlConfigInit  sync.Once
)

// initURLConfig initializes blocked networks and allowed domains
func initURLConfig() {
	urlConfigInit.Do(func() {
		// Parse CIDR strings into IPNet objects
		for _, cidr := range blockedCIDRs {
			if _, ipNet, err := net.ParseCIDR(cidr); err == nil {
				blockedNets = append(blockedNets, ipNet)
			} else {
				glog.Warningf("Failed to parse blocked CIDR %q: %v", cidr, err)
			}
		}

		// Parse operator-configured CIDRs that override the blocklist, so a
		// deployment can fetch pipelines from hosts on an internal network.
		userCIDRs := common.GetStringConfigWithDefault(common.PipelineURLAllowedCIDRs, "")
		for _, c := range strings.Split(userCIDRs, ",") {
			if c = strings.TrimSpace(c); c == "" {
				continue
			}
			if _, ipNet, err := net.ParseCIDR(c); err == nil {
				allowedNets = append(allowedNets, ipNet)
			} else {
				glog.Warningf("Failed to parse allowed CIDR %q: %v", c, err)
			}
		}

		// Build allowed domains: defaults + user-configured
		allDomains := append([]string{}, defaultAllowedDomains...)
		userDomains := common.GetStringConfigWithDefault(common.PipelineURLAllowedDomains, "")
		if userDomains != "" {
			for _, d := range strings.Split(userDomains, ",") {
				if d = strings.TrimSpace(d); d != "" {
					allDomains = append(allDomains, d)
				}
			}
		}

		// Compile domain patterns into regex
		for _, domain := range allDomains {
			domain = strings.ToLower(strings.TrimSuffix(domain, "."))
			if domain == "" {
				continue
			}
			pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(domain), "\\*", ".*") + "$"
			if re, err := regexp.Compile(pattern); err == nil {
				allowedDomains = append(allowedDomains, re)
			} else {
				glog.Warningf("Failed to compile domain pattern %q: %v", pattern, err)
			}
		}
	})
}

// ValidatePipelineURL validates a pipeline URL is safe to fetch
// Can be disabled via PIPELINE_URL_VALIDATION_ENABLED=false (for testing purposes only)
func ValidatePipelineURL(urlStr string) error {
	return ValidatePipelineURLWithContext(context.Background(), urlStr)
}

// ValidatePipelineURLWithContext stops DNS validation when the request ends.
func ValidatePipelineURLWithContext(ctx context.Context, urlStr string) error {
	// Allow disabling validation
	if !common.GetBoolConfigWithDefault(common.PipelineURLValidationEnabled, true) {
		return nil
	}

	initURLConfig()

	parsed, err := url.ParseRequestURI(urlStr)
	if err != nil {
		glog.V(2).Info("Pipeline URL rejected: malformed URL")
		return util.NewInvalidInputError("invalid URL: specify a valid pipeline URL")
	}

	// Validate scheme
	allowHTTP := common.GetBoolConfigWithDefault(common.PipelineURLAllowHTTP, false)
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !allowHTTP) {
		glog.V(2).Info("Pipeline URL rejected: scheme")
		return util.NewInvalidInputError("URL scheme %q not allowed, use https", parsed.Scheme)
	}

	// Validate port
	port := parsed.Port()
	if port != "" && port != defaultPorts[parsed.Scheme] {
		glog.V(2).Info("Pipeline URL rejected: port")
		return util.NewInvalidInputError(
			"%s requires port %s, got %q",
			strings.ToUpper(parsed.Scheme),
			defaultPorts[parsed.Scheme],
			port,
		)
	}

	// Check the same hostname that net/http dials. The transport converts
	// non-ASCII names using IDNA before it connects.
	host := parsed.Hostname()
	if strings.Contains(host, "%") {
		glog.V(2).Info("Pipeline URL rejected: IPv6 zone")
		return util.NewInvalidInputError("Pipeline URL host must not contain an IPv6 zone")
	}
	for _, c := range host {
		if c > unicode.MaxASCII {
			host, err = idna.Lookup.ToASCII(host)
			if err != nil {
				glog.V(2).Info("Pipeline URL rejected: invalid hostname")
				return util.NewInvalidInputError("Invalid pipeline URL host")
			}
			break
		}
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !isDomainAllowed(host) {
		glog.V(2).Info("Pipeline URL rejected: domain")
		return util.NewInvalidInputError("URL domain %q not in allowlist", host)
	}

	// Resolve DNS and validate IPs are not in blocked ranges
	if err := validateResolvedIPs(ctx, host); err != nil {
		return err
	}

	return nil
}

func isDomainAllowed(host string) bool {
	for _, re := range allowedDomains {
		if re.MatchString(host) {
			return true
		}
	}
	return false
}

const dnsLookupTimeout = 5 * time.Second

func pipelineDNSError(ctx context.Context, err error) error {
	var dnsErr *net.DNSError
	isDNS := errors.As(err, &dnsErr)
	switch {
	case ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) || (isDNS && dnsErr.IsTimeout):
		return util.NewPublicStatusError(codes.DeadlineExceeded, "Pipeline source DNS lookup timed out. Retry later")
	case ctx.Err() == context.Canceled || errors.Is(err, context.Canceled):
		return util.NewPublicStatusError(codes.Canceled, "Pipeline source DNS lookup canceled")
	case isDNS && dnsErr.IsTemporary:
		return util.NewUnavailableError("Pipeline source DNS lookup is temporarily unavailable. Retry later")
	default:
		return util.NewInvalidInputError("Cannot resolve the pipeline source. Check the URL hostname")
	}
}

func validateResolvedIPs(ctx context.Context, host string) error {
	ctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		glog.V(2).Info("Pipeline URL rejected: DNS resolution")
		return pipelineDNSError(ctx, err)
	}

	for _, addr := range addrs {
		if isBlockedIP(addr.IP) {
			glog.V(2).Info("Pipeline URL rejected: blocked IP range")
			return util.NewInvalidInputError("URL resolves to blocked IP range: %v", addr.IP)
		}
	}
	return nil
}

func isBlockedIP(ip net.IP) bool {
	// An operator-configured CIDR overrides the blocklist.
	for _, ipNet := range allowedNets {
		if ipNet.Contains(ip) {
			return false
		}
	}
	for _, ipNet := range blockedNets {
		if ipNet.Contains(ip) {
			return true
		}
	}
	return false
}

const minimumHTTPTimeout = 1

// SafePipelineHTTPClient creates an HTTP client with timeout and redirect validation.
// When URL validation is enabled, its custom dialer also enforces IP validation at
// connection time to prevent DNS rebinding (TOCTOU) attacks.
// Redirect validation follows the caller's context. The HTTP client timeout
// does not cancel CheckRedirect itself, so an active DNS check may continue
// until the caller cancels or the separate DNS timeout expires.
func SafePipelineHTTPClient() *http.Client {
	timeoutSeconds := common.GetIntConfigWithDefault(common.PipelineURLTimeout, 30)
	if timeoutSeconds < minimumHTTPTimeout {
		timeoutSeconds = 30
	}
	timeout := time.Duration(timeoutSeconds) * time.Second

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// The validation switch is test-only and must bypass both the URL checks and
	// the connection-time private IP guard. Production keeps the secure default.
	if common.GetBoolConfigWithDefault(common.PipelineURLValidationEnabled, true) {
		transport.DialContext = safeDialContext
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return util.NewInvalidInputError("too many redirects")
			}
			return ValidatePipelineURLWithContext(req.Context(), req.URL.String())
		},
	}
}

// safeDialContext resolves the host, validates all IPs against blocked ranges,
// and connects only to a validated IP. This closes the DNS TOCTOU gap where
// a host could resolve to a safe IP during validation but a blocked IP at
// connection time (DNS rebinding).
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %v", addr, err)
	}

	initURLConfig()

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, pipelineDNSError(ctx, err)
	}

	for _, a := range addrs {
		if isBlockedIP(a.IP) {
			return nil, util.NewInvalidInputError("connection to blocked IP range denied")
		}
	}

	// Connect using the resolved IPs directly
	var dialer net.Dialer
	var lastErr error
	for _, a := range addrs {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	// Preserve net.Error so the client can distinguish a dial timeout.
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("no addresses resolved for the pipeline source")
}
