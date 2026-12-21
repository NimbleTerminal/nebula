// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func FuzzHNTypesetter(f *testing.F) {
	f.Add([]byte(`[43910101, 43910042, 43909918]`))
	f.Add([]byte(`[{"id":1,"title":"Hello <world>","url":"https://example.com","by":"pg","score":42,"descendants":3}]`))
	f.Add([]byte(`{"hits":[{"objectID":"99","title":"WASM","url":"javascript:bad()","author":"bob","points":10,"num_comments":1}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 || !utf8.Valid(data) || !json.Valid(data) {
			return
		}
		stories, err := parseHNPayload(data, 15)
		if err != nil {
			return
		}
		markup := renderHNHTML("Fuzz HN", stories)
		doc, err := nebula.NewDocument("Fuzz HN", markup)
		if err != nil {
			t.Fatalf("NewDocument failed on rendered HTML: %v", err)
		}
		if _, err := doc.Parse(context.Background()); err != nil {
			t.Fatalf("nthtml Document.Parse failed on rendered HTML: %v", err)
		}
	})
}

func FuzzFilterTransform(f *testing.F) {
	f.Add([]byte(`[{"id": 9007199254740993, "title": "Go <3 WASM", "by": "alice"}, {"id": 2, "title": "Rust GPU", "by": "bob"}]`), "go", "title", false, false)
	f.Add([]byte(`{"z_page": 0, "hits": [{"title": "NimbleTerminal", "tags": ["tui", "go"]}], "a_nbHits": 1}`), "tui", "tags", false, false)
	f.Add([]byte(`[43910101, 43910042, 43909918]`), "101", "", true, true)
	f.Add([]byte(`[]`), "", "", false, false)
	f.Add([]byte(`{"stories": []}`), "x", "meta.topic", true, false)

	f.Fuzz(func(t *testing.T, data []byte, keyword, field string, caseSensitive, invert bool) {
		if len(data) > 64<<10 || len(keyword) > 256 || len(field) > 128 {
			return
		}
		if !utf8.Valid(data) || !utf8.ValidString(keyword) || !utf8.ValidString(field) || !json.Valid(data) {
			return
		}

		nodeAny, err := newFilterTransformNode(nebula.NodeInit{
			ID:   "fuzz-filter",
			Type: FilterTransformID,
			Params: nebula.NewParams(map[string]any{
				"keyword":        keyword,
				"field":          field,
				"case_sensitive": caseSensitive,
				"invert":         invert,
			}),
		})
		if err != nil {
			return
		}
		fn := nodeAny.(*filterTransformNode)

		out1, kept1, total1, err1 := fn.filterPayload(context.Background(), data, keyword)
		if err1 != nil {
			return
		}
		if !utf8.Valid(out1) || !json.Valid(out1) {
			t.Fatalf("filterPayload produced invalid UTF-8 JSON: %q", out1)
		}
		if kept1 < 0 || total1 < 0 || kept1 > total1 {
			t.Fatalf("invalid filter counts kept=%d total=%d", kept1, total1)
		}

		// 1. Verify byte-for-byte determinism across repeated evaluations.
		out2, kept2, total2, err2 := fn.filterPayload(context.Background(), data, keyword)
		if err2 != nil {
			t.Fatalf("second filterPayload failed: %v", err2)
		}
		if kept1 != kept2 || total1 != total2 || !bytes.Equal(out1, out2) {
			t.Fatalf("non-deterministic output:\n1: %s\n2: %s", out1, out2)
		}

		// 2. Verify sorted top-level envelope keys and byte-verbatim kept elements.
		trimmed := bytes.TrimSpace(data)
		switch trimmed[0] {
		case '[':
			var inElems, outElems []json.RawMessage
			if err := json.Unmarshal(trimmed, &inElems); err != nil {
				t.Fatalf("unmarshal input array: %v", err)
			}
			if err := json.Unmarshal(out1, &outElems); err != nil {
				t.Fatalf("unmarshal output array: %v", err)
			}
			if len(outElems) != kept1 || len(inElems) != total1 {
				t.Fatalf("count mismatch: len(out)=%d kept=%d len(in)=%d total=%d", len(outElems), kept1, len(inElems), total1)
			}
			if !isVerbatimSubsequence(outElems, inElems) {
				t.Fatalf("output elements are not a byte-verbatim subsequence of input:\nin:  %s\nout: %s", trimmed, out1)
			}

		case '{':
			topKeys, err := readTopLevelObjectKeys(out1)
			if err != nil {
				t.Fatalf("readTopLevelObjectKeys: %v", err)
			}
			if !slices.IsSorted(topKeys) {
				t.Fatalf("envelope keys are not sorted in wire order: %v", topKeys)
			}
			var inEnv, outEnv map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &inEnv); err != nil {
				t.Fatalf("unmarshal input object: %v", err)
			}
			if err := json.Unmarshal(out1, &outEnv); err != nil {
				t.Fatalf("unmarshal output object: %v", err)
			}
			targetKey, err := resolveEnvelopeArrayKey(inEnv, fn.arrayField)
			if err != nil {
				t.Fatalf("resolveEnvelopeArrayKey: %v", err)
			}
			var inElems, outElems []json.RawMessage
			if err := json.Unmarshal(inEnv[targetKey], &inElems); err != nil {
				t.Fatalf("unmarshal input envelope array: %v", err)
			}
			if err := json.Unmarshal(outEnv[targetKey], &outElems); err != nil {
				t.Fatalf("unmarshal output envelope array: %v", err)
			}
			if !isVerbatimSubsequence(outElems, inElems) {
				t.Fatalf("envelope output elements are not byte-verbatim:\nin:  %s\nout: %s", inEnv[targetKey], outEnv[targetKey])
			}
			for k, inRaw := range inEnv {
				if k == targetKey {
					continue
				}
				if !bytes.Equal(bytes.TrimSpace(outEnv[k]), bytes.TrimSpace(inRaw)) {
					t.Fatalf("sibling envelope field %q was mutated:\nin:  %s\nout: %s", k, inRaw, outEnv[k])
				}
			}
		}
	})
}

func isVerbatimSubsequence(kept, original []json.RawMessage) bool {
	if len(kept) == 0 {
		return true
	}
	j := 0
	for _, k := range kept {
		want := bytes.TrimSpace(k)
		found := false
		for j < len(original) {
			cand := bytes.TrimSpace(original[j])
			j++
			if bytes.Equal(want, cand) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func readTopLevelObjectKeys(raw []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, err
	}
	var keys []string
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := kt.(string)
		if !ok {
			return nil, err
		}
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func FuzzScene3DJSON(f *testing.F) {
	f.Add([]byte(`{"mesh":"torus","yaw":45,"pitch":20,"distance":3.2,"fov":50,"background":"#0b1020","grid":true}`))
	f.Add([]byte(`{"objects":[{"name":"orb","shape":"sphere","position":[0,0.5,0],"scale":[1,1,1],"color":"#38bdf8","textured":true}]}`))
	f.Add([]byte(`{"target":[0,0,0.1],"objects":[{"name":"p0","shape":"panel","transform":[1.2,0,0,0,0,0,0.8,0,0,-1,0,0,0,0,0.1,1],"uv_rect":[0,0,0.5,0.5],"unlit":true}]}`))
	f.Add([]byte(`{"values":[0.1,0.5,0.9],"phase":1.5,"scale":4.0}`))
	f.Add([]byte(`[{"score":412},{"score":184},{"value":99}]`))
	f.Add([]byte(`{"mesh":"torus","mesh":"cube"}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 72<<10 {
			return
		}
		// 1. Fuzz gpu/compute JSON data parser: normalized values must always be finite 0..1.
		vals, n, _, _, err := parseComputeDataJSON(data)
		if err == nil {
			if n < 0 || n > len(vals) {
				t.Fatalf("invalid compute value count %d", n)
			}
			for i := range n {
				v := float64(vals[i])
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0.0 || v > 1.0 {
					t.Fatalf("out-of-bounds normalized compute value[%d]=%v", i, v)
				}
			}
		}

		// 2. Fuzz strict Scene3DPayload parser + 3D frame builder.
		payload, err := ParseScene3DPayload(data)
		if err != nil {
			return
		}
		litFrame, _, err := buildNT3DSceneFrames(scene3DConfig{
			mesh:       "torus",
			width:      64,
			height:     48,
			fovDeg:     45,
			distance:   3.2,
			yawDeg:     30,
			pitchDeg:   20,
			spinDeg:    12,
			background: color.RGBA{R: 11, G: 16, B: 32, A: 255},
			grid:       true,
		}, 0, &payload, nil, nil, true, nil)
		if err != nil {
			t.Fatalf("buildNT3DSceneFrames failed after valid ParseScene3DPayload: %v", err)
		}
		if litFrame.Width != 64 || litFrame.Height != 48 {
			t.Fatalf("unexpected nt3d.Frame dimensions %dx%d", litFrame.Width, litFrame.Height)
		}
	})
}

