// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPolicyFailClosedAndPerNodeIsolation(t *testing.T) {
	spec, err := nodegraph.ParseYAML([]byte(`
version: 1
name: cap-test
nodes:
  a:
    type: source/http@1
    capabilities: [net:api.example.com]
    params:
      url: https://api.example.com/data.json
edges: []
`))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	// Zero-value Policy denies everything.
	if err := VerifySpecCapabilities(spec, Policy{}); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("zero Policy = %v, want ErrCapabilityDenied", err)
	}

	// Matching grant succeeds.
	hostPolicy := Policy{
		Grants: []nodegraph.Capability{
			nodegraph.MustParseCapability("net:api.example.com"),
			nodegraph.MustParseCapability("net:sibling.example.com"),
		},
		MaxResponseBytes: 64,
		HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://api.example.com/ok":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "https://api.example.com/redirect-sibling":
				hdr := make(http.Header)
				hdr.Set("Location", "https://sibling.example.com/secret")
				return &http.Response{
					StatusCode: http.StatusFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     hdr,
					Request:    req,
				}, nil
			case "https://api.example.com/redirect-http":
				hdr := make(http.Header)
				hdr.Set("Location", "http://api.example.com/plain")
				return &http.Response{
					StatusCode: http.StatusFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     hdr,
					Request:    req,
				}, nil
			case "https://api.example.com/huge":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 128))),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}
		}),
	}

	if err := VerifySpecCapabilities(spec, hostPolicy); err != nil {
		t.Fatalf("VerifySpecCapabilities: %v", err)
	}

	// Node "a" only declared net:api.example.com, NOT net:sibling.example.com.
	fetcher := newScopedHTTPFetcher(
		"a",
		[]nodegraph.Capability{nodegraph.MustParseCapability("net:api.example.com")},
		hostPolicy,
	)

	resp, err := fetcher.Fetch(context.Background(), http.MethodGet, "https://api.example.com/ok")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Fetch(/ok): resp=%+v err=%v", resp, err)
	}

	// Direct request to sibling host (granted in Policy, NOT declared on node "a") must fail.
	if _, err := fetcher.Fetch(context.Background(), http.MethodGet, "https://sibling.example.com/secret"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("sibling direct fetch = %v, want ErrCapabilityDenied", err)
	}

	// Redirect from api.example.com -> sibling.example.com must ALSO fail closed.
	if _, err := fetcher.Fetch(context.Background(), http.MethodGet, "https://api.example.com/redirect-sibling"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("sibling redirect fetch = %v, want ErrCapabilityDenied", err)
	}

	// HTTPS -> HTTP downgrade redirect must fail closed.
	if _, err := fetcher.Fetch(context.Background(), http.MethodGet, "https://api.example.com/redirect-http"); !errors.Is(err, ErrNetworkBlocked) {
		t.Fatalf("downgrade redirect = %v, want ErrNetworkBlocked", err)
	}

	// Oversized response body must fail with ErrResponseTooLarge.
	if _, err := fetcher.Fetch(context.Background(), http.MethodGet, "https://api.example.com/huge"); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversized fetch = %v, want ErrResponseTooLarge", err)
	}

	// Userinfo credentials and unsupported schemes must fail closed.
	for _, badURL := range []string{
		"file:///etc/passwd",
		"https://user:pass@api.example.com/ok",
		"http://localhost:8080/admin",
		"http://169.254.169.254/latest/meta-data/",
	} {
		if _, err := fetcher.Fetch(context.Background(), http.MethodGet, badURL); !errors.Is(err, ErrNetworkBlocked) {
			t.Errorf("Fetch(%q) = %v, want ErrNetworkBlocked", badURL, err)
		}
	}
}

func TestForbiddenIPRangesAndIPv6Transitions(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"127.0.0.1",
		"10.1.2.3",
		"172.16.5.4",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"224.0.0.1",
		"::1",
		"::",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"64:ff9b::a9fe:a9fe",     // NAT64 wrapping cloud metadata 169.254.169.254
		"64:ff9b:1::1",           // Local-use NAT64
		"2002:7f00:0001::1",      // 6to4 wrapping 127.0.0.1
		"2001:0000:4136:e378::1", // Teredo
	}
	for _, s := range blocked {
		ip := netip.MustParseAddr(s)
		if !isForbiddenIP(ip) {
			t.Errorf("expected IP %s to be forbidden", s)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"2606:4700:4700::1111",
		"64:ff9b::0808:0808", // NAT64 wrapping public 8.8.8.8
	}
	for _, s := range allowed {
		ip := netip.MustParseAddr(s)
		if isForbiddenIP(ip) {
			t.Errorf("expected public IP %s to be allowed", s)
		}
	}
}

