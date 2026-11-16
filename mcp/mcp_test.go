// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/mcp"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
	"nimbleterminal.dev/ntnodegraph/ngmcp"
)

const sampleStoriesJSON = `[
  {"id": 101, "title": "NimbleTerminal MCP Live Patching", "url": "https://nimbleterminal.dev/mcp", "by": "evan", "score": 312, "descendants": 74},
  {"id": 102, "title": "Unrelated Rust Compiler Release Notes", "url": "https://blog.rust-lang.org/", "by": "rustc", "score": 190, "descendants": 40}
]`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func hermeticTransport() http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() != "hacker-news.firebaseio.com" {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(bytes.NewReader([]byte("blocked"))),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json; charset=utf-8")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte(sampleStoriesJSON))),
			Header:     hdr,
			Request:    req,
		}, nil
	})
}

func TestMCPWorkspaceAgentLifecycleAndSecurity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.yaml")
	if err := os.WriteFile(outsideFile, []byte("version: 1\nname: secret\nnodes: {}\nedges: []\n"), 0o600); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}
	// Create a symlink inside wsDir pointing outside wsDir to verify symlink confinement.
	_ = os.Symlink(outsideFile, filepath.Join(wsDir, "escape.yaml"))

	srv, err := mcp.NewServer(mcp.Config{
		Version:       "test",
		Catalog:       nodes.DefaultCatalog(),
		WorkspaceRoot: wsDir,
		Policy: nebula.Policy{
			Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")},
			HTTPTransport: hermeticTransport(),
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, c2sR, s2cW)
		_ = s2cW.Close()
	}()

	client := ngmcp.NewClient(s2cR, c2sW)
	defer func() {
		_ = client.Close()
		<-done
	}()

	if _, err := client.Initialize(ctx, ngmcp.ImplementationInfo{Name: "m7-test", Version: "1.0"}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// 1. Verify all 6 tools ("component", "edit", "list", "read", "run", "validate") are registered.
	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, td := range tools {
		names = append(names, td.Name)
	}
	wantNames := []string{"component", "edit", "list", "read", "run", "validate"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("expected tools %v, got %v", wantNames, names)
	}

	// 2. Verify "list" exposes hot/cold inlet metadata and frame_bound annotations.
	listRes, err := client.CallTool(ctx, "list", map[string]any{"query": "filter"})
	if err != nil || listRes.IsError {
		t.Fatalf("list failed: err=%v res=%+v", err, listRes)
	}
	listText := listRes.Content[0].Text
	if !strings.Contains(listText, `"nimbleterminal.dev/nebula"`) ||
		!strings.Contains(listText, `"in": true`) ||
		!strings.Contains(listText, `"keyword": false`) {
		t.Fatalf("expected namespaced hot/cold inlet annotations on transform/filter@1:\n%s", listText)
	}

	// 3. Author hn.yaml via "edit" (create + splice + auto_layout).
	editRes, err := client.CallTool(ctx, "edit", map[string]any{
		"target":      "pipelines/hn.yaml",
		"create":      true,
		"graph_name":  "hn-mcp-test",
		"auto_layout": true,
		"ops": []map[string]any{
			{
				"op":           "add_node",
				"id":           "hn",
				"type":         "source/http@1",
				"capabilities": []string{"net:hacker-news.firebaseio.com"},
				"params": map[string]any{
					"url":  "https://hacker-news.firebaseio.com/v0/topstories.json",
					"poll": "60s",
				},
			},
			{
				"op":     "add_node",
				"id":     "typeset",
				"type":   "wasm/neomantra.hn-typesetter@1",
				"params": map[string]any{"limit": 10},
			},
			{
				"op":   "add_node",
				"id":   "view",
				"type": "surface/nthtml@1",
			},
			{
				"op":   "connect",
				"from": "hn.body",
				"to":   "typeset.json",
			},
			{
				"op":   "connect",
				"from": "typeset.document",
				"to":   "view.document",
			},
			{
				"op":     "splice_node",
				"id":     "filter",
				"type":   "transform/filter@1",
				"from":   "hn.body",
				"to":     "typeset.json",
				"params": map[string]any{"keyword": "NimbleTerminal"},
			},
			{
				"op":   "add_node",
				"id":   "audit",
				"type": "surface/log@1",
			},
			{
				"op":   "connect",
				"from": "filter.out",
				"to":   "audit.in",
			},
		},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("edit create+splice failed: err=%v res=%+v", err, editRes)
	}

	// 4. Validate the saved pipeline (including capability policy check).
	valRes, err := client.CallTool(ctx, "validate", map[string]any{"target": "pipelines/hn.yaml"})
	if err != nil || valRes.IsError || !strings.Contains(valRes.Content[0].Text, `"valid": true`) {
		t.Fatalf("validate failed: err=%v res=%+v", err, valRes)
	}

	// 5. Run a live one-shot wave on pipelines/hn.yaml and verify filtered NTHTML surface + log capture!
	runRes, err := client.CallTool(ctx, "run", map[string]any{"target": "pipelines/hn.yaml"})
	if err != nil || runRes.IsError {
		t.Fatalf("run failed: err=%v res=%+v", err, runRes)
	}
	runText := runRes.Content[0].Text
	if !strings.Contains(runText, "NimbleTerminal MCP Live Patching") {
		t.Fatalf("expected filtered story in surface output:\n%s", runText)
	}
	if strings.Contains(runText, "Unrelated Rust Compiler") {
		t.Fatalf("expected unrelated story to be filtered out:\n%s", runText)
	}

	// 6. Run an inline deterministic ManualClock test using "inject" with zero network capabilities!
	inlineSpec := `version: 1
name: synthetic-timer-test
nodes:
  timer:
    type: source/timer@1
    params:
      interval: 24h
  sink:
    type: surface/log@1
    params:
      prefix: injected
edges:
  - from: timer.count
    to: sink.in
`
	injRes, err := client.CallTool(ctx, "run", map[string]any{
		"spec":       inlineSpec,
		"max_frames": 2,
		"inject": []map[string]any{
			{
				"node":   "timer",
				"outlet": "count",
				"value":  42,
			},
		},
	})
	if err != nil || injRes.IsError {
		t.Fatalf("manual inject run failed: err=%v res=%+v", err, injRes)
	}
	if !strings.Contains(injRes.Content[0].Text, "injected") ||
		!strings.Contains(injRes.Content[0].Text, "42") {
		t.Fatalf("unexpected manual inject output:\n%s", injRes.Content[0].Text)
	}

	// Also verify inlet injection (retuning cold keyword + pushing synthetic JSON wave) on pipelines/hn.yaml!
	inletInjRes, err := client.CallTool(ctx, "run", map[string]any{
		"target":     "pipelines/hn.yaml",
		"max_frames": 2,
		"inject": []map[string]any{
			{
				"node":  "filter",
				"inlet": "keyword",
				"value": "Agent",
			},
			{
				"node":  "filter",
				"inlet": "in",
				"value": []map[string]any{
					{"id": 901, "title": "Agent Graph Authoring", "url": "https://nimbleterminal.dev/mcp", "by": "evan", "score": 99, "descendants": 12},
					{"id": 902, "title": "Manual Spreadsheet", "url": "https://example.com", "by": "spreadsheet", "score": 10, "descendants": 1},
				},
			},
		},
	})
	if err != nil || inletInjRes.IsError {
		t.Fatalf("inlet inject run failed: err=%v res=%+v", err, inletInjRes)
	}
	if !strings.Contains(inletInjRes.Content[0].Text, "Agent Graph Authoring") {
		t.Fatalf("expected synthetic injected story in output:\n%s", inletInjRes.Content[0].Text)
	}

	// 7. Fail-closed capability enforcement: running an ungranted capability MUST fail closed!
	ungrantedSpec := `version: 1
name: unauthorized
nodes:
  evil:
    type: source/http@1
    capabilities: [net:evil.example.com]
    params:
      url: https://evil.example.com/steal
  sink:
    type: surface/log@1
edges:
  - from: evil.body
    to: sink.in
`
	deniedRes, err := client.CallTool(ctx, "run", map[string]any{"spec": ungrantedSpec})
	if err != nil {
		t.Fatalf("unexpected RPC error: %v", err)
	}
	if !deniedRes.IsError || !strings.Contains(deniedRes.Content[0].Text, "capability_denied") {
		t.Fatalf("expected fail-closed capability denial, got %+v", deniedRes)
	}

	// 8. Workspace confinement: "../" path traversal and symlink escapes MUST fail closed!
	for _, badTarget := range []string{"../secret.yaml", "../../etc/passwd", "escape.yaml"} {
		badRead, rErr := client.CallTool(ctx, "read", map[string]any{"target": badTarget})
		if rErr != nil {
			t.Fatalf("RPC error on %q: %v", badTarget, rErr)
		}
		if !badRead.IsError {
			t.Fatalf("expected confined FileStore to reject %q, got success: %+v", badTarget, badRead)
		}
	}
}

func TestMCPLiveStudioCoEditingOverSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Verify non-loopback TCP bind is rejected fail-closed!
	dummySrv, err := mcp.NewServer(mcp.Config{WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer dummy: %v", err)
	}
	if _, bindErr := mcp.ListenLoopback(ctx, "0.0.0.0:0", dummySrv); !errors.Is(bindErr, mcp.ErrNonLoopbackListen) {
		t.Fatalf("expected ErrNonLoopbackListen on 0.0.0.0:0, got %v", bindErr)
	}

	initialYAML := `version: 1
name: live-studio
nodes:
  hn:
    type: source/http@1
    capabilities: [net:hacker-news.firebaseio.com]
    params:
      poll: 60s
      url: https://hacker-news.firebaseio.com/v0/topstories.json
    ui: {x: 40, y: 120}
  typeset:
    type: wasm/neomantra.hn-typesetter@1
    params:
      limit: 10
    ui: {x: 340, y: 120}
  view:
    type: surface/nthtml@1
    ui: {x: 640, y: 120}
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`
	initSpec, err := nodegraph.ParseYAML([]byte(initialYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	specPath := filepath.Join(t.TempDir(), "hn-studio.yaml")
	if err := os.WriteFile(specPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	clk, err := nebula.NewTickerClock(120)
	if err != nil {
		t.Fatalf("NewTickerClock: %v", err)
	}
	policy := nebula.Policy{
		Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")},
		HTTPTransport: hermeticTransport(),
	}

	st, err := studio.New(ctx, studio.Config{
		InitialSpec:         initSpec,
		SpecPath:            specPath,
		Catalog:             nodes.DefaultCatalog(),
		Policy:              policy,
		Clock:               clk,
		Mode:                editor.RenderGrid,
		Width:               140,
		Height:              36,
		ShowInspector:       true,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	bridge := studio.NewRemoteBridge(st)
	defer bridge.Close()

	liveSrv, err := mcp.NewServer(mcp.Config{
		Version: "test",
		Catalog: nodes.DefaultCatalog(),
		Policy:  policy,
		Studio:  bridge,
	})
	if err != nil {
		t.Fatalf("mcp.NewServer(Studio): %v", err)
	}

	c2bR, c2bW := io.Pipe()
	b2cR, b2cW := io.Pipe()
	bridgeDone := make(chan error, 1)
	if runtime.GOOS == "js" {
		go func() {
			bridgeDone <- liveSrv.ServeStdio(ctx, c2bR, b2cW)
			_ = b2cW.Close()
		}()
	} else {
		ln, err := mcp.ListenLoopback(ctx, "127.0.0.1:0", liveSrv)
		if err != nil {
			t.Fatalf("ListenLoopback: %v", err)
		}
		defer func() { _ = ln.Close() }()

		// Bridge stdio pipes through ConnectStdio (exercising `nebula mcp --connect <addr>`).
		go func() {
			bridgeDone <- mcp.ConnectStdio(ctx, ln.Addr(), c2bR, b2cW)
			_ = b2cW.Close()
		}()
	}

	client := ngmcp.NewClient(b2cR, c2bW)
	defer func() {
		_ = client.Close()
		<-bridgeDone
	}()

	if _, err := client.Initialize(ctx, ngmcp.ImplementationInfo{Name: "co-editor", Version: "1.0"}); err != nil {
		t.Fatalf("Initialize over socket: %v", err)
	}

	// 1. Read live Studio state.
	readRes, err := client.CallTool(ctx, "read", map[string]any{})
	if err != nil || readRes.IsError {
		t.Fatalf("live read failed: err=%v res=%+v", err, readRes)
	}
	if !strings.Contains(readRes.Content[0].Text, `"mode": "studio_live"`) {
		t.Fatalf("expected studio_live metadata in read:\n%s", readRes.Content[0].Text)
	}

	// 2. Agent splices transform/filter@1 live into the Studio graph and saves to disk!
	spliceRes, err := client.CallTool(ctx, "edit", map[string]any{
		"save":        true,
		"auto_layout": true,
		"ops": []map[string]any{
			{
				"op":     "splice_node",
				"id":     "filter",
				"type":   "transform/filter@1",
				"from":   "hn.body",
				"to":     "typeset.json",
				"params": map[string]any{"keyword": "NimbleTerminal"},
			},
		},
	})
	if err != nil || spliceRes.IsError {
		t.Fatalf("live splice failed: err=%v res=%+v", err, spliceRes)
	}

	// Verify live hot-reload preserved hn, typeset, and view without restart!
	rep := st.LastReloadReport()
	if rep == nil || len(rep.AddedNodes) != 1 || rep.AddedNodes[0] != "filter" || len(rep.RestartedNodes) != 0 {
		t.Fatalf("expected zero-restart splice reload report, got %+v", rep)
	}
	if _, ok := st.Editor().Spec().Nodes["filter"]; !ok {
		t.Fatal("expected Studio visual editor canvas to contain spliced 'filter' node")
	}

	// 3. Agent attempts to escalate capabilities on the live Studio session -> rejected fail-closed!
	badEdit, err := client.CallTool(ctx, "edit", map[string]any{
		"ops": []map[string]any{
			{
				"op":           "add_node",
				"id":           "rogue",
				"type":         "source/http@1",
				"capabilities": []string{"net:rogue.example.com"},
				"params":       map[string]any{"url": "https://rogue.example.com/data"},
			},
		},
	})
	if err != nil {
		t.Fatalf("RPC error on denied edit: %v", err)
	}
	if !badEdit.IsError {
		t.Fatalf("expected ungranted capability edit on live Studio to fail closed, got %+v", badEdit)
	}
	if _, exists := st.Editor().Spec().Nodes["rogue"]; exists {
		t.Fatal("expected rogue node to be rolled back cleanly")
	}

	// 4. Trigger & inspect live Studio surface output via "run".
	liveRun, err := client.CallTool(ctx, "run", map[string]any{"timeout_ms": 500})
	if err != nil || liveRun.IsError {
		t.Fatalf("live Studio run failed: err=%v res=%+v", err, liveRun)
	}
	var parsedRun map[string]any
	if err := json.Unmarshal([]byte(liveRun.Content[0].Text), &parsedRun); err != nil {
		t.Fatalf("unmarshal live run: %v", err)
	}
	if parsedRun["mode"] != "studio_live" {
		t.Fatalf("expected mode=studio_live, got %v", parsedRun["mode"])
	}

	// 5. Human user presses Undo in Studio -> cleanly reverts the agent's MCP splice!
	if _, undoErr := st.Editor().Undo(); undoErr != nil {
		t.Fatalf("Studio Undo of MCP edit failed: %v", undoErr)
	}
	if _, stillThere := st.Editor().Spec().Nodes["filter"]; stillThere {
		t.Fatal("expected Studio Undo to revert the MCP agent's 'filter' node splice")
	}
	if _, stillInEngine := st.Engine().Spec().Nodes["filter"]; stillInEngine {
		t.Fatal("expected Studio Undo to hot-reload live Engine back to pre-MCP topology")
	}
}

func TestMCPComponentExtractPersistAndExecute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsDir := t.TempDir()
	srv, err := mcp.NewServer(mcp.Config{
		Version:       "test",
		WorkspaceRoot: wsDir,
		Policy: nebula.Policy{
			Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")},
			HTTPTransport: hermeticTransport(),
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, c2sR, s2cW)
		_ = s2cW.Close()
	}()

	client := ngmcp.NewClient(s2cR, c2sW)
	if _, err := client.Initialize(ctx, ngmcp.ImplementationInfo{Name: "m14-test", Version: "1.0"}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// 1. Create a pipeline with filter + typesetter, then extract those 2 nodes into a reusable component!
	editRes, err := client.CallTool(ctx, "edit", map[string]any{
		"target": "rig.yaml",
		"create": true,
		"ops": []map[string]any{
			{
				"op":           "add_node",
				"id":           "hn",
				"type":         "source/http@1",
				"capabilities": []string{"net:hacker-news.firebaseio.com"},
				"params":       map[string]any{"url": "https://hacker-news.firebaseio.com/v0/topstories.json"},
			},
			{
				"op":     "add_node",
				"id":     "filter",
				"type":   "transform/filter@1",
				"params": map[string]any{"keyword": "NimbleTerminal"},
			},
			{
				"op":     "add_node",
				"id":     "typeset",
				"type":   "transform/hn-typesetter@1",
				"params": map[string]any{"limit": 5},
			},
			{
				"op":   "add_node",
				"id":   "view",
				"type": "surface/nthtml@1",
			},
			{"op": "connect", "from": "hn.body", "to": "filter.in"},
			{"op": "connect", "from": "filter.out", "to": "typeset.json"},
			{"op": "connect", "from": "typeset.document", "to": "view.document"},
		},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("edit rig.yaml failed: err=%v res=%+v", err, editRes)
	}

	extRes, err := client.CallTool(ctx, "component", map[string]any{
		"action":         "extract",
		"target":         "rig.yaml",
		"nodes":          []string{"filter", "typeset"},
		"component_name": "hn-curate",
		"instance_id":    "curate",
		"expose_params":  []string{"filter.keyword"},
	})
	if err != nil || extRes.IsError {
		t.Fatalf("component extract failed: err=%v res=%+v", err, extRes)
	}
	savedCompPath := filepath.Join(wsDir, "lib", "hn-curate.yaml")
	if _, statErr := os.Stat(savedCompPath); statErr != nil {
		t.Fatalf("expected persisted component at %s: %v", savedCompPath, statErr)
	}
	_ = client.Close()
	<-done

	// 2. Start a brand-new MCP server against wsDir (auto-loading <wsDir>/lib/hn-curate.yaml) and execute rig.yaml!
	srv2, err := mcp.NewServer(mcp.Config{
		Version:       "test",
		WorkspaceRoot: wsDir,
		Policy: nebula.Policy{
			Grants:        []nodegraph.Capability{nodegraph.MustParseCapability("net:hacker-news.firebaseio.com")},
			HTTPTransport: hermeticTransport(),
		},
	})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	c2sR2, c2sW2 := io.Pipe()
	s2cR2, s2cW2 := io.Pipe()
	done2 := make(chan error, 1)
	go func() {
		done2 <- srv2.ServeStdio(ctx, c2sR2, s2cW2)
		_ = s2cW2.Close()
	}()
	client2 := ngmcp.NewClient(s2cR2, c2sW2)
	defer func() {
		_ = client2.Close()
		<-done2
	}()
	if _, err := client2.Initialize(ctx, ngmcp.ImplementationInfo{Name: "m14-test-2", Version: "1.0"}); err != nil {
		t.Fatalf("Initialize 2: %v", err)
	}

	runRes, err := client2.CallTool(ctx, "run", map[string]any{
		"target":     "rig.yaml",
		"timeout_ms": 2000,
	})
	if err != nil || runRes.IsError {
		t.Fatalf("run rig.yaml with persisted component failed: err=%v res=%+v", err, runRes)
	}
	if !strings.Contains(runRes.Content[0].Text, "NimbleTerminal MCP Live Patching") {
		t.Fatalf("expected curated story in log output, got: %s", runRes.Content[0].Text)
	}
}

func TestStoresEnforceAtomicRevisionCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	fsStore, err := mcp.NewFileStore(wsDir, "")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	specA, err := nodegraph.NewSpec("cas-test")
	if err != nil {
		t.Fatalf("NewSpec: %v", err)
	}

	// Non-zero ExpectedRevision when creating a missing file must fail with ErrConflict.
	if _, err := fsStore.Put(ctx, "cas.yaml", specA, nodegraph.SpecDiff{}, ngmcp.PutOptions{
		Create:           true,
		ExpectedRevision: 99,
	}); !errors.Is(err, ngmcp.ErrConflict) {
		t.Fatalf("expected ErrConflict on create with non-zero revision, got %v", err)
	}

	res1, err := fsStore.Put(ctx, "cas.yaml", specA, nodegraph.SpecDiff{}, ngmcp.PutOptions{
		Create:           true,
		ExpectedRevision: 0,
	})
	if err != nil || res1.Revision == 0 {
		t.Fatalf("initial FileStore.Put: res=%+v err=%v", res1, err)
	}

	// Out-of-band disk write outside MCP must advance revision and reject stale ExpectedRevision.
	if err := os.WriteFile(filepath.Join(wsDir, "cas.yaml"), []byte("version: 1\nname: external-edit\nnodes: {}\nedges: []\n"), 0o644); err != nil {
		t.Fatalf("external WriteFile: %v", err)
	}
	if _, err := fsStore.Put(ctx, "cas.yaml", specA, nodegraph.SpecDiff{}, ngmcp.PutOptions{
		ExpectedRevision: res1.Revision,
	}); !errors.Is(err, ngmcp.ErrConflict) {
		t.Fatalf("expected ErrConflict after external disk edit, got %v", err)
	}

	// StudioStore must also reject stale ExpectedRevision when the human edits on the canvas.
	st, err := studio.New(ctx, studio.Config{
		InitialSpec: specA,
		Catalog:     nodes.DefaultCatalog(),
		Mode:        editor.RenderGrid,
		Layout:      studio.LayoutSplit,
		Width:       100,
		Height:      28,
	})
	if err != nil {
		t.Fatalf("studio.New: %v", err)
	}
	defer func() { _ = st.Shutdown() }()

	bridge := studio.NewRemoteBridge(st)
	defer bridge.Close()
	stStore := mcp.NewStudioStore(bridge)

	gotSpec, rev0, err := stStore.Get(ctx, "studio")
	if err != nil || rev0 == 0 {
		t.Fatalf("StudioStore.Get: rev=%d err=%v", rev0, err)
	}
	// Simulate an intervening commit advancing Studio's revision.
	edited, err := nodegraph.ApplyEdits(gotSpec, nodegraph.AddNode("log1", nodegraph.NodeSpec{Type: nodes.LogSurfaceID}))
	if err != nil {
		t.Fatalf("ApplyEdits: %v", err)
	}
	if _, err := stStore.Put(ctx, "studio", edited, nodegraph.Diff(gotSpec, edited), ngmcp.PutOptions{
		ExpectedRevision: rev0,
	}); err != nil {
		t.Fatalf("first StudioStore.Put: %v", err)
	}
	// Reusing stale rev0 must now fail with ErrConflict.
	if _, err := stStore.Put(ctx, "studio", gotSpec, nodegraph.Diff(edited, gotSpec), ngmcp.PutOptions{
		ExpectedRevision: rev0,
	}); !errors.Is(err, ngmcp.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale StudioStore.Put, got %v", err)
	}
}