func FuzzTableIngest(f *testing.F) {
	f.Add([]byte("time,open,high,low,close,volume\n2026-11-12T00:00:00Z,100,110,95,105,1200\n"), "auto", "")
	f.Add([]byte("author\tscore\tactive\nalice\t42\ttrue\nbob\tNA\tfalse\n"), "tsv", "")
	f.Add([]byte(`[{"k":"a","v":1.5},{"k":"b","v":2.5}]`), "json", "")
	f.Add([]byte(`{"stories":[{"title":"Nebula","score":99}]}`), "auto", "stories")
	f.Add([]byte(`{"columns":[{"name":"x","kind":"number","values":[1,null,3]}]}`), "json", "")

	f.Fuzz(func(t *testing.T, data []byte, format, field string) {
		if len(data) > 64<<10 || len(field) > 64 || !utf8.Valid(data) || !utf8.ValidString(field) {
			return
		}
		switch format {
		case "auto", "csv", "tsv", "json":
		default:
			format = "auto"
		}

		tbl1, err := parseBytesAsTable("fuzz", data, format, field)
		if err != nil {
			return
		}
		j1, err := tbl1.MarshalRowsJSON()
		if err != nil {
			t.Fatalf("MarshalRowsJSON failed on valid Table: %v", err)
		}
		if !utf8.Valid(j1) || !json.Valid(j1) {
			t.Fatalf("MarshalRowsJSON produced invalid UTF-8 JSON: %q", j1)
		}

		// Verify byte-for-byte deterministic parsing and JSON serialization.
		tbl2, err := parseBytesAsTable("fuzz", data, format, field)
		if err != nil {
			t.Fatalf("second parseBytesAsTable failed: %v", err)
		}
		j2, err := tbl2.MarshalRowsJSON()
		if err != nil {
			t.Fatalf("second MarshalRowsJSON failed: %v", err)
		}
		if !bytes.Equal(j1, j2) {
			t.Fatalf("non-deterministic table parse/marshal:\n1: %s\n2: %s", j1, j2)
		}
	})
}

