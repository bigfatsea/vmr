// Ver 2026-09-16, by Sonnet 5
package diagnose

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"vmr/internal/adapter"
	"vmr/internal/config"
	"vmr/internal/core"
	"vmr/internal/fmtutil"

	_ "vmr/internal/adapter/anthropic"
	_ "vmr/internal/adapter/openai"
	_ "vmr/internal/adapter/openairesponses"
)

func mkEndpoint(cfg *config.Config, protocol, provider, model string) *core.Endpoint {
	p, _ := cfg.ProviderByName(provider)
	baseURL := p.BaseURL[protocol]
	ep := &core.Endpoint{Provider: provider, AdapterType: protocol, BaseURL: baseURL, APIKey: p.APIKey, Model: model, RoleMap: p.RoleMap}
	if ad, ok := adapter.Get(protocol); ok {
		ep.FullURL = ad.ResolveURL(baseURL)
	}
	return ep
}

// echoUpstream returns an httptest.Server that answers a probe.Request- or
// probe.RoleCompatRequest-shaped body with a 200 whose content echoes back
// the nonce it was asked for — the mock stand-in for "a real, working
// provider" used by every test that needs testEndpoint to classify an
// endpoint as StatusOK now that a bare 200 is no longer enough (see
// TestTestEndpoint_EchoVerification). The nonce-bearing prompt is always the
// LAST message: probe.Request sends one "user" message (last == first),
// probe.RoleCompatRequest (what an openai-completions testEndpoint now sends)
// sends a leading "developer" message followed by it.
func echoUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		reply := ""
		if err := json.Unmarshal(body, &req); err == nil && len(req.Messages) > 0 {
			content := req.Messages[len(req.Messages)-1].Content
			const prefix = "Reply with exactly this token and nothing else: "
			if i := strings.Index(content, prefix); i >= 0 {
				reply = content[i+len(prefix):]
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, reply)
	}))
}

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEnvCheck_DNSFailure(t *testing.T) {
	cfg, err := config.Parse([]byte(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: "https://this-host-does-not-exist.invalid"}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`))
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := cfg.ProviderByName("p1")
	r := envCheck(context.Background(), cfg, "openai-completions", "p1", p1)
	if r.Status != StatusFail {
		t.Errorf("status = %s, want fail", r.Status)
	}
	if !strings.Contains(r.Detail, "dns:FAIL") {
		t.Errorf("detail = %q, want dns:FAIL", r.Detail)
	}
}

func TestEnvCheck_UntrustedTLSFails(t *testing.T) {
	// httptest.NewTLSServer uses a self-signed cert: a real client (and
	// diagnose, which validates against system roots like one) must reject
	// it — this proves the TLS check actually verifies the chain, not just
	// "a TLS handshake happened".
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := cfg.ProviderByName("p1")
	r := envCheck(context.Background(), cfg, "openai-completions", "p1", p1)
	if r.Status != StatusFail || !strings.Contains(r.Detail, "tls:FAIL") {
		t.Errorf("result = %+v, want fail with tls:FAIL", r)
	}
}

func TestEnvCheck_EmptyAPIKeyWarns(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: ""}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := cfg.ProviderByName("p1")
	r := envCheck(context.Background(), cfg, "openai-completions", "p1", p1)
	if r.Status != StatusWarn || !strings.Contains(r.Detail, "api_key:EMPTY") {
		t.Errorf("result = %+v, want warn with api_key:EMPTY", r)
	}
}

func TestEnvCheck_ProxyReachability(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()

	openProxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer openProxy.Close()
	go func() {
		for {
			c, err := openProxy.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
http_proxy: "http://%s"
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k, proxy: true}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, openProxy.Addr().String(), upstream.URL)))
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := cfg.ProviderByName("p1")
	r := envCheck(context.Background(), cfg, "openai-completions", "p1", p1)
	if !strings.Contains(r.Detail, "proxy:yes") {
		t.Errorf("detail = %q, want proxy:yes (this provider is configured to go through a proxy)", r.Detail)
	}
	if !strings.Contains(r.Detail, "proxy_reachable:ok") {
		t.Errorf("detail = %q, want proxy_reachable:ok (an accepting listener stands in for a reachable proxy)", r.Detail)
	}
}

// TestEnvCheck_ProxiedProviderSkipsDirectDNS locks in the fix for a real
// false-positive: a provider only ever reachable through the configured
// proxy (router.NewUpstreamClient never dials it directly) must not be
// reported as failing because a direct DNS lookup for its host fails —
// that lookup answers a question the real request path never asks.
func TestEnvCheck_ProxiedProviderSkipsDirectDNS(t *testing.T) {
	openProxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer openProxy.Close()
	go func() {
		for {
			c, err := openProxy.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
http_proxy: "http://%s"
providers:
  - {name: p1, base_url: {openai-completions: "http://this-host-does-not-exist.invalid"}, api_key: k, proxy: true}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, openProxy.Addr().String())))
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := cfg.ProviderByName("p1")
	r := envCheck(context.Background(), cfg, "openai-completions", "p1", p1)
	if r.Status != StatusOK {
		t.Errorf("status = %s, want ok (a proxy-only-reachable host must not fail on a direct DNS check it never needs); detail=%q", r.Status, r.Detail)
	}
	if strings.Contains(r.Detail, "dns:") {
		t.Errorf("detail = %q, should not attempt a direct DNS lookup when a proxy applies", r.Detail)
	}
	if !strings.Contains(r.Detail, "proxy:yes") || !strings.Contains(r.Detail, "proxy_reachable:ok") {
		t.Errorf("detail = %q, want proxy:yes and proxy_reachable:ok", r.Detail)
	}
}

func TestTestEndpoint_StatusClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		httpStatus int
		body       string
		wantStatus Status
		wantSubstr string
	}{
		{"unauthorized", http.StatusUnauthorized, `{}`, StatusFail, "auth failed"},
		{"not_found", http.StatusNotFound, `{}`, StatusFail, "model not found"},
		{"rate_limited", http.StatusTooManyRequests, `{}`, StatusWarn, "rate-limited"},
		{"server_error", http.StatusInternalServerError, `{}`, StatusFail, "upstream error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.httpStatus)
				fmt.Fprint(w, tc.body)
			}))
			defer ts.Close()
			cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
			if err != nil {
				t.Fatal(err)
			}
			ep := mkEndpoint(cfg, "openai-completions", "p1", "m")
			r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
			if r.Status != tc.wantStatus {
				t.Errorf("status = %s, want %s (detail=%q)", r.Status, tc.wantStatus, r.Detail)
			}
			if !strings.Contains(r.Detail, tc.wantSubstr) {
				t.Errorf("detail = %q, want substring %q", r.Detail, tc.wantSubstr)
			}
		})
	}
}

// TestTestEndpoint_EchoVerification covers the two 200-OK outcomes the nonce
// echo check distinguishes: a server that genuinely echoes probe.Request's
// nonce back (real, fresh completion — StatusOK) versus one that returns 200
// with unrelated content, as a relay/gateway serving a cached or canned
// response would (StatusWarn, not StatusFail — the endpoint IS reachable).
func TestTestEndpoint_EchoVerification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		echo       bool
		wantStatus Status
	}{
		{"nonce echoed back: verified live completion", true, StatusOK},
		{"200 but nonce absent: unverified, not a hard failure", false, StatusWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ts *httptest.Server
			if tc.echo {
				ts = echoUpstream(t)
			} else {
				ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"I can't help with that."}}]}`)
				}))
			}
			defer ts.Close()
			cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
			if err != nil {
				t.Fatal(err)
			}
			ep := mkEndpoint(cfg, "openai-completions", "p1", "m")
			r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
			if r.Status != tc.wantStatus {
				t.Errorf("status = %s, want %s (detail=%q)", r.Status, tc.wantStatus, r.Detail)
			}
		})
	}
}

