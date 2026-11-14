// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/ntvideo"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// CueSyncID is the node type identifier for the PTS-locked subtitle cue synchronizer.
var CueSyncID = nodegraph.MustParseTypeID("transform/cue-sync@1")

// CueSyncDescriptor returns the NodeDescriptor for transform/cue-sync@1.
func CueSyncDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          CueSyncID,
			Description: "Synchronizes playback timestamps (video meta pts_sec or numeric pts) against a subtitle cue table via ntvideo.CueCursor, emitting active cue progress JSON and edge-triggered cue_enter / cue_exit events.",
			Inlets: []nodegraph.PortDef{
				{Name: "meta", Type: nodegraph.TypeJSON, Description: "Upstream source/video@1 telemetry JSON carrying pts_sec (hot)."},
				{Name: "pts", Type: nodegraph.TypeNumber, Description: "Direct playback timestamp in seconds >= 0 (hot)."},
				{Name: "cues", Type: nodegraph.TypeTable, Description: "Subtitle cue sheet table from source/subtitles@1 (hot; evaluates immediately if pts was already latched)."},
				{Name: "offset_ms", Type: nodegraph.TypeNumber, Description: "Live subtitle lead/lag offset override in milliseconds -10000..10000 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "cue", Type: nodegraph.TypeJSON, Description: "Active cue state JSON (active, cue_id, serial, pts_sec, elapsed_sec, duration_sec, progress, entrance_sec, settled, text)."},
				{Name: "text", Type: nodegraph.TypeString, Description: "Active plain-text lyric/caption string (empty when between cues)."},
				{Name: "cue_enter", Type: nodegraph.TypeEvent, Description: "Fires on each CueEnter transition."},
				{Name: "cue_exit", Type: nodegraph.TypeEvent, Description: "Fires on each CueExit transition."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "lead_ms",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-10000.0),
					Max:         nodegraph.FloatBound(10000.0),
					Description: "Subtitle sync offset in milliseconds (positive shifts cues earlier; negative delays cues).",
				},
				{
					Name:        "entrance_ratio",
					Type:        nodegraph.ParamNumber,
					Default:     0.40,
					Min:         nodegraph.FloatBound(0.05),
					Max:         nodegraph.FloatBound(1.0),
					Description: "Fraction of each cue's duration allocated to its entrance animation (0.40 = 2/5 in ntrick).",
				},
				{
					Name:        "max_entrance_ms",
					Type:        nodegraph.ParamNumber,
					Default:     1500.0,
					Min:         nodegraph.FloatBound(100.0),
					Max:         nodegraph.FloatBound(10000.0),
					Description: "Maximum entrance animation window per cue in milliseconds (1500ms = 45 ticks @ 30fps in ntrick).",
				},
				{
					Name:        "loop",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Treat backward PTS jumps without an explicit seek as end-of-stream loop wraparound.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"meta":      true,
			"pts":       true,
			"cues":      true,
			"offset_ms": false,
		},
		Factory: newCueSyncNode,
	}
}

// CueSyncNode is the runtime instance for transform/cue-sync@1.
type CueSyncNode struct {
	leadMS        float64
	entranceRatio float64
	maxEntranceMS float64
	loop          bool

	mu          sync.Mutex
	cachedTable *nebula.Table
	timeline    *ntvideo.CueTimeline
	timelineDur time.Duration
	cursor      *ntvideo.CueCursor
	hasPTS      bool
	lastPTSSec  float64
	serial      int
	serialByID  map[string]int
}

func newCueSyncNode(init nebula.NodeInit) (nebula.Node, error) {
	leadMS := init.Params.Float("lead_ms", 0.0)
	if math.IsNaN(leadMS) || math.IsInf(leadMS, 0) || leadMS < -10000 || leadMS > 10000 {
		return nil, fmt.Errorf("%w: lead_ms %v outside -10000..10000", nodegraph.ErrInvalidParam, leadMS)
	}
	entranceRatio := init.Params.Float("entrance_ratio", 0.40)
	if math.IsNaN(entranceRatio) || math.IsInf(entranceRatio, 0) || entranceRatio < 0.05 || entranceRatio > 1.0 {
		return nil, fmt.Errorf("%w: entrance_ratio %v outside 0.05..1.0", nodegraph.ErrInvalidParam, entranceRatio)
	}
	maxEntranceMS := init.Params.Float("max_entrance_ms", 1500.0)
	if math.IsNaN(maxEntranceMS) || math.IsInf(maxEntranceMS, 0) || maxEntranceMS < 100 || maxEntranceMS > 10000 {
		return nil, fmt.Errorf("%w: max_entrance_ms %v outside 100..10000", nodegraph.ErrInvalidParam, maxEntranceMS)
	}

	return &CueSyncNode{
		leadMS:        leadMS,
		entranceRatio: entranceRatio,
		maxEntranceMS: maxEntranceMS,
		loop:          init.Params.Bool("loop", false),
		cursor:        ntvideo.NewCueCursor(nil, "0"),
		serialByID:    make(map[string]int),
	}, nil
}

