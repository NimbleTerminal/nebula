// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/NimbleMarkets/ntcharts/v2/canvas/runes"
	"github.com/NimbleMarkets/ntcharts/v2/linechart"
	"github.com/NimbleMarkets/ntcharts/v2/linechart/streamlinechart"
	ntchartsspec "github.com/NimbleMarkets/ntcharts/v2/spec"
	"github.com/mattn/go-runewidth"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// NTChartsSurfaceID is the node type identifier for the ntcharts terminal & raster chart surface.
var NTChartsSurfaceID = nodegraph.MustParseTypeID("surface/ntcharts@1")

type viewModel interface {
	View() string
}

// NTChartsSurfaceDescriptor returns the NodeDescriptor for surface/ntcharts@1.
//
// surface/ntcharts@1 is FrameBound: incoming tabular, JSON, or scalar data on
// its hot "data" inlet coalesces to the global 60 Hz frame clock, while cold
// inlets ("title", "columns", "rows") adjust labels and viewport dimensions.
func NTChartsSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          NTChartsSurfaceID,
			Description: "Renders bar, line, timeseries, OHLC candlestick, heatmap, scatter, sparkline, and streamline charts via ntcharts/v2.",
			Inlets: []nodegraph.PortDef{
				{Name: "data", Type: nodegraph.TypeAny, Required: true, Description: "Table, ntcharts Spec/row JSON, CSV bytes/string, or scalar number stream (hot)."},
				{Name: "title", Type: nodegraph.TypeString, Description: "Dynamic chart title override (cold)."},
				{Name: "columns", Type: nodegraph.TypeNumber, Description: "Terminal cell width override 20..300 (cold)."},
				{Name: "rows", Type: nodegraph.TypeNumber, Description: "Terminal cell height override 6..120 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "rendered", Type: nodegraph.TypeEvent, Description: "Emits after each completed frame render."},
				{Name: "frame", Type: rgba8FrameType, Description: "Rendered RGBA8 chart image when mode is raster."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "chart",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "bar", "line", "timeseries", "ohlc", "heatmap", "scatter", "sparkline", "streamline"},
					Description: "Chart family (auto infers ohlc, timeseries, bar, line, or streamline from input shape).",
				},
				{
					Name:        "mode",
					Type:        nodegraph.ParamString,
					Default:     "tty",
					Enum:        []string{"tty", "raster", "discard"},
					Description: "Surface output backend: tty (ANSI terminal chart), raster (RGBA8 frame), or discard.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional chart title rendered above the plot.",
				},
				{
					Name:        "x",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional X-axis, category, or timestamp column name.",
				},
				{
					Name:        "y",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional comma-separated Y-series column names.",
				},
				{
					Name:        "y2",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional right-hand Y2 series column name (line, scatter, timeseries, or bar+line combo).",
				},
				{
					Name:        "z",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional Z-value column name for sparse (x, y, z) heatmap tables.",
				},
				{
					Name:        "orientation",
					Type:        nodegraph.ParamString,
					Default:     "vertical",
					Enum:        []string{"vertical", "horizontal"},
					Description: "Bar orientation (vertical or horizontal).",
				},
				{
					Name:        "stacked",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Stack multiple series on bar charts.",
				},
				{
					Name:        "volume",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Render volume subpanel below OHLC candlesticks when volume data is present.",
				},
				{
					Name:        "candle_style",
					Type:        nodegraph.ParamString,
					Default:     "block",
					Enum:        []string{"line", "block"},
					Description: "OHLC candlestick body style.",
				},
				{
					Name:        "scale",
					Type:        nodegraph.ParamString,
					Default:     "linear",
					Enum:        []string{"linear", "log"},
					Description: "Y-axis scale (linear or log).",
				},
				{
					Name:        "show_legend",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Display series colour legend in the header line.",
				},
				{
					Name:        "palette",
					Type:        nodegraph.ParamString,
					Default:     "nebula",
					Enum:        []string{"nebula", "emerald", "amber", "mono"},
					Description: "Colour theme palette.",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamInt,
					Default:     78,
					Min:         nodegraph.FloatBound(20),
					Max:         nodegraph.FloatBound(300),
					Description: "Default width in terminal character cells.",
				},
				{
					Name:        "rows",
					Type:        nodegraph.ParamInt,
					Default:     20,
					Min:         nodegraph.FloatBound(6),
					Max:         nodegraph.FloatBound(120),
					Description: "Default height in terminal character rows.",
				},
				{
					Name:        "window",
					Type:        nodegraph.ParamInt,
					Default:     120,
					Min:         nodegraph.FloatBound(8),
					Max:         nodegraph.FloatBound(2048),
					Description: "Rolling sample window for scalar number streams.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		FrameBound: true,
		Factory:    newNTChartsSurfaceNode,
	}
}

// NTChartsSurface is the concrete runtime instance for surface/ntcharts@1.
type NTChartsSurface struct {
	host         nebula.HostServices
	chart        string
	mode         string
	defaultTitle string
	xCol         string
	yCols        []string
	y2Col        string
	zCol         string
	orientation  string
	stacked      bool
	volume       bool
	candleStyle  string
	scale        string
	showLegend   bool
	palette      string
	defaultCols  int
	defaultRows  int
	window       int

	mu          sync.RWMutex
	renderCount uint64
	streamBuf   []float64
	lastTTY     string
	lastFrame   *nebula.Frame
	lastSpec    *ntchartsspec.Spec
	ttyState    ttySurfaceState
}