func TestTestEndpoint_NetworkError(t *testing.T) {
	// Nothing listens here: a closed local listener's former address.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: "http://%s"}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, addr)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "openai-completions", "p1", "m")
	r := testEndpoint(context.Background(), cfg, ep, 2*time.Second)
	if r.Status != StatusFail || !strings.Contains(r.Detail, "network error") {
		t.Errorf("result = %+v, want fail with network error", r)
	}
	// One unit throughout, not Duration.String()'s default of "141ms" below
	// a second and "1.068s" above it — a mixed-unit column doesn't scan as
	// a column.
	if matched, _ := regexp.MatchString(`\(\d+\.\d{3}s\)`, r.Detail); !matched {
		t.Errorf("detail = %q, want a NN.NNNs latency, not Duration.String()'s default unit-switching format", r.Detail)
	}
}

// roleRejectingUpstream mimics a provider that speaks the openai-completions protocol
// but 400s any request whose first message's role is "developer" — the
// exact real-world failure mode role_map exists for (OpenAI's o1/o3-series
// introduced that role; not every self-described-OpenAI-compatible provider
// accepts it). Any other role gets the usual echoUpstream-style reply, read
// from the LAST message — probe.RoleCompatRequest's shape is [{role,
// preamble}, {role: "user", the nonce-echo instruction}].
func roleRejectingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Messages[0].Role == "developer" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"Unrecognized request argument supplied: role 'developer'"}}`)
			return
		}
		last := req.Messages[len(req.Messages)-1].Content
		reply := ""
		const prefix = "Reply with exactly this token and nothing else: "
		if i := strings.Index(last, prefix); i >= 0 {
			reply = last[i+len(prefix):]
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, reply)
	}))
}

// TestTestEndpoint_OpenAIDeveloperRole_FailsWithoutRoleMap covers exactly the
// config mistake this probe shape exists to catch: an openai-completions
// endpoint with no role_map, behind a provider that rejects the "developer"
// role — the single connectivity check must itself fail, with a role_map
// hint, not report StatusOK the way it would if testEndpoint still probed
// with plain "user".
func TestTestEndpoint_OpenAIDeveloperRole_FailsWithoutRoleMap(t *testing.T) {
	ts := roleRejectingUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "openai-completions", "p1", "m") // no RoleMap set
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status != StatusFail {
		t.Fatalf("status = %s, want fail (detail=%q)", r.Status, r.Detail)
	}
	if !strings.Contains(r.Detail, "role_map") {
		t.Errorf("detail = %q, want a role_map hint", r.Detail)
	}
}

// TestTestEndpoint_OpenAIDeveloperRole_SucceedsWithRoleMap covers the fixed
// config: the same role-rejecting upstream, but this provider's role_map
// rewrites "developer" to "system" before the request leaves vmr —
// jsonscan.RewriteRoles applies it inside ad.BuildRequest, so the upstream
// never sees "developer" at all.
func TestTestEndpoint_OpenAIDeveloperRole_SucceedsWithRoleMap(t *testing.T) {
	ts := roleRejectingUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k, role_map: {developer: system}}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "openai-completions", "p1", "m") // RoleMap inherited from the provider
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status != StatusOK {
		t.Fatalf("status = %s, want ok (detail=%q)", r.Status, r.Detail)
	}
}

// TestTestEndpoint_AnthropicStillProbesWithUser locks in that only the
// openai-completions probe shape changed: an anthropic-messages endpoint hitting
// the same role-rejecting mock must still pass, because testEndpoint never
// sends it anything but role "user" — "developer" is an OpenAI-only role, no
// Anthropic client ever sends it, and there is nothing to check there.
func TestTestEndpoint_AnthropicStillProbesWithUser(t *testing.T) {
	ts := roleRejectingUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {anthropic-messages: %q}, api_key: k}
models:
  vm: {endpoints: {anthropic-messages: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "anthropic-messages", "p1", "m")
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status != StatusOK {
		t.Fatalf("status = %s, want ok (detail=%q) — anthropic endpoints must never be probed with role \"developer\"", r.Status, r.Detail)
	}
}

// TestTestEndpoint_AnthropicSendsVersionHeader covers the independent
// review's follow-up finding: testEndpoint built its synthetic probe
// request with an empty header map, and Anthropic{}.BuildRequest
// deliberately never invents an anthropic-version the caller didn't supply
// -- so the base `vmr diagnose` connectivity check (not just -guard) was
// rejected with HTTP 400 by any spec-compliant Anthropic endpoint,
// misreporting a perfectly healthy endpoint as unreachable.
// TestCollectEndpointTriples_IncludesFallbackOnlyProvider covers the
// independent review's finding: collectEndpointTriples only walked
// cfg.Models[...].Endpoints, never cfg.FallbackEndpoints -- a provider
// declared exclusively as a top-level fallback (a disaster-recovery tier
// with no matching primary endpoint anywhere) never appeared in either the
// base `vmr diagnose` connectivity check or -guard's security probes,
// leaving it completely unverified until failover reached it for real.
func TestCollectEndpointTriples_IncludesFallbackOnlyProvider(t *testing.T) {
	cfg, err := config.Parse([]byte(`
