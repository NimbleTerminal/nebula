// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

const (
	defaultTapTTYCols = 76
	defaultTapTTYRows = 18
)

// OutletTapEvent captures a non-intrusive inspection sample from any node
// outlet in a running Nebula Engine without mutating graph edges or specs.
type OutletTapEvent struct {
	NodeID     string
	Outlet     string
	Seq        uint64
	At         time.Time
	Value      Value
	Frame      *Frame
	TTY        string
	Lines      []string
	Summary    string
	Numeric    float64
	HasNumeric bool
}

// TapConfig controls which node outlets an Engine probes and bounds the size
// and frequency of synthesized preview payloads.
type TapConfig struct {
	// AllNodes taps every node emission in the Engine when true.
	AllNodes bool

	// WatchedNodes maps tapped node IDs to an optional outlet filter:
	// "" or "*" watches every outlet of that node; any other string watches
	// only that named outlet.
	WatchedNodes map[string]string

	// FullResNodes optionally marks node IDs (such as an active Studio Viewer
	// tap) that should retain full-resolution Frame/Texture readback rather
	// than MaxPreviewWidth x MaxPreviewHeight thumbnail downscaling.
	FullResNodes map[string]bool

	// MaxPreviewWidth and MaxPreviewHeight bound Frame and GPU Texture preview
	// dimensions when > 0 (preserving aspect ratio) for nodes not listed in
	// FullResNodes.
	MaxPreviewWidth  int
	MaxPreviewHeight int

	// MaxTTYCols and MaxTTYRows bound formatted text, table, JSON, and document
	// previews when > 0 (defaults: 76 columns, 18 rows).
	MaxTTYCols int
	MaxTTYRows int

	// MinInterval optionally rate-limits live tap callbacks per (nodeID, outlet)
	// when > 0. Cached outlet replays ignore MinInterval so newly selected taps
	// populate immediately.
	MinInterval time.Duration

	// ReplayCached immediately emits the most recently observed outlet Value
	// for watched nodes on the Engine coordinator goroutine when SetTap is
	// called on a running Engine.
	ReplayCached bool
}

func cloneTapConfig(cfg TapConfig) TapConfig {
	out := cfg
	if len(cfg.WatchedNodes) > 0 {
		out.WatchedNodes = make(map[string]string, len(cfg.WatchedNodes))
		for k, v := range cfg.WatchedNodes {
			out.WatchedNodes[k] = v
		}
	} else {
		out.WatchedNodes = nil
	}
	if len(cfg.FullResNodes) > 0 {
		out.FullResNodes = make(map[string]bool, len(cfg.FullResNodes))
		for k, v := range cfg.FullResNodes {
			if v {
				out.FullResNodes[k] = true
			}
		}
	} else {
		out.FullResNodes = nil
	}
	return out
}

func (cfg TapConfig) isEmpty() bool {
	return !cfg.AllNodes && len(cfg.WatchedNodes) == 0
}

func (cfg TapConfig) matches(nodeID, outlet string) bool {
	if cfg.AllNodes {
		return true
	}
	if len(cfg.WatchedNodes) == 0 {
		return false
	}
	filter, ok := cfg.WatchedNodes[nodeID]
	if !ok {
		return false
	}
	return filter == "" || filter == "*" || filter == outlet
}

// SetTap installs or updates a live, non-intrusive outlet tap on the Engine
// without modifying the graph Spec or restarting any nodes. Passing a nil fn
// or an empty TapConfig disables tapping with zero fast-path overhead.
func (e *Engine) SetTap(cfg TapConfig, fn func(OutletTapEvent)) {
	cp := cloneTapConfig(cfg)
	active := fn != nil && !cp.isEmpty()

	e.tapMu.Lock()
	e.tapCfg = cp
	e.tapFn = fn
	e.tapActive.Store(active)
	e.tapMu.Unlock()

	if active && cp.ReplayCached && e.tapReplayNotifyCh != nil {
		select {
		case e.tapReplayNotifyCh <- struct{}{}:
		default:
		}
	}
}

// ClearTap disables any active outlet tap on the Engine.
func (e *Engine) ClearTap() {
	e.SetTap(TapConfig{}, nil)
}