func FuzzNTChartsSurface(f *testing.F) {
	f.Add([]byte("cat,val,val2\nA,10,5\nB,25,15\nC,18,9\n"), uint8(0))
	f.Add([]byte("time,open,high,low,close,volume\n2026-11-10T00:00:00Z,10,12,9,11,500\n2026-11-11T00:00:00Z,11,14,10,13,800\n"), uint8(3))
	f.Add([]byte(`[{"x":0,"y":0,"z":1.5},{"x":1,"y":1,"z":3.2}]`), uint8(4))
	f.Add([]byte(`{"type":"sparkline","width":40,"height":8,"data":{"series":[{"name":"s","values":[{"y":1},{"y":4},{"y":2}]}]}}`), uint8(6))

	charts := []string{"auto", "bar", "line", "timeseries", "ohlc", "heatmap", "scatter", "sparkline", "streamline"}

	f.Fuzz(func(t *testing.T, data []byte, chartIdx uint8) {
		if len(data) > 32<<10 || !utf8.Valid(data) {
			return
		}
		chart := charts[int(chartIdx)%len(charts)]
		rawNode, err := newNTChartsSurfaceNode(nebula.NodeInit{
			ID:   "fuzz-chart",
			Type: NTChartsSurfaceID,
			Params: nebula.NewParams(map[string]any{
				"chart":   chart,
				"volume":  true,
				"columns": 48,
				"rows":    12,
			}),
		})
		if err != nil {
			t.Fatalf("newNTChartsSurfaceNode: %v", err)
		}
		surf := rawNode.(*NTChartsSurface)
		sv, err := nebula.StringValue(string(data))
		if err != nil {
			return
		}
		view1, _, err := surf.renderChartANSI(sv, 48, 12, "Fuzz")
		if err != nil {
			return
		}
		if !utf8.ValidString(view1) {
			t.Fatalf("renderChartANSI emitted invalid UTF-8")
		}
		view2, _, err := surf.renderChartANSI(sv, 48, 12, "Fuzz")
		if err != nil || view1 != view2 {
			t.Fatalf("non-deterministic chart output (err=%v)", err)
		}
	})
}

func FuzzY4MVideoDecode(f *testing.F) {
	seedFrame := RenderSynthVideoFrame("smpte", 16, 12, 0, 0)
	if encoded, err := EncodeY4M([]*image.RGBA{seedFrame}, 24, 1); err == nil {
		f.Add(encoded)
	}
	// 4:2:0 2x2 minimal valid stream (4 Y + 1 Cb + 1 Cr = 6 bytes).
	f.Add([]byte("YUV4MPEG2 W2 H2 F30:1 Ip A1:1 C420\nFRAME\n\x10\x80\xeb\x40\x80\x80"))
	// 4:2:2 2x2 minimal valid stream (4 Y + 2 Cb + 2 Cr = 8 bytes).
	f.Add([]byte("YUV4MPEG2 W2 H2 F25:1 Ip C422\nFRAME\n\x20\x40\x60\x80\x70\x90\x90\x70"))
	// Mono 2x2 minimal valid stream (4 Y bytes).
	f.Add([]byte("YUV4MPEG2 W2 H2 F24:1 Cmono\nFRAME\n\x00\x55\xaa\xff"))
	// Invalid/adversarial headers.
	f.Add([]byte("YUV4MPEG2 W999999 H999999 C444\nFRAME\n"))
	f.Add([]byte("YUV4MPEG2 W3 H3 C420\nFRAME\n123456789"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			return
		}
		frames1, fps1, err := DecodeY4MFrames(data, 8)
		if err != nil {
			return
		}
		if len(frames1) == 0 || fps1 <= 0 || math.IsNaN(fps1) || math.IsInf(fps1, 0) {
			t.Fatalf("invalid decoded metadata: frames=%d fps=%v", len(frames1), fps1)
		}
		frames2, fps2, err := DecodeY4MFrames(data, 8)
		if err != nil || len(frames1) != len(frames2) || fps1 != fps2 {
			t.Fatalf("non-deterministic DecodeY4MFrames: err=%v len1=%d len2=%d", err, len(frames1), len(frames2))
		}
		for i := range frames1 {
			if !bytes.Equal(frames1[i].Pix, frames2[i].Pix) {
				t.Fatalf("frame %d pixel mismatch across repeated Y4M decode", i)
			}
		}
	})
}

type fuzzCollectEmitter struct {
	values map[string]nebula.Value
}

func (e *fuzzCollectEmitter) Emit(_ context.Context, outlet string, v nebula.Value) error {
	if e.values == nil {
		e.values = make(map[string]nebula.Value, 4)
	}
	e.values[outlet] = v
	return nil
}