listen: 127.0.0.1:0
providers:
  - {name: primary, base_url: {openai-completions: "https://primary.example"}, api_key: k}
  - {name: fb, base_url: {openai-completions: "https://fallback.example"}, api_key: k}
models:
  vm:
    endpoints:
      openai-completions:
        - {providers: [primary], models: [model-a]}
fallback_endpoints:
  openai-completions:
    - {providers: [fb], models: [model-b], priority: 90}
`))
	if err != nil {
		t.Fatal(err)
	}
	keys := collectEndpointTriples(cfg)
	want := epKey{"openai-completions", "fb", "model-b"}
	found := false
	for _, k := range keys {
		if k == want {
			found = true
		}
	}
	if !found {
		t.Errorf("collectEndpointTriples(cfg) = %v, want it to include the fallback-only triple %v", keys, want)
	}
}

func TestTestEndpoint_AnthropicSendsVersionHeader(t *testing.T) {
	ts := versionCheckingUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {anthropic-messages: %q}, api_key: k}
models:
  vm: {endpoints: {anthropic-messages: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "anthropic-messages", "p1", "m")
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status != StatusOK {
		t.Fatalf("status = %s, want ok (detail=%q) — anthropic-version must be sent", r.Status, r.Detail)
	}
}

// versionCheckingUpstream fails the probe (400, matching Anthropic's real
// error shape) if anthropic-version is missing -- the regression net for
// the missing-header bug: a lenient mock that ignores the header would
// otherwise pass even when vmr never sent it. Reply shape otherwise mirrors
// echoUpstream's (probe.Echoed is a protocol-agnostic substring search, so
// the exact reply envelope doesn't need to be Anthropic-shaped).
func versionCheckingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("anthropic-version") == "" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"anthropic-version header is required"}}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		reply := ""
		if err := json.Unmarshal(body, &req); err == nil && len(req.Messages) > 0 {
			content := req.Messages[len(req.Messages)-1].Content
			const prefix = "Reply with exactly this token and nothing else: "
			if i := strings.Index(content, prefix); i >= 0 {
				reply = content[i+len(prefix):]
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, reply)
	}))
}

// responsesEchoUpstream is echoUpstream's Responses-protocol counterpart:
// probe.ResponsesRequest sends a bare-string top-level "input" (no message
// array at all), so the nonce extraction reads that field directly instead
// of the last element of a "messages" array.
func responsesEchoUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Input string `json:"input"`
		}
		reply := ""
		if err := json.Unmarshal(body, &req); err == nil {
			const prefix = "Reply with exactly this token and nothing else: "
			if i := strings.Index(req.Input, prefix); i >= 0 {
				reply = req.Input[i+len(prefix):]
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"id":"resp_1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, reply)
	}))
}

// responsesShapeCheckingUpstream fails the probe (400) if it ever receives
// a "messages" key — the regression net for testEndpoint's dispatch bug:
// sending the Chat-Completions-shaped probe body to a Responses endpoint
// would otherwise go unnoticed (a well-behaved mock upstream might just
// ignore the unexpected "input" field and answer 200 anyway, which would
// pass even a broken dispatch).
func responsesShapeCheckingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"messages"`) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"missing required parameter: 'input'"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"resp_1","output":[]}`)
	}))
}

func TestTestEndpoint_ResponsesProtocolUsesResponsesShapedProbe(t *testing.T) {
	ts := responsesEchoUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-responses: %q}, api_key: k}
models:
  vm: {endpoints: {openai-responses: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "openai-responses", "p1", "m")
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status != StatusOK {
		t.Fatalf("status = %s, want ok (detail=%q)", r.Status, r.Detail)
	}
}

func TestTestEndpoint_ResponsesProtocolNeverSendsMessagesShape(t *testing.T) {
	ts := responsesShapeCheckingUpstream(t)
	defer ts.Close()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-responses: %q}, api_key: k}
models:
  vm: {endpoints: {openai-responses: [{providers: [p1], models: [m]}]}}
`, ts.URL)))
	if err != nil {
		t.Fatal(err)
	}
	ep := mkEndpoint(cfg, "openai-responses", "p1", "m")
	r := testEndpoint(context.Background(), cfg, ep, 5*time.Second)
	if r.Status == StatusFail {
		t.Fatalf("status = fail (detail=%q) — testEndpoint sent a Chat-Completions-shaped probe body to a Responses endpoint", r.Detail)
	}
}

