// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// Default network safety bounds for capability-scoped host HTTP fetches.
const (
	DefaultMaxResponseBytes int64 = 4 << 20 // 4 MiB
	DefaultRequestTimeout         = 15 * time.Second
	defaultMaxRedirects           = 5
)

// Sentinel errors for host capability policy and scoped I/O.
var (
	ErrCapabilityDenied = errors.New("nebula: capability denied by host policy")
	ErrNetworkBlocked   = errors.New("nebula: network target blocked by policy")
	ErrPathBlocked      = errors.New("nebula: filesystem target blocked by policy")
	ErrDeviceBlocked    = errors.New("nebula: camera device blocked by policy")
	ErrAudioBlocked     = errors.New("nebula: audio device blocked by policy")
	ErrResponseTooLarge = errors.New("nebula: HTTP response exceeds byte limit")
)

// GPUBackendMode controls how Nebula selects between hardware WebGPU and
// deterministic CPU software execution when the "gpu" capability is granted.
type GPUBackendMode string

const (
	// GPUBackendAuto (default when empty) initializes a real WebGPU adapter via
	// ntgpuimage / gogpu/wgpu when available and transparently falls back to
	// deterministic CPU execution when no WebGPU adapter is present.
	GPUBackendAuto GPUBackendMode = "auto"

	// GPUBackendWGPU requires a real WebGPU adapter and fails if none is available.
	GPUBackendWGPU GPUBackendMode = "wgpu"

	// GPUBackendSoftware forces deterministic CPU software execution without
	// opening a WebGPU adapter.
	GPUBackendSoftware GPUBackendMode = "software"
)

// ParseGPUBackendMode parses "auto" (or ""), "wgpu", or "software".
func ParseGPUBackendMode(raw string) (GPUBackendMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return GPUBackendAuto, nil
	case "wgpu", "webgpu":
		return GPUBackendWGPU, nil
	case "software", "cpu":
		return GPUBackendSoftware, nil
	default:
		return "", fmt.Errorf("nebula: invalid GPU backend mode %q (expected auto, wgpu, or software)", raw)
	}
}

// Effective returns the normalized GPUBackendMode, defaulting "" to GPUBackendAuto.
func (m GPUBackendMode) Effective() GPUBackendMode {
	switch m {
	case GPUBackendWGPU:
		return GPUBackendWGPU
	case GPUBackendSoftware:
		return GPUBackendSoftware
	default:
		return GPUBackendAuto
	}
}

// Policy configures the host-granted capabilities and I/O safety bounds for a
// Nebula Engine instance.
//
// Zero-value Policy fails closed and grants zero capabilities.
type Policy struct {
	// Grants lists the capabilities explicitly granted by the host. A capability
	// declared by a node in Spec is permitted iff at least one valid entry in
	// Grants covers it via Capability.Covers.
	Grants []nodegraph.Capability

	// AllowPrivateNet permits HTTP connections to loopback, link-local, and
	// RFC 1918 / RFC 4193 private addresses (intended for local development and
	// hermetic tests). False by default to prevent SSRF.
	AllowPrivateNet bool

	// MaxResponseBytes caps the response body size read by FetchHTTP. Zero
	// defaults to DefaultMaxResponseBytes (4 MiB).
	MaxResponseBytes int64

	// RequestTimeout bounds the total duration of a single FetchHTTP call. Zero
	// defaults to DefaultRequestTimeout (15s).
	RequestTimeout time.Duration

	// HTTPTransport optionally overrides the underlying http.RoundTripper used
	// after all capability, redirect, and URL checks pass.
	HTTPTransport http.RoundTripper

	// GPUBackend controls WebGPU vs software execution once Grants covers "gpu".
	// Zero value defaults to GPUBackendAuto.
	GPUBackend GPUBackendMode

	// CameraWorkerPath optionally specifies a trusted ntcamera-worker executable
	// path on Linux when Grants covers "camera:<device>". Empty resolves beside
	// the host executable per ntmediabox convention.
	CameraWorkerPath string

	// CameraStagePath optionally specifies a trusted ntconfine-stage executable
	// path on Linux when Grants covers "camera:<device>". Empty resolves beside
	// the host executable per ntmediabox convention.
	CameraStagePath string
}

// Allows reports whether Policy grants req.
func (p Policy) Allows(req nodegraph.Capability) bool {
	if !req.Valid() {
		return false
	}
	for _, g := range p.Grants {
		if g.Valid() && g.Covers(req) {
			return true
		}
	}
	return false
}