func FuzzSubtitlesAndCueOverlay(f *testing.F) {
	f.Add([]byte("1\n00:00:00,200 --> 00:00:02,000\n♪ Never gonna give you up ♪\n\n2\n00:00:02,100 --> 00:00:04,000\n<b>Never</b> gonna let you down\n"), uint16(800), uint8(0))
	f.Add([]byte("WEBVTT\n\n00:00:00.100 --> 00:00:01.900\nHello \x1b[31mANSI\x1b[0m \u202ebidi\n"), uint16(500), uint8(1))
	f.Add([]byte("1\n00:00:05,000 --> 00:00:01,000\ninverted\n"), uint16(1200), uint8(2))
	f.Add([]byte(""), uint16(0), uint8(3))

	f.Fuzz(func(t *testing.T, data []byte, ptsMillis uint16, presetIdx uint8) {
		if len(data) > 32<<10 || !utf8.Valid(data) {
			return
		}
		preset := TuiffectsPresets[int(presetIdx)%len(TuiffectsPresets)]

		subRaw, err := newSubtitleSourceNode(nebula.NodeInit{
			ID:   "fuzz-srt",
			Type: SubtitleSourceID,
			Params: nebula.NewParams(map[string]any{
				"path":   "",
				"data":   string(data),
				"format": "auto",
			}),
		})
		if err != nil {
			return
		}
		sub := subRaw.(*SubtitleSourceNode)
		subOut := &fuzzCollectEmitter{}
		if err := sub.Run(context.Background(), subOut); err != nil {
			return
		}
		cuesVal, ok := subOut.values["cues"]
		if !ok {
			return
		}
		tbl, ok := cuesVal.Table()
		if !ok || tbl == nil {
			t.Fatalf("source/subtitles emitted invalid table value")
		}

		syncRaw, err := newCueSyncNode(nebula.NodeInit{
			ID:     "fuzz-sync",
			Type:   CueSyncID,
			Params: nebula.NewParams(nil),
		})
		if err != nil {
			t.Fatalf("newCueSyncNode: %v", err)
		}
		syncNode := syncRaw.(*CueSyncNode)
		state := nebula.NewInletState(map[string]nebula.Value{"cues": cuesVal})
		ptsVal, err := nebula.NumberValue(float64(ptsMillis) / 1000.0)
		if err != nil {
			return
		}
		syncOut := &fuzzCollectEmitter{}
		if err := syncNode.OnInput(context.Background(), "pts", ptsVal, state, syncOut); err != nil {
			t.Fatalf("CueSyncNode.OnInput failed on valid cue table: %v", err)
		}
		cueVal, ok := syncOut.values["cue"]
		if !ok {
			t.Fatalf("CueSyncNode did not emit cue JSON")
		}

		fxRaw, err := newTuiffectsNode(nebula.NodeInit{
			ID:   "fuzz-fx",
			Type: TuiffectsID,
			Params: nebula.NewParams(map[string]any{
				"preset":     preset,
				"box_width":  40,
				"box_height": 6,
			}),
		})
		if err != nil {
			t.Fatalf("newTuiffectsNode: %v", err)
		}
		fxNode := fxRaw.(*TuiffectsNode)
		fxOut := &fuzzCollectEmitter{}
		if err := fxNode.OnInput(context.Background(), "cue", cueVal, nebula.NewInletState(nil), fxOut); err != nil {
			t.Fatalf("TuiffectsNode.OnInput failed: %v", err)
		}
		ovVal, ok := fxOut.values["overlay"]
		if !ok {
			t.Fatalf("TuiffectsNode did not emit overlay JSON")
		}
		rawOV, ok := ovVal.JSON()
		if !ok || !utf8.Valid(rawOV) || !json.Valid(rawOV) {
			t.Fatalf("TuiffectsNode emitted invalid overlay JSON")
		}
		ov, err := nebula.DecodeCellOverlayJSON(rawOV)
		if err != nil {
			t.Fatalf("DecodeCellOverlayJSON failed on emitted overlay: %v", err)
		}
		baseGrid := "HEADER\n123456\n123456\n123456\n123456\n123456"
		comp := nebula.CompositeCellOverlay(baseGrid, 40, 6, ov)
		if !utf8.ValidString(comp) {
			t.Fatalf("CompositeCellOverlay produced invalid UTF-8")
		}
	})
}

func FuzzLayoutSurface(f *testing.F) {
	f.Add(
		[]byte(`{"ntlayout":"1","vars":{"$side":"20ch"},"root":{"display":"grid","columns":"1fr $side","children":[{"slot":"slot_a","border":"1"},{"slot":"slot_b","border":"1"}]}}`),
		[]byte(`{"slot_c":"metric: 42"}`),
		[]byte(`{"$side":"24ch"}`),
		"Hello \x1b[32mLayout\x1b[0m 世界",
		uint8(80),
		uint8(24),
	)
	f.Add(
		[]byte("ntlayout: \"1\"\nroot:\n  display: flex\n  children:\n    - slot: slot_a\n      flex-grow: 1\n    - slot: slot_b\n      width: 16ch\n"),
		[]byte(`{}`),
		[]byte(`{}`),
		"panel text",
		uint8(48),
		uint8(12),
	)
	f.Add([]byte(`{"ntlayout":"1","root":{"width":"2m"}}`), []byte(`{}`), []byte(`{}`), "x", uint8(40), uint8(10))

	f.Fuzz(func(t *testing.T, rawLayout, rawPanels, rawVars []byte, slotText string, colsRaw, rowsRaw uint8) {
		if len(rawLayout) > 32<<10 || len(rawPanels) > 16<<10 || len(rawVars) > 8<<10 || len(slotText) > 8<<10 {
			return
		}
		if !utf8.Valid(rawLayout) || !utf8.ValidString(slotText) {
			return
		}

		cols := 8 + int(colsRaw)%120
		rows := 4 + int(rowsRaw)%48

		nodeAny, err := newLayoutSurfaceNode(nebula.NodeInit{
			ID:   "fuzz-layout",
			Type: LayoutSurfaceID,
			Params: nebula.NewParams(map[string]any{
				"layout":  string(rawLayout),
				"backend": "term",
				"mode":    "discard",
				"columns": cols,
				"rows":    rows,
			}),
		})
		if err != nil {
			return
		}
		surf := nodeAny.(*LayoutSurface)

		inlets := map[string]nebula.Value{
			"slot_a": nebula.MustStringValue(slotText),
		}
		if utf8.Valid(rawPanels) && json.Valid(rawPanels) {
			if pv, err := nebula.JSONValue(rawPanels); err == nil {
				inlets["panels"] = pv
			}
		}
		if utf8.Valid(rawVars) && json.Valid(rawVars) {
			if vv, err := nebula.JSONValue(rawVars); err == nil {
				inlets["vars"] = vv
			}
		}

		state := nebula.NewInletState(inlets)
		out1 := &fuzzCollectEmitter{}
		if err := surf.OnFrame(context.Background(), nebula.FrameTick{Seq: 1}, state, out1); err != nil {
			return
		}
		solved1 := surf.LastTermSolved()
		_, tty1, err := surf.renderTermBackend(context.Background(), cols, rows, map[string]slotPayload{
			"slot_a": {kind: slotKind(0), text: slotText},
		}, nil)
		if err != nil {
			t.Fatalf("renderTermBackend failed after valid OnFrame: %v", err)
		}
		if !utf8.ValidString(tty1) {
			t.Fatalf("renderTermBackend produced invalid UTF-8")
		}
		_, tty2, err := surf.renderTermBackend(context.Background(), cols, rows, map[string]slotPayload{
			"slot_a": {kind: slotKind(0), text: slotText},
		}, nil)
		if err != nil || tty1 != tty2 {
			t.Fatalf("non-deterministic renderTermBackend output (err=%v)", err)
		}
		if solved1.Cols != cols || solved1.Rows != rows {
			t.Fatalf("unexpected solved dimensions %dx%d, want %dx%d", solved1.Cols, solved1.Rows, cols, rows)
		}
	})
}