// TestRun_DeveloperRoleIsPlainConnectivityFailure locks in the merged design
// end to end via Run: a missing role_map on an openai-completions endpoint
// surfaces as an ordinary "connect" phase failure — there is no separate
// phase or second request, "developer role doesn't work" simply IS
// "connectivity doesn't work" for that endpoint.
func TestRun_DeveloperRoleIsPlainConnectivityFailure(t *testing.T) {
	ts := roleRejectingUpstream(t)
	defer ts.Close()

	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q, anthropic-messages: %q}, api_key: k}
models:
  vm-openai: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
  vm-anthropic: {endpoints: {anthropic-messages: [{providers: [p1], models: [m]}]}}
`, ts.URL, ts.URL))

	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var connOpenAI, connAnthropic Result
	for _, r := range rep.Results {
		if r.Phase != "connect" {
			continue
		}
		if strings.HasPrefix(r.Target, "openai-completions:") {
			connOpenAI = r
		}
		if strings.HasPrefix(r.Target, "anthropic-messages:") {
			connAnthropic = r
		}
		if r.Phase == "role" {
			t.Errorf("got a %q phase result — the merged design has no separate role phase", r.Phase)
		}
	}
	if connOpenAI.Status != StatusFail {
		t.Errorf("openai-completions connect result = %+v, want fail (no role_map, provider rejects developer)", connOpenAI)
	}
	if !strings.Contains(connOpenAI.Detail, "role_map") {
		t.Errorf("openai-completions connect detail = %q, want a role_map hint", connOpenAI.Detail)
	}
	if connAnthropic.Status != StatusOK {
		t.Errorf("anthropic connect result = %+v, want ok (never probed with role \"developer\")", connAnthropic)
	}
	if n := rep.FailCount(); n == 0 {
		t.Error("FailCount() = 0, want > 0 (missing role_map should be a diagnosable failure)")
	}
}

// TestFormatSeconds locks in the single-unit rendering testEndpoint uses for
// every latency it reports, above and below the 1-second boundary where
// time.Duration.String() would otherwise switch from "141ms" to "1.068s".
func TestFormatSeconds(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{141 * time.Millisecond, "0.141s"},
		{7 * time.Millisecond, "0.007s"},
		{1068 * time.Millisecond, "1.068s"},
		{0, "0.000s"},
	}
	for _, tc := range cases {
		if got := formatSeconds(tc.d); got != tc.want {
			t.Errorf("formatSeconds(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestRun_FullReport(t *testing.T) {
	goodUp := echoUpstream(t)
	defer goodUp.Close()
	badUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"model not found"}`)
	}))
	defer badUp.Close()

	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: good, base_url: {openai-completions: %q}, api_key: k1}
  - {name: bad, base_url: {openai-completions: %q}, api_key: k2}
models:
  vm:
    endpoints:
      openai-completions:
        - {providers: [bad], models: [m], priority: 0}
        - {providers: [good], models: [m], priority: 1}
