// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

//go:embed gpu-3d-studio.yaml
var gpu3DStudioYAML []byte

//go:embed wasm-hn-studio.yaml
var wasmHNStudioYAML []byte

//go:embed live-hn-studio.yaml
var liveHNStudioYAML []byte

//go:embed charts-studio.yaml
var chartsStudioYAML []byte

//go:embed video-fx-studio.yaml
var videoFXStudioYAML []byte

//go:embed lyric-fx-studio.yaml
var lyricFXStudioYAML []byte

//go:embed subgraphs-studio.yaml
var subgraphsStudioYAML []byte

//go:embed layout-apps-studio.yaml
var layoutAppsStudioYAML []byte

//go:embed shader-lab-studio.yaml
var shaderLabStudioYAML []byte

//go:embed camera-fx-studio.yaml
var cameraFXStudioYAML []byte

//go:embed audio-fx-studio.yaml
var audioFXStudioYAML []byte

//go:embed max-msp-studio.yaml
var maxMSPStudioYAML []byte

// Preset describes a self-contained browser/native Nebula Studio patch.
type Preset struct {
	ID             string
	Title          string
	Description    string
	SpecYAML       []byte
	Grants         []string
	OfflineFixture bool
}

var presets = []Preset{
	{
		ID:          "gpu-3d",
		Title:       "WebGPU Compute & 3D Diorama Studio",
		Description: "Zero-readback WGSL plasma compute -> nt3d 3D diorama -> bloom -> surface/nt3d (WebGPU or CPU fallback).",
		SpecYAML:    gpu3DStudioYAML,
		Grants:      []string{"gpu"},
	},
	{
		ID:          "shader-lab",
		Title:       "Composable WGSL Shadertoy & 3D Orbit Studio",
		Description: "Multi-pass gpu/shader@1 with temporal ping-pong feedback -> 3D diorama -> bloom + mouse-drag 3D orbit camera.",
		SpecYAML:    shaderLabStudioYAML,
		Grants:      []string{"gpu"},
	},
	{
		ID:          "camera-fx",
		Title:       "Live Camera & WGSL Lens Grade Studio",
		Description: "Live source/camera@1 (synth:bars or browser getUserMedia webcam) -> WGSL exposure/mirror/swirl lens -> 3D stage.",
		SpecYAML:    cameraFXStudioYAML,
		Grants:      []string{"gpu", "camera:*"},
	},
	{
		ID:          "audio-fx",
		Title:       "SoundFont 2 Synth, FFT Spectrum & Audio-Reactive WGSL Studio",
		Description: "source/audio@1 (SF2+MIDI) + source/media-probe@1 -> Hann FFT & beat analyzer -> WGSL cover shader -> 3D stage + EQ & WebAudio.",
		SpecYAML:    audioFXStudioYAML,
		Grants:      []string{"gpu", "audio:*"},
	},
	{
		ID:          "max-msp",
		Title:       "Max/MSP/Jitter Euclidean Synth, SVF Dub Delay & Vector Scope Studio",
		Description: "[metro] BPM/swing -> 3 Euclidean [step-seq] voices + [lfo] sweep -> 4-ch SF2 rack -> [svf~] dub delay -> WGSL Lissajous scope & WebAudio.",
		SpecYAML:    maxMSPStudioYAML,
		Grants:      []string{"gpu", "audio:*"},
	},
	{
		ID:          "video-fx",
		Title:       "GPU Video Compositor & Cinema FX Studio",
		Description: "Broadcast chroma-key reel + WGSL plasma backdrop -> chroma_key -> cinema grade -> CRT -> surface/video@1.",
		SpecYAML:    videoFXStudioYAML,
		Grants:      []string{"gpu"},
	},
	{
		ID:          "lyric-fx",
		Title:       "PTS Subtitles, tuiffects & Stage Curtain Studio",
		Description: "SRT subtitles + PTS cue cursor -> tuiffects lyric animations + WGSL swirl & curtain + Kitty/Glyph toggle.",
		SpecYAML:    lyricFXStudioYAML,
		Grants:      []string{"gpu"},
	},
	{
		ID:          "subgraphs",
		Title:       "Composable Subgraphs & Component Library Studio",
		Description: "Reusable graph/cinema-stage@1 + graph/lyric-overlay@1 stdlib components with Enter drill-in & live hot-reload.",
		SpecYAML:    subgraphsStudioYAML,
		Grants:      []string{"gpu"},
	},
	{
		ID:             "layout-apps",
		Title:          "Multi-Surface Layout & 3D App Studio",
		Description:    "Declarative ntlayout Grid/Flexbox + ntlayout/spatial curved 3D control-room monitors + merged-border TUI.",
		SpecYAML:       layoutAppsStudioYAML,
		Grants:         []string{"gpu", "net:ops.nebula.local"},
		OfflineFixture: true,
	},
	{
		ID:             "wasm-hn",
		Title:          "Nested WASI Hacker News & Dual-Surface Studio",
		Description:    "Browser-in-browser WASI hn-typesetter + transform/filter + nthtml & Kitty raster preview (offline fixture).",
		SpecYAML:       wasmHNStudioYAML,
		Grants:         []string{"net:hn.nebula.local"},
		OfflineFixture: true,
	},
	{
		ID:          "live-hn",
		Title:       "Live Browser Fetch + WASI Hacker News",
		Description: "Live HTTPS browser fetch() from hn.algolia.com under fail-closed net:hn.algolia.com capability.",
		SpecYAML:    liveHNStudioYAML,
		Grants:      []string{"net:hn.algolia.com"},
	},
	{
		ID:             "charts",
		Title:          "Tabular Dataflow & NTCharts Studio",
		Description:    "CSV/JSON -> table -> aggregate -> live OHLCV candlestick & horizontal bar charts via surface/ntcharts@1.",
		SpecYAML:       chartsStudioYAML,
		Grants:         []string{"net:market.nebula.local", "net:hn.nebula.local"},
		OfflineFixture: true,
	},
}