func (e *Engine) maybeEmitTap(ctx context.Context, nodeID, outlet string, val Value, isReplay bool) {
	if !e.tapActive.Load() {
		return
	}
	e.tapMu.RLock()
	cfg := e.tapCfg
	fn := e.tapFn
	e.tapMu.RUnlock()

	if fn == nil || cfg.isEmpty() {
		return
	}

	concreteRef := nodegraph.PortRef{Node: nodeID, Port: outlet}
	aliases := e.subgraphTapAliases[concreteRef]

	emitOne := func(target nodegraph.PortRef, now time.Time) {
		if !isReplay && cfg.MinInterval > 0 {
			if last, ok := e.tapLastSent[target]; ok && now.Sub(last) < cfg.MinInterval {
				return
			}
			if e.tapLastSent == nil {
				e.tapLastSent = make(map[nodegraph.PortRef]time.Time)
			}
			e.tapLastSent[target] = now
		}
		ev := e.buildOutletTapEvent(ctx, cfg, target.Node, target.Port, val, now)
		fn(ev)
	}

	var now time.Time
	if cfg.matches(nodeID, outlet) {
		now = time.Now()
		emitOne(concreteRef, now)
	}
	for _, alias := range aliases {
		if cfg.matches(alias.Node, alias.Port) {
			if now.IsZero() {
				now = time.Now()
			}
			emitOne(alias, now)
		}
	}
}

func (e *Engine) replayTappedOutlets(ctx context.Context) {
	if !e.tapActive.Load() {
		return
	}
	e.tapMu.RLock()
	cfg := e.tapCfg
	fn := e.tapFn
	e.tapMu.RUnlock()
	if fn == nil || cfg.isEmpty() {
		return
	}

	// Iterate in deterministic topological node order and sorted outlet order.
	for _, id := range e.topoOrder {
		nr := e.nodes[id]
		if nr == nil || nr.faulted || len(nr.lastOutlets) == 0 {
			continue
		}
		ports := make([]string, 0, len(nr.lastOutlets))
		for port := range nr.lastOutlets {
			matched := cfg.matches(id, port)
			if !matched {
				for _, alias := range e.subgraphTapAliases[nodegraph.PortRef{Node: id, Port: port}] {
					if cfg.matches(alias.Node, alias.Port) {
						matched = true
						break
					}
				}
			}
			if matched {
				ports = append(ports, port)
			}
		}
		if len(ports) == 0 {
			continue
		}
		slices.Sort(ports)
		for _, port := range ports {
			e.maybeEmitTap(ctx, id, port, nr.lastOutlets[port], true)
		}
	}
}

func (e *Engine) buildOutletTapEvent(
	ctx context.Context,
	cfg TapConfig,
	nodeID, outlet string,
	val Value,
	at time.Time,
) OutletTapEvent {
	maxCols := cfg.MaxTTYCols
	if maxCols <= 0 {
		maxCols = defaultTapTTYCols
	}
	maxRows := cfg.MaxTTYRows
	if maxRows <= 0 {
		maxRows = defaultTapTTYRows
	}

	maxW, maxH := cfg.MaxPreviewWidth, cfg.MaxPreviewHeight
	if cfg.FullResNodes != nil && cfg.FullResNodes[nodeID] {
		maxW, maxH = 0, 0
	}

	var frm *Frame
	switch val.Type().Base {
	case nodegraph.BaseFrame:
		if rawFrm, ok := val.Frame(); ok && rawFrm != nil {
			frm = DownscaleFrame(rawFrm, maxW, maxH)
		}
	case nodegraph.BaseTexture:
		if tex, ok := val.Texture(); ok && tex.ID != 0 && e.gpuRuntime != nil {
			if readFrm, err := e.gpuRuntime.ReadTexturePreview(ctx, tex, maxW, maxH); err == nil {
				frm = readFrm
			}
		}
	case nodegraph.BaseScene:
		if scn, ok := val.Scene(); ok && scn != nil {
			_, resolved := scn.ResolvedObjects()
			explicitViewerTap := cfg.FullResNodes != nil && cfg.FullResNodes[nodeID]
			if resolved || explicitViewerTap {
				pw, ph := 256, 160
				if explicitViewerTap {
					pw, ph = 512, 320
				} else if maxW > 0 && maxH > 0 {
					pw, ph = maxW, maxH
				}
				if prevFrm, err := scn.RenderPreviewFrame(ctx, pw, ph); err == nil {
					frm = prevFrm
				}
			}
		}
	}

	tty, lines, summary, num, hasNum := FormatValuePreview(ctx, val, maxCols, maxRows)
	seq := e.tapSeq.Add(1)
	return OutletTapEvent{
		NodeID:     nodeID,
		Outlet:     outlet,
		Seq:        seq,
		At:         at,
		Value:      val,
		Frame:      frm,
		TTY:        tty,
		Lines:      lines,
		Summary:    summary,
		Numeric:    num,
		HasNumeric: hasNum,
	}
}