func extractPTSFromMetaJSON(raw []byte) (float64, error) {
	if len(raw) == 0 || len(raw) > 16384 {
		return 0, fmt.Errorf("%w: invalid or oversized video meta JSON", nebula.ErrInvalidValue)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, fmt.Errorf("%w: decode video meta JSON: %v", nebula.ErrInvalidValue, err)
	}
	pts, ok := jsonFloat(m["pts_sec"])
	if !ok || pts < 0 {
		return 0, fmt.Errorf("%w: video meta JSON missing non-negative pts_sec", nebula.ErrInvalidValue)
	}
	return pts, nil
}

func cueTimelineFromTable(tbl *nebula.Table) (*ntvideo.CueTimeline, time.Duration, error) {
	if tbl == nil {
		return ntvideo.NewCueTimeline(nil), 0, nil
	}
	startCol, hasStart := tbl.ColumnByName("start_sec")
	endCol, hasEnd := tbl.ColumnByName("end_sec")
	textCol, hasText := tbl.ColumnByName("text")
	if !hasStart || startCol.Kind != nebula.ColumnNumber ||
		!hasEnd || endCol.Kind != nebula.ColumnNumber ||
		!hasText || textCol.Kind != nebula.ColumnString {
		return nil, 0, fmt.Errorf("%w: cue table requires numeric start_sec, end_sec and string text columns", nebula.ErrInvalidValue)
	}
	idCol, hasID := tbl.ColumnByName("id")

	rows := tbl.NumRows()
	cues := make([]ntvideo.CaptionCue, 0, rows)
	var maxEnd time.Duration
	for i := range rows {
		if startCol.IsNull(i) || endCol.IsNull(i) || textCol.IsNull(i) {
			continue
		}
		s := startCol.Numbers[i]
		e := endCol.Numbers[i]
		if math.IsNaN(s) || math.IsInf(s, 0) || math.IsNaN(e) || math.IsInf(e, 0) || s < 0 || e <= s || s > 86400 || e > 86400 {
			continue
		}
		startDur := time.Duration(math.Round(s * float64(time.Second)))
		endDur := time.Duration(math.Round(e * float64(time.Second)))
		if endDur <= startDur {
			continue
		}
		id := strconv.Itoa(len(cues))
		if hasID && idCol.Kind == nebula.ColumnString && !idCol.IsNull(i) && strings.TrimSpace(idCol.Strings[i]) != "" {
			id = strings.TrimSpace(idCol.Strings[i])
		}
		if endDur > maxEnd {
			maxEnd = endDur
		}
		cues = append(cues, ntvideo.CaptionCue{
			ID:    id,
			Start: startDur,
			End:   endDur,
			Text:  textCol.Strings[i],
		})
	}
	return ntvideo.NewCueTimeline(cues), maxEnd, nil
}