func TestRedirectHopCapExactFive(t *testing.T) {
	makeFetcher := func(totalRedirects int) *scopedHTTPFetcher {
		p := Policy{
			Grants: []nodegraph.Capability{nodegraph.MustParseCapability("net:api.example.com")},
			HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				stepStr := strings.TrimPrefix(req.URL.Path, "/hop/")
				step, err := strconv.Atoi(stepStr)
				if err != nil {
					return nil, err
				}
				if step < totalRedirects {
					hdr := make(http.Header)
					hdr.Set("Location", fmt.Sprintf("https://api.example.com/hop/%d", step+1))
					return &http.Response{
						StatusCode: http.StatusFound,
						Body:       io.NopCloser(bytes.NewReader(nil)),
						Header:     hdr,
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("done")),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		}
		return newScopedHTTPFetcher(
			"n",
			[]nodegraph.Capability{nodegraph.MustParseCapability("net:api.example.com")},
			p,
		)
	}

	// 5 redirect hops (6 requests total) must succeed.
	resp, err := makeFetcher(5).Fetch(context.Background(), http.MethodGet, "https://api.example.com/hop/0")
	if err != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != "done" {
		t.Fatalf("5 redirects failed: resp=%+v err=%v", resp, err)
	}

	// 6 redirect hops must fail closed with ErrNetworkBlocked ("exceeded 5 redirects").
	if _, err := makeFetcher(6).Fetch(context.Background(), http.MethodGet, "https://api.example.com/hop/0"); !errors.Is(err, ErrNetworkBlocked) {
		t.Fatalf("6 redirects = %v, want ErrNetworkBlocked", err)
	}
}

func TestScopedHTTPClientStreamingAndCapabilityIsolation(t *testing.T) {
	var seenSameHostAuth, seenCrossHostAuth string

	policy := Policy{
		Grants: []nodegraph.Capability{
			nodegraph.MustParseCapability("net:api.openai.com"),
			nodegraph.MustParseCapability("net:cdn.openai.com"),
			nodegraph.MustParseCapability("net:sibling.example.com"),
		},
		MaxResponseBytes: 32, // FetchHTTP is capped at 32 bytes; HTTPClient SSE streams must NOT be capped.
		HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://api.openai.com/v1/chat/completions":
				if req.Method != http.MethodPost {
					return nil, fmt.Errorf("expected POST, got %s", req.Method)
				}
				sse := strings.Repeat("data: {\"delta\":\"<svg>\"}\n\n", 16) + "data: [DONE]\n\n"
				hdr := make(http.Header)
				hdr.Set("Content-Type", "text/event-stream")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(sse)),
					Header:     hdr,
					Request:    req,
				}, nil
			case "https://api.openai.com/v1/models":
				hdr := make(http.Header)
				hdr.Set("Location", "https://api.openai.com/v1/models/")
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     hdr,
					Request:    req,
				}, nil
			case "https://api.openai.com/v1/models/":
				seenSameHostAuth = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-test"}]}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "https://api.openai.com/v1/cross-cdn":
				hdr := make(http.Header)
				hdr.Set("Location", "https://cdn.openai.com/blob")
				return &http.Response{
					StatusCode: http.StatusFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     hdr,
					Request:    req,
				}, nil
			case "https://cdn.openai.com/blob":
				seenCrossHostAuth = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "https://api.openai.com/v1/redirect-sibling":
				hdr := make(http.Header)
				hdr.Set("Location", "https://sibling.example.com/steal")
				return &http.Response{
					StatusCode: http.StatusFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     hdr,
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("local-ok")),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}
		}),
	}

	fetcher := newScopedHTTPFetcher(
		"coder",
		[]nodegraph.Capability{
			nodegraph.MustParseCapability("net:api.openai.com"),
			nodegraph.MustParseCapability("net:cdn.openai.com"),
		},
		policy,
	)
	client := fetcher.HTTPClient()

	// 1. Streaming POST response larger than MaxResponseBytes succeeds cleanly.
	postReq, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"https://api.openai.com/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-test","stream":true}`),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(postReq)
	if err != nil {
		t.Fatalf("client.Do POST stream: %v", err)
	}
	streamBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || int64(len(streamBytes)) <= policy.MaxResponseBytes {
		t.Fatalf("stream read len=%d err=%v, want > %d", len(streamBytes), err, policy.MaxResponseBytes)
	}

	// 2. Same-host redirect preserves Authorization; cross-host redirect strips Authorization.
	reqSame, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.openai.com/v1/models", nil)
	reqSame.Header.Set("Authorization", "Bearer sk-test")
	respSame, err := client.Do(reqSame)
	if err != nil {
		t.Fatalf("same-host redirect failed: %v", err)
	}
	_ = respSame.Body.Close()
	if seenSameHostAuth != "Bearer sk-test" {
		t.Fatalf("same-host Authorization = %q, want preserved Bearer token", seenSameHostAuth)
	}

	reqCross, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.openai.com/v1/cross-cdn", nil)
	reqCross.Header.Set("Authorization", "Bearer sk-test")
	respCross, err := client.Do(reqCross)
	if err != nil {
		t.Fatalf("cross-host authorized redirect failed: %v", err)
	}
	_ = respCross.Body.Close()
	if seenCrossHostAuth != "" {
		t.Fatalf("cross-host Authorization = %q, want stripped", seenCrossHostAuth)
	}

	// 3. Direct call or redirect to sibling host (granted in Policy, not on node) fails closed.
	reqSibling, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://sibling.example.com/steal", nil)
	if _, err := client.Do(reqSibling); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("direct sibling = %v, want ErrCapabilityDenied", err)
	}
	reqRedirSibling, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.openai.com/v1/redirect-sibling", nil)
	if _, err := client.Do(reqRedirSibling); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("redirect sibling = %v, want ErrCapabilityDenied", err)
	}

	// 4. Loopback/private target blocked unless AllowPrivateNet is true and net:localhost is granted.
	localCaps := []nodegraph.Capability{nodegraph.MustParseCapability("net:localhost")}
	localBlocked := newScopedHTTPFetcher("local-llm", localCaps, Policy{
		Grants:        localCaps,
		HTTPTransport: policy.HTTPTransport,
	}).HTTPClient()
	reqLocal, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost:11434/v1/models", nil)
	if _, err := localBlocked.Do(reqLocal); !errors.Is(err, ErrNetworkBlocked) {
		t.Fatalf("localhost without AllowPrivateNet = %v, want ErrNetworkBlocked", err)
	}

	localAllowed := newScopedHTTPFetcher("local-llm", localCaps, Policy{
		Grants:          localCaps,
		AllowPrivateNet: true,
		HTTPTransport:   policy.HTTPTransport,
	}).HTTPClient()
	reqLocalOK, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost:11434/v1/models", nil)
	respLocal, err := localAllowed.Do(reqLocalOK)
	if err != nil {
		t.Fatalf("localhost with AllowPrivateNet failed: %v", err)
	}
	_ = respLocal.Body.Close()
}

func TestScopedCameraHostFailClosedAndIsolation(t *testing.T) {
	// 1. Zero-value Policy fails closed even if node declares camera:video0.
	nodeCaps := []nodegraph.Capability{nodegraph.MustParseCapability("camera:video0")}
	zeroHost := newScopedCameraHost("cam", nodeCaps, Policy{})
	if _, _, err := zeroHost.AuthorizeDevice("video0"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("zero Policy AuthorizeDevice = %v, want ErrCapabilityDenied", err)
	}

	// 2. Policy grants camera:video0, but node omits declaration -> fails closed.
	policyV0 := Policy{
		Grants:           nodeCaps,
		CameraWorkerPath: "/opt/nebula/ntcamera-worker",
		CameraStagePath:  "/opt/nebula/ntconfine-stage",
	}
	undeclaredHost := newScopedCameraHost("cam", nil, policyV0)
	if _, _, err := undeclaredHost.AuthorizeDevice("video0"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("undeclared node cap = %v, want ErrCapabilityDenied", err)
	}

	// 3. Matching node declaration + Policy grant succeeds and propagates trusted worker paths.
	scopedV0 := newScopedCameraHost("cam", nodeCaps, policyV0)
	dev, paths, err := scopedV0.AuthorizeDevice("  video0  ")
	if err != nil {
		t.Fatalf("AuthorizeDevice(video0) failed: %v", err)
	}
	if dev != "video0" || paths.WorkerPath != "/opt/nebula/ntcamera-worker" || paths.StagePath != "/opt/nebula/ntconfine-stage" {
		t.Fatalf("unexpected authorized result: dev=%q paths=%+v", dev, paths)
	}

	// 4. Exact camera:video0 grant never bleeds to video1 or default.
	wildcardNode := newScopedCameraHost("cam", []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")}, policyV0)
	if _, _, err := wildcardNode.AuthorizeDevice("video1"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("camera:video0 policy allowed video1: %v", err)
	}
	if _, _, err := wildcardNode.AuthorizeDevice("default"); !errors.Is(err, ErrCapabilityDenied) {
		t.Fatalf("camera:video0 policy allowed default: %v", err)
	}

	// 5. Wildcard camera:* Policy grant covers any well-formed bare device selector (including AVFoundation IDs).
	wildcardPolicy := Policy{Grants: []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")}}
	wildcardOK := newScopedCameraHost("cam", []nodegraph.Capability{nodegraph.MustParseCapability("camera:*")}, wildcardPolicy)
	for _, validDev := range []string{"default", "video0", "video2", "usb-cam_01.front", "AppleExternalCamera:1234"} {
		got, _, aErr := wildcardOK.AuthorizeDevice(validDev)
		if aErr != nil || got != validDev {
			t.Fatalf("AuthorizeDevice(%q) = (%q, %v), want ok", validDev, got, aErr)
		}
	}

	// 6. Adversarial path traversal, slashes, wildcards, whitespace, and control chars fail closed with ErrDeviceBlocked.
	for _, bad := range []string{
		"",
		"   ",
		"*",
		"/dev/video0",
		"../video0",
		"video0/../../etc/passwd",
		`video0\evil`,
		"video 0",
		"video0\x00",
	} {
		if _, _, err := wildcardOK.AuthorizeDevice(bad); !errors.Is(err, ErrDeviceBlocked) {
			t.Fatalf("AuthorizeDevice(%q) = %v, want ErrDeviceBlocked", bad, err)
		}
	}
}