// DownscaleFrame returns frm unchanged when within (maxWidth, maxHeight), or a
// box-downscaled immutable *Frame preserving aspect ratio when larger.
func DownscaleFrame(frm *Frame, maxWidth, maxHeight int) *Frame {
	if frm == nil {
		return nil
	}
	dstW, dstH := fitPreviewDims(frm.Width(), frm.Height(), maxWidth, maxHeight)
	if dstW == frm.Width() && dstH == frm.Height() {
		return frm
	}
	scaled := DownscaleRGBA(frm.RGBA(), maxWidth, maxHeight)
	if scaled == nil {
		return frm
	}
	out, err := NewRGBAFrame(scaled)
	if err != nil {
		return frm
	}
	return out
}

// DownscaleRGBA box-downscales src to fit within (maxWidth, maxHeight) while
// preserving aspect ratio. If src already fits, src is returned as-is.
func DownscaleRGBA(src *image.RGBA, maxWidth, maxHeight int) *image.RGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := fitPreviewDims(srcW, srcH, maxWidth, maxHeight)
	if dstW == srcW && dstH == srcH {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := range dstH {
		sy0 := (dy * srcH) / dstH
		sy1 := max(sy0+1, ((dy+1)*srcH)/dstH)
		if sy1 > srcH {
			sy1 = srcH
		}
		for dx := range dstW {
			sx0 := (dx * srcW) / dstW
			sx1 := max(sx0+1, ((dx+1)*srcW)/dstW)
			if sx1 > srcW {
				sx1 = srcW
			}
			var rSum, gSum, bSum, aSum uint64
			var count uint64
			for sy := sy0; sy < sy1; sy++ {
				rowOff := src.PixOffset(b.Min.X+sx0, b.Min.Y+sy)
				for sx := sx0; sx < sx1; sx++ {
					rSum += uint64(src.Pix[rowOff])
					gSum += uint64(src.Pix[rowOff+1])
					bSum += uint64(src.Pix[rowOff+2])
					aSum += uint64(src.Pix[rowOff+3])
					count++
					rowOff += 4
				}
			}
			dOff := dy*dst.Stride + dx*4
			if count > 0 {
				dst.Pix[dOff] = uint8((rSum + count/2) / count)
				dst.Pix[dOff+1] = uint8((gSum + count/2) / count)
				dst.Pix[dOff+2] = uint8((bSum + count/2) / count)
				dst.Pix[dOff+3] = uint8((aSum + count/2) / count)
			}
		}
	}
	return dst
}