func newNTChartsSurfaceNode(init nebula.NodeInit) (nebula.Node, error) {
	chart := strings.ToLower(strings.TrimSpace(init.Params.String("chart", "auto")))
	switch chart {
	case "auto", "bar", "line", "timeseries", "ohlc", "heatmap", "scatter", "sparkline", "streamline":
	default:
		return nil, fmt.Errorf("%w: unsupported chart %q", nodegraph.ErrInvalidParam, chart)
	}
	mode := strings.ToLower(strings.TrimSpace(init.Params.String("mode", "tty")))
	switch mode {
	case "tty", "raster", "discard":
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", nodegraph.ErrInvalidParam, mode)
	}
	orient := strings.ToLower(strings.TrimSpace(init.Params.String("orientation", "vertical")))
	switch orient {
	case "vertical", "horizontal":
	default:
		return nil, fmt.Errorf("%w: unsupported orientation %q", nodegraph.ErrInvalidParam, orient)
	}
	candleStyle := strings.ToLower(strings.TrimSpace(init.Params.String("candle_style", "block")))
	switch candleStyle {
	case "line", "block":
	default:
		return nil, fmt.Errorf("%w: unsupported candle_style %q", nodegraph.ErrInvalidParam, candleStyle)
	}
	scale := strings.ToLower(strings.TrimSpace(init.Params.String("scale", "linear")))
	switch scale {
	case "linear", "log":
	default:
		return nil, fmt.Errorf("%w: unsupported scale %q", nodegraph.ErrInvalidParam, scale)
	}
	palette := strings.ToLower(strings.TrimSpace(init.Params.String("palette", "nebula")))
	switch palette {
	case "nebula", "emerald", "amber", "mono":
	default:
		return nil, fmt.Errorf("%w: unsupported palette %q", nodegraph.ErrInvalidParam, palette)
	}

	cols := int(init.Params.Int("columns", 78))
	if cols < 20 || cols > 300 {
		return nil, fmt.Errorf("%w: columns %d outside 20..300", nodegraph.ErrInvalidParam, cols)
	}
	rows := int(init.Params.Int("rows", 20))
	if rows < 6 || rows > 120 {
		return nil, fmt.Errorf("%w: rows %d outside 6..120", nodegraph.ErrInvalidParam, rows)
	}
	window := int(init.Params.Int("window", 120))
	if window < 8 || window > 2048 {
		return nil, fmt.Errorf("%w: window %d outside 8..2048", nodegraph.ErrInvalidParam, window)
	}

	var yCols []string
	if rawY := strings.TrimSpace(init.Params.String("y", "")); rawY != "" {
		for _, part := range strings.Split(rawY, ",") {
			if c := strings.TrimSpace(part); c != "" {
				yCols = append(yCols, c)
			}
		}
	}

	return &NTChartsSurface{
		host:         init.Host,
		chart:        chart,
		mode:         mode,
		defaultTitle: sanitizeSingleLineTitle(init.Params.String("title", "")),
		xCol:         strings.TrimSpace(init.Params.String("x", "")),
		yCols:        yCols,
		y2Col:        strings.TrimSpace(init.Params.String("y2", "")),
		zCol:         strings.TrimSpace(init.Params.String("z", "")),
		orientation:  orient,
		stacked:      init.Params.Bool("stacked", false),
		volume:       init.Params.Bool("volume", false),
		candleStyle:  candleStyle,
		scale:        scale,
		showLegend:   init.Params.Bool("show_legend", true),
		palette:      palette,
		defaultCols:  cols,
		defaultRows:  rows,
		window:       window,
	}, nil
}

type legendBadge struct {
	name  string
	color string
}

// OnFrame implements nebula.FrameNode.
func (s *NTChartsSurface) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dataVal, ok := state.Get("data")
	if !ok {
		return nil
	}

	cols := s.defaultCols
	if cv, ok := state.Get("columns"); ok {
		if n, okN := cv.Number(); okN && !math.IsNaN(n) && !math.IsInf(n, 0) {
			cols = max(20, min(300, int(math.Round(n))))
		}
	}
	rows := s.defaultRows
	if rv, ok := state.Get("rows"); ok {
		if n, okN := rv.Number(); okN && !math.IsNaN(n) && !math.IsInf(n, 0) {
			rows = max(6, min(120, int(math.Round(n))))
		}
	}
	title := s.defaultTitle
	if tv, ok := state.Get("title"); ok {
		if str, okS := tv.StringVal(); okS {
			title = sanitizeSingleLineTitle(str)
		}
	}

	if s.mode == "tty" {
		rows = clampTTYMaxRows(s.host.Output(), rows, false)
		rows = max(6, rows)
	}

	renderedANSI, builtSpec, err := s.renderChartANSI(dataVal, cols, rows, title)
	if err != nil {
		return err
	}

	var (
		ttyText string
		frm     *nebula.Frame
	)

	switch s.mode {
	case "tty":
		ttyText = renderedANSI
		if err := s.ttyState.writeFrame(s.host.Output(), ttyText, nil); err != nil {
			return fmt.Errorf("ntcharts output write: %w", err)
		}

	case "raster":
		rgba := renderANSIChartToRGBA(renderedANSI, cols)
		frm, err = nebula.NewRGBAFrame(rgba)
		if err != nil {
			return err
		}
		frmVal, err := nebula.FrameValue(frm)
		if err != nil {
			return err
		}
		if err := out.Emit(ctx, "frame", frmVal); err != nil {
			return err
		}

	case "discard":
		// Validated and built chart above; suppress output emission.
	}

	s.mu.Lock()
	s.renderCount++
	s.lastTTY = ttyText
	s.lastFrame = frm
	s.lastSpec = builtSpec
	s.mu.Unlock()

	s.host.NotifyRender(nebula.FrameRenderEvent{
		Tick:  tick,
		TTY:   ttyText,
		Frame: frm,
	})

	return out.Emit(ctx, "rendered", nebula.BangValue())
}

// Close implements nebula.Node.
func (s *NTChartsSurface) Close() error { return nil }

// RenderCount returns the number of frames rendered by this surface.
func (s *NTChartsSurface) RenderCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.renderCount
}

// LastTTY returns the most recently rendered ANSI terminal chart string (in "tty" mode).
func (s *NTChartsSurface) LastTTY() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastTTY
}

// LastFrame returns the most recently rendered RGBA8 chart frame (in "raster" mode).
func (s *NTChartsSurface) LastFrame() *nebula.Frame {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFrame
}

// LastSpec returns a snapshot pointer to the last resolved ntcharts Spec (when Spec-backed).
func (s *NTChartsSurface) LastSpec() *ntchartsspec.Spec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastSpec
}

