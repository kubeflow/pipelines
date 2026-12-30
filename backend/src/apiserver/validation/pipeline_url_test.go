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
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
)

// resetURLConfig resets the sync.Once to allow re-initialization with new config
func resetURLConfig() {
	urlConfigInit = sync.Once{}
	blockedNets = nil
	allowedNets = nil
	allowedDomains = nil
}

func TestValidatePipelineURL_AllowedDomains(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	// Default allowed domains should pass
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com/bucket/file.yaml"))
	assert.NoError(t, ValidatePipelineURL("https://github.com/kubeflow/pipelines/raw/main/test.yaml"))
	assert.NoError(t, ValidatePipelineURL("https://s3.amazonaws.com/bucket/file.yaml"))

	// Disallowed domain should fail
	err := ValidatePipelineURL("https://evil.com/malicious.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowlist")
}

func TestValidatePipelineURL_BlockedDomain(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	// localhost should fail (not in allowlist)
	err := ValidatePipelineURL("https://localhost/file.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowlist")
}

func TestValidatePipelineURL_SchemeRestriction(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	// HTTP blocked by default
	err := ValidatePipelineURL("http://storage.googleapis.com/bucket/file.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "scheme")

	// HTTPS allowed
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com/bucket/file.yaml"))
}

func TestValidatePipelineURL_HTTPAllowedWhenConfigured(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOW_HTTP", "true")
	resetURLConfig()

	// HTTP allowed when configured
	assert.NoError(t, ValidatePipelineURL("http://storage.googleapis.com/bucket/file.yaml"))
}

func TestValidatePipelineURL_PortRestriction(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	// Default port (no port specified) should pass
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com/bucket/file.yaml"))

	// Explicit standard port should pass
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com:443/bucket/file.yaml"))

	// Non-standard port should fail
	err := ValidatePipelineURL("https://storage.googleapis.com:8080/bucket/file.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "port")
}

func TestValidatePipelineURL_PortMustMatchScheme(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOW_HTTP", "true")
	resetURLConfig()

	// HTTPS on port 80 should fail
	err := ValidatePipelineURL("https://storage.googleapis.com:80/bucket/file.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "HTTPS requires port 443")

	// HTTP on port 443 should fail
	err = ValidatePipelineURL("http://storage.googleapis.com:443/bucket/file.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP requires port 80")
}

func TestValidatePipelineURL_UserConfiguredDomains(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_DOMAINS", "example.com")
	resetURLConfig()

	// User-configured domain should pass
	assert.NoError(t, ValidatePipelineURL("https://example.com/test.yaml"))

	// Default domains should still pass
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com/bucket/file.yaml"))
}

func TestValidatePipelineURL_InvalidURL(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	err := ValidatePipelineURL("not-a-valid-url")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid URL")
}

func TestValidatePipelineURL_FileSchemeBlocked(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	err := ValidatePipelineURL("file:///etc/passwd")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "scheme")
}

func TestIsBlockedIP(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	tests := []struct {
		ip      string
		blocked bool
		desc    string
	}{
		// Loopback
		{"127.0.0.1", true, "IPv4 loopback"},
		{"127.255.255.255", true, "IPv4 loopback range end"},
		{"::1", true, "IPv6 loopback"},

		// Private IPv4
		{"10.0.0.1", true, "Private Class A"},
		{"10.255.255.255", true, "Private Class A end"},
		{"172.16.0.1", true, "Private Class B start"},
		{"172.31.255.255", true, "Private Class B end"},
		{"192.168.1.1", true, "Private Class C"},
		{"192.168.255.255", true, "Private Class C end"},

		// Link-local / metadata
		{"169.254.0.1", true, "Link-local"},
		{"169.254.169.254", true, "Cloud metadata endpoint"},

		// Public IPs (should NOT be blocked)
		{"8.8.8.8", false, "Google DNS"},
		{"1.1.1.1", false, "Cloudflare DNS"},
		{"142.250.80.46", false, "Google public"},
		{"151.101.1.140", false, "GitHub"},
	}

	for _, tt := range tests {
		ip := net.ParseIP(tt.ip)
		assert.NotNil(t, ip, "Failed to parse IP: %s", tt.ip)
		assert.Equal(t, tt.blocked, isBlockedIP(ip), "%s: IP %s should be blocked=%v", tt.desc, tt.ip, tt.blocked)
	}
}

func TestIsBlockedIP_IPv6Metadata(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	ip := net.ParseIP("fd00:ec2::254")
	assert.NotNil(t, ip)
	assert.True(t, isBlockedIP(ip), "AWS EC2 IPv6 metadata endpoint should be blocked")
}

func TestValidatePipelineURL_HostnameNormalization(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	// Trailing dot (FQDN) should be normalized and pass
	assert.NoError(t, ValidatePipelineURL("https://storage.googleapis.com./bucket/file.yaml"))

	// Mixed case should be normalized and pass
	assert.NoError(t, ValidatePipelineURL("https://Storage.GoogleAPIs.COM/bucket/file.yaml"))
}

func TestIsDomainAllowed_ConfiguredDomainNormalization(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_DOMAINS", "Artifacts.Example.COM, fqdn.example.org., *.Wild.Example.NET., .")
	resetURLConfig()
	initURLConfig()

	// Normalized hostnames match mixed-case, trailing-dot, and wildcard config entries
	assert.True(t, isDomainAllowed("artifacts.example.com"))
	assert.True(t, isDomainAllowed("fqdn.example.org"))
	assert.True(t, isDomainAllowed("sub.wild.example.net"))

	// Empty / dot-only entry must not compile to an empty-host match, and unrelated hosts stay rejected
	assert.False(t, isDomainAllowed(""))
	assert.False(t, isDomainAllowed("evil.example.com"))
}

func TestSafePipelineHTTPClient_RedirectValidation(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	client := SafePipelineHTTPClient()

	// Simulate a redirect to a disallowed domain
	redirectRequest := &http.Request{
		URL: &url.URL{
			Scheme: "https",
			Host:   "evil.com",
			Path:   "/malicious.yaml",
		},
	}
	via := []*http.Request{{}} // one prior redirect
	err := client.CheckRedirect(redirectRequest, via)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowlist")

	// Simulate a redirect to an allowed domain
	allowedRequest := &http.Request{
		URL: &url.URL{
			Scheme: "https",
			Host:   "storage.googleapis.com",
			Path:   "/bucket/redirected.yaml",
		},
	}
	err = client.CheckRedirect(allowedRequest, via)
	assert.NoError(t, err)
}

func TestSafePipelineHTTPClient_TooManyRedirects(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	client := SafePipelineHTTPClient()

	redirectRequest := &http.Request{
		URL: &url.URL{
			Scheme: "https",
			Host:   "storage.googleapis.com",
			Path:   "/file.yaml",
		},
	}
	// 10 prior redirects should trigger "too many redirects"
	via := make([]*http.Request, 10)
	err := client.CheckRedirect(redirectRequest, via)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "too many redirects")
}

func TestSafePipelineHTTPClient_ZeroTimeoutDefaultsTo30(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_TIMEOUT", "0")
	resetURLConfig()

	client := SafePipelineHTTPClient()
	assert.Equal(t, 30*time.Second, client.Timeout, "Zero timeout should default to 30 seconds")
}

func TestSafePipelineHTTPClient_HasTimeout(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	client := SafePipelineHTTPClient()
	assert.NotNil(t, client)
	assert.True(t, client.Timeout > 0, "Client should have a timeout configured")
}

func TestSafePipelineHTTPClient_CustomTimeout(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_TIMEOUT", "60")
	resetURLConfig()

	client := SafePipelineHTTPClient()
	assert.NotNil(t, client)
	// 60 seconds = 60,000,000,000 nanoseconds
	assert.Equal(t, int64(60_000_000_000), int64(client.Timeout))
}

func TestSafePipelineHTTPClient_HasCustomTransport(t *testing.T) {
	viper.Reset()
	resetURLConfig()

	client := SafePipelineHTTPClient()
	assert.NotNil(t, client.Transport, "Client should have a custom transport to prevent DNS rebinding")
	_, ok := client.Transport.(*http.Transport)
	assert.True(t, ok, "Transport should be *http.Transport with custom DialContext")
}

func TestSafePipelineHTTPClient_ValidationDisabledAllowsPrivateAddress(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_VALIDATION_ENABLED", "false")
	resetURLConfig()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	resp, err := SafePipelineHTTPClient().Get(server.URL)
	if assert.NoError(t, err) {
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}
}

func TestSafeDialContext_BlocksPrivateIPs(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	ctx := context.Background()
	// 127.0.0.1 is in the loopback blocked range
	_, err := safeDialContext(ctx, "tcp", "127.0.0.1:443")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "blocked IP")
}