// FormatValuePreview produces a deterministic, bounded multi-line TTY string,
// compact line slice (suitable for on-card preview drawers), concise summary,
// and optional scalar value for sparkline telemetry.
func FormatValuePreview(
	ctx context.Context,
	val Value,
	maxCols, maxRows int,
) (tty string, lines []string, summary string, numeric float64, hasNumeric bool) {
	if maxCols <= 0 {
		maxCols = defaultTapTTYCols
	}
	if maxRows <= 0 {
		maxRows = defaultTapTTYRows
	}
	if !val.Valid() {
		return "(empty)", []string{"(empty)"}, "empty", 0, false
	}

	switch val.Type().Base {
	case nodegraph.BaseNumber:
		n, _ := val.Number()
		formatted := strconv.FormatFloat(n, 'g', 8, 64)
		summary = formatted
		line := "number · " + formatted
		return line, []string{formatted}, summary, n, true

	case nodegraph.BaseBool:
		b, _ := val.Bool()
		n := 0.0
		if b {
			n = 1.0
		}
		summary = strconv.FormatBool(b)
		line := "bool · " + summary
		return line, []string{summary}, summary, n, true

	case nodegraph.BaseString:
		s, _ := val.StringVal()
		summary = truncatePreviewRunes(strings.ReplaceAll(s, "\n", " ↵ "), min(maxCols, 44))
		lines = splitAndBoundLines(s, maxCols, maxRows)
		return strings.Join(lines, "\n"), lines, summary, 0, false

	case nodegraph.BaseBytes:
		raw, _ := val.Bytes()
		summary = fmt.Sprintf("bytes (%d B)", len(raw))
		dumpLen := min(len(raw), 128)
		dump := strings.TrimRight(hex.Dump(raw[:dumpLen]), "\n")
		if dump == "" {
			lines = []string{"(0 bytes)"}
		} else {
			lines = splitAndBoundLines(dump, maxCols, maxRows)
			if len(raw) > dumpLen && len(lines) < maxRows {
				lines = append(lines, fmt.Sprintf("… +%d bytes", len(raw)-dumpLen))
			}
		}
		return strings.Join(lines, "\n"), lines, summary, float64(len(raw)), false

	case nodegraph.BaseJSON:
		raw, _ := val.JSON()
		summary = summarizeJSONBytes(raw)
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, raw, "", "  "); err == nil {
			lines = splitAndBoundLines(pretty.String(), maxCols, maxRows)
		} else {
			lines = splitAndBoundLines(string(raw), maxCols, maxRows)
		}
		return strings.Join(lines, "\n"), lines, summary, 0, false

	case nodegraph.BaseTable:
		tbl, _ := val.Table()
		if tbl == nil {
			return "table(nil)", []string{"table(nil)"}, "table(nil)", 0, false
		}
		if tbl.Name() != "" {
			summary = fmt.Sprintf("%s · %d×%d", tbl.Name(), tbl.NumRows(), tbl.NumCols())
		} else {
			summary = fmt.Sprintf("%d rows × %d cols", tbl.NumRows(), tbl.NumCols())
		}
		lines = formatTablePreviewLines(tbl, maxCols, maxRows)
		return strings.Join(lines, "\n"), lines, summary, float64(tbl.NumRows()), false

	case nodegraph.BaseDocument:
		doc, _ := val.Document()
		if doc == nil {
			return "document(nil)", []string{"document(nil)"}, "document(nil)", 0, false
		}
		if doc.Title() != "" {
			summary = fmt.Sprintf("doc %q (%d B)", doc.Title(), len(doc.HTMLBytes()))
		} else {
			summary = fmt.Sprintf("doc (%d B)", len(doc.HTMLBytes()))
		}
		if parsed, err := doc.Parse(ctx); err == nil {
			if rendered, tErr := parsed.TTY(ctx, max(20, maxCols)); tErr == nil && strings.TrimSpace(rendered) != "" {
				rawLines := strings.Split(strings.TrimRight(rendered, "\n"), "\n")
				if len(rawLines) > maxRows {
					rawLines = append(rawLines[:maxRows-1], fmt.Sprintf("… +%d lines", len(rawLines)-(maxRows-1)))
				}
				return rendered, rawLines, summary, 0, false
			}
		}
		lines = splitAndBoundLines(doc.HTMLString(), maxCols, maxRows)
		return strings.Join(lines, "\n"), lines, summary, 0, false

	case nodegraph.BaseFrame:
		frm, _ := val.Frame()
		if frm == nil {
			return "frame(nil)", []string{"frame(nil)"}, "frame(nil)", 0, false
		}
		summary = fmt.Sprintf("%d×%d %s", frm.Width(), frm.Height(), frm.Format())
		lines = []string{"frame<" + frm.Format() + ">", summary}
		return strings.Join(lines, " · "), lines, summary, 0, false

	case nodegraph.BaseTexture:
		tex, _ := val.Texture()
		summary = fmt.Sprintf("GPU #%d · %d×%d %s", tex.ID, tex.Width, tex.Height, tex.Format)
		lines = []string{fmt.Sprintf("texture<%s> #%d", tex.Format, tex.ID), fmt.Sprintf("%d×%d GPU", tex.Width, tex.Height)}
		return strings.Join(lines, " · "), lines, summary, 0, false

	case nodegraph.BaseScene:
		scn, _ := val.Scene()
		if scn == nil {
			return "scene(nil)", []string{"scene(nil)"}, "scene(nil)", 0, false
		}
		objsCount := scn.ObjectCountHint()
		if scn.Name() != "" {
			summary = fmt.Sprintf("%s · %d objs", scn.Name(), objsCount)
		} else {
			summary = fmt.Sprintf("%d 3D objs", objsCount)
		}
		lines = []string{val.Type().String(), summary}
		return strings.Join(lines, " · "), lines, summary, float64(objsCount), false

	case BaseAudioPCM:
		aud, _ := val.Audio()
		if aud == nil {
			return "audio/pcm(nil)", []string{"audio/pcm(nil)"}, "audio/pcm(nil)", 0, false
		}
		rms := aud.CombinedRMS()
		summary = fmt.Sprintf("%dHz %dch · %.1f dBFS", aud.SampleRate(), aud.Channels(), aud.DBFS())
		lines = formatAudioPreviewLines(aud, maxCols, maxRows)
		return strings.Join(lines, "\n"), lines, summary, rms, true

	case nodegraph.BaseEvent:
		payload, _ := val.EventPayload()
		if payload == nil {
			return "event · bang", []string{"bang!"}, "bang", 1, true
		}
		if inner, ok := payload.(Value); ok && inner.Valid() {
			innerTTY, innerLines, innerSum, n, hasN := FormatValuePreview(ctx, inner, maxCols, maxRows)
			return "event(" + innerSum + ")\n" + innerTTY, innerLines, "event(" + innerSum + ")", n, hasN
		}
		summary = fmt.Sprintf("event(%T)", payload)
		return summary, []string{summary}, summary, 1, true

	default:
		summary = val.Summary()
		return summary, []string{summary}, summary, 0, false
	}
}

