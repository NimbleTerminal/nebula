// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command m7-mcp is the Milestone 7 runnable example demonstrating agentic
// authoring, validation, fail-closed capability enforcement, bounded runtime
// execution, and live Nebula Studio co-editing over the Model Context Protocol
// (MCP) using nimbleterminal.dev/ntnodegraph/ngmcp and nebula/mcp.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/mcp"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
	"nimbleterminal.dev/ntnodegraph/ngmcp"
)

//go:embed hn-mcp.yaml
var baselineMCPYAML []byte

const mcpStoriesJSON = `[
  {"id": 70101, "title": "Show HN: Authoring Declarative Media Graphs Over MCP Without Scripting", "url": "https://nimbleterminal.dev/mcp", "by": "neomantra", "score": 512, "descendants": 144},
  {"id": 70102, "title": "Fail-Closed Capability Sandboxes for Autonomous Coding Agents", "url": "https://nimbleterminal.dev/security", "by": "sec_arch", "score": 389, "descendants": 96},
  {"id": 70103, "title": "Live Co-Editing Between Humans and MCP Agents in Terminal Studio", "url": "https://nimbleterminal.dev/studio", "by": "evan", "score": 341, "descendants": 81},
  {"id": 70104, "title": "Vintage Mechanical Keyboards Restoration Guide", "url": "https://example.com/keyboards", "by": "clack", "score": 178, "descendants": 42}
]`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func hermeticHNTransport() http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() != "hacker-news.firebaseio.com" || req.URL.Path != "/v0/topstories.json" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(bytes.NewReader([]byte("not found"))),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json; charset=utf-8")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte(mcpStoriesJSON))),
			Header:     hdr,
			Request:    req,
		}, nil
	})
}

func main() {
	liveNet := flag.Bool("live", false, "Fetch live Hacker News stories instead of using the hermetic fixture")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var transport http.RoundTripper
	if !*liveNet {
		transport = hermeticHNTransport()
	}

	if err := runM7Demo(ctx, transport, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "m7-mcp: %v\n", err)
		os.Exit(1)
	}
}