func TestSafeDialContext_BlocksMetadataIP(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	ctx := context.Background()
	// 169.254.169.254 is the cloud metadata endpoint
	_, err := safeDialContext(ctx, "tcp", "169.254.169.254:80")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "blocked IP")
}

func TestSafeDialContext_InvalidAddress(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	ctx := context.Background()
	_, err := safeDialContext(ctx, "tcp", "no-port")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid address")
}

func TestSafePipelineHTTPClient_DisablesProxyFromEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://tinyproxy.tinyproxy.svc.cluster.local:3128")
	t.Setenv("HTTP_PROXY", "http://tinyproxy.tinyproxy.svc.cluster.local:3128")
	viper.Reset()
	resetURLConfig()

	client := SafePipelineHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	assert.True(t, ok)
	assert.Nil(t, transport.Proxy)
}

func TestIsBlockedIP_AllowedCIDROverride(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_CIDRS", "10.20.0.0/16")
	resetURLConfig()
	initURLConfig()

	assert.False(t, isBlockedIP(net.ParseIP("10.20.30.40")), "configured CIDR should be allowed")
	assert.True(t, isBlockedIP(net.ParseIP("10.99.0.1")), "10.x outside the override stays blocked")
	assert.True(t, isBlockedIP(net.ParseIP("127.0.0.1")), "loopback stays blocked")
	assert.False(t, isBlockedIP(net.ParseIP("8.8.8.8")), "public IPs unaffected")
}

