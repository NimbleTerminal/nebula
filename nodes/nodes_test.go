// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestHackerNewsPipelineTTYAndRasterModes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id": 101, "title": "First <Story>", "url": "https://example.com/a", "by": "alice", "score": 99, "descendants": 12},
			{"id": 102, "title": "Bad Link", "url": "javascript:alert(1)", "by": "mallory", "score": 5, "descendants": 0},
			{"id": 103, "title": "Third Story", "url": "https://example.org/c", "by": "bob", "score": 42, "descendants": 7}
		]`))
	}))
	defer srv.Close()

	for _, mode := range []string{"tty", "raster"} {
		t.Run(mode, func(t *testing.T) {
			yamlSpec := fmt.Sprintf(`version: 1
name: hn-%s
nodes:
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: %q
      poll: 0s
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 2
  view:
    type: surface/nthtml@1
    params:
      mode: %s
      width: 480
      columns: 76
edges:
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`, mode, srv.URL+"/v0/topstories.json", mode)

			spec, err := nodegraph.ParseYAML([]byte(yamlSpec))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			var outBuf bytes.Buffer
			eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants:          []nodegraph.Capability{nodegraph.MustParseCapability("net:127.0.0.1")},
					AllowPrivateNet: true,
				},
				Output:               &outBuf,
				StopAfterFirstRender: true,
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := eng.Run(ctx); err != nil {
				t.Fatalf("Engine.Run: %v", err)
			}

			viewNode, ok := eng.Node("view")
			if !ok {
				t.Fatal("missing view node")
			}
			surf := viewNode.(*NTHTMLSurface)
			if surf.RenderCount() != 1 {
				t.Fatalf("RenderCount = %d, want 1", surf.RenderCount())
			}

			doc := surf.LastDocument()
			if doc == nil {
				t.Fatal("expected non-nil LastDocument")
			}
			htmlStr := doc.HTMLString()
			// limit=2 must exclude Third Story; <Story> must be escaped; javascript: URL must be sanitized.
			if !strings.Contains(htmlStr, "First &lt;Story&gt;") {
				t.Errorf("expected HTML-escaped title in %s", htmlStr)
			}
			if strings.Contains(htmlStr, "javascript:") {
				t.Errorf("javascript: URL was not sanitized out of %s", htmlStr)
			}
			if strings.Contains(htmlStr, "Third Story") {
				t.Errorf("limit=2 did not truncate third story:\n%s", htmlStr)
			}

			if mode == "tty" {
				if !strings.Contains(outBuf.String(), "First <Story>") {
					t.Errorf("expected TTY output to contain rendered story title, got:\n%s", outBuf.String())
				}
			} else {
				frm := surf.LastFrame()
				if frm == nil || frm.Width() != 480 || frm.Height() <= 0 {
					t.Fatalf("unexpected raster frame: %+v", frm)
				}
			}
		})
	}
	if hits.Load() < 2 {
		t.Fatalf("expected >= 2 server hits across modes, got %d", hits.Load())
	}
}

func TestFirebaseTopStoryIDsAndTimerTrigger(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[4390000%d, 4390001%d, 4390002%d]`, n, n, n)
	}))
	defer srv.Close()

	specYAML := fmt.Sprintf(`version: 1
name: timer-triggered-hn
nodes:
  clock_trig:
    type: source/timer@1
    params:
      interval: 15ms
      immediate: false
      max_ticks: 1
  hn:
    type: source/http@1
    capabilities: [net:127.0.0.1]
    params:
      url: %q
      poll: 0s
  typeset:
    type: transform/hn-typesetter@1
    params:
      limit: 2
  log:
    type: surface/log@1
    params:
      prefix: status
  view:
    type: surface/nthtml@1
    params:
      mode: tty
edges:
  - from: clock_trig.tick
    to: hn.trigger
    kind: event
  - from: hn.status
    to: log.in
  - from: hn.body
    to: typeset.json
  - from: typeset.document
    to: view.document
`, srv.URL+"/v0/topstories.json")

	spec, err := nodegraph.ParseYAML([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var outBuf bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	eng, err := nebula.NewEngine(spec, DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants:          []nodegraph.Capability{nodegraph.MustParseCapability("net:127.0.0.1")},
			AllowPrivateNet: true,
		},
		Output: &outBuf,
		OnRender: func(ev nebula.FrameRenderEvent) {
			// Stop after initial fetch + timer-triggered second fetch render.
			if reqCount.Load() >= 2 && strings.Contains(ev.TTY, "43900002") {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Engine.Run: %v", err)
	}
	out := outBuf.String()
	if !strings.Contains(out, "status: number(200)") {
		t.Fatalf("expected surface/log status line in output:\n%s", out)
	}
	if !strings.Contains(out, "43900002") {
		t.Fatalf("expected timer-triggered second HN payload in output:\n%s", out)
	}
}