func FuzzSpatialLayout(f *testing.F) {
	f.Add(
		[]byte(`{"width":640,"height":360,"slots":[{"slot":"header","x":0,"y":0,"width":640,"height":60},{"slot":"main","x":0,"y":60,"width":420,"height":240},{"slot":"side","x":420,"y":60,"width":220,"height":240}]}`),
		uint8(0),
		true,
		float64(2.6),
		float64(115),
		float64(0),
	)
	f.Add(
		[]byte(`{"width":800,"height":450,"slots":[{"slot":"hero","x":10,"y":10,"width":780,"height":430}]}`),
		uint8(1),
		false,
		float64(1.8),
		float64(180),
		float64(45),
	)
	f.Add(
		[]byte(`{"width":320,"height":200,"slots":[{"slot":"card","x":0,"y":0,"width":320,"height":200}]}`),
		uint8(2),
		true,
		float64(3.0),
		float64(90),
		float64(-120),
	)

	surfaces := []string{"cylinder", "plane", "billboard"}

	f.Fuzz(func(t *testing.T, rawBoxes []byte, surfIdx uint8, concave bool, radius, arcDeg, yaw float64) {
		if len(rawBoxes) > 64<<10 {
			return
		}
		if math.IsNaN(radius) || math.IsInf(radius, 0) {
			radius = 2.5
		}
		radius = math.Max(0.4, math.Min(25.0, math.Abs(radius)))
		if math.IsNaN(arcDeg) || math.IsInf(arcDeg, 0) {
			arcDeg = 110.0
		}
		arcDeg = math.Max(15.0, math.Min(340.0, math.Abs(arcDeg)))
		if math.IsNaN(yaw) || math.IsInf(yaw, 0) {
			yaw = 0
		}

		nodeAny, err := newSpatialLayoutNode(nebula.NodeInit{
			ID:   "fuzz-spatial",
			Type: SpatialLayoutTransformID,
			Params: nebula.NewParams(map[string]any{
				"surface":         surfaces[int(surfIdx)%len(surfaces)],
				"shape":           "panel",
				"concave":         concave,
				"radius":          radius,
				"arc_deg":         arcDeg,
				"units_per_meter": 320.0,
				"panel_scale":     0.95,
			}),
		})
		if err != nil {
			t.Fatalf("newSpatialLayoutNode unexpected error: %v", err)
		}
		node := nodeAny.(*SpatialLayoutNode)

		boxesVal, err := nebula.JSONValue(rawBoxes)
		if err != nil {
			return
		}
		yawVal, err := nebula.NumberValue(math.Max(-360, math.Min(360, yaw)))
		if err != nil {
			return
		}
		state := nebula.NewInletState(map[string]nebula.Value{
			"boxes": boxesVal,
			"yaw":   yawVal,
		})
		out := &fuzzCollectEmitter{}
		if err := node.OnInput(context.Background(), "boxes", boxesVal, state, out); err != nil {
			return
		}
		sceneRaw := node.LastSceneJSON()
		// Every Scene3DPayload emitted by transform/spatial-layout@1 must strictly pass
		// ParseScene3DPayload AND buildNT3DSceneFrames without error.
		parsedScene, err := ParseScene3DPayload(sceneRaw)
		if err != nil {
			t.Fatalf("emitted Scene3DPayload failed ParseScene3DPayload: %v\njson: %s", err, string(sceneRaw))
		}
		if _, _, err := buildNT3DSceneFrames(scene3DConfig{
			mesh:       "torus",
			width:      64,
			height:     48,
			fovDeg:     45,
			distance:   3.2,
			yawDeg:     15,
			pitchDeg:   15,
			spinDeg:    0,
			background: color.RGBA{R: 7, G: 11, B: 22, A: 255},
			grid:       true,
		}, 0, &parsedScene, nil, nil, true, nil); err != nil {
			t.Fatalf("emitted Scene3DPayload failed buildNT3DSceneFrames: %v", err)
		}
	})
}