func TestIsBlockedIP_AllowedCIDRsParsing(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_CIDRS", "not-a-cidr, 10.20.0.0/16, 192.168.5.0/24, ")
	resetURLConfig()
	initURLConfig()

	// A malformed entry is skipped without discarding the valid ones.
	assert.False(t, isBlockedIP(net.ParseIP("10.20.0.1")))
	assert.False(t, isBlockedIP(net.ParseIP("192.168.5.10")))
	assert.True(t, isBlockedIP(net.ParseIP("192.168.6.10")), "outside the override stays blocked")
}

func TestIsBlockedIP_NoOverrideConfigured(t *testing.T) {
	viper.Reset()
	resetURLConfig()
	initURLConfig()

	assert.True(t, isBlockedIP(net.ParseIP("10.20.30.40")), "default behavior unchanged")
	assert.False(t, isBlockedIP(net.ParseIP("8.8.8.8")))
}

func TestValidatePipelineURL_AllowedCIDRStillNeedsDomain(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_CIDRS", "10.20.0.0/16")
	resetURLConfig()

	// The override only relaxes the IP check; the domain allowlist still applies.
	err := ValidatePipelineURL("https://10.20.30.40/pipeline.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowlist")

	viper.Set("PIPELINE_URL_ALLOWED_DOMAINS", "10.20.30.40")
	resetURLConfig()
	assert.NoError(t, ValidatePipelineURL("https://10.20.30.40/pipeline.yaml"))
}

func TestSafeDialContext_AllowedCIDRPassesIPCheck(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_CIDRS", "10.20.0.0/16")
	resetURLConfig()
	initURLConfig()

	// Bounded so an unroutable address fails fast rather than on TCP timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := safeDialContext(ctx, "tcp", "10.20.30.40:9")
	if err != nil {
		assert.NotContains(t, err.Error(), "blocked IP range denied")
	}
}

func TestPipelineURLValidatesTransportHostname(t *testing.T) {
	viper.Reset()
	viper.Set("PIPELINE_URL_ALLOWED_DOMAINS", "2001:db8::20,192.0.2.20")
	resetURLConfig()
	t.Cleanup(func() {
		viper.Reset()
		resetURLConfig()
	})
	for _, tc := range []struct{ host, want string }{
		{"[2001:db8::20%25eth0]", "zone"},
		{"é.example.invalid", "xn--9ca.example.invalid"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			address := "https://" + tc.host + "/pipeline.yaml"
			assert.ErrorContains(t, ValidatePipelineURL(address), tc.want)
			req, err := http.NewRequest(http.MethodGet, address, nil)
			if assert.NoError(t, err) {
				assert.ErrorContains(t, SafePipelineHTTPClient().CheckRedirect(req, nil), tc.want)
			}
		})
	}
	assert.NoError(t, ValidatePipelineURL("https://[2001:db8::20]/pipeline.yaml"))
	assert.NoError(t, ValidatePipelineURL("https://192.0.2.20/pipeline.yaml"))
	// The same IP with Unicode digits normalizes to the allowed literal.
	assert.NoError(t, ValidatePipelineURL("https://１９２.０.２.２０/pipeline.yaml"))
}

func TestPipelineURLRejectionLogs(t *testing.T) {
	if os.Getenv("KFP_TEST_URL_REJECTIONS") == "1" {
		resetURLConfig()
		for _, source := range []string{
			"ftp://private.example/spec.yaml",
			"https://private.example:8443/spec.yaml",
			"https://private.invalid/spec.yaml",
		} {
			assert.Error(t, ValidatePipelineURL(source+"?token=private"))
		}
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPipelineURLRejectionLogs$", "-logtostderr", "-v=2")
	cmd.Env = append(os.Environ(), "KFP_TEST_URL_REJECTIONS=1")
	output, err := cmd.CombinedOutput()
	assert.NoError(t, err, "%s", output)
	assert.NotContains(t, string(output), "private")
	for _, reason := range []string{"scheme", "port", "domain"} {
		assert.Contains(t, string(output), "Pipeline URL rejected: "+reason)
	}
}
