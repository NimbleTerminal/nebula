// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func TestTabularPipelineAndAllNTChartsFamilies(t *testing.T) {
	t.Run("csv_ohlc_volume_tty_and_raster_to_image", func(t *testing.T) {
		const yamlSpec = `version: 1
name: ohlc-tty-and-raster
nodes:
  feed:
    type: source/emit@1
  parse_ohlc:
    type: transform/table@1
    params:
      name: NEB/USD
      format: csv
  candle_tty:
    type: surface/ntcharts@1
    params:
      chart: auto
      mode: tty
      title: NEB/USD 1D Candlesticks
      volume: true
      candle_style: block
      palette: nebula
      columns: 72
      rows: 22
  candle_raster:
    type: surface/ntcharts@1
    params:
      chart: ohlc
      mode: raster
      title: NEB/USD Raster
      volume: true
      candle_style: line
      palette: emerald
      columns: 64
      rows: 20
  img_sink:
    type: surface/image@1
    params:
      mode: halfblock
      columns: 48
      max_rows: 20
edges:
  - from: feed.csv
    to: parse_ohlc.in
  - from: parse_ohlc.table
    to: candle_tty.data
  - from: parse_ohlc.table
    to: candle_raster.data
  - from: candle_raster.frame
    to: img_sink.frame
    kind: frame
`
		cat := DefaultCatalog()
		cat.MustRegister(nebula.NodeDescriptor{
			TypeDef: nodegraph.TypeDef{
				ID: nodegraph.MustParseTypeID("source/emit@1"),
				Outlets: []nodegraph.PortDef{
					{Name: "csv", Type: nodegraph.TypeString},
				},
				Backends: []string{nebula.BackendName},
			},
			Factory: func(nebula.NodeInit) (nebula.Node, error) { return noopTestNode{}, nil },
		})

		spec, err := nodegraph.ParseYAML([]byte(yamlSpec))
		if err != nil {
			t.Fatalf("ParseYAML: %v", err)
		}

		var (
			mu      sync.Mutex
			renders = map[string]nebula.FrameRenderEvent{}
			outBuf  bytes.Buffer
		)
		clk := nebula.NewManualClock(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC))
		eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
			Clock:  clk,
			Output: &outBuf,
			OnRender: func(ev nebula.FrameRenderEvent) {
				mu.Lock()
				renders[ev.NodeID] = ev
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- eng.Run(ctx) }()
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}

		const ohlcCSV = `time,open,high,low,close,volume
2026-11-05T00:00:00Z,112.0,118.5,110.2,117.4,14200
2026-11-06T00:00:00Z,117.4,121.0,114.0,115.1,18900
2026-11-07T00:00:00Z,115.1,124.8,114.8,123.9,22400
2026-11-08T00:00:00Z,123.9,126.2,119.5,120.4,16100
2026-11-09T00:00:00Z,120.4,129.7,120.0,128.6,27500
2026-11-10T00:00:00Z,128.6,133.4,126.8,132.1,31000
`
		if err := eng.Inject(ctx, "feed", "csv", nebula.MustStringValue(ohlcCSV)); err != nil {
			t.Fatalf("Inject: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier(after inject): %v", err)
		}
		// Tick 1 renders candle_tty and candle_raster; Tick 2 renders downstream img_sink.
		for range 2 {
			if _, err := clk.Advance(ctx, time.Second/60); err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if err := eng.Barrier(ctx); err != nil {
				t.Fatalf("Barrier(tick): %v", err)
			}
		}

		cancel()
		if runErr := <-done; runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Run: %v", runErr)
		}

		mu.Lock()
		defer mu.Unlock()

		ttyEv, okTTY := renders["candle_tty"]
		if !okTTY || ttyEv.TTY == "" {
			t.Fatalf("expected candle_tty render, got %+v", ttyEv)
		}
		plainTTY := ansi.Strip(ttyEv.TTY)
		if !strings.Contains(plainTTY, "NEB/USD 1D Candlesticks") {
			t.Fatalf("expected title in TTY output, got:\n%s", plainTTY)
		}

		rasEv, okRas := renders["candle_raster"]
		if !okRas || rasEv.Frame == nil {
			t.Fatalf("expected candle_raster RGBA8 frame, got %+v", rasEv)
		}
		if rasEv.Frame.Width() != 64*chartCellW+2*chartPadPx || rasEv.Frame.Height() < 16*chartCellH {
			t.Fatalf("unexpected raster frame dimensions %dx%d", rasEv.Frame.Width(), rasEv.Frame.Height())
		}
		if countNonCardPixels(rasEv.Frame) < 200 {
			t.Fatalf("expected crisp chart strokes/text in raster frame, got < 200 foreground pixels")
		}

		imgEv, okImg := renders["img_sink"]
		if !okImg || imgEv.TTY == "" {
			t.Fatalf("expected downstream surface/image@1 render from candle_raster.frame")
		}
	})

	t.Run("json_aggregate_bar_and_combo_and_heatmap_and_timeseries", func(t *testing.T) {
		recordsJSON := `{"stories":[
			{"author":"alice","score":180,"comments":45,"ts":"2026-11-10T09:00:00Z"},
			{"author":"bob","score":95,"comments":22,"ts":"2026-11-10T10:00:00Z"},
			{"author":"alice","score":220,"comments":64,"ts":"2026-11-10T11:00:00Z"},
			{"author":"carol","score":310,"comments":88,"ts":"2026-11-10T12:00:00Z"}
		]}`

		tbl, err := nebula.ParseTableJSON("hn", []byte(recordsJSON), "stories")
		if err != nil {
			t.Fatalf("ParseTableJSON: %v", err)
		}

		// Aggregate sum(score) grouped by author.
		aggNode, err := newAggregateTransformNode(nebula.NodeInit{
			ID:   "agg",
			Type: AggregateTransformID,
			Params: nebula.NewParams(map[string]any{
				"group_by":  "author",
				"value":     "score",
				"op":        "sum",
				"as":        "total_score",
				"sort_desc": true,
			}),
		})
		if err != nil {
			t.Fatalf("newAggregateTransformNode: %v", err)
		}
		var emitted map[string]nebula.Value
		em := captureEmitter{vals: &emitted}
		tv, _ := nebula.TableValue(tbl)
		if err := aggNode.(nebula.InputNode).OnInput(context.Background(), "table", tv, nebula.InletState{}, em); err != nil {
			t.Fatalf("aggregate OnInput: %v", err)
		}
		aggTbl, ok := emitted["table"].Table()
		if !ok || aggTbl.NumRows() != 3 {
			t.Fatalf("expected 3 aggregated author rows, got %+v", aggTbl)
		}
		// alice=400, carol=310, bob=95
		aCol, _ := aggTbl.ColumnByName("author")
		sCol, _ := aggTbl.ColumnByName("total_score")
		if aCol.Strings[0] != "alice" || sCol.Numbers[0] != 400 || aCol.Strings[1] != "carol" || aCol.Strings[2] != "bob" {
			t.Fatalf("unexpected aggregated order/values: authors=%v scores=%v", aCol.Strings, sCol.Numbers)
		}

		// Exercise chart variants directly via renderChartANSI:
		variants := []struct {
			name   string
			params map[string]any
			input  nebula.Value
		}{
			{
				name:   "horizontal_bar",
				params: map[string]any{"chart": "bar", "orientation": "horizontal", "title": "Top Authors", "columns": 64, "rows": 14},
				input:  emitted["table"],
			},
			{
				name:   "bar_line_combo_y2",
				params: map[string]any{"chart": "bar", "x": "author", "y": "score", "y2": "comments", "columns": 68, "rows": 16},
				input:  tv,
			},
			{
				name:   "dual_axis_timeseries",
				params: map[string]any{"chart": "timeseries", "x": "ts", "y": "score", "y2": "comments", "palette": "amber", "columns": 72, "rows": 16},
				input:  tv,
			},
			{
				name:   "log_line",
				params: map[string]any{"chart": "line", "y": "score,comments", "scale": "log", "columns": 64, "rows": 16},
				input:  tv,
			},
			{
				name:   "scatter",
				params: map[string]any{"chart": "scatter", "x": "comments", "y": "score", "columns": 64, "rows": 16},
				input:  tv,
			},
			{
				name:   "sparkline",
				params: map[string]any{"chart": "sparkline", "y": "score", "columns": 48, "rows": 8},
				input:  tv,
			},
			{
				name:   "dense_heatmap",
				params: map[string]any{"chart": "heatmap", "palette": "emerald", "columns": 48, "rows": 12},
				input:  tv,
			},
			{
				name: "explicit_ntcharts_spec_json",
				params: map[string]any{
					"chart":   "auto",
					"columns": 56,
					"rows":    14,
				},
				input: mustJSONVal(t, `{"type":"bar","title":"Spec Direct","width":56,"height":12,"x_axis":{"type":"category","labels":["Q1","Q2","Q3"]},"data":{"series":[{"name":"Rev","values":[{"x":"Q1","y":12},{"x":"Q2","y":19},{"x":"Q3","y":27}]}]}}`),
			},
		}

		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				rawNode, err := newNTChartsSurfaceNode(nebula.NodeInit{
					ID:     tc.name,
					Type:   NTChartsSurfaceID,
					Params: nebula.NewParams(tc.params),
				})
				if err != nil {
					t.Fatalf("newNTChartsSurfaceNode: %v", err)
				}
				surf := rawNode.(*NTChartsSurface)
				view, _, err := surf.renderChartANSI(tc.input, surf.defaultCols, surf.defaultRows, surf.defaultTitle)
				if err != nil {
					t.Fatalf("renderChartANSI(%s): %v", tc.name, err)
				}
				if strings.TrimSpace(ansi.Strip(view)) == "" {
					t.Fatalf("empty chart view for %s", tc.name)
				}
				// Verify rasterizer handles every chart variant cleanly without panic.
				rgba := renderANSIChartToRGBA(view, surf.defaultCols)
				if rgba.Bounds().Dx() <= 0 || rgba.Bounds().Dy() <= 0 {
					t.Fatalf("invalid raster bounds for %s: %v", tc.name, rgba.Bounds())
				}
			})
		}
	})

	t.Run("scalar_streamline_and_empty_table_placeholder", func(t *testing.T) {
		rawNode, err := newNTChartsSurfaceNode(nebula.NodeInit{
			ID:   "stream",
			Type: NTChartsSurfaceID,
			Params: nebula.NewParams(map[string]any{
				"chart":   "auto",
				"title":   "Live Wave",
				"window":  16,
				"columns": 50,
				"rows":    12,
			}),
		})
		if err != nil {
			t.Fatalf("newNTChartsSurfaceNode: %v", err)
		}
		surf := rawNode.(*NTChartsSurface)
		var lastView string
		for i := range 24 {
			nv, _ := nebula.NumberValue(math.Sin(float64(i)*0.3)*50 + 50)
			v, _, err := surf.renderChartANSI(nv, 50, 12, "Live Wave")
			if err != nil {
				t.Fatalf("renderChartANSI(step %d): %v", i, err)
			}
			lastView = v
		}
		if !strings.Contains(ansi.Strip(lastView), "Live Wave") {
			t.Fatalf("expected streamline header 'Live Wave', got:\n%s", ansi.Strip(lastView))
		}
		surf.mu.RLock()
		bufLen := len(surf.streamBuf)
		surf.mu.RUnlock()
		if bufLen != 16 {
			t.Fatalf("expected bounded rolling window of 16 samples, got %d", bufLen)
		}

		// Empty 0-row table renders graceful placeholder without failing.
		emptyTbl, err := nebula.NewTable("filtered", "", []nebula.Column{
			{Name: "category", Kind: nebula.ColumnString, Strings: []string{}},
			{Name: "value", Kind: nebula.ColumnNumber, Numbers: []float64{}},
		})
		if err != nil {
			t.Fatalf("NewTable(empty): %v", err)
		}
		ev, _ := nebula.TableValue(emptyTbl)
		emptyView, _, err := surf.renderChartANSI(ev, 50, 10, "Empty Check")
		if err != nil {
			t.Fatalf("renderChartANSI(empty): %v", err)
		}
		if !strings.Contains(ansi.Strip(emptyView), "(no data rows)") {
			t.Fatalf("expected (no data rows) placeholder, got:\n%s", ansi.Strip(emptyView))
		}
	})
}

func countNonCardPixels(frm *nebula.Frame) int {
	img := frm.RGBA()
	b := img.Bounds()
	count := 0
	for y := b.Min.Y + 1; y < b.Max.Y-1; y++ {
		for x := b.Min.X + 1; x < b.Max.X-1; x++ {
			off := img.PixOffset(x, y)
			r, g, bl := img.Pix[off], img.Pix[off+1], img.Pix[off+2]
			if r != chartCardBG.R || g != chartCardBG.G || bl != chartCardBG.B {
				count++
			}
		}
	}
	return count
}

func mustJSONVal(t *testing.T, raw string) nebula.Value {
	t.Helper()
	v, err := nebula.JSONValue([]byte(raw))
	if err != nil {
		t.Fatalf("JSONValue: %v", err)
	}
	return v
}

type noopTestNode struct{}

func (noopTestNode) Close() error { return nil }

type captureEmitter struct {
	vals *map[string]nebula.Value
}

func (c captureEmitter) Emit(_ context.Context, outlet string, val nebula.Value) error {
	if *c.vals == nil {
		*c.vals = make(map[string]nebula.Value)
	}
	(*c.vals)[outlet] = val
	return nil
}