// VerifySpecCapabilities checks that every capability declared on every node in
// spec is granted by policy. Nodes are checked in deterministic ID order.
func VerifySpecCapabilities(spec *nodegraph.Spec, policy Policy) error {
	if spec == nil {
		return fmt.Errorf("%w: nil spec", nodegraph.ErrInvalidSpec)
	}
	for _, id := range slices.Sorted(maps.Keys(spec.Nodes)) {
		node := spec.Nodes[id]
		for _, c := range node.Capabilities {
			if !policy.Allows(c) {
				return fmt.Errorf("node %q: %w: %q", id, ErrCapabilityDenied, c)
			}
		}
	}
	return nil
}

// HTTPResponse is plain, bounded response data returned by HostServices.FetchHTTP.
type HTTPResponse struct {
	StatusCode  int
	ContentType string
	FinalURL    string
	Body        []byte
}

type scopedHTTPFetcher struct {
	nodeID    string
	nodeCaps  []nodegraph.Capability
	policy    Policy
	transport http.RoundTripper
	client    *http.Client
	maxBytes  int64
	timeout   time.Duration
}

type scopedRoundTripper struct {
	fetcher *scopedHTTPFetcher
	base    http.RoundTripper
}

func (rt *scopedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: nil HTTP request or URL", ErrNetworkBlocked)
	}
	if err := rt.fetcher.authorizeURL(req.URL); err != nil {
		return nil, err
	}
	if isSyncWASMCall(req.Context()) && rt.fetcher.policy.HTTPTransport == nil {
		return nil, errors.New("nebula: synchronous WASM guest fetch_http unavailable over async browser fetch; wire source/http@1 upstream")
	}
	return rt.base.RoundTrip(req)
}

func newScopedHTTPFetcher(nodeID string, nodeCaps []nodegraph.Capability, policy Policy) *scopedHTTPFetcher {
	maxBytes := policy.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	timeout := policy.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}

	f := &scopedHTTPFetcher{
		nodeID:   nodeID,
		nodeCaps: append([]nodegraph.Capability(nil), nodeCaps...),
		policy:   policy,
		maxBytes: maxBytes,
		timeout:  timeout,
	}

	baseTransport := policy.HTTPTransport
	if baseTransport == nil {
		baseTransport = newSafeHTTPTransport(policy.AllowPrivateNet)
	}
	f.transport = &scopedRoundTripper{
		fetcher: f,
		base:    baseTransport,
	}
	f.client = &http.Client{
		Transport:     f.transport,
		CheckRedirect: f.checkRedirect,
	}
	return f
}

func (f *scopedHTTPFetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > defaultMaxRedirects {
		return fmt.Errorf("%w: exceeded %d redirects", ErrNetworkBlocked, defaultMaxRedirects)
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("%w: refused HTTPS to HTTP redirect downgrade", ErrNetworkBlocked)
	}
	if len(via) > 0 && !strings.EqualFold(via[len(via)-1].URL.Host, req.URL.Host) {
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
	}
	return f.authorizeURL(req.URL)
}

func (f *scopedHTTPFetcher) HTTPClient() *http.Client {
	return &http.Client{
		Transport:     f.transport,
		CheckRedirect: f.checkRedirect,
	}
}

func (f *scopedHTTPFetcher) authorizeURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: nil URL", ErrNetworkBlocked)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported URL scheme %q", ErrNetworkBlocked, u.Scheme)
	}
	if u.Opaque != "" {
		return fmt.Errorf("%w: opaque URL forbidden", ErrNetworkBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: URL userinfo credentials forbidden", ErrNetworkBlocked)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("%w: URL missing hostname", ErrNetworkBlocked)
	}
	if !f.policy.AllowPrivateNet {
		if isLocalHostname(host) {
			return fmt.Errorf("%w: local/private hostname %q forbidden", ErrNetworkBlocked, host)
		}
		if ip, err := netip.ParseAddr(host); err == nil && isForbiddenIP(ip) {
			return fmt.Errorf("%w: non-public IP %s forbidden", ErrNetworkBlocked, ip)
		}
	}

	reqCap := nodegraph.Capability{Kind: "net", Scope: host}
	if !reqCap.Valid() {
		return fmt.Errorf("%w: invalid target host %q", ErrNetworkBlocked, host)
	}
	nodeAllowed := false
	for _, nc := range f.nodeCaps {
		if nc.Valid() && nc.Covers(reqCap) {
			nodeAllowed = true
			break
		}
	}
	if !nodeAllowed {
		return fmt.Errorf("node %q: %w: %q not declared on node", f.nodeID, ErrCapabilityDenied, reqCap)
	}
	if !f.policy.Allows(reqCap) {
		return fmt.Errorf("node %q: %w: %q", f.nodeID, ErrCapabilityDenied, reqCap)
	}
	return nil
}