`, goodUp.URL, badUp.URL))

	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep == nil {
		t.Fatal("rep is nil")
	}

	var haveConfig, haveEnvGood, haveEnvBad, haveConnGood, haveConnBad bool
	var routeEntries []Result
	for _, r := range rep.Results {
		switch {
		case r.Phase == "config":
			haveConfig = true
			// "model(s)" alone is ambiguous with the real upstream models
			// named in the Connectivity/Routing sections just below it —
			// this count is virtual models (config.Models), so the label
			// must say so.
			if !strings.Contains(r.Detail, "virtual model(s)") {
				t.Errorf("config detail = %q, want it to say \"virtual model(s)\"", r.Detail)
			}
		case r.Phase == "env" && r.Target == "openai-completions:good":
			haveEnvGood = true
		case r.Phase == "env" && r.Target == "openai-completions:bad":
			haveEnvBad = true
		case r.Phase == "connect" && strings.Contains(r.Target, ":good:"):
			haveConnGood = true
			if r.Status != StatusOK {
				t.Errorf("good endpoint connect status = %s, want ok", r.Status)
			}
		case r.Phase == "connect" && strings.Contains(r.Target, ":bad:"):
			haveConnBad = true
			if r.Status != StatusFail {
				t.Errorf("bad endpoint connect status = %s, want fail", r.Status)
			}
		case r.Phase == "route":
			routeEntries = append(routeEntries, r)
		}
	}
	if !haveConfig || !haveEnvGood || !haveEnvBad || !haveConnGood || !haveConnBad {
		t.Fatalf("missing expected result rows: config=%v envGood=%v envBad=%v connGood=%v connBad=%v",
			haveConfig, haveEnvGood, haveEnvBad, haveConnGood, haveConnBad)
	}
	if len(routeEntries) != 2 {
		t.Fatalf("route entries = %d, want 2", len(routeEntries))
	}
	// priority 0 (bad) sorts first; its connectivity failure must be
	// reflected in the route preview even though diagnose never touches a
	// live health registry.
	if !strings.Contains(routeEntries[0].Target, "p=0. bad:m") {
		t.Errorf("first route entry = %+v, want priority-0 (bad) endpoint first", routeEntries[0])
	}
	if routeEntries[0].Group != "vm [openai-completions]" || routeEntries[1].Group != "vm [openai-completions]" {
		t.Errorf("route entries should share Group %q: got %q, %q", "vm [openai-completions]", routeEntries[0].Group, routeEntries[1].Group)
	}
	if routeEntries[0].Status != StatusFail {
		t.Errorf("route entry for the failing endpoint = %+v, want fail", routeEntries[0])
	}
	if routeEntries[1].Status != StatusOK {
		t.Errorf("route entry for the healthy endpoint = %+v, want ok", routeEntries[1])
	}
	if got := rep.FailCount(); got == 0 {
		t.Errorf("FailCount() = %d, want > 0 (bad endpoint should count)", got)
	}

	table := FormatTable(rep)
	if !strings.Contains(table, "Summary:") {
		t.Errorf("FormatTable output missing summary line: %q", table)
	}
}

// TestRun_ConnectivityResultsSortedByProviderThenModel locks in the fix for
// scattered connectivity output: the old order fell out of iterating
// virtual models (alphabetical by *model* name), so two endpoints on the
// same provider landed apart whenever a different, alphabetically-earlier
// model referenced one of them first. Phase 3 results must instead sort by
// (protocol, provider, model) — every "alpha" endpoint adjacent, regardless
// of which virtual model declared it or in what order.
func TestRun_ConnectivityResultsSortedByProviderThenModel(t *testing.T) {
	up := echoUpstream(t)
	defer up.Close()
	// vm-a (alphabetically first) references zulu before alpha; vm-z (last)
	// references alpha's second model. A model-iteration order would emit
	// zulu/m1, alpha/m2 (from vm-a) then alpha/m1 (from vm-z) — alpha's two
	// endpoints split apart. Provider-sorted order must not do that.
	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: zulu, base_url: {openai-completions: %[1]q}, api_key: k1}
  - {name: alpha, base_url: {openai-completions: %[1]q}, api_key: k2}
models:
  vm-a: {endpoints: {openai-completions: [{providers: [zulu], models: [m1]}, {providers: [alpha], models: [m2]}]}}
  vm-z: {endpoints: {openai-completions: [{providers: [alpha], models: [m1]}]}}
`, up.URL))

	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var targets []string
	for _, r := range rep.Results {
		if r.Phase == "connect" {
			targets = append(targets, r.Target)
		}
	}
	got := strings.Join(targets, ",")
	want := "openai-completions:alpha:m1,openai-completions:alpha:m2,openai-completions:zulu:m1"
	if got != want {
		t.Errorf("connect targets = %q, want %q (provider-sorted, same provider's endpoints adjacent)", got, want)
	}
}

// TestRun_MultiProviderEntry_TestsEveryNamedProvider pins that a
// multi-provider entry gets a connectivity check for each named provider,
// not just the first.
func TestRun_MultiProviderEntry_TestsEveryNamedProvider(t *testing.T) {
	up := echoUpstream(t)
	defer up.Close()
	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %[1]q}, api_key: k1}
  - {name: p2, base_url: {openai-completions: %[1]q}, api_key: k2}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1, p2], models: [m]}]}}