func (s *NTChartsSurface) renderChartANSI(
	dataVal nebula.Value,
	cols, rows int,
	titleOverride string,
) (string, *ntchartsspec.Spec, error) {
	// 1. Scalar number stream -> append to bounded rolling window.
	if dataVal.Type().Base == nodegraph.BaseNumber {
		num, _ := dataVal.Number()
		s.mu.Lock()
		s.streamBuf = append(s.streamBuf, num)
		if len(s.streamBuf) > s.window {
			s.streamBuf = slices.Clone(s.streamBuf[len(s.streamBuf)-s.window:])
		}
		bufSnap := slices.Clone(s.streamBuf)
		s.mu.Unlock()

		effChart := s.chart
		if effChart == "auto" {
			effChart = "streamline"
		}
		if effChart == "streamline" {
			view, err := s.renderStreamlineSeries(
				[]namedFloatSeries{{name: "stream", values: bufSnap}},
				"",
				nil,
				cols,
				rows,
				titleOverride,
			)
			return view, nil, err
		}
		seq := make([]float64, len(bufSnap))
		for i := range seq {
			seq[i] = float64(i + 1)
		}
		tbl, err := nebula.NewTable("stream", "", []nebula.Column{
			{Name: "seq", Kind: nebula.ColumnNumber, Numbers: seq},
			{Name: "value", Kind: nebula.ColumnNumber, Numbers: bufSnap},
		})
		if err != nil {
			return "", nil, err
		}
		return s.renderTableChart(tbl, cols, rows, titleOverride)
	}

	// 2. Check for native ntcharts/v2/spec.Spec JSON payload before table parsing.
	if raw, okRaw := extractRawBytes(dataVal); okRaw {
		if sp, okSpec, specErr := tryDecodeNTChartsSpec(raw); specErr != nil {
			return "", nil, specErr
		} else if okSpec {
			return s.renderExplicitSpec(sp, cols, rows, titleOverride)
		}
	}

	// 3. Extract or parse *nebula.Table.
	var (
		tbl *nebula.Table
		err error
	)
	switch dataVal.Type().Base {
	case nodegraph.BaseTable:
		var ok bool
		tbl, ok = dataVal.Table()
		if !ok || tbl == nil {
			return "", nil, fmt.Errorf("%w: surface/ntcharts expected non-nil table", nebula.ErrInvalidValue)
		}
	case nodegraph.BaseJSON:
		raw, _ := dataVal.JSON()
		tbl, err = nebula.ParseTableJSON("", raw, "")
	case nodegraph.BaseBytes:
		raw, _ := dataVal.Bytes()
		tbl, err = parseBytesAsTable("", raw, "auto", "")
	case nodegraph.BaseString:
		str, _ := dataVal.StringVal()
		tbl, err = parseBytesAsTable("", []byte(str), "auto", "")
	default:
		return "", nil, fmt.Errorf("%w: surface/ntcharts cannot render %s", nebula.ErrInvalidValue, dataVal.Type())
	}
	if err != nil {
		return "", nil, err
	}

	return s.renderTableChart(tbl, cols, rows, titleOverride)
}

func extractRawBytes(v nebula.Value) ([]byte, bool) {
	switch v.Type().Base {
	case nodegraph.BaseJSON:
		return v.JSON()
	case nodegraph.BaseBytes:
		return v.Bytes()
	case nodegraph.BaseString:
		s, ok := v.StringVal()
		return []byte(s), ok
	default:
		return nil, false
	}
}