func lookupPreset(id string) (Preset, error) {
	for _, p := range presets {
		if p.ID == id {
			return p, nil
		}
	}
	return Preset{}, fmt.Errorf("unknown preset %q (expected gpu-3d, shader-lab, camera-fx, audio-fx, max-msp, video-fx, lyric-fx, subgraphs, layout-apps, wasm-hn, live-hn, or charts)", id)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func buildPresetPolicy(p Preset, gpuBackend nebula.GPUBackendMode) (nebula.Policy, error) {
	grants := make([]nodegraph.Capability, 0, len(p.Grants))
	for _, raw := range p.Grants {
		capVal, err := nodegraph.ParseCapability(raw)
		if err != nil {
			return nebula.Policy{}, err
		}
		grants = append(grants, capVal)
	}

	var transport http.RoundTripper
	if p.OfflineFixture {
		hnPayload := buildOfflineHNFixture()
		marketCSV := buildOfflineMarketCSV()
		transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			switch req.URL.Hostname() {
			case "hn.nebula.local":
				hdr.Set("Content-Type", "application/json; charset=utf-8")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(hnPayload)),
					Request:    req,
				}, nil
			case "market.nebula.local":
				hdr.Set("Content-Type", "text/csv; charset=utf-8")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(marketCSV)),
					Request:    req,
				}, nil
			case "ops.nebula.local":
				contentType, payload, ok := buildOfflineOpsFixture(req.URL.Path)
				if ok {
					hdr.Set("Content-Type", contentType)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     hdr,
						Body:       io.NopCloser(bytes.NewReader(payload)),
						Request:    req,
					}, nil
				}
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader([]byte("not found"))),
				Request:    req,
			}, nil
		})
	}

	return nebula.Policy{
		Grants:          grants,
		AllowPrivateNet: p.OfflineFixture,
		GPUBackend:      gpuBackend,
		HTTPTransport:   transport,
	}, nil
}

