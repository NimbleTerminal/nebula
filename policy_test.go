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

	"nimbleterminal.dev/nebula/internal/nodegraph"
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