func FuzzGPUShaderAndCameraPose(f *testing.F) {
	f.Add(
		`let c = palette(uv.x + uni.time * 0.2); return vec4<f32>(c, 1.0);`,
		[]byte(`{"params":[0.4,1.2,-0.5,0.25],"mouse":[120,80,1,0],"time":2.5}`),
		[]byte(`{"yaw":42.5,"pitch":-18.0,"zoom":1.15,"pan_x":0.2,"pan_y":-0.1,"settled":true}`),
	)
	f.Add(
		`fn shade(uv: vec2<f32>) -> vec4<f32> { let fb = sampleFeedback(uv); return mix(sample0(uv), fb, uni.params[0].w); }`,
		[]byte(`{"params":[1e308,-1e308,0,0.5]}`),
		[]byte(`{"yaw":-180,"pitch":85,"distance":4.2,"fov":60,"projection":"perspective","object":"hero"}`),
	)
	f.Add(
		`let broken: vec4<f32> = 42.0; return broken;`,
		[]byte(`null`),
		[]byte(`null`),
	)

	f.Fuzz(func(t *testing.T, code string, rawUni []byte, rawCam []byte) {
		if len(code) <= 32<<10 {
			mode, expanded := ExpandShaderSource(code)
			if mode != nebula.GPUShaderFragment && mode != nebula.GPUShaderCompute {
				t.Fatalf("unexpected GPUShaderMode %q", mode)
			}
			// Static WGSL parse + lower + validate must never panic on untrusted input.
			_ = nebula.ValidateWGSL(expanded)
		}

		if len(rawUni) <= 64<<10 {
			var defs [16]float32
			params, mouse, tOvr, err := parseShaderUniformJSON(rawUni, defs)
			if err == nil {
				for i, p := range params {
					if math.IsNaN(float64(p)) || math.IsInf(float64(p), 0) {
						t.Fatalf("non-finite shader param[%d]=%v from %q", i, p, string(rawUni))
					}
				}
				for i, m := range mouse {
					if math.IsNaN(float64(m)) || math.IsInf(float64(m), 0) {
						t.Fatalf("non-finite shader mouse[%d]=%v from %q", i, m, string(rawUni))
					}
				}
				if tOvr != nil && (math.IsNaN(float64(*tOvr)) || math.IsInf(float64(*tOvr), 0)) {
					t.Fatalf("non-finite shader time override %v from %q", *tOvr, string(rawUni))
				}
			}
		}

		if len(rawCam) <= 16<<10 {
			pose, err := nebula.ParseCamera3DPose(rawCam)
			if err == nil {
				for _, ptr := range []*float64{pose.Yaw, pose.Pitch, pose.Zoom, pose.Distance, pose.PanX, pose.PanY, pose.FOV} {
					if ptr != nil && (math.IsNaN(*ptr) || math.IsInf(*ptr, 0)) {
						t.Fatalf("non-finite Camera3DPose value %v from %q", *ptr, string(rawCam))
					}
				}
				if _, err := nebula.Camera3DValue(pose); err != nil {
					t.Fatalf("Camera3DValue failed on accepted Camera3DPose: %v", err)
				}
			}
		}
	})
}

func FuzzCameraSource(f *testing.F) {
	f.Add("synth:bars", "YUYV", 64, 48, 30.0, true, 2)
	f.Add("synth:cyber", "UYVY", 32, 32, 0.0, false, 1)
	f.Add("video0", "YUYV", 640, 480, 24.0, true, 0)
	f.Add("/dev/video0", "YUYV", 640, 480, 30.0, true, 0)
	f.Add("../video0", "BAD", 33, -5, -1.0, false, -2)

	cat := DefaultCatalog()
	valOpts := nodegraph.ValidateOptions{Backend: cat.BackendProfile()}

	f.Fuzz(func(t *testing.T, device, format string, width, height int, fps float64, autoplay bool, maxFrames int) {
		if len(device) > 512 || len(format) > 64 {
			return
		}
		spec := &nodegraph.Spec{
			Version: 1,
			Name:    "fuzz-camera",
			Nodes: map[string]nodegraph.NodeSpec{
				"cam": {
					Type: CameraSourceID,
					Params: map[string]any{
						"device":     device,
						"format":     format,
						"width":      width,
						"height":     height,
						"fps":        fps,
						"autoplay":   autoplay,
						"max_frames": maxFrames,
					},
				},
			},
		}
		if _, err := nodegraph.Validate(spec, cat.SharedRegistry(), valOpts); err != nil {
			return
		}
		// Zero-grant Policy must never allow non-synth camera instantiation!
		eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{})
		if err != nil {
			return
		}
		rawNode, ok := eng.Node("cam")
		if !ok {
			t.Fatalf("missing cam node after NewEngine")
		}
		camNode := rawNode.(*CameraSourceNode)
		if !camNode.isSynth {
			t.Fatalf("non-synth camera device %q constructed under zero-grant Policy", device)
		}
		_ = camNode.Close()
	})
}