`, up.URL))

	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var targets []string
	for _, r := range rep.Results {
		if r.Phase == "connect" {
			targets = append(targets, r.Target)
		}
	}
	got := strings.Join(targets, ",")
	want := "openai-completions:p1:m,openai-completions:p2:m"
	if got != want {
		t.Errorf("connect targets = %q, want %q (both providers on the shared entry must be tested)", got, want)
	}
}

// TestRun_ChecksRunConcurrently locks in the fix for the worst-case-latency
// problem: several slow providers must not each be waited out sequentially.
// Phase 2 never sends an HTTP request (DNS + TLS-if-https only, and these
// providers are plain http:// so not even TLS), so only Phase 3's real
// request hits the slow handler — with N=6 endpoints each taking 300ms,
// sequential Phase 3 would take at least N*300ms=1.8s; concurrent execution
// (checkConcurrency covers all 6 at once) should finish in well under half
// that.
func TestRun_ChecksRunConcurrently(t *testing.T) {
	const (
		delay = 300 * time.Millisecond
		n     = 6
	)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		fmt.Fprint(w, `{}`)
	}))
	defer slow.Close()

	var providers strings.Builder
	var models strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&providers, "  - {name: p%d, base_url: {openai-completions: %q}, api_key: k}\n", i, slow.URL)
		fmt.Fprintf(&models, "  vm%d: {endpoints: {openai-completions: [{providers: [p%d], models: [m]}]}}\n", i, i)
	}
	cfgPath := writeConfig(t, fmt.Sprintf("listen: 127.0.0.1:0\nproviders:\n%s\nmodels:\n%s", providers.String(), models.String()))

	start := time.Now()
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := rep.FailCount(); got != 0 {
		t.Errorf("FailCount() = %d, want 0 (all providers respond, just slowly)", got)
	}
	// Sequential Phase 3 alone would take at least n*delay=1.8s; concurrent
	// execution should land well under half of that.
	if want := n * delay / 2; elapsed >= want {
		t.Errorf("elapsed = %s, want under %s (checks should run concurrently, sequential worst case is %s)", elapsed, want, n*delay)
	}
}

func TestRun_NoTestRoutingSkipsConnectivity(t *testing.T) {
	cfgPath := writeConfig(t, `
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: "http://127.0.0.1:1/unreachable"}, api_key: k}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`)
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: false})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, r := range rep.Results {
		if r.Phase == "connect" {
			t.Errorf("connect phase should be skipped, got %+v", r)
		}
	}
	// The route preview should still appear, just without any annotation.
	var sawRoute bool
	for _, r := range rep.Results {
		if r.Phase == "route" {
			sawRoute = true
			if r.Status != StatusOK {
				t.Errorf("route entry without a connectivity test should default to ok, got %+v", r)
			}
		}
	}
	if !sawRoute {
		t.Error("expected at least one route entry")
	}
}

// TestRun_ConsistencyIssuesSkipEnvAndConnect locks in the check-gates-
// diagnose wiring: a config that's structurally valid (BuildSnapshot
// succeeds) but fails config.Check (here: a missing api_key on a PUBLIC
// provider — an empty key on a loopback/private upstream is only a warning)
// must skip both Phase 2 (env) and Phase 3 (connect) — real network I/O —
// entirely, surfacing the issue as its own "check" phase result instead,
// while the static route preview (no network) still renders.
func TestRun_ConsistencyIssuesSkipEnvAndConnect(t *testing.T) {
	cfgPath := writeConfig(t, `
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: "http://provider.invalid:1/unreachable"}, api_key: ""}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`)
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var sawCheck, sawRoute bool
	for _, r := range rep.Results {
		switch r.Phase {
		case "env", "connect":
			t.Errorf("%s phase should be skipped when config.Check finds issues, got %+v", r.Phase, r)
		case "check":
			sawCheck = true
			if r.Status != StatusFail {
				t.Errorf("check result should be StatusFail, got %+v", r)
			}
		case "route":
			sawRoute = true
		}
	}
	if !sawCheck {
		t.Error("expected a check phase result for the missing api_key")
	}
	if !sawRoute {
		t.Error("expected the static route preview to still render")
	}
	if n := rep.FailCount(); n == 0 {
		t.Error("FailCount() should be > 0 so cmdDiagnose exits non-zero")
	}
}

// TestRun_WarningOnlyConsistencyIssueDoesNotSkipEnvAndConnect is the
// negative counterpart to TestRun_ConsistencyIssuesSkipEnvAndConnect: a
// config that only trips a SeverityWarning check (here, config.checkListenExposure
// — a non-loopback listen with no api_keys, which is a risk worth flagging
// but not a broken config) must NOT skip Phase 2/3. Regression test for a
// real bug where checkListenExposure's addition made every such config
// silently skip real connectivity testing — first reported after `vmr
// diagnose` unexpectedly refused to dial out for an otherwise-valid config.
func TestRun_WarningOnlyConsistencyIssueDoesNotSkipEnvAndConnect(t *testing.T) {
	cfgPath := writeConfig(t, `
listen: 0.0.0.0:0
providers:
  - {name: p1, base_url: {openai-completions: "http://127.0.0.1:1/unreachable"}, api_key: k1}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`)
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var sawCheck, sawEnv bool
	for _, r := range rep.Results {
		switch r.Phase {
		case "check":
			sawCheck = true
			if r.Status != StatusWarn {
				t.Errorf("check result for a warning-severity issue should be StatusWarn, got %+v", r)
			}
		case "env":
			sawEnv = true
		}
	}
	if !sawCheck {
		t.Error("expected a check phase result for the non-loopback listen with no api_keys")
	}
	if !sawEnv {
		t.Error("Phase 2 (env) should NOT be skipped for a warning-only consistency issue")
	}
}

func TestRun_BadConfigReturnsNilReport(t *testing.T) {
	cfgPath := writeConfig(t, "not: [valid, config")
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath})
	if err == nil {
		t.Fatal("expected an error for invalid config")
	}
	if rep != nil {
		t.Errorf("rep = %+v, want nil on config failure", rep)
	}
}