// OnInput implements nebula.InputNode.
func (n *CueSyncNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	if cv, ok := state.Get("cues"); ok {
		tbl, ok := cv.Table()
		if !ok {
			return fmt.Errorf("%w: transform/cue-sync cues inlet expected table", nebula.ErrInvalidValue)
		}
		if tbl != n.cachedTable {
			tl, dur, err := cueTimelineFromTable(tbl)
			if err != nil {
				return err
			}
			n.cachedTable = tbl
			n.timeline = tl
			n.timelineDur = dur
			n.cursor.SetTimeline(tl, "0")
		}
	}

	switch inlet {
	case "meta":
		raw, ok := val.JSON()
		if !ok {
			return fmt.Errorf("%w: transform/cue-sync meta inlet expected json", nebula.ErrInvalidValue)
		}
		pts, err := extractPTSFromMetaJSON(raw)
		if err != nil {
			return err
		}
		n.lastPTSSec = pts
		n.hasPTS = true
	case "pts":
		pts, ok := val.Number()
		if !ok || math.IsNaN(pts) || math.IsInf(pts, 0) || pts < 0 {
			return fmt.Errorf("%w: transform/cue-sync pts inlet expected number >= 0", nebula.ErrInvalidValue)
		}
		n.lastPTSSec = pts
		n.hasPTS = true
	case "cues":
		if !n.hasPTS {
			return nil
		}
	default:
		return nil
	}

	offsetMS := n.leadMS
	if ov, ok := state.Get("offset_ms"); ok {
		if num, ok := ov.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			offsetMS = math.Max(-10000.0, math.Min(10000.0, num))
		}
	}

	effSec := math.Max(0.0, n.lastPTSSec+offsetMS/1000.0)
	pos := time.Duration(math.Round(effSec * float64(time.Second)))

	events := n.cursor.Observe(pos, n.timelineDur, n.loop)
	enteredCount := 0
	exitedCount := 0
	for _, ev := range events {
		switch ev.Kind {
		case ntvideo.CueEnter:
			n.serial++
			n.serialByID[ev.Cue.ID] = n.serial
			enteredCount++
		case ntvideo.CueExit:
			exitedCount++
		}
	}

	activeCues := n.cursor.Active()
	var (
		payload map[string]any
		outText string
	)

	if len(activeCues) == 0 {
		payload = map[string]any{
			"active":       false,
			"cue_id":       "",
			"duration_sec": 0.0,
			"elapsed_sec":  0.0,
			"end_sec":      0.0,
			"entrance_sec": 0.0,
			"progress":     0.0,
			"pts_sec":      math.Round(effSec*1000.0) / 1000.0,
			"serial":       int64(n.serial),
			"settled":      false,
			"start_sec":    0.0,
			"text":         "",
		}
	} else {
		// Select the most recently started active cue when cues overlap; join texts cleanly if simultaneous.
		primary := activeCues[len(activeCues)-1]
		texts := make([]string, 0, len(activeCues))
		for _, c := range activeCues {
			if strings.TrimSpace(c.Text) != "" {
				texts = append(texts, c.Text)
			}
		}
		outText = strings.Join(texts, "\n")

		cueSerial := n.serialByID[primary.ID]
		if cueSerial == 0 {
			n.serial++
			cueSerial = n.serial
			n.serialByID[primary.ID] = cueSerial
		}

		durSec := math.Max(0.001, (primary.End - primary.Start).Seconds())
		elapsedSec := math.Max(0.0, math.Min(durSec, (pos-primary.Start).Seconds()))
		progress := math.Max(0.0, math.Min(1.0, elapsedSec/durSec))
		entranceSec := math.Min(n.maxEntranceMS/1000.0, math.Max(1.0/30.0, durSec*n.entranceRatio))
		settled := elapsedSec >= entranceSec

		payload = map[string]any{
			"active":       true,
			"cue_id":       primary.ID,
			"duration_sec": math.Round(durSec*1000.0) / 1000.0,
			"elapsed_sec":  math.Round(elapsedSec*1000.0) / 1000.0,
			"end_sec":      math.Round(primary.End.Seconds()*1000.0) / 1000.0,
			"entrance_sec": math.Round(entranceSec*1000.0) / 1000.0,
			"progress":     math.Round(progress*1000000.0) / 1000000.0,
			"pts_sec":      math.Round(effSec*1000.0) / 1000.0,
			"serial":       int64(cueSerial),
			"settled":      settled,
			"start_sec":    math.Round(primary.Start.Seconds()*1000.0) / 1000.0,
			"text":         outText,
		}
	}

	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	jsonVal, err := nebula.JSONValue(rawJSON)
	if err != nil {
		return err
	}
	textVal, err := nebula.StringValue(outText)
	if err != nil {
		return err
	}

	for range exitedCount {
		if err := out.Emit(ctx, "cue_exit", nebula.BangValue()); err != nil {
			return err
		}
	}
	for range enteredCount {
		if err := out.Emit(ctx, "cue_enter", nebula.BangValue()); err != nil {
			return err
		}
	}
	if err := out.Emit(ctx, "text", textVal); err != nil {
		return err
	}
	return out.Emit(ctx, "cue", jsonVal)
}

// Close implements nebula.Node.
func (n *CueSyncNode) Close() error { return nil }