type syncWASMCallCtxKey struct{}

func isSyncWASMCall(ctx context.Context) bool {
	v, _ := ctx.Value(syncWASMCallCtxKey{}).(bool)
	return v
}

func (f *scopedHTTPFetcher) Fetch(ctx context.Context, method, rawURL string) (HTTPResponse, error) {
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return HTTPResponse{}, fmt.Errorf("%w: unsupported HTTP method %q", ErrNetworkBlocked, method)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return HTTPResponse{}, fmt.Errorf("%w: %v", ErrNetworkBlocked, err)
	}
	if err := f.authorizeURL(parsed); err != nil {
		return HTTPResponse{}, err
	}
	if isSyncWASMCall(ctx) && f.policy.HTTPTransport == nil {
		return HTTPResponse{}, errors.New("nebula: synchronous WASM guest fetch_http unavailable over async browser fetch; wire source/http@1 upstream")
	}

	reqCtx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, parsed.String(), nil)
	if err != nil {
		return HTTPResponse{}, err
	}
	req.Header.Set("User-Agent", "Nebula/0.1 (+https://nimbleterminal.dev)")
	req.Header.Set("Accept", "application/json, text/html, */*;q=0.8")

	resp, err := f.client.Do(req)
	if err != nil {
		return HTTPResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return HTTPResponse{}, err
	}
	if int64(len(body)) > f.maxBytes {
		return HTTPResponse{}, fmt.Errorf("%w: limit %d bytes", ErrResponseTooLarge, f.maxBytes)
	}

	finalURL := parsed.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return HTTPResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		FinalURL:    finalURL,
		Body:        body,
	}, nil
}

func isLocalHostname(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return true
	}
	return false
}

var (
	nat64WellKnown  = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local      = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour       = netip.MustParsePrefix("2002::/16")
	teredo          = netip.MustParsePrefix("2001::/32")
	v4Compatible    = netip.MustParsePrefix("::/96")
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	thisNetwork     = netip.MustParsePrefix("0.0.0.0/8")
	ietfProtocol    = netip.MustParsePrefix("192.0.0.0/24")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

func isForbiddenIP(addr netip.Addr) bool {
	return forbiddenAddr(addr.Unmap(), 0)
}

func forbiddenAddr(a netip.Addr, depth int) bool {
	if depth > 1 || !a.IsValid() {
		return true
	}
	if a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified() {
		return true
	}
	if a.Is4() {
		return cgnatPrefix.Contains(a) ||
			thisNetwork.Contains(a) ||
			ietfProtocol.Contains(a) ||
			benchmarkPrefix.Contains(a)
	}
	switch {
	case nat64Local.Contains(a), teredo.Contains(a):
		return true
	case nat64WellKnown.Contains(a), v4Compatible.Contains(a):
		b := a.As16()
		return forbiddenAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), depth+1)
	case sixToFour.Contains(a):
		b := a.As16()
		return forbiddenAddr(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), depth+1)
	}
	return false
}

type scopedFileHost struct {
	nodeID   string
	nodeCaps []nodegraph.Capability
	policy   Policy
}

func newScopedFileHost(nodeID string, nodeCaps []nodegraph.Capability, policy Policy) *scopedFileHost {
	return &scopedFileHost{
		nodeID:   nodeID,
		nodeCaps: append([]nodegraph.Capability(nil), nodeCaps...),
		policy:   policy,
	}
}

func cleanScopedReadPath(rawPath string) (string, nodegraph.Capability, error) {
	if rawPath == "" {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: empty filesystem path", ErrPathBlocked)
	}
	if strings.ContainsRune(rawPath, 0) || strings.ContainsRune(rawPath, '\\') {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: invalid path characters in %q", ErrPathBlocked, rawPath)
	}
	if slices.Contains(strings.Split(rawPath, "/"), "..") {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: path traversal segment in %q", ErrPathBlocked, rawPath)
	}
	cleaned := path.Clean(rawPath)
	if cleaned == "" || cleaned == "." || cleaned == "/" || cleaned == "*" ||
		strings.HasSuffix(cleaned, "/*") || slices.Contains(strings.Split(cleaned, "/"), "..") {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: invalid target file path %q", ErrPathBlocked, rawPath)
	}
	reqCap := nodegraph.Capability{Kind: "fs", Scope: cleaned}
	if !reqCap.Valid() {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: unsupported path %q", ErrPathBlocked, rawPath)
	}
	return cleaned, reqCap, nil
}