func runM7Demo(ctx context.Context, transport http.RoundTripper, out io.Writer) error {
	wsDir, err := os.MkdirTemp("", "nebula-m7-mcp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(wsDir) }()

	specFile := filepath.Join(wsDir, "hn-mcp.yaml")
	if err := os.WriteFile(specFile, baselineMCPYAML, 0o600); err != nil {
		return err
	}

	policy := nebula.Policy{
		Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")},
		HTTPTransport: transport,
	}

	srv, err := mcp.NewServer(mcp.Config{
		Version:       "m7-example",
		Catalog:       nodes.DefaultCatalog(),
		WorkspaceRoot: wsDir,
		DefaultSpec:   "hn-mcp.yaml",
		Policy:        policy,
	})
	if err != nil {
		return fmt.Errorf("mcp.NewServer: %w", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(ctx, c2sR, s2cW)
		_ = s2cW.Close()
	}()

	client := ngmcp.NewClient(s2cR, c2sW)
	defer func() {
		_ = client.Close()
		<-srvDone
	}()

	// Step 1: MCP Handshake & Catalog Discovery ("list")
	initRes, err := client.Initialize(ctx, ngmcp.ImplementationInfo{Name: "nebula-agent-demo", Version: "1.0.0"})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	tools, err := client.ListTools(ctx)
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	toolNames := make([]string, len(tools))
	for i, td := range tools {
		toolNames[i] = td.Name
	}

	listRes, err := client.CallTool(ctx, "list", map[string]any{"namespace": "transform"})
	if err != nil || listRes.IsError {
		return fmt.Errorf("list tool failed: %v", err)
	}
	fmt.Fprintf(out, "=== Step 1: MCP Handshake & Discovery ===\n")
	fmt.Fprintf(out, "Server: %s (%s) | Protocol: %s\n", initRes.ServerInfo.Name, initRes.ServerInfo.Version, initRes.ProtocolVersion)
	fmt.Fprintf(out, "Tools:  %v\n", toolNames)
	fmt.Fprintf(out, "Transform catalog discovered transform/filter@1: %v\n\n",
		strings.Contains(listRes.Content[0].Text, "transform/filter@1"))

	// Step 2: Inspect Baseline Spec ("read")
	readRes, err := client.CallTool(ctx, "read", map[string]any{})
	if err != nil || readRes.IsError {
		return fmt.Errorf("read tool failed: %v", err)
	}
	var readPayload struct {
		Target           string   `json:"target"`
		Valid            bool     `json:"valid"`
		TopologicalOrder []string `json:"topological_order"`
	}
	if err := json.Unmarshal([]byte(readRes.Content[0].Text), &readPayload); err != nil {
		return err
	}
	fmt.Fprintf(out, "=== Step 2: Read Baseline Graph ===\n")
	fmt.Fprintf(out, "Target: %s | Valid: %v | Order: %v\n\n",
		readPayload.Target, readPayload.Valid, readPayload.TopologicalOrder)

	// Step 3: Atomic Edge Splice + Fan-Out + Sugiyama Auto-Layout ("edit")
	editRes, err := client.CallTool(ctx, "edit", map[string]any{
		"auto_layout": true,
		"ops": []map[string]any{
			{
				"op":     "splice_node",
				"id":     "filter",
				"type":   "transform/filter@1",
				"from":   "hn.body",
				"to":     "typeset.json",
				"params": map[string]any{"keyword": "MCP"},
			},
			{
				"op":     "add_node",
				"id":     "audit",
				"type":   "surface/log@1",
				"params": map[string]any{"prefix": "mcp-audit"},
			},
			{
				"op":   "connect",
				"from": "filter.out",
				"to":   "audit.in",
			},
			{
				"op":    "put_group",
				"id":    "agent_stage",
				"label": "Agent Filter Stage",
				"nodes": []string{"filter", "audit"},
			},
		},
	})
	if err != nil || editRes.IsError {
		return fmt.Errorf("edit tool failed: err=%v text=%s", err, editRes.Content[0].Text)
	}
	var editPayload struct {
		Saved            bool               `json:"saved"`
		RuntimeChanges   bool               `json:"runtime_changes"`
		TopologicalOrder []string           `json:"topological_order"`
		Diff             nodegraph.SpecDiff `json:"diff"`
	}
	if err := json.Unmarshal([]byte(editRes.Content[0].Text), &editPayload); err != nil {
		return err
	}
	fmt.Fprintf(out, "=== Step 3: Transactional MCP Graph Patch ===\n")
	fmt.Fprintf(out, "Saved: %v | RuntimeChanges: %v | AddedNodes: %v | NewOrder: %v\n\n",
		editPayload.Saved, editPayload.RuntimeChanges, editPayload.Diff.AddedNodes, editPayload.TopologicalOrder)

	// Step 4: Validate & Verify Fail-Closed Host Capability Gate ("validate" & denied "run")
	valRes, err := client.CallTool(ctx, "validate", map[string]any{})
	if err != nil || valRes.IsError {
		return fmt.Errorf("validate tool failed: %v", err)
	}
	deniedRun, err := client.CallTool(ctx, "run", map[string]any{
		"spec": `version: 1
name: rogue-agent-attempt
nodes:
  exfil:
    type: source/http@1
    capabilities: [net:ungranted.example.com]
    params:
      url: https://ungranted.example.com/secret
  sink:
    type: surface/log@1
edges:
  - from: exfil.body
    to: sink.in
`,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "=== Step 4: Static Validation & Fail-Closed Capability Policy ===\n")
	fmt.Fprintf(out, "Patched graph valid: %v\n", strings.Contains(valRes.Content[0].Text, `"valid": true`))
	fmt.Fprintf(out, "Ungranted capability 'net:ungranted.example.com' blocked fail-closed: %v\n\n", deniedRun.IsError)

	// Step 5: Execute Bounded Runtime Wave ("run")
	runRes, err := client.CallTool(ctx, "run", map[string]any{})
	if err != nil || runRes.IsError {
		errText := ""
		if len(runRes.Content) > 0 {
			errText = runRes.Content[0].Text
		}
		return fmt.Errorf("run tool failed: err=%v text=%s", err, errText)
	}
	var runPayload struct {
		Mode     string `json:"mode"`
		Surfaces []struct {
			NodeID  string `json:"node_id"`
			Renders int    `json:"renders"`
			TTY     string `json:"tty"`
		} `json:"surfaces"`
		Logs []string `json:"logs"`
	}
	if err := json.Unmarshal([]byte(runRes.Content[0].Text), &runPayload); err != nil {
		return err
	}
	plainTTY := ""
	if len(runPayload.Surfaces) > 0 {
		plainTTY = strings.TrimSpace(ansi.Strip(runPayload.Surfaces[0].TTY))
	}
	fmt.Fprintf(out, "=== Step 5: Bounded MCP Wave Execution ===\n")
	fmt.Fprintf(out, "Mode: %s | Surfaces rendered: %d | Audit log lines: %d\n",
		runPayload.Mode, len(runPayload.Surfaces), len(runPayload.Logs))
	for _, line := range strings.Split(plainTTY, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			fmt.Fprintf(out, "  %s\n", trimmed)
		}
	}
	fmt.Fprintln(out)

	// Step 6: Live Nebula Studio Co-Editing Over Loopback Socket + Human Undo
	patchedBytes, err := os.ReadFile(specFile)
	if err != nil {
		return err
	}
	patchedSpec, err := nodegraph.ParseYAML(patchedBytes)
	if err != nil {
		return err
	}
	clk, err := nebula.NewTickerClock(120)
	if err != nil {
		return err
	}
	st, err := studio.New(ctx, studio.Config{
		InitialSpec:         patchedSpec,
		SpecPath:            specFile,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              policy,
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Width:               132,
		Height:              34,
		ShowInspector:       true,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		return fmt.Errorf("studio.New: %w", err)
	}
	defer func() { _ = st.Shutdown() }()

	bridge := studio.NewRemoteBridge(st)
	defer bridge.Close()

	liveSrv, err := mcp.NewServer(mcp.Config{
		Version: "m7-live",
		Catalog: nodes.DefaultCatalog(),
		Policy:  policy,
		Studio:  bridge,
	})
	if err != nil {
		return err
	}
	ln, err := mcp.ListenLoopback(ctx, "127.0.0.1:0", liveSrv)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	bInR, bInW := io.Pipe()
	bOutR, bOutW := io.Pipe()
	connDone := make(chan struct{})
	go func() {
		defer close(connDone)
		_ = mcp.ConnectStdio(ctx, ln.Addr(), bInR, bOutW)
		_ = bOutW.Close()
	}()
	liveClient := ngmcp.NewClient(bOutR, bInW)
	defer func() {
		_ = liveClient.Close()
		<-connDone
	}()

	if _, err := liveClient.Initialize(ctx, ngmcp.ImplementationInfo{Name: "studio-co-pilot", Version: "1.0.0"}); err != nil {
		return err
	}
	retuneRes, err := liveClient.CallTool(ctx, "edit", map[string]any{
		"ops": []map[string]any{
			{
				"op":    "set_param",
				"node":  "filter",
				"key":   "keyword",
				"value": "Capability",
			},
		},
	})
	if err != nil || retuneRes.IsError {
		return fmt.Errorf("live studio retune failed: %v", err)
	}
	rep := st.LastReloadReport()
	preservedCount := 0
	if rep != nil {
		preservedCount = len(rep.KeptNodes)
	}
	if _, err := st.Editor().Undo(); err != nil {
		return fmt.Errorf("studio undo failed: %w", err)
	}
	restoredKeyword := st.Editor().Spec().Nodes["filter"].Params["keyword"]

	fmt.Fprintf(out, "=== Step 6: Live Studio Co-Editing & Human Undo ===\n")
	fmt.Fprintf(out, "Loopback MCP attached -> retuned filter.keyword='Capability' (preserved nodes without restart: %d)\n", preservedCount)
	fmt.Fprintf(out, "Human Undo ('u') reverted MCP edit back to filter.keyword=%q\n", restoredKeyword)
	return nil
}