func summarizeJSONBytes(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "json (0 B)"
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return fmt.Sprintf("json object (%d keys, %d B)", len(obj), len(raw))
		}
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			return fmt.Sprintf("json array (%d items, %d B)", len(arr), len(raw))
		}
	}
	return fmt.Sprintf("json (%d B)", len(raw))
}

func formatTablePreviewLines(tbl *Table, maxCols, maxRows int) []string {
	numCols := tbl.NumCols()
	numRows := tbl.NumRows()
	if numCols == 0 {
		return []string{"(empty table)"}
	}

	cols := tbl.Columns()
	showCols := min(numCols, 6)
	dataBudget := max(1, maxRows-3)
	showRows := min(numRows, dataBudget)

	colWidths := make([]int, showCols)
	cells := make([][]string, showRows)
	for r := range showRows {
		cells[r] = make([]string, showCols)
	}

	perColCap := max(6, (maxCols-3*showCols)/max(1, showCols))
	for c := range showCols {
		hdr := truncatePreviewRunes(cols[c].Name, perColCap)
		colWidths[c] = utf8.RuneCountInString(hdr)
		for r := range showRows {
			txt := truncatePreviewRunes(formatTableCell(cols[c], r), perColCap)
			cells[r][c] = txt
			if w := utf8.RuneCountInString(txt); w > colWidths[c] {
				colWidths[c] = w
			}
		}
	}

	var out []string
	var hdrBuf, sepBuf strings.Builder
	for c := range showCols {
		if c > 0 {
			hdrBuf.WriteString(" │ ")
			sepBuf.WriteString("─┼─")
		}
		hdr := truncatePreviewRunes(cols[c].Name, colWidths[c])
		hdrBuf.WriteString(padRightRunes(hdr, colWidths[c]))
		sepBuf.WriteString(strings.Repeat("─", colWidths[c]))
	}
	if numCols > showCols {
		_, _ = fmt.Fprintf(&hdrBuf, " │ +%d", numCols-showCols)
		sepBuf.WriteString("─┼────")
	}
	out = append(out, truncatePreviewRunes(hdrBuf.String(), maxCols))
	out = append(out, truncatePreviewRunes(sepBuf.String(), maxCols))

	for r := range showRows {
		var rowBuf strings.Builder
		for c := range showCols {
			if c > 0 {
				rowBuf.WriteString(" │ ")
			}
			rowBuf.WriteString(padRightRunes(cells[r][c], colWidths[c]))
		}
		out = append(out, truncatePreviewRunes(rowBuf.String(), maxCols))
	}
	if numRows == 0 {
		out = append(out, "(0 rows)")
	} else if numRows > showRows && len(out) < maxRows {
		out = append(out, fmt.Sprintf("… +%d more rows (%d×%d total)", numRows-showRows, numRows, numCols))
	}
	return out
}

func formatTableCell(col Column, row int) string {
	if col.IsNull(row) {
		return "null"
	}
	switch col.Kind {
	case ColumnString:
		return strings.ReplaceAll(col.Strings[row], "\n", " ")
	case ColumnNumber:
		return strconv.FormatFloat(col.Numbers[row], 'g', 6, 64)
	case ColumnBool:
		return strconv.FormatBool(col.Bools[row])
	case ColumnTime:
		return time.UnixMilli(col.Times[row]).UTC().Format(time.RFC3339)
	default:
		return ""
	}
}

func splitAndBoundLines(s string, maxCols, maxRows int) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	raw := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(raw) == 0 {
		return []string{""}
	}
	limit := min(len(raw), maxRows)
	out := make([]string, 0, limit)
	for i := range limit {
		if i == maxRows-1 && len(raw) > maxRows {
			out = append(out, fmt.Sprintf("… +%d more lines", len(raw)-(maxRows-1)))
			break
		}
		out = append(out, truncatePreviewRunes(raw[i], maxCols))
	}
	return out
}

func truncatePreviewRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func padRightRunes(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return s + strings.Repeat(" ", width-n)
}