func buildOfflineHNFixture() []byte {
	type story struct {
		ID          int64  `json:"id"`
		Title       string `json:"title"`
		URL         string `json:"url"`
		By          string `json:"by"`
		Score       int64  `json:"score"`
		Descendants int64  `json:"descendants"`
	}
	items := []story{
		{
			ID:          43990001,
			Title:       "Nebula M9: Realtime Media Dataflow & Visual Editor Running Locally in the Browser",
			URL:         "https://nimbleterminal.dev/nebula",
			By:          "neomantra",
			Score:       542,
			Descendants: 164,
		},
		{
			ID:          43990002,
			Title:       "Nested WebAssembly Sandboxes: Hosting WASI Preview 1 Nodes Inside Go js/wasm",
			URL:         "https://nimbleterminal.dev/blog/wasm-in-wasm",
			By:          "evan",
			Score:       389,
			Descendants: 112,
		},
		{
			ID:          43990003,
			Title:       "Zero-Readback WebGPU Compute & 3D Diorama Pipelines with ntgpuimage and nt3d",
			URL:         "https://nimbleterminal.dev/nt3d",
			By:          "gpu_alchemist",
			Score:       318,
			Descendants: 87,
		},
		{
			ID:          43990004,
			Title:       "Booba + ntwebterm: Ghostty VT100 & Kitty Pixel Graphics in Any Web Browser",
			URL:         "https://nimbleterminal.dev/booba",
			By:          "vt_hacker",
			Score:       294,
			Descendants: 76,
		},
		{
			ID:          43990005,
			Title:       "Why Declarative Dataflow Specs Should Never Become Turing-Complete Languages",
			URL:         "https://nimbleterminal.dev/ntnodegraph",
			By:          "patchcord",
			Score:       261,
			Descendants: 93,
		},
		{
			ID:          43990006,
			Title:       "Hot-Reloading Stateful Audio/Visual Graphs Without Restarting Live Nodes",
			URL:         "https://cycling74.com/",
			By:          "dsp_artisan",
			Score:       229,
			Descendants: 54,
		},
		{
			ID:          43990007,
			Title:       "Fail-Closed Capabilities for Agentic MCP Co-Editing of Live Pipelines",
			URL:         "https://modelcontextprotocol.io/",
			By:          "sec_architect",
			Score:       198,
			Descendants: 61,
		},
		{
			ID:          43990008,
			Title:       "Constrained HTML/CSS Typesetting to Terminal Cells and RGBA8 Surfaces with nthtml",
			URL:         "https://nimbleterminal.dev/nthtml",
			By:          "typesetter",
			Score:       175,
			Descendants: 42,
		},
	}
	raw, _ := json.Marshal(map[string]any{"stories": items})
	return raw
}

func buildOfflineMarketCSV() []byte {
	return []byte(`time,open,high,low,close,volume
2026-11-03T00:00:00Z,108.4,114.2,107.1,113.5,18400
2026-11-04T00:00:00Z,113.5,117.9,111.8,116.2,22100
2026-11-05T00:00:00Z,116.2,118.0,110.5,112.4,19300
2026-11-06T00:00:00Z,112.4,121.6,112.0,120.8,28700
2026-11-07T00:00:00Z,120.8,125.4,119.2,124.7,31900
2026-11-08T00:00:00Z,124.7,126.9,121.0,122.5,20400
2026-11-09T00:00:00Z,122.5,130.8,122.1,129.9,35600
2026-11-10T00:00:00Z,129.9,135.2,128.6,134.1,39800
`)
}

func buildOfflineOpsFixture(path string) (string, []byte, bool) {
	switch path {
	case "/v1/cluster.csv":
		return "text/csv; charset=utf-8", []byte("service,rps,p99_ms\ningestor,1840,4.2\nsolver,1290,1.6\nrenderer,60,8.1\n"), true
	case "/v1/briefings.json":
		return "application/json; charset=utf-8", []byte(`[
  {"id": 501, "title": "ntlayout CSS Grid & Flexbox Engine Live in Nebula", "url": "https://nimbleterminal.dev/ntlayout", "by": "ops", "score": 256, "descendants": 32},
  {"id": 502, "title": "Zero-Scripting Declarative Multi-Surface Composition", "url": "https://nimbleterminal.dev/nebula", "by": "arch", "score": 198, "descendants": 19}
]`), true
	case "/v1/panels.json":
		return "application/json; charset=utf-8", []byte(`{"header":"NEBULA OPS DECK · US-EAST-1 · NOMINAL","region":"US-EAST-1 · 99.99% SLA","status":"ALL 12 NODES HEALTHY · GPU ZERO-COPY","footer":"[ntlayout v1] Grid+Flex · Term+Px+3D"}`), true
	default:
		return "", nil, false
	}
}