// TestSnippetRuneSafe: provider error bodies are frequently Chinese; the
// 120-byte cut must land on a rune boundary, never mid-character.
func TestSnippetRuneSafe(t *testing.T) {
	body := []byte(strings.Repeat("错", 100)) // 300 bytes of 3-byte runes
	got := snippet(body)
	if !utf8.ValidString(got) {
		t.Errorf("snippet produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("long body must be truncated with an ellipsis: %q", got)
	}
	if short := snippet([]byte("plain")); short != "plain" {
		t.Errorf("short body must pass through: %q", short)
	}
}

// TestFormatTable_GroupedFixedWidth locks in the layout FormatTable produces:
// one section per phase (blank line separated, human-readable title instead
// of the bare phase string), route entries sub-grouped and indented under
// their Group header, and target columns padded to that section's own
// longest entry so status/detail line up. RanAt is only ever time.Now()
// (never a persisted, foreign-offset value read back later — see its own
// doc comment), but the summary line still goes through fmtutil.DisplayZone
// like every other timestamp render in this codebase, for the same
// grep-ability/consistency reason, not because a skew is actually possible
// here; DisplayZone is pinned to a non-UTC zone so this assertion actually
// proves the conversion happens rather than coincidentally matching input.
func TestFormatTable_GroupedFixedWidth(t *testing.T) {
	origZone := fmtutil.DisplayZone
	fmtutil.DisplayZone = time.FixedZone("TEST+05:00", 5*3600)
	defer func() { fmtutil.DisplayZone = origZone }()

	ranAt := time.Date(2026, 7, 19, 10, 42, 7, 0, time.UTC)
	rep := &Report{RanAt: ranAt, Results: []Result{
		{Phase: "config", Target: "config.yaml", Status: StatusOK, Detail: "1 provider(s), 1 model(s)"},
		{Phase: "env", Target: "openai-completions:short", Status: StatusOK, Detail: "dns:ok api_key:set"},
		{Phase: "env", Target: "openai-completions:a-much-longer-name", Status: StatusFail, Detail: "dns:FAIL"},
		{Phase: "route", Group: "agent [openai-completions]", Target: "1. p1/m1", Status: StatusOK},
		{Phase: "route", Group: "agent [openai-completions]", Target: "2. p2/a-longer-model-name", Status: StatusFail, Detail: "connectivity test: boom"},
		{Phase: "route", Group: "coding [openai-completions]", Target: "1. p3/m3", Status: StatusOK},
	}}
	table := FormatTable(rep)
	lines := strings.Split(strings.TrimRight(table, "\n"), "\n")

	rule := strings.Repeat("=", 50)
	wantPrefix := []string{
		"", // blank line separates the Result heading from whatever printed before it (e.g. live progress narration)
		rule,
		"Result",
		rule,
		"Config", // no blank line here: Config, like every other section, opens immediately under its title
		"  config.yaml  ok    1 provider(s), 1 model(s)",
		"",
		"Environment",
	}
	for i, want := range wantPrefix {
		if lines[i] != want {
			t.Errorf("line %d = %q, want %q", i, lines[i], want)
		}
	}

	// Both env rows must align: same target-column width within the
	// section, computed from "openai-completions:a-much-longer-name" (36 chars).
	envShort := lines[8]
	envLong := lines[9]
	if envShort != "  openai-completions:short               ok    dns:ok api_key:set" {
		t.Errorf("env short row not padded to the section's longest target: %q", envShort)
	}
	if envLong != "  openai-completions:a-much-longer-name  fail  dns:FAIL" {
		t.Errorf("env long row: %q", envLong)
	}

	if !strings.Contains(table, "\n\nRouting\n  agent [openai-completions]\n") {
		t.Errorf("route section must open with a blank line, the phase title, then the first Group header: %q", table)
	}
	if !strings.Contains(table, "    1. p1/m1") || !strings.Contains(table, "    2. p2/a-longer-model-name") {
		t.Errorf("route rows under a Group must be indented one level deeper than ungrouped rows: %q", table)
	}
	if !strings.Contains(table, "  coding [openai-completions]\n    1. p3/m3") {
		t.Errorf("a Group change must print a new sub-header: %q", table)
	}
	if strings.Count(table, "agent [openai-completions]") != 1 {
		t.Errorf("a Group header must print once, not once per row: %q", table)
	}
	if !strings.HasSuffix(table, "Summary: 4 ok, 0 warn, 2 fail (2026-07-19 15:42:07)\n") {
		t.Errorf("summary line must report ok/warn/fail counts and RanAt converted through fmtutil.DisplayZone (10:42:07 UTC -> 15:42:07 at TEST+05:00): %q", table)
	}
}

// TestRun_ProgressReportsPerCheck verifies Options.Progress gets a header
// line before each concurrent phase plus one line per completed check, and
// that a nil Progress (the default) produces no output at all — nothing
// about Run's returned Report should depend on whether Progress is set.
func TestRun_ProgressReportsPerCheck(t *testing.T) {
	up := echoUpstream(t)
	defer up.Close()
	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k1}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`, up.URL))

	var progress strings.Builder
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second, Progress: &progress})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	out := progress.String()
	rule := strings.Repeat("=", 50)
	wantTitle := rule + "\nvmr diagnose\n" + rule + "\n"
	if !strings.HasPrefix(out, wantTitle) {
		t.Errorf("progress must open with a rule-bracketed title: got %q, want prefix %q", out, wantTitle)
	}
	if strings.Contains(out, "Config") {
		t.Errorf("config load is synchronous and already resolved by the time there's anything to narrate — it must not get its own progress line: %q", out)
	}
	// The config Result itself (not narrated, but still part of the
	// Report) must carry the resolved absolute path and come first.
	if rep.Results[0].Phase != "config" {
		t.Fatalf("first result phase = %q, want config", rep.Results[0].Phase)
	}
	absCfgPath, _ := filepath.Abs(cfgPath)
	if rep.Results[0].Target != absCfgPath {
		t.Errorf("config result target = %q, want absolute path %q", rep.Results[0].Target, absCfgPath)
	}
	if !strings.Contains(out, "Environment: checking 1 provider(s)") {
		t.Errorf("missing environment phase header: %q", out)
	}
	if !strings.Contains(out, "  Done  openai-completions:p1\n") {
		t.Errorf("a successful per-check progress line must read Done, not ok: %q", out)
	}
	if !strings.Contains(out, "Connectivity: probing 1 endpoint(s)") {
		t.Errorf("missing connectivity phase header: %q", out)
	}
	if !strings.Contains(out, "  Done  openai-completions:p1:m\n") {
		t.Errorf("missing per-check connectivity progress line: %q", out)
	}

	// Progress is purely observational: a nil Progress must produce the
	// identical Report (same data, just no narration written anywhere).
	repSilent, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Run (no progress): %v", err)
	}
	if len(repSilent.Results) != len(rep.Results) {
		t.Errorf("result count differs with Progress unset: %d vs %d", len(repSilent.Results), len(rep.Results))
	}
}

// TestRun_ProviderFilter_NarrowsEveryPhase: with -provider p1, a broken
// neighbour (p2: missing api_key on a public host, a SeverityError) neither
// gates the network phases nor fails the run, and no phase reports p2. p1's
// one (protocol, provider, model) triple is shared by two virtual models
// and must still be probed exactly once.
func TestRun_ProviderFilter_NarrowsEveryPhase(t *testing.T) {
	ts := echoUpstream(t)
	defer ts.Close()
	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: %q}, api_key: k1}
  - {name: p2, base_url: {openai-completions: "http://provider.invalid:1/unreachable"}, api_key: ""}
models:
  vm1: {endpoints: {openai-completions: [{providers: [p1, p2], models: [m]}]}}
  vm2: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
  vm3: {endpoints: {openai-completions: [{providers: [p2], models: [m]}]}}
`, ts.URL))
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second, Providers: []string{"p1"}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	count := map[string]int{}
	groups := map[string]bool{}
	for _, r := range rep.Results {
		count[r.Phase]++
		if r.Phase != "config" && strings.Contains(r.Target, "p2") {
			t.Errorf("filtered-out provider p2 still reported: %+v", r)
		}
		if r.Phase == "route" {
			groups[r.Group] = true
		}
	}
	if count["env"] != 1 {
		t.Errorf("env results = %d, want 1 (p1 only)", count["env"])
	}
	if count["connect"] != 1 {
		t.Errorf("connect results = %d, want 1 (p1:m shared by vm1/vm2 probed once)", count["connect"])
	}
	if count["route"] != 2 || groups[fmtutil.ModelLabel("vm3", "openai-completions")] {
		t.Errorf("route rows = %d groups=%v, want p1's two rows and no vm3 group", count["route"], groups)
	}
	if n := rep.FailCount(); n != 0 {
		t.Errorf("FailCount() = %d, want 0 — p2's issue is out of scope\n%s", n, FormatTable(rep))
	}
}