func FuzzAudioNodes(f *testing.F) {
	f.Add([]byte(`{"key":60,"vel":100,"chan":0,"dur_ms":250}`), []byte{0, 64, 128, 255, 32, 96, 200, 10}, "synth:sine440", "none", 48000, 16)
	f.Add([]byte(`{"notes":[48,55,60,64,67],"vel":127,"dur_ms":500}`), []byte{255, 0, 255, 0, 128, 128, 64, 192}, "synth:chords", "default", 44100, 24)
	f.Add([]byte(`{"key":-5,"notes":[999]}`), []byte{}, "../secret.wav", "/dev/dsp", 22050, 8)

	cat := DefaultCatalog()
	valOpts := nodegraph.ValidateOptions{Backend: cat.BackendProfile()}

	f.Fuzz(func(t *testing.T, noteJSON, pcmSeed []byte, source, device string, sampleRate, bands int) {
		if len(noteJSON) > 16<<10 || len(pcmSeed) > 8192 || len(source) > 256 || len(device) > 128 {
			return
		}

		// 1. Fuzz live MIDI note JSON parser: all returned MIDI fields must be bounded and finite.
		if keys, vel, ch, durMs, err := parseLiveNoteJSON(noteJSON); err == nil {
			if len(keys) == 0 || len(keys) > 16 {
				t.Fatalf("invalid live note key count %d", len(keys))
			}
			for _, k := range keys {
				if k > 127 {
					t.Fatalf("out-of-range MIDI key %d", k)
				}
			}
			if vel < 1 || vel > 127 || ch > 15 || math.IsNaN(durMs) || math.IsInf(durMs, 0) || durMs <= 0 || durMs > 10000 {
				t.Fatalf("out-of-bounds live note fields vel=%d ch=%d durMs=%v", vel, ch, durMs)
			}
		}

		// 2. Fuzz AudioBuffer + transform/audio-analyze@1 FFT & ShaderUniforms compatibility.
		if len(pcmSeed) >= 2 {
			sr := min(max(sampleRate, nebula.MinAudioSampleRate), nebula.MaxAudioSampleRate)
			nFrames := min(max(len(pcmSeed)/2, 1), 1024)
			left := make([]float32, nFrames)
			right := make([]float32, nFrames)
			for i := range nFrames {
				bL := pcmSeed[(2*i)%len(pcmSeed)]
				bR := pcmSeed[(2*i+1)%len(pcmSeed)]
				left[i] = (float32(bL)/127.5 - 1.0) * 1.25
				right[i] = (float32(bR)/127.5 - 1.0) * 1.25
			}
			buf, err := nebula.NewAudioBuffer(sr, left, right, 0.1, 1)
			if err != nil {
				t.Fatalf("NewAudioBuffer failed on bounded inputs: %v", err)
			}
			if math.IsNaN(buf.CombinedRMS()) || math.IsInf(buf.CombinedRMS(), 0) || math.IsNaN(buf.DBFS()) || math.IsInf(buf.DBFS(), 0) {
				t.Fatalf("non-finite AudioBuffer metrics rms=%v dbfs=%v", buf.CombinedRMS(), buf.DBFS())
			}

			nb := min(max(bands, minAnalyzerBands), maxAnalyzerBands)
			anAny, err := newAudioAnalyzeNode(nebula.NodeInit{
				ID:   "fuzz-analyze",
				Type: AudioAnalyzeID,
				Params: nebula.NewParams(map[string]any{
					"bands":        nb,
					"fft_size":     256,
					"smoothing":    0.35,
					"feedback_mix": 0.65,
				}),
			})
			if err != nil {
				t.Fatalf("newAudioAnalyzeNode: %v", err)
			}
			an := anAny.(*AudioAnalyzeNode)
			pcmVal, err := nebula.AudioValue(buf)
			if err != nil {
				t.Fatalf("AudioValue: %v", err)
			}
			emitted := make(map[string]nebula.Value, 5)
			err = an.OnInput(context.Background(), "pcm", pcmVal, nebula.InletState{}, fuzzEmitterFunc(func(_ context.Context, outlet string, v nebula.Value) error {
				emitted[outlet] = v
				return nil
			}))
			if err != nil {
				t.Fatalf("AudioAnalyzeNode.OnInput failed: %v", err)
			}
			rawUni, ok := emitted["uniforms"].JSON()
			if !ok || !json.Valid(rawUni) {
				t.Fatalf("AudioAnalyzeNode emitted invalid uniforms JSON: %q", string(rawUni))
			}
			// Must parse cleanly through gpu/shader@1's parseShaderUniformJSON!
			var defs [16]float32
			if params, _, _, err := parseShaderUniformJSON(rawUni, defs); err != nil {
				t.Fatalf("gpu/shader@1 rejected analyzer uniforms %q: %v", string(rawUni), err)
			} else {
				for idx, pv := range params {
					if math.IsNaN(float64(pv)) || math.IsInf(float64(pv), 0) {
						t.Fatalf("non-finite analyzer shader param[%d]=%v", idx, pv)
					}
				}
			}
		}

		// 3. Zero-grant Policy must NEVER allow non-synth audio source or non-"none" speaker device!
		spec := &nodegraph.Spec{
			Version: 1,
			Name:    "fuzz-audio-policy",
			Nodes: map[string]nodegraph.NodeSpec{
				"src": {
					Type: AudioSourceID,
					Params: map[string]any{
						"source":   source,
						"fps":      0.0,
						"autoplay": false,
					},
				},
				"out": {
					Type: AudioSurfaceID,
					Params: map[string]any{
						"device": device,
					},
				},
			},
			Edges: []nodegraph.EdgeSpec{
				{From: nodegraph.PortRef{Node: "src", Port: "pcm"}, To: nodegraph.PortRef{Node: "out", Port: "pcm"}},
			},
		}
		if _, err := nodegraph.Validate(spec, cat.SharedRegistry(), valOpts); err != nil {
			return
		}
		eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{})
		if err != nil {
			return
		}
		defer eng.Stop()
		rawSrc, ok := eng.Node("src")
		if !ok {
			t.Fatalf("missing src node after NewEngine")
		}
		srcNode := rawSrc.(*AudioSourceNode)
		if !strings.HasPrefix(strings.ToLower(srcNode.source), "synth:") || srcNode.sf2Path != "" {
			t.Fatalf("non-synth audio source %q constructed under zero-grant Policy", srcNode.source)
		}
		rawOut, ok := eng.Node("out")
		if !ok {
			t.Fatalf("missing out node after NewEngine")
		}
		outNode := rawOut.(*AudioSurfaceNode)
		if outNode.sink != nil || !strings.EqualFold(outNode.device, "none") {
			t.Fatalf("speaker device %q constructed under zero-grant Policy", outNode.device)
		}
		_ = srcNode.Close()
		_ = outNode.Close()
	})
}