func tryDecodeNTChartsSpec(raw []byte) (ntchartsspec.Spec, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return ntchartsspec.Spec{}, false, nil
	}
	var probe struct {
		Type ntchartsspec.ChartType `json:"type"`
		Data json.RawMessage        `json:"data"`
		Heat json.RawMessage        `json:"heat"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return ntchartsspec.Spec{}, false, nil
	}
	if !probe.Type.IsKnown() || (len(probe.Data) == 0 && len(probe.Heat) == 0) {
		return ntchartsspec.Spec{}, false, nil
	}
	var sp ntchartsspec.Spec
	if err := json.Unmarshal(trimmed, &sp); err != nil {
		return ntchartsspec.Spec{}, true, fmt.Errorf("%w: invalid ntcharts spec JSON: %v", nebula.ErrInvalidValue, err)
	}
	return sp, true, nil
}

func (s *NTChartsSurface) renderExplicitSpec(
	sp ntchartsspec.Spec,
	cols, rows int,
	titleOverride string,
) (string, *ntchartsspec.Spec, error) {
	effTitle := sanitizeSingleLineTitle(sp.Title)
	if titleOverride != "" {
		effTitle = titleOverride
	}
	if len(sp.Theme.Palette) == 0 && sp.Type != ntchartsspec.ChartTypeOHLC {
		sp.Theme.Palette = paletteSeriesColors(s.palette)
	}
	if len(sp.Theme.Gradient) == 0 && sp.Type == ntchartsspec.ChartTypeHeatmap {
		sp.Theme.Gradient = paletteHeatmapGradient(s.palette)
	}

	badges := specLegendBadges(sp)
	header := formatChartHeader(effTitle, badges, s.showLegend, cols)
	plotRows := rows
	if header != "" {
		plotRows = max(4, rows-1)
	}
	sp.Width = cols
	sp.Height = plotRows

	if sp.Type == ntchartsspec.ChartTypeStreamline {
		var left []namedFloatSeries
		var y2Name string
		var y2Vals []float64
		for _, ser := range sp.Data.Series {
			vals := make([]float64, len(ser.Values))
			for i, pt := range ser.Values {
				vals[i] = pt.Y
			}
			if ser.YAxis == ntchartsspec.YAxisRight && y2Name == "" {
				y2Name = ser.Name
				y2Vals = vals
				continue
			}
			left = append(left, namedFloatSeries{name: ser.Name, values: vals})
		}
		view, err := s.renderStreamlineSeries(left, y2Name, y2Vals, cols, rows, effTitle)
		return view, &sp, err
	}

	built, err := ntchartsspec.Build(sp)
	if err != nil {
		return "", nil, fmt.Errorf("ntcharts spec build: %w", err)
	}
	vm, ok := built.(viewModel)
	if !ok {
		return "", nil, fmt.Errorf("ntcharts model %T does not implement View()", built)
	}
	body := vm.View()
	if header != "" {
		return header + "\n" + body, &sp, nil
	}
	return body, &sp, nil
}

type namedFloatSeries struct {
	name   string
	values []float64
}

func (s *NTChartsSurface) renderStreamlineSeries(
	left []namedFloatSeries,
	y2Name string,
	y2Vals []float64,
	cols, rows int,
	title string,
) (string, error) {
	colors := paletteSeriesColors(s.palette)
	var badges []legendBadge
	for i, ser := range left {
		badges = append(badges, legendBadge{name: ser.name, color: colors[i%len(colors)]})
	}
	if y2Name != "" {
		badges = append(badges, legendBadge{name: y2Name + " (R)", color: colors[len(left)%len(colors)]})
	}
	header := formatChartHeader(title, badges, s.showLegend, cols)
	plotRows := rows
	if header != "" {
		plotRows = max(4, rows-1)
	}

	var opts []streamlinechart.Option
	if s.scale == "log" {
		opts = append(opts, streamlinechart.WithYScale(linechart.ScaleLog))
	}
	axisStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#64748b"))
	labelStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94a3b8"))
	opts = append(opts, streamlinechart.WithAxesStyles(axisStyle, labelStyle))

	if y2Name != "" && len(y2Vals) > 0 {
		y2Color := colors[len(left)%len(colors)]
		y2Axis := linechart.Axis{
			AutoMin:    true,
			AutoMax:    true,
			LabelStyle: lipgloss.NewStyle().Foreground(lipgloss.Color(y2Color)),
		}
		if s.scale == "log" {
			y2Axis.Scale = linechart.ScaleLog
		}
		opts = append(opts,
			streamlinechart.WithY2Axis(y2Axis),
			streamlinechart.WithDataSetYAxis(y2Name, linechart.YAxisRight),
		)
	}

	m := streamlinechart.New(cols, plotRows, opts...)
	for i, ser := range left {
		c := colors[i%len(colors)]
		st := lipgloss.NewStyle().Foreground(lipgloss.Color(c))
		name := ser.name
		if i == 0 && len(left) == 1 && y2Name == "" {
			name = streamlinechart.DefaultDataSetName
			m.SetStyles(runes.ArcLineStyle, st)
		} else {
			m.SetDataSetStyles(name, runes.ArcLineStyle, st)
		}
		for _, v := range ser.values {
			if s.scale == "log" && v <= 0 {
				continue
			}
			m.PushDataSet(name, v)
		}
	}
	if y2Name != "" && len(y2Vals) > 0 {
		y2Color := colors[len(left)%len(colors)]
		m.SetDataSetStyles(y2Name, runes.ArcLineStyle, lipgloss.NewStyle().Foreground(lipgloss.Color(y2Color)))
		for _, v := range y2Vals {
			if s.scale == "log" && v <= 0 {
				continue
			}
			m.PushDataSet(y2Name, v)
		}
	}
	m.DrawAll()
	body := m.View()
	if header != "" {
		return header + "\n" + body, nil
	}
	return body, nil
}

func (s *NTChartsSurface) renderTableChart(
	tbl *nebula.Table,
	cols, rows int,
	titleOverride string,
) (string, *ntchartsspec.Spec, error) {
	effTitle := titleOverride
	if effTitle == "" && s.defaultTitle == "" && tbl.Name() != "" {
		effTitle = sanitizeSingleLineTitle(tbl.Name())
	}

	if tbl.NumRows() == 0 {
		return renderEmptyChartPlaceholder(effTitle, cols, rows), nil, nil
	}

	chartKind := s.resolveTableChartType(tbl)
	if chartKind == "streamline" {
		left, y2Name, y2Vals, err := s.extractFloatSeries(tbl)
		if err != nil {
			return "", nil, err
		}
		view, err := s.renderStreamlineSeries(left, y2Name, y2Vals, cols, rows, effTitle)
		return view, nil, err
	}

	sp, err := s.buildSpecFromTable(tbl, chartKind)
	if err != nil {
		return "", nil, err
	}
	sp.Title = effTitle
	return s.renderExplicitSpec(sp, cols, rows, effTitle)
}

func (s *NTChartsSurface) resolveTableChartType(tbl *nebula.Table) string {
	if s.chart != "auto" {
		return s.chart
	}
	if hasOHLCColumns(tbl) {
		return "ohlc"
	}
	if xCol, ok := s.selectXColumn(tbl); ok {
		switch xCol.Kind {
		case nebula.ColumnTime:
			return "timeseries"
		case nebula.ColumnString:
			return "bar"
		}
	}
	if rows := s.defaultRows; rows <= 8 && countNumericColumns(tbl) == 1 {
		return "sparkline"
	}
	return "line"
}

func hasOHLCColumns(tbl *nebula.Table) bool {
	if tbl.Format() == "ohlc" {
		return true
	}
	_, okO := lookupAnyColumn(tbl, "open", "o")
	_, okH := lookupAnyColumn(tbl, "high", "h")
	_, okL := lookupAnyColumn(tbl, "low", "l")
	_, okC := lookupAnyColumn(tbl, "close", "c")
	return okO && okH && okL && okC
}

func lookupAnyColumn(tbl *nebula.Table, candidates ...string) (nebula.Column, bool) {
	for _, name := range candidates {
		if c, ok := tbl.ColumnByNameFold(name); ok && c.Kind == nebula.ColumnNumber {
			return c, true
		}
	}
	return nebula.Column{}, false
}

func countNumericColumns(tbl *nebula.Table) int {
	n := 0
	for i := range tbl.NumCols() {
		if c, ok := tbl.ColumnAt(i); ok && c.Kind == nebula.ColumnNumber {
			n++
		}
	}
	return n
}

func (s *NTChartsSurface) selectXColumn(tbl *nebula.Table) (nebula.Column, bool) {
	if s.xCol != "" {
		return tbl.ColumnByNameFold(s.xCol)
	}
	// Prefer first time column, then first string column.
	for i := range tbl.NumCols() {
		if c, ok := tbl.ColumnAt(i); ok && c.Kind == nebula.ColumnTime {
			return c, true
		}
	}
	for i := range tbl.NumCols() {
		if c, ok := tbl.ColumnAt(i); ok && c.Kind == nebula.ColumnString {
			return c, true
		}
	}
	// If there are >= 2 numeric columns and x wasn't specified, keep X implicit (0..N-1)
	// unless the first column is named "x", "seq", "index", or "step".
	for _, candidate := range []string{"x", "seq", "index", "step"} {
		if c, ok := tbl.ColumnByNameFold(candidate); ok && c.Kind == nebula.ColumnNumber && countNumericColumns(tbl) >= 2 {
			return c, true
		}
	}
	return nebula.Column{}, false
}

func (s *NTChartsSurface) selectYColumns(tbl *nebula.Table, excludeNames map[string]bool, singleDefault bool) ([]nebula.Column, error) {
	if len(s.yCols) > 0 {
		out := make([]nebula.Column, 0, len(s.yCols))
		for _, name := range s.yCols {
			c, ok := tbl.ColumnByNameFold(name)
			if !ok {
				return nil, fmt.Errorf("%w: surface/ntcharts unknown y column %q", nebula.ErrInvalidValue, name)
			}
			if c.Kind != nebula.ColumnNumber {
				return nil, fmt.Errorf("%w: surface/ntcharts y column %q must be numeric (got %s)", nebula.ErrInvalidValue, c.Name, c.Kind)
			}
			out = append(out, c)
		}
		return out, nil
	}

	var out []nebula.Column
	for i := range tbl.NumCols() {
		c, ok := tbl.ColumnAt(i)
		if !ok || c.Kind != nebula.ColumnNumber {
			continue
		}
		if excludeNames[strings.ToLower(c.Name)] {
			continue
		}
		out = append(out, c)
		if singleDefault {
			break
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: surface/ntcharts table has no numeric Y columns to plot", nebula.ErrInvalidValue)
	}
	return out, nil
}

func (s *NTChartsSurface) extractFloatSeries(tbl *nebula.Table) ([]namedFloatSeries, string, []float64, error) {
	excluded := map[string]bool{}
	if xCol, ok := s.selectXColumn(tbl); ok {
		excluded[strings.ToLower(xCol.Name)] = true
	}
	var y2Name string
	var y2Vals []float64
	if s.y2Col != "" {
		c2, ok := tbl.ColumnByNameFold(s.y2Col)
		if !ok || c2.Kind != nebula.ColumnNumber {
			return nil, "", nil, fmt.Errorf("%w: invalid numeric y2 column %q", nebula.ErrInvalidValue, s.y2Col)
		}
		excluded[strings.ToLower(c2.Name)] = true
		y2Name = c2.Name
		for r := range tbl.NumRows() {
			if !c2.IsNull(r) {
				y2Vals = append(y2Vals, c2.Numbers[r])
			}
		}
	}
	yCols, err := s.selectYColumns(tbl, excluded, false)
	if err != nil {
		return nil, "", nil, err
	}
	left := make([]namedFloatSeries, len(yCols))
	for i, c := range yCols {
		vals := make([]float64, 0, tbl.NumRows())
		for r := range tbl.NumRows() {
			if !c.IsNull(r) {
				vals = append(vals, c.Numbers[r])
			}
		}
		left[i] = namedFloatSeries{name: c.Name, values: vals}
	}
	return left, y2Name, y2Vals, nil
}

func (s *NTChartsSurface) buildSpecFromTable(tbl *nebula.Table, chartKind string) (ntchartsspec.Spec, error) {
	switch chartKind {
	case "ohlc":
		return s.buildOHLCSpec(tbl)
	case "heatmap":
		return s.buildHeatmapSpec(tbl)
	case "sparkline":
		return s.buildSparklineSpec(tbl)
	default:
		return s.buildCartesianSpec(tbl, ntchartsspec.ChartType(chartKind))
	}
}

func (s *NTChartsSurface) buildOHLCSpec(tbl *nebula.Table) (ntchartsspec.Spec, error) {
	oCol, okO := lookupAnyColumn(tbl, "open", "o")
	hCol, okH := lookupAnyColumn(tbl, "high", "h")
	lCol, okL := lookupAnyColumn(tbl, "low", "l")
	cCol, okC := lookupAnyColumn(tbl, "close", "c")
	if !okO || !okH || !okL || !okC {
		return ntchartsspec.Spec{}, fmt.Errorf("%w: ohlc chart requires numeric open, high, low, close columns", nebula.ErrInvalidValue)
	}
	vCol, hasVolCol := lookupAnyColumn(tbl, "volume", "vol", "v")

	// Resolve time column (or synthesize 1-hour intervals from a deterministic epoch).
	var (
		tCol    nebula.Column
		hasTCol bool
	)
	if s.xCol != "" {
		tCol, hasTCol = tbl.ColumnByNameFold(s.xCol)
	} else {
		for _, name := range []string{"time", "timestamp", "date", "t", "ts"} {
			if c, ok := tbl.ColumnByNameFold(name); ok {
				tCol = c
				hasTCol = true
				break
			}
		}
		if !hasTCol {
			for i := range tbl.NumCols() {
				if c, ok := tbl.ColumnAt(i); ok && c.Kind == nebula.ColumnTime {
					tCol = c
					hasTCol = true
					break
				}
			}
		}
	}

	baseEpoch := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pts := make([]ntchartsspec.OHLCPoint, 0, tbl.NumRows())
	for r := range tbl.NumRows() {
		if oCol.IsNull(r) || hCol.IsNull(r) || lCol.IsNull(r) || cCol.IsNull(r) {
			continue
		}
		ptTime := resolveRowTime(tCol, hasTCol, r, baseEpoch)
		pt := ntchartsspec.OHLCPoint{
			T: ptTime,
			O: oCol.Numbers[r],
			H: hCol.Numbers[r],
			L: lCol.Numbers[r],
			C: cCol.Numbers[r],
		}
		if hasVolCol && !vCol.IsNull(r) && vCol.Numbers[r] >= 0 {
			vv := vCol.Numbers[r]
			pt.V = &vv
		}
		pts = append(pts, pt)
	}
	if len(pts) == 0 {
		return ntchartsspec.Spec{}, fmt.Errorf("%w: ohlc table contains zero complete candle rows", nebula.ErrInvalidValue)
	}

	seriesName := tbl.Name()
	if seriesName == "" {
		seriesName = "OHLC"
	}
	sp := ntchartsspec.Spec{
		Type: ntchartsspec.ChartTypeOHLC,
		Data: ntchartsspec.Data{
			Series: []ntchartsspec.Series{
				{
					Name: seriesName,
					OHLC: pts,
				},
			},
		},
		Options: ntchartsspec.Options{
			Volume:      s.volume && hasVolCol,
			CandleStyle: s.candleStyle,
		},
		Theme: ntchartsspec.Theme{
			Palette: paletteOHLCColors(s.palette),
		},
	}
	if s.scale == "log" {
		sp.YAxis.Scale = ntchartsspec.ScaleLog
	}
	return sp, nil
}

func resolveRowTime(col nebula.Column, hasCol bool, row int, base time.Time) time.Time {
	if !hasCol || col.IsNull(row) {
		return base.Add(time.Duration(row) * time.Hour)
	}
	switch col.Kind {
	case nebula.ColumnTime:
		return time.UnixMilli(col.Times[row]).UTC()
	case nebula.ColumnString:
		if t, ok := ntchartsspec.PointTime(col.Strings[row]); ok {
			return t.UTC()
		}
	case nebula.ColumnNumber:
		v := col.Numbers[row]
		if v >= 1e11 { // epoch milliseconds
			return time.UnixMilli(int64(math.Round(v))).UTC()
		}
		if v >= 1e8 { // epoch seconds
			return time.UnixMilli(int64(math.Round(v * 1000))).UTC()
		}
		return base.Add(time.Duration(v * float64(time.Hour)))
	}
	return base.Add(time.Duration(row) * time.Hour)
}

func (s *NTChartsSurface) buildHeatmapSpec(tbl *nebula.Table) (ntchartsspec.Spec, error) {
	// Mode A: Sparse (x, y, z) cells when z param is set (or table has exact x, y, z columns).
	zName := s.zCol
	if zName == "" && tbl.NumCols() == 3 {
		if _, okX := tbl.ColumnByNameFold("x"); okX {
			if _, okY := tbl.ColumnByNameFold("y"); okY {
				if zc, okZ := tbl.ColumnByNameFold("z"); okZ && zc.Kind == nebula.ColumnNumber {
					zName = zc.Name
				}
			}
		}
	}
	if zName != "" {
		return s.buildSparseHeatmapSpec(tbl, zName)
	}

	// Mode B: Dense matrix — optional string/time first column provides row labels,
	// remaining numeric columns form Matrix[row][col] with column headers as X labels.
	var (
		rowLabels []string
		colLabels []string
		numCols   []nebula.Column
	)
	for i := range tbl.NumCols() {
		c, _ := tbl.ColumnAt(i)
		if i == 0 && (c.Kind == nebula.ColumnString || c.Kind == nebula.ColumnTime) {
			rowLabels = formatColumnLabels(c)
			continue
		}
		if c.Kind == nebula.ColumnNumber {
			colLabels = append(colLabels, c.Name)
			numCols = append(numCols, c)
		}
	}
	if len(numCols) == 0 {
		return ntchartsspec.Spec{}, fmt.Errorf("%w: heatmap requires numeric matrix columns or (x, y, z) columns", nebula.ErrInvalidValue)
	}
	matrix := make([][]float64, tbl.NumRows())
	for r := range tbl.NumRows() {
		row := make([]float64, len(numCols))
		for cIdx, col := range numCols {
			if !col.IsNull(r) {
				row[cIdx] = col.Numbers[r]
			}
		}
		matrix[r] = row
	}
	return ntchartsspec.Spec{
		Type:  ntchartsspec.ChartTypeHeatmap,
		XAxis: ntchartsspec.XAxis{Labels: colLabels},
		YAxis: ntchartsspec.YAxis{Labels: rowLabels},
		Heat:  &ntchartsspec.HeatData{Matrix: matrix},
		Theme: ntchartsspec.Theme{Gradient: paletteHeatmapGradient(s.palette)},
	}, nil
}

func (s *NTChartsSurface) buildSparseHeatmapSpec(tbl *nebula.Table, zName string) (ntchartsspec.Spec, error) {
	zCol, ok := tbl.ColumnByNameFold(zName)
	if !ok || zCol.Kind != nebula.ColumnNumber {
		return ntchartsspec.Spec{}, fmt.Errorf("%w: heatmap z column %q must be numeric", nebula.ErrInvalidValue, zName)
	}
	xName := s.xCol
	if xName == "" {
		xName = "x"
	}
	yName := "y"
	if len(s.yCols) > 0 {
		yName = s.yCols[0]
	}
	xCol, okX := tbl.ColumnByNameFold(xName)
	yCol, okY := tbl.ColumnByNameFold(yName)
	if !okX || !okY {
		return ntchartsspec.Spec{}, fmt.Errorf("%w: sparse heatmap requires x (%q) and y (%q) columns", nebula.ErrInvalidValue, xName, yName)
	}

	var (
		xLabels []string
		yLabels []string
		xIdxMap = make(map[string]int)
		yIdxMap = make(map[string]int)
		cells   []ntchartsspec.HeatCell
	)
	for r := range tbl.NumRows() {
		if xCol.IsNull(r) || yCol.IsNull(r) || zCol.IsNull(r) {
			continue
		}
		var cx, cy float64
		if xCol.Kind == nebula.ColumnNumber {
			cx = math.Max(0, xCol.Numbers[r])
		} else {
			lbl := formatCellLabel(xCol, r)
			idx, exists := xIdxMap[lbl]
			if !exists {
				idx = len(xLabels)
				xIdxMap[lbl] = idx
				xLabels = append(xLabels, lbl)
			}
			cx = float64(idx)
		}
		if yCol.Kind == nebula.ColumnNumber {
			cy = math.Max(0, yCol.Numbers[r])
		} else {
			lbl := formatCellLabel(yCol, r)
			idx, exists := yIdxMap[lbl]
			if !exists {
				idx = len(yLabels)
				yIdxMap[lbl] = idx
				yLabels = append(yLabels, lbl)
			}
			cy = float64(idx)
		}
		cells = append(cells, ntchartsspec.HeatCell{X: cx, Y: cy, Z: zCol.Numbers[r]})
	}
	return ntchartsspec.Spec{
		Type:  ntchartsspec.ChartTypeHeatmap,
		XAxis: ntchartsspec.XAxis{Labels: xLabels},
		YAxis: ntchartsspec.YAxis{Labels: yLabels},
		Heat:  &ntchartsspec.HeatData{Cells: cells},
		Theme: ntchartsspec.Theme{Gradient: paletteHeatmapGradient(s.palette)},
	}, nil
}

func (s *NTChartsSurface) buildSparklineSpec(tbl *nebula.Table) (ntchartsspec.Spec, error) {
	excluded := map[string]bool{}
	if xCol, ok := s.selectXColumn(tbl); ok {
		excluded[strings.ToLower(xCol.Name)] = true
	}
	yCols, err := s.selectYColumns(tbl, excluded, true)
	if err != nil {
		return ntchartsspec.Spec{}, err
	}
	col := yCols[0]
	pts := make([]ntchartsspec.DataPoint, 0, tbl.NumRows())
	for r := range tbl.NumRows() {
		if !col.IsNull(r) {
			pts = append(pts, ntchartsspec.DataPoint{Y: col.Numbers[r]})
		}
	}
	return ntchartsspec.Spec{
		Type: ntchartsspec.ChartTypeSparkline,
		Data: ntchartsspec.Data{
			Series: []ntchartsspec.Series{{Name: col.Name, Values: pts}},
		},
		Theme: ntchartsspec.Theme{Palette: paletteSeriesColors(s.palette)},
	}, nil
}

func (s *NTChartsSurface) buildCartesianSpec(tbl *nebula.Table, chartType ntchartsspec.ChartType) (ntchartsspec.Spec, error) {
	excluded := map[string]bool{}
	xCol, hasX := s.selectXColumn(tbl)
	if hasX {
		excluded[strings.ToLower(xCol.Name)] = true
	}

	var (
		hasY2 bool
		y2Col nebula.Column
	)
	if s.y2Col != "" {
		var ok bool
		y2Col, ok = tbl.ColumnByNameFold(s.y2Col)
		if !ok || y2Col.Kind != nebula.ColumnNumber {
			return ntchartsspec.Spec{}, fmt.Errorf("%w: surface/ntcharts invalid numeric y2 column %q", nebula.ErrInvalidValue, s.y2Col)
		}
		excluded[strings.ToLower(y2Col.Name)] = true
		hasY2 = true
	}

	// Bar charts default to a single Y series unless stacked=true or multiple Y columns were explicitly requested.
	singleDefault := chartType == ntchartsspec.ChartTypeBar && !s.stacked && len(s.yCols) == 0
	yCols, err := s.selectYColumns(tbl, excluded, singleDefault)
	if err != nil {
		return ntchartsspec.Spec{}, err
	}

	sp := ntchartsspec.Spec{
		Type: chartType,
		Options: ntchartsspec.Options{
			Orientation: s.orientation,
			Stacked:     s.stacked || (chartType == ntchartsspec.ChartTypeBar && len(yCols) > 1 && !hasY2),
			ShowLegend:  s.showLegend,
		},
		Theme: ntchartsspec.Theme{
			Palette: paletteSeriesColors(s.palette),
		},
	}
	if s.scale == "log" && chartType != ntchartsspec.ChartTypeBar {
		sp.YAxis.Scale = ntchartsspec.ScaleLog
	}

	baseEpoch := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	switch chartType {
	case ntchartsspec.ChartTypeBar:
		labels := make([]string, tbl.NumRows())
		seenLabels := make(map[string]int, tbl.NumRows())
		for r := range tbl.NumRows() {
			var rawLbl string
			if hasX {
				rawLbl = truncateRunes(formatCellLabel(xCol, r), 16)
			}
			if rawLbl == "" {
				rawLbl = strconv.Itoa(r + 1)
			}
			seenLabels[rawLbl]++
			if count := seenLabels[rawLbl]; count > 1 {
				rawLbl = fmt.Sprintf("%s #%d", truncateRunes(rawLbl, 12), count)
			}
			labels[r] = rawLbl
		}
		sp.XAxis.Type = ntchartsspec.XAxisCategory
		sp.XAxis.Labels = labels

		for _, yc := range yCols {
			pts := make([]ntchartsspec.DataPoint, tbl.NumRows())
			for r := range tbl.NumRows() {
				var yv float64
				if !yc.IsNull(r) {
					yv = yc.Numbers[r]
				}
				pts[r] = ntchartsspec.DataPoint{X: labels[r], Y: yv}
			}
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   yc.Name,
				Values: pts,
			})
		}
		if hasY2 && len(sp.Data.Series) == 1 {
			// Categorical bar + right-axis line combo!
			pts := make([]ntchartsspec.DataPoint, 0, tbl.NumRows())
			for r := range tbl.NumRows() {
				if y2Col.IsNull(r) {
					continue
				}
				pts = append(pts, ntchartsspec.DataPoint{X: labels[r], Y: y2Col.Numbers[r]})
			}
			sp.Y2Axis = &ntchartsspec.YAxis{Title: y2Col.Name}
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   y2Col.Name,
				Type:   string(ntchartsspec.ChartTypeLine),
				YAxis:  ntchartsspec.YAxisRight,
				Values: pts,
			})
		}

	case ntchartsspec.ChartTypeTimeSeries:
		sp.XAxis.Type = ntchartsspec.XAxisTime
		buildTimePoints := func(yc nebula.Column) []ntchartsspec.DataPoint {
			pts := make([]ntchartsspec.DataPoint, 0, tbl.NumRows())
			for r := range tbl.NumRows() {
				if yc.IsNull(r) {
					continue
				}
				if sp.YAxis.Scale == ntchartsspec.ScaleLog && yc.Numbers[r] <= 0 {
					continue
				}
				pts = append(pts, ntchartsspec.DataPoint{
					X: resolveRowTime(xCol, hasX, r, baseEpoch),
					Y: yc.Numbers[r],
				})
			}
			return pts
		}
		for _, yc := range yCols {
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   yc.Name,
				Values: buildTimePoints(yc),
			})
		}
		if hasY2 {
			y2Axis := &ntchartsspec.YAxis{Title: y2Col.Name}
			if s.scale == "log" {
				y2Axis.Scale = ntchartsspec.ScaleLog
			}
			sp.Y2Axis = y2Axis
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   y2Col.Name,
				YAxis:  ntchartsspec.YAxisRight,
				Values: buildTimePoints(y2Col),
			})
		}

	default: // ChartTypeLine, ChartTypeScatter
		isCat := hasX && xCol.Kind == nebula.ColumnString
		var catLabels []string
		if isCat {
			sp.XAxis.Type = ntchartsspec.XAxisCategory
			seen := make(map[string]bool)
			for r := range tbl.NumRows() {
				lbl := formatCellLabel(xCol, r)
				if !seen[lbl] {
					seen[lbl] = true
					catLabels = append(catLabels, lbl)
				}
			}
			sp.XAxis.Labels = catLabels
		}

		buildXYPoints := func(yc nebula.Column, logScale bool) []ntchartsspec.DataPoint {
			pts := make([]ntchartsspec.DataPoint, 0, tbl.NumRows())
			for r := range tbl.NumRows() {
				if yc.IsNull(r) || (hasX && xCol.IsNull(r)) {
					continue
				}
				if logScale && yc.Numbers[r] <= 0 {
					continue
				}
				var xv any = float64(r)
				if hasX {
					switch xCol.Kind {
					case nebula.ColumnNumber:
						xv = xCol.Numbers[r]
					case nebula.ColumnTime:
						xv = float64(xCol.Times[r])
					case nebula.ColumnString:
						xv = xCol.Strings[r]
					}
				}
				pts = append(pts, ntchartsspec.DataPoint{X: xv, Y: yc.Numbers[r]})
			}
			return pts
		}

		logLeft := sp.YAxis.Scale == ntchartsspec.ScaleLog
		for _, yc := range yCols {
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   yc.Name,
				Values: buildXYPoints(yc, logLeft),
			})
		}
		if hasY2 {
			y2Axis := &ntchartsspec.YAxis{Title: y2Col.Name}
			if s.scale == "log" {
				y2Axis.Scale = ntchartsspec.ScaleLog
			}
			sp.Y2Axis = y2Axis
			sp.Data.Series = append(sp.Data.Series, ntchartsspec.Series{
				Name:   y2Col.Name,
				YAxis:  ntchartsspec.YAxisRight,
				Values: buildXYPoints(y2Col, s.scale == "log"),
			})
		}
	}

	return sp, nil
}

func formatColumnLabels(col nebula.Column) []string {
	out := make([]string, col.Len())
	for r := range col.Len() {
		out[r] = formatCellLabel(col, r)
	}
	return out
}

func formatCellLabel(col nebula.Column, row int) string {
	if col.IsNull(row) {
		return ""
	}
	switch col.Kind {
	case nebula.ColumnString:
		return col.Strings[row]
	case nebula.ColumnNumber:
		return strconv.FormatFloat(col.Numbers[row], 'g', -1, 64)
	case nebula.ColumnBool:
		return strconv.FormatBool(col.Bools[row])
	case nebula.ColumnTime:
		return time.UnixMilli(col.Times[row]).UTC().Format("2006-01-02")
	default:
		return ""
	}
}

func truncateRunes(s string, maxCols int) string {
	if runewidth.StringWidth(s) <= maxCols {
		return s
	}
	if maxCols <= 1 {
		return s[:min(len(s), 1)]
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if w+rw > maxCols-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String()
}

func specLegendBadges(sp ntchartsspec.Spec) []legendBadge {
	if sp.Type == ntchartsspec.ChartTypeHeatmap || sp.Type == ntchartsspec.ChartTypeSparkline {
		return nil
	}
	if sp.Type == ntchartsspec.ChartTypeOHLC {
		pal := sp.Theme.Palette
		up, down := "#2dd4bf", "#fb7185"
		if len(pal) >= 2 {
			up, down = pal[0], pal[1]
		}
		return []legendBadge{
			{name: "up", color: up},
			{name: "down", color: down},
		}
	}
	if len(sp.Data.Series) <= 1 && sp.Y2Axis == nil {
		return nil
	}
	pal := sp.Theme.Palette
	if len(pal) == 0 {
		pal = paletteSeriesColors("nebula")
	}
	badges := make([]legendBadge, 0, len(sp.Data.Series))
	for i, ser := range sp.Data.Series {
		c := ser.Color
		if c == "" {
			c = pal[i%len(pal)]
		}
		lbl := ser.Name
		if ser.YAxis == ntchartsspec.YAxisRight {
			lbl += " (R)"
		}
		badges = append(badges, legendBadge{name: lbl, color: c})
	}
	return badges
}

func formatChartHeader(title string, badges []legendBadge, showLegend bool, cols int) string {
	if !showLegend {
		badges = nil
	}
	if title == "" && len(badges) == 0 {
		return ""
	}

	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#f8fafc"))
	var parts []string
	usedCols := 0

	if title != "" {
		maxTitle := cols
		if len(badges) > 0 {
			maxTitle = max(12, cols/2)
		}
		truncTitle := truncateRunes(title, maxTitle)
		usedCols += runewidth.StringWidth(truncTitle)
		parts = append(parts, titleStyle.Render(truncTitle))
	}

	for _, b := range badges {
		lbl := "■ " + sanitizeSingleLineTitle(b.name)
		w := runewidth.StringWidth(lbl)
		sep := 2
		if len(parts) == 0 {
			sep = 0
		}
		if usedCols+sep+w > cols {
			break
		}
		if sep > 0 {
			parts = append(parts, "  ")
		}
		st := lipgloss.NewStyle().Foreground(lipgloss.Color(b.color))
		parts = append(parts, st.Render(lbl))
		usedCols += sep + w
	}

	return strings.Join(parts, "")
}

func renderEmptyChartPlaceholder(title string, cols, rows int) string {
	borderStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#475569"))
	msg := "(no data rows)"
	if title != "" {
		msg = title + " — (no data rows)"
	}
	msg = truncateRunes(msg, max(4, cols-4))

	lines := make([]string, rows)
	top := "┌" + strings.Repeat("─", max(0, cols-2)) + "┐"
	bot := "└" + strings.Repeat("─", max(0, cols-2)) + "┘"
	lines[0] = borderStyle.Render(top)
	lines[rows-1] = borderStyle.Render(bot)
	midRow := rows / 2
	for r := 1; r < rows-1; r++ {
		if r == midRow {
			padLeft := max(0, (cols-2-runewidth.StringWidth(msg))/2)
			padRight := max(0, cols-2-padLeft-runewidth.StringWidth(msg))
			inner := strings.Repeat(" ", padLeft) + msg + strings.Repeat(" ", padRight)
			lines[r] = borderStyle.Render("│") + inner + borderStyle.Render("│")
		} else {
			lines[r] = borderStyle.Render("│") + strings.Repeat(" ", max(0, cols-2)) + borderStyle.Render("│")
		}
	}
	return strings.Join(lines, "\n")
}

func paletteSeriesColors(name string) []string {
	switch name {
	case "emerald":
		return []string{"#34d399", "#10b981", "#6ee7b7", "#2dd4bf", "#a3e635"}
	case "amber":
		return []string{"#fbbf24", "#f97316", "#fb7185", "#e879f9", "#38bdf8"}
	case "mono":
		return []string{"#f8fafc", "#94a3b8", "#64748b", "#cbd5e1", "#475569"}
	default: // "nebula"
		return []string{"#2dd4bf", "#38bdf8", "#a78bfa", "#fb7185", "#fbbf24"}
	}
}

func paletteOHLCColors(name string) []string {
	switch name {
	case "emerald":
		return []string{"#34d399", "#f87171"}
	case "amber":
		return []string{"#fbbf24", "#ef4444"}
	case "mono":
		return []string{"#f8fafc", "#64748b"}
	default: // "nebula"
		return []string{"#2dd4bf", "#fb7185"}
	}
}

func paletteHeatmapGradient(name string) []string {
	switch name {
	case "emerald":
		return []string{"#064e3b", "#047857", "#10b981", "#6ee7b7", "#ecfdf5"}
	case "amber":
		return []string{"#1c1917", "#7c2d12", "#ea580c", "#fbbf24", "#fef08a"}
	case "mono":
		return []string{"#0f172a", "#334155", "#64748b", "#cbd5e1", "#f8fafc"}
	default: // "nebula"
		return []string{"#0f172a", "#1e3a8a", "#0d9488", "#2dd4bf", "#fde047"}
	}
}