func (h *scopedFileHost) authorizeLexical(rawPath string) (string, nodegraph.Capability, error) {
	if h == nil {
		return "", nodegraph.Capability{}, fmt.Errorf("%w: \"fs\"", ErrCapabilityDenied)
	}
	cleaned, reqCap, err := cleanScopedReadPath(rawPath)
	if err != nil {
		return "", nodegraph.Capability{}, fmt.Errorf("node %q: %w", h.nodeID, err)
	}
	nodeAllowed := false
	for _, nc := range h.nodeCaps {
		if nc.Kind == "fs" && nc.Valid() && nc.Covers(reqCap) {
			nodeAllowed = true
			break
		}
	}
	if !nodeAllowed {
		return "", nodegraph.Capability{}, fmt.Errorf("node %q: %w: %q not declared on node", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	if !h.policy.Allows(reqCap) {
		return "", nodegraph.Capability{}, fmt.Errorf("node %q: %w: %q", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	return cleaned, reqCap, nil
}

func fsScopeCoversRealTarget(scope, realTarget string) bool {
	if scope == "*" {
		return true
	}
	if strings.HasSuffix(scope, "/*") {
		rawDir := strings.TrimSuffix(scope, "/*")
		if rawDir == "" {
			rawDir = "/"
		}
		absDir, err := filepath.Abs(filepath.FromSlash(rawDir))
		if err != nil {
			return false
		}
		realDir, err := filepath.EvalSymlinks(absDir)
		if err != nil {
			return false
		}
		rel, err := filepath.Rel(realDir, realTarget)
		if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
			return false
		}
		return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	absGrant, err := filepath.Abs(filepath.FromSlash(scope))
	if err != nil {
		return false
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(absGrant))
	if err != nil {
		return false
	}
	expectedReal := filepath.Join(parentReal, filepath.Base(absGrant))
	return expectedReal == realTarget
}

func (h *scopedFileHost) verifyRealTargetConfinement(reqCap nodegraph.Capability, realTarget string) error {
	nodeConfined := false
	for _, nc := range h.nodeCaps {
		if nc.Kind == "fs" && nc.Valid() && nc.Covers(reqCap) && fsScopeCoversRealTarget(nc.Scope, realTarget) {
			nodeConfined = true
			break
		}
	}
	if !nodeConfined {
		return fmt.Errorf("node %q: %w: symlink target escapes node fs capability %q", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	policyConfined := false
	for _, g := range h.policy.Grants {
		if g.Kind == "fs" && g.Valid() && g.Covers(reqCap) && fsScopeCoversRealTarget(g.Scope, realTarget) {
			policyConfined = true
			break
		}
	}
	if !policyConfined {
		return fmt.Errorf("node %q: %w: symlink target escapes granted fs policy for %q", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	return nil
}

func (h *scopedFileHost) AuthorizeRead(rawPath string) (string, error) {
	cleaned, reqCap, err := h.authorizeLexical(rawPath)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "js" {
		if absPath, aErr := filepath.Abs(filepath.FromSlash(cleaned)); aErr == nil {
			if _, lErr := os.Lstat(absPath); lErr == nil {
				realTarget, rErr := filepath.EvalSymlinks(absPath)
				if rErr != nil {
					return "", fmt.Errorf("node %q: %w: %v", h.nodeID, ErrPathBlocked, rErr)
				}
				if err := h.verifyRealTargetConfinement(reqCap, realTarget); err != nil {
					return "", err
				}
				return realTarget, nil
			}
		}
	}
	return cleaned, nil
}

func (h *scopedFileHost) OpenRead(rawPath string) (*os.File, string, error) {
	cleaned, reqCap, err := h.authorizeLexical(rawPath)
	if err != nil {
		return nil, "", err
	}
	absTarget, err := filepath.Abs(filepath.FromSlash(cleaned))
	if err != nil {
		return nil, "", fmt.Errorf("node %q: %w: %v", h.nodeID, ErrPathBlocked, err)
	}
	realTarget := absTarget
	if runtime.GOOS != "js" {
		realTarget, err = filepath.EvalSymlinks(absTarget)
		if err != nil {
			return nil, "", fmt.Errorf("node %q: %w: %v", h.nodeID, ErrPathBlocked, err)
		}
		if err := h.verifyRealTargetConfinement(reqCap, realTarget); err != nil {
			return nil, "", err
		}
	}

	f, err := os.Open(realTarget)
	if err != nil {
		return nil, "", err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, "", fmt.Errorf("node %q: %w: %q is not a regular file", h.nodeID, ErrPathBlocked, cleaned)
	}
	if runtime.GOOS != "js" {
		lst, lErr := os.Lstat(realTarget)
		if lErr != nil || !os.SameFile(st, lst) {
			_ = f.Close()
			return nil, "", fmt.Errorf("node %q: %w: concurrent path replacement on %q", h.nodeID, ErrPathBlocked, cleaned)
		}
	}
	return f, realTarget, nil
}

const maxCameraDeviceBytes = 128

type scopedCameraHost struct {
	nodeID   string
	nodeCaps []nodegraph.Capability
	policy   Policy
}

func newScopedCameraHost(nodeID string, nodeCaps []nodegraph.Capability, policy Policy) *scopedCameraHost {
	return &scopedCameraHost{
		nodeID:   nodeID,
		nodeCaps: append([]nodegraph.Capability(nil), nodeCaps...),
		policy:   policy,
	}
}

func (h *scopedCameraHost) AuthorizeDevice(rawDevice string) (string, CameraWorkerPaths, error) {
	cleaned := strings.TrimSpace(rawDevice)
	if cleaned == "" || len(cleaned) > maxCameraDeviceBytes {
		return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: empty or oversized camera device %q", h.nodeID, ErrDeviceBlocked, rawDevice)
	}
	if cleaned == "*" || strings.Contains(cleaned, "..") || strings.ContainsAny(cleaned, `/\*`) {
		return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: invalid camera device %q", h.nodeID, ErrDeviceBlocked, rawDevice)
	}
	for _, r := range cleaned {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: control/whitespace rune in camera device %q", h.nodeID, ErrDeviceBlocked, rawDevice)
		}
	}

	reqCap := nodegraph.Capability{Kind: "camera", Scope: cleaned}
	if !reqCap.Valid() {
		return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: invalid camera capability scope %q", h.nodeID, ErrDeviceBlocked, rawDevice)
	}

	declared := false
	for _, nc := range h.nodeCaps {
		if nc.Kind == "camera" && nc.Valid() && nc.Covers(reqCap) {
			declared = true
			break
		}
	}
	if !declared {
		return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: %q not declared on node", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	if !h.policy.Allows(reqCap) {
		return "", CameraWorkerPaths{}, fmt.Errorf("node %q: %w: %q", h.nodeID, ErrCapabilityDenied, reqCap)
	}

	return cleaned, CameraWorkerPaths{
		WorkerPath: h.policy.CameraWorkerPath,
		StagePath:  h.policy.CameraStagePath,
	}, nil
}

const maxAudioDeviceBytes = 128

type scopedAudioHost struct {
	nodeID   string
	nodeCaps []nodegraph.Capability
	policy   Policy
}

func newScopedAudioHost(nodeID string, nodeCaps []nodegraph.Capability, policy Policy) *scopedAudioHost {
	return &scopedAudioHost{
		nodeID:   nodeID,
		nodeCaps: append([]nodegraph.Capability(nil), nodeCaps...),
		policy:   policy,
	}
}

func (h *scopedAudioHost) AuthorizeDevice(rawDevice string) (string, error) {
	cleaned := strings.TrimSpace(rawDevice)
	if cleaned == "" || len(cleaned) > maxAudioDeviceBytes {
		return "", fmt.Errorf("node %q: %w: empty or oversized audio device %q", h.nodeID, ErrAudioBlocked, rawDevice)
	}
	if cleaned == "*" || strings.Contains(cleaned, "..") || strings.ContainsAny(cleaned, `/\*`) {
		return "", fmt.Errorf("node %q: %w: invalid audio device %q", h.nodeID, ErrAudioBlocked, rawDevice)
	}
	for _, r := range cleaned {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("node %q: %w: control/whitespace rune in audio device %q", h.nodeID, ErrAudioBlocked, rawDevice)
		}
	}

	reqCap := nodegraph.Capability{Kind: "audio", Scope: cleaned}
	if !reqCap.Valid() {
		return "", fmt.Errorf("node %q: %w: invalid audio capability scope %q", h.nodeID, ErrAudioBlocked, rawDevice)
	}

	declared := false
	for _, nc := range h.nodeCaps {
		if nc.Kind == "audio" && nc.Valid() && nc.Covers(reqCap) {
			declared = true
			break
		}
	}
	if !declared {
		return "", fmt.Errorf("node %q: %w: %q not declared on node", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	if !h.policy.Allows(reqCap) {
		return "", fmt.Errorf("node %q: %w: %q", h.nodeID, ErrCapabilityDenied, reqCap)
	}
	return cleaned, nil
}