// TestRun_ProviderFilter_GroupNameSelectsEveryKey: an api_keys group name
// selects all its expanded "<group>-<label>" entries; one expanded name
// selects just that key.
func TestRun_ProviderFilter_GroupNameSelectsEveryKey(t *testing.T) {
	ts := echoUpstream(t)
	defer ts.Close()
	cfgPath := writeConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:0
providers:
  - name: grp
    base_url: {openai-completions: %q}
    api_keys:
      a: sk-aaaaaaaaaaaaaaaa
      b: sk-bbbbbbbbbbbbbbbb
  - {name: other, base_url: {openai-completions: %q}, api_key: k1}
models:
  vm: {endpoints: {openai-completions: [{providers: [grp, other], models: [m]}]}}
`, ts.URL, ts.URL))
	connects := func(names ...string) []string {
		rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, TestRouting: true, TestTimeout: 5 * time.Second, Providers: names})
		if err != nil {
			t.Fatalf("Run(%v): %v", names, err)
		}
		var got []string
		for _, r := range rep.Results {
			if r.Phase == "connect" {
				got = append(got, r.Target)
			}
		}
		return got
	}
	if got := connects("grp"); len(got) != 2 {
		t.Errorf("group name: connect targets = %v, want both grp-a and grp-b", got)
	}
	if got := connects("grp-a"); len(got) != 1 || !strings.Contains(got[0], "grp-a") {
		t.Errorf("expanded name: connect targets = %v, want grp-a only", got)
	}
	if got := connects("grp-b", "other"); len(got) != 2 {
		t.Errorf("comma list: connect targets = %v, want grp-b and other", got)
	}
}

func TestRun_ProviderFilter_UnknownNameErrors(t *testing.T) {
	cfgPath := writeConfig(t, `
listen: 127.0.0.1:0
providers:
  - {name: p1, base_url: {openai-completions: "http://127.0.0.1:1"}, api_key: k1}
models:
  vm: {endpoints: {openai-completions: [{providers: [p1], models: [m]}]}}
`)
	rep, err := Run(context.Background(), Options{ConfigPath: cfgPath, Providers: []string{"nope"}})
	if rep != nil || err == nil || !strings.Contains(err.Error(), `"nope"`) || !strings.Contains(err.Error(), "p1") {
		t.Errorf("Run with unknown provider: rep=%v err=%v, want nil report and an error naming it and the known ones", rep, err)
	}
}