func FuzzMaxMSPNodes(f *testing.F) {
	f.Add("euclidean", "dorian", "seventh", "lowpass", "triangle", "0,-,2,4", 60, 16, 5, 2400.0, 0.45, 320.0, 0.55)
	f.Add("pattern", "minor_pentatonic", "single", "bandpass", "sample_hold", "0,3,-,7,.,-2", 38, 12, 7, 650.0, 0.88, 120.0, 0.85)
	f.Add("arp_pendulum", "chromatic", "triad", "highpass", "sine", "99,-99,bad", 72, 8, 8, 12000.0, 0.0, 15.0, 0.0)

	f.Fuzz(func(
		t *testing.T,
		seqMode, scale, chord, filterMode, lfoShape, pattern string,
		root, steps, hits int,
		cutoff, res, delayMs, feedback float64,
	) {
		if len(seqMode) > 32 || len(scale) > 32 || len(chord) > 32 || len(filterMode) > 32 || len(lfoShape) > 32 || len(pattern) > 256 {
			return
		}

		// 1. Fuzz transform/step-seq@1: emitted note JSON must always satisfy parseLiveNoteMessage!
		seqAny, seqErr := newStepSeqNode(nebula.NodeInit{
			ID:   "fuzz-seq",
			Type: StepSeqID,
			Params: nebula.NewParams(map[string]any{
				"mode":    seqMode,
				"scale":   scale,
				"chord":   chord,
				"pattern": pattern,
				"root":    min(max(root, 24), 96),
				"steps":   min(max(steps, 2), 32),
				"hits":    min(max(hits, 0), 32),
			}),
		})
		if seqErr == nil {
			seqNode := seqAny.(*StepSeqNode)
			for s := -3; s <= 5; s++ {
				sv, _ := nebula.NumberValue(float64(s))
				err := seqNode.OnInput(context.Background(), "step", sv, nebula.InletState{}, fuzzEmitterFunc(func(_ context.Context, outlet string, v nebula.Value) error {
					if outlet == "note" {
						raw, ok := v.JSON()
						if !ok || !json.Valid(raw) {
							t.Fatalf("step-seq emitted invalid JSON: %q", string(raw))
						}
						if _, pErr := parseLiveNoteMessage(raw); pErr != nil {
							t.Fatalf("step-seq emitted note rejected by source/audio@1: %v (%s)", pErr, string(raw))
						}
					}
					return nil
				}))
				if err != nil {
					t.Fatalf("StepSeqNode.OnInput failed: %v", err)
				}
			}
		}

		// 2. Fuzz transform/lfo@1: all emitted numbers must be finite and within [min, max] when depth <= 1.
		lfoAny, lfoErr := newControlLFONode(nebula.NodeInit{
			ID:   "fuzz-lfo",
			Type: ControlLFOID,
			Params: nebula.NewParams(map[string]any{
				"shape":        lfoShape,
				"period_steps": 16.0,
				"min":          100.0,
				"max":          5000.0,
			}),
		})
		if lfoErr == nil {
			lfoNode := lfoAny.(*ControlLFONode)
			sv, _ := nebula.NumberValue(float64(steps))
			err := lfoNode.OnInput(context.Background(), "step", sv, nebula.InletState{}, fuzzEmitterFunc(func(_ context.Context, outlet string, v nebula.Value) error {
				num, ok := v.Number()
				if !ok || math.IsNaN(num) || math.IsInf(num, 0) {
					t.Fatalf("non-finite LFO outlet %s=%v", outlet, num)
				}
				if outlet == "value" && (num < 99.999 || num > 5000.001) {
					t.Fatalf("LFO value %v outside [100, 5000]", num)
				}
				return nil
			}))
			if err != nil {
				t.Fatalf("ControlLFONode.OnInput failed: %v", err)
			}
		}

		// 3. Fuzz transform/audio-delay@1 SVF + ping-pong delay stability: never NaN/Inf or > [-1, 1].
		if !math.IsNaN(cutoff) && !math.IsInf(cutoff, 0) &&
			!math.IsNaN(res) && !math.IsInf(res, 0) &&
			!math.IsNaN(delayMs) && !math.IsInf(delayMs, 0) &&
			!math.IsNaN(feedback) && !math.IsInf(feedback, 0) {
			dlyAny, dlyErr := newAudioDelayNode(nebula.NodeInit{
				ID:   "fuzz-delay",
				Type: AudioDelayID,
				Params: nebula.NewParams(map[string]any{
					"filter_mode": filterMode,
					"cutoff_hz":   min(max(cutoff, minSVFCutoffHz), maxSVFCutoffHz),
					"resonance":   min(max(res, 0.0), maxSVFResonance),
					"delay_ms":    min(max(delayMs, minDelayMs), maxDelayMs),
					"feedback":    min(max(feedback, 0.0), maxDelayFeedbk),
					"mix":         0.5,
					"ping_pong":   true,
				}),
			})
			if dlyErr == nil {
				dly := dlyAny.(*AudioDelayNode)
				left := make([]float32, 256)
				right := make([]float32, 256)
				for i := range 256 {
					left[i] = float32(math.Sin(float64(i) * 0.23))
					right[i] = float32(math.Cos(float64(i) * 0.17))
				}
				buf, _ := nebula.NewAudioBuffer(48000, left, right, 0, 1)
				pcmVal, _ := nebula.AudioValue(buf)
				err := dly.OnInput(context.Background(), "pcm", pcmVal, nebula.InletState{}, fuzzEmitterFunc(func(_ context.Context, outlet string, v nebula.Value) error {
					if outlet == "pcm" {
						outAud, ok := v.Audio()
						if !ok || outAud == nil || math.IsNaN(outAud.CombinedRMS()) || math.IsInf(outAud.CombinedRMS(), 0) || outAud.CombinedPeak() > 1.0001 {
							t.Fatalf("unstable audio-delay output: %v", outAud)
						}
					}
					return nil
				}))
				if err != nil {
					t.Fatalf("AudioDelayNode.OnInput failed: %v", err)
				}
			}
		}
	})
}

type fuzzEmitterFunc func(ctx context.Context, outlet string, v nebula.Value) error

func (fn fuzzEmitterFunc) Emit(ctx context.Context, outlet string, v nebula.Value) error {
	return fn(ctx, outlet, v)
}
