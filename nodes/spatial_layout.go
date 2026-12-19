// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"nimbleterminal.dev/nt3d"
	nt3dmath "nimbleterminal.dev/nt3d/math"
	"nimbleterminal.dev/ntlayout"
	"nimbleterminal.dev/ntlayout/px"
	"nimbleterminal.dev/ntlayout/spatial"
	"nimbleterminal.dev/ntlayout/spec"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// SpatialLayoutTransformID is the node type identifier for the 3D spatial layout projector.
var SpatialLayoutTransformID = nodegraph.MustParseTypeID("transform/spatial-layout@1")

const maxLayoutBoxesJSONBytes = 64 * 1024

// ParseLayoutBoxesPayload strictly parses and bounds untrusted JSON slot-box
// snapshots emitted by surface/layout@1.boxes.
func ParseLayoutBoxesPayload(raw []byte) (LayoutBoxesPayload, error) {
	var out LayoutBoxesPayload
	if len(raw) > maxLayoutBoxesJSONBytes {
		return out, fmt.Errorf("%w: boxes JSON exceeds %d bytes", nebula.ErrInvalidValue, maxLayoutBoxesJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return out, fmt.Errorf("%w: empty boxes JSON", nebula.ErrInvalidValue)
	}
	if err := checkJSONDepthAndUniqueKeys(trimmed, 8); err != nil {
		return out, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: invalid boxes JSON: %v", nebula.ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return out, fmt.Errorf("%w: trailing tokens in boxes JSON", nebula.ErrInvalidValue)
	}
	if math.IsNaN(out.Width) || math.IsInf(out.Width, 0) || out.Width < 1.0 || out.Width > 8192.0 {
		return out, fmt.Errorf("%w: boxes width %v outside 1..8192", nebula.ErrInvalidValue, out.Width)
	}
	if math.IsNaN(out.Height) || math.IsInf(out.Height, 0) || out.Height < 1.0 || out.Height > 8192.0 {
		return out, fmt.Errorf("%w: boxes height %v outside 1..8192", nebula.ErrInvalidValue, out.Height)
	}
	if len(out.Slots) > maxScene3DObjects {
		return out, fmt.Errorf("%w: boxes slots (%d) exceed max %d", nebula.ErrInvalidValue, len(out.Slots), maxScene3DObjects)
	}
	for i, s := range out.Slots {
		if len(s.Slot) > 64 || (s.Slot != "" && !ntlayout.IsIdent(s.Slot)) {
			return out, fmt.Errorf("%w: slots[%d] invalid slot identifier %q", nebula.ErrInvalidValue, i, s.Slot)
		}
		if len(s.ID) > 64 {
			return out, fmt.Errorf("%w: slots[%d] id exceeds 64 bytes", nebula.ErrInvalidValue, i)
		}
		for name, v := range map[string]float64{"x": s.X, "y": s.Y, "width": s.Width, "height": s.Height} {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 16384.0 {
				return out, fmt.Errorf("%w: slots[%d] %s=%v out of bounds", nebula.ErrInvalidValue, i, name, v)
			}
		}
		if s.Width < 0 || s.Height < 0 {
			return out, fmt.Errorf("%w: slots[%d] negative dimensions %vx%v", nebula.ErrInvalidValue, i, s.Width, s.Height)
		}
	}
	return out, nil
}

// SpatialLayoutDescriptor returns the NodeDescriptor for transform/spatial-layout@1.
//
// transform/spatial-layout@1 projects 2D ntlayout boxes—either streamed live from
// surface/layout@1.boxes or solved from its own declarative "ntlayout": "1"
// document—onto 3D Cylinder, Plane, or Billboard surfaces via ntlayout/spatial,
// emitting a Scene3DPayload JSON document ("scene") with per-panel 4x4 affine
// transforms and UV atlas sub-rectangles for gpu/scene3d@1 or surface/nt3d@1,
// plus a columnar nebula.Table ("placements") of 3D world coordinates.
func SpatialLayoutDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          SpatialLayoutTransformID,
			Description: "Projects 2D ntlayout slots onto 3D Cylinder, Plane, or Billboard surfaces (ntlayout/spatial), emitting scene JSON + placements table for curved 3D control-room walls.",
			Inlets: []nodegraph.PortDef{
				{Name: "boxes", Type: nodegraph.TypeJSON, Description: "Solved 2D slot rectangles from surface/layout@1.boxes (hot)."},
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Evaluates standalone layout param when boxes inlet is unconnected (hot)."},
				{Name: "camera", Type: nodegraph.TypeJSON, Description: "Optional Camera3DPose JSON override for camera-tracking billboard projection (cold)."},
				{Name: "vars", Type: nodegraph.TypeJSON, Description: "Optional runtime \"$var\": \"value\" overrides for standalone layout solving (cold)."},
				{Name: "yaw", Type: nodegraph.TypeNumber, Description: "Optional camera azimuth angle in degrees for billboard tracking and scene camera override (cold)."},
				{Name: "pitch", Type: nodegraph.TypeNumber, Description: "Optional camera elevation angle in degrees -89..89 for billboard tracking and scene camera override (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "scene", Type: nodegraph.TypeJSON, Description: "Declarative Scene3DPayload JSON (objects with panel/quad transforms and uv_rect crops) for gpu/scene3d@1.scene."},
				{Name: "table", Type: nodegraph.TypeTable, Description: "Columnar table of projected 3D panel positions, meter dimensions, UV sub-rects, and recommended DPI."},
				{Name: "geom", Type: nodegraph.TypeScene, Description: "First-class 3D Nebula Scene (panels + 3D bezels + UV sub-rects) for gpu/scene3d@1.geometry and Studio 3D wire taps."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "surface",
					Type:        nodegraph.ParamString,
					Default:     "cylinder",
					Enum:        []string{"cylinder", "plane", "billboard"},
					Description: "3D spatial projection surface type.",
				},
				{
					Name:        "shape",
					Type:        nodegraph.ParamString,
					Default:     "panel",
					Enum:        []string{"panel", "quad"},
					Description: "3D display primitive: panel adds a metallic 3D hardware bezel/backplate behind each screen; quad is zero-thickness.",
				},
				{
					Name:        "concave",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Curve cylinder panels inward around the viewer like a control room (true) or outward like a pillar (false).",
				},
				{
					Name:        "radius",
					Type:        nodegraph.ParamNumber,
					Default:     2.6,
					Min:         nodegraph.FloatBound(0.4),
					Max:         nodegraph.FloatBound(25.0),
					Description: "Cylinder radius in meters.",
				},
				{
					Name:        "arc_deg",
					Type:        nodegraph.ParamNumber,
					Default:     115.0,
					Min:         nodegraph.FloatBound(15.0),
					Max:         nodegraph.FloatBound(340.0),
					Description: "Total horizontal cylinder arc in degrees.",
				},
				{
					Name:        "units_per_meter",
					Type:        nodegraph.ParamNumber,
					Default:     320.0,
					Min:         nodegraph.FloatBound(10.0),
					Max:         nodegraph.FloatBound(4000.0),
					Description: "2D layout units/pixels per 3D world meter.",
				},
				{
					Name:        "panel_scale",
					Type:        nodegraph.ParamNumber,
					Default:     0.95,
					Min:         nodegraph.FloatBound(0.50),
					Max:         nodegraph.FloatBound(1.00),
					Description: "Per-panel physical scale factor (< 1.0 leaves clean architectural air-gaps between adjacent curved screens).",
				},
				{
					Name:        "elevation",
					Type:        nodegraph.ParamNumber,
					Default:     0.05,
					Min:         nodegraph.FloatBound(-10.0),
					Max:         nodegraph.FloatBound(10.0),
					Description: "Vertical world-space Z offset in meters.",
				},
				{
					Name:        "unlit",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Render screen faces as self-luminous displays (true) or diffuse/specular lit surfaces (false).",
				},
				{
					Name:        "layout",
					Type:        nodegraph.ParamString,
					Default:     defaultLayoutSurfaceSpec,
					Description: "Standalone \"ntlayout\": \"1\" JSON or YAML document used when boxes inlet is unconnected.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     640,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(4096),
					Description: "Standalone 2D layout width in pixels when boxes inlet is unconnected.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     360,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(4096),
					Description: "Standalone 2D layout height in pixels when boxes inlet is unconnected.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"boxes":   true,
			"trigger": true,
			"camera":  false,
			"vars":    false,
			"yaw":     false,
			"pitch":   false,
		},
		Factory: newSpatialLayoutNode,
	}
}

type spatialLayoutConfig struct {
	surface       string
	shape         string
	concave       bool
	radius        float32
	arcRad        float32
	unitsPerMeter float32
	panelScale    float32
	elevation     float32
	unlit         bool
	standaloneW   int
	standaloneH   int
}

// SpatialLayoutNode is the concrete runtime instance for transform/spatial-layout@1.
type SpatialLayoutNode struct {
	cfg      spatialLayoutConfig
	baseVars map[string]string
	tree     *ntlayout.ArenaTree
	root     ntlayout.NodeID
	idToSlot map[ntlayout.NodeID]string

	mu             sync.RWMutex
	lastSceneJSON  []byte
	lastPlacements []spatial.PanelPlacement
}

func newSpatialLayoutNode(init nebula.NodeInit) (nebula.Node, error) {
	surfName := strings.ToLower(strings.TrimSpace(init.Params.String("surface", "cylinder")))
	switch surfName {
	case "cylinder", "plane", "billboard":
	default:
		return nil, fmt.Errorf("%w: unsupported spatial surface %q", nodegraph.ErrInvalidParam, surfName)
	}

	shape := strings.ToLower(strings.TrimSpace(init.Params.String("shape", "panel")))
	switch shape {
	case "panel", "quad":
	default:
		return nil, fmt.Errorf("%w: unsupported spatial shape %q", nodegraph.ErrInvalidParam, shape)
	}

	radius := init.Params.Float("radius", 2.6)
	if math.IsNaN(radius) || math.IsInf(radius, 0) || radius < 0.4 || radius > 25.0 {
		return nil, fmt.Errorf("%w: radius %v outside 0.4..25", nodegraph.ErrInvalidParam, radius)
	}
	arcDeg := init.Params.Float("arc_deg", 115.0)
	if math.IsNaN(arcDeg) || math.IsInf(arcDeg, 0) || arcDeg < 15.0 || arcDeg > 340.0 {
		return nil, fmt.Errorf("%w: arc_deg %v outside 15..340", nodegraph.ErrInvalidParam, arcDeg)
	}
	upm := init.Params.Float("units_per_meter", 320.0)
	if math.IsNaN(upm) || math.IsInf(upm, 0) || upm < 10.0 || upm > 4000.0 {
		return nil, fmt.Errorf("%w: units_per_meter %v outside 10..4000", nodegraph.ErrInvalidParam, upm)
	}
	panelScale := init.Params.Float("panel_scale", 0.95)
	if math.IsNaN(panelScale) || math.IsInf(panelScale, 0) || panelScale < 0.50 || panelScale > 1.00 {
		return nil, fmt.Errorf("%w: panel_scale %v outside 0.50..1.00", nodegraph.ErrInvalidParam, panelScale)
	}
	elev := init.Params.Float("elevation", 0.05)
	if math.IsNaN(elev) || math.IsInf(elev, 0) || elev < -10.0 || elev > 10.0 {
		return nil, fmt.Errorf("%w: elevation %v outside -10..10", nodegraph.ErrInvalidParam, elev)
	}
	standaloneW := int(init.Params.Int("width", 640))
	if standaloneW < 16 || standaloneW > 4096 {
		return nil, fmt.Errorf("%w: width %d outside 16..4096", nodegraph.ErrInvalidParam, standaloneW)
	}
	standaloneH := int(init.Params.Int("height", 360))
	if standaloneH < 16 || standaloneH > 4096 {
		return nil, fmt.Errorf("%w: height %d outside 16..4096", nodegraph.ErrInvalidParam, standaloneH)
	}

	rawSpec := init.Params.String("layout", defaultLayoutSurfaceSpec)
	if strings.TrimSpace(rawSpec) == "" {
		rawSpec = defaultLayoutSurfaceSpec
	}
	if len(rawSpec) > maxLayoutSpecBytes {
		return nil, fmt.Errorf("%w: layout spec exceeds %d bytes", nodegraph.ErrInvalidParam, maxLayoutSpecBytes)
	}
	if !utf8.ValidString(rawSpec) {
		return nil, fmt.Errorf("%w: layout spec must be valid UTF-8", nodegraph.ErrInvalidParam)
	}
	doc, err := parseLayoutDocument([]byte(rawSpec))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	tree, root, slotMap, err := spec.BuildTree(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	if tree.Len() > maxLayoutNodes {
		return nil, fmt.Errorf("%w: layout node count %d exceeds limit %d", nodegraph.ErrInvalidParam, tree.Len(), maxLayoutNodes)
	}
	probeTree, probeRoot, _, err := spec.BuildTree(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	if err := px.ValidateAndScaleTree(probeTree, probeRoot, layoutPxUnitPolicy()); err != nil {
		return nil, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}

	baseVars := make(map[string]string, len(doc.Vars))
	for k, v := range doc.Vars {
		baseVars[k] = v
	}
	var idToSlot map[ntlayout.NodeID]string
	if len(slotMap) > 0 {
		idToSlot = invertSlotNodeMap(slotMap)
	}

	return &SpatialLayoutNode{
		cfg: spatialLayoutConfig{
			surface:       surfName,
			shape:         shape,
			concave:       init.Params.Bool("concave", true),
			radius:        float32(radius),
			arcRad:        float32(arcDeg * math.Pi / 180.0),
			unitsPerMeter: float32(upm),
			panelScale:    float32(panelScale),
			elevation:     float32(elev),
			unlit:         init.Params.Bool("unlit", true),
			standaloneW:   standaloneW,
			standaloneH:   standaloneH,
		},
		baseVars: baseVars,
		tree:     tree,
		root:     root,
		idToSlot: idToSlot,
	}, nil
}

type projectedPanel struct {
	name      string
	placement spatial.PanelPlacement
	uvRect    [4]float64
}

var _ nebula.InputNode = (*SpatialLayoutNode)(nil)

// OnInput implements nebula.InputNode.
func (n *SpatialLayoutNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var yawOvr, pitchOvr *float64
	if cv, ok := state.Get("camera"); ok {
		if raw, ok := cv.Bytes(); ok && len(raw) > 0 {
			pose, cErr := nebula.ParseCamera3DPose(raw)
			if cErr != nil {
				return cErr
			}
			if pose.Yaw != nil {
				clamped := math.Max(-360.0, math.Min(360.0, *pose.Yaw))
				yawOvr = &clamped
			}
			if pose.Pitch != nil {
				clamped := math.Max(-89.0, math.Min(89.0, *pose.Pitch))
				pitchOvr = &clamped
			}
		}
	}
	if yv, ok := state.Get("yaw"); ok {
		if num, ok := yv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			clamped := math.Max(-360.0, math.Min(360.0, num))
			yawOvr = &clamped
		}
	}
	if pv, ok := state.Get("pitch"); ok {
		if num, ok := pv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			clamped := math.Max(-89.0, math.Min(89.0, num))
			pitchOvr = &clamped
		}
	}

	surf := n.buildSpatialSurface(yawOvr, pitchOvr)

	var (
		panels     []projectedPanel
		placements []spatial.PanelPlacement
		err        error
	)

	if inlet == "boxes" {
		raw, ok := val.JSON()
		if !ok {
			return fmt.Errorf("%w: transform/spatial-layout boxes inlet expected json", nebula.ErrInvalidValue)
		}
		boxes, pErr := ParseLayoutBoxesPayload(raw)
		if pErr != nil {
			return pErr
		}
		panels, placements = projectFromBoxesPayload(boxes, surf)
	} else if bv, hasBoxes := state.Get("boxes"); hasBoxes {
		raw, ok := bv.JSON()
		if !ok {
			return fmt.Errorf("%w: transform/spatial-layout boxes inlet expected json", nebula.ErrInvalidValue)
		}
		boxes, pErr := ParseLayoutBoxesPayload(raw)
		if pErr != nil {
			return pErr
		}
		panels, placements = projectFromBoxesPayload(boxes, surf)
	} else {
		panels, placements, err = n.projectStandaloneTree(state, surf)
		if err != nil {
			return err
		}
	}

	scenePayload := n.buildScenePayload(panels, yawOvr, pitchOvr)
	sceneRaw, err := json.Marshal(scenePayload)
	if err != nil {
		return err
	}
	sceneVal, err := nebula.JSONValue(sceneRaw)
	if err != nil {
		return err
	}

	tbl, err := buildPlacementsTable(panels)
	if err != nil {
		return err
	}
	tblVal, err := nebula.TableValue(tbl)
	if err != nil {
		return err
	}

	geomScene, err := n.buildNebulaScene(panels, placements)
	if err != nil {
		return err
	}
	geomVal, err := nebula.SceneValue(geomScene)
	if err != nil {
		return err
	}

	n.mu.Lock()
	n.lastSceneJSON = sceneRaw
	n.lastPlacements = placements
	n.mu.Unlock()

	if err := out.Emit(ctx, "table", tblVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "geom", geomVal); err != nil {
		return err
	}
	return out.Emit(ctx, "scene", sceneVal)
}

// Close implements nebula.Node.
func (n *SpatialLayoutNode) Close() error { return nil }

// LastSceneJSON returns a copy of the most recently emitted Scene3DPayload JSON.
func (n *SpatialLayoutNode) LastSceneJSON() []byte {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return append([]byte(nil), n.lastSceneJSON...)
}

// LastPlacements returns a copy of the most recently computed 3D panel placements.
func (n *SpatialLayoutNode) LastPlacements() []spatial.PanelPlacement {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return append([]spatial.PanelPlacement(nil), n.lastPlacements...)
}

func (n *SpatialLayoutNode) buildSpatialSurface(yawOvr, pitchOvr *float64) spatial.Surface {
	// Align forward/normal directions with nt3d.Camera's default Azimuth=0 eye direction
	// so panels face directly into gpu/scene3d@1's camera at yaw=0.
	eye0 := (nt3d.Camera{Elevation: 0, Azimuth: 0, Distance: 1.0}).Eye()
	eyeDir := spatial.Vec3{X: eye0.X, Y: eye0.Y, Z: 0}.Normalize()
	if eyeDir == (spatial.Vec3{}) {
		eyeDir = spatial.Vec3{X: 0, Y: -1, Z: 0}
	}
	worldUp := spatial.Vec3{X: 0, Y: 0, Z: 1}
	viewerRight := worldUp.Cross(eyeDir).Normalize()

	const defaultPPM = 256.0

	switch n.cfg.surface {
	case "plane":
		return spatial.Plane{
			Center:         spatial.Vec3{X: 0, Y: 0, Z: n.cfg.elevation},
			Right:          viewerRight,
			Up:             worldUp,
			UnitsPerMeter:  n.cfg.unitsPerMeter,
			PixelsPerMeter: defaultPPM,
		}

	case "billboard":
		yaw := 0.0
		if yawOvr != nil {
			yaw = *yawOvr
		}
		pitch := 18.0
		if pitchOvr != nil {
			pitch = *pitchOvr
		}
		camEye := (nt3d.Camera{Elevation: pitch, Azimuth: yaw, Distance: 3.2}).Eye()
		return spatial.Billboard{
			Origin:         spatial.Vec3{X: 0, Y: 0, Z: n.cfg.elevation},
			CameraPos:      spatial.Vec3{X: camEye.X, Y: camEye.Y, Z: camEye.Z},
			Up:             worldUp,
			UnitsPerMeter:  n.cfg.unitsPerMeter,
			PixelsPerMeter: defaultPPM,
		}

	default: // "cylinder"
		if n.cfg.concave {
			// Place the curved control-room arc so its 3D depth centroid sits at the origin,
			// with panels curving inward around the viewer and facing +eyeDir.
			sagittaMid := float32(0.5 * (1.0 + math.Cos(float64(n.cfg.arcRad)*0.5)))
			center := eyeDir.Scale(n.cfg.radius * sagittaMid).Add(spatial.Vec3{Z: n.cfg.elevation})
			return spatial.Cylinder{
				Center:         center,
				Axis:           worldUp,
				Forward:        eyeDir.Scale(-1),
				Radius:         n.cfg.radius,
				ArcRadians:     n.cfg.arcRad,
				UnitsPerMeter:  n.cfg.unitsPerMeter,
				PixelsPerMeter: defaultPPM,
				Concave:        true,
			}
		}
		return spatial.Cylinder{
			Center:         spatial.Vec3{X: 0, Y: 0, Z: n.cfg.elevation},
			Axis:           worldUp,
			Forward:        eyeDir,
			Radius:         n.cfg.radius,
			ArcRadians:     n.cfg.arcRad,
			UnitsPerMeter:  n.cfg.unitsPerMeter,
			PixelsPerMeter: defaultPPM,
			Concave:        false,
		}
	}
}

func (n *SpatialLayoutNode) projectStandaloneTree(
	state nebula.InletState,
	surf spatial.Surface,
) ([]projectedPanel, []spatial.PanelPlacement, error) {
	varOverrides, err := parseRuntimeVarsOverride(state)
	if err != nil {
		return nil, nil, err
	}
	rootW := float32(n.cfg.standaloneW)
	rootH := float32(n.cfg.standaloneH)

	applyTreeVars(n.tree, n.baseVars, varOverrides)
	pxScaleBp := func(d ntlayout.Dimension, _ bool) float32 {
		switch d.Unit {
		case ntlayout.UnitCh:
			return d.Value * layoutPxPerCh
		case ntlayout.UnitRow:
			return d.Value * layoutPxPerRow
		default:
			return d.Value
		}
	}
	if err := spec.EvaluateBreakpoints(n.tree, n.root, ntlayout.NewSize(rootW, rootH), pxScaleBp); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}
	if err := scaleActiveTreeForPx(n.tree, n.root); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}
	ntlayout.ComputeLayout(n.tree, n.root, ntlayout.NewSize(ntlayout.Definite(rootW), ntlayout.Definite(rootH)))

	rawPlacements := spatial.ProjectSlots(n.tree, n.root, surf, n.idToSlot)
	if len(rawPlacements) > maxScene3DObjects {
		rawPlacements = rawPlacements[:maxScene3DObjects]
	}

	panels := make([]projectedPanel, 0, len(rawPlacements))
	kept := make([]spatial.PanelPlacement, 0, len(rawPlacements))
	for i, pl := range rawPlacements {
		uv, ok := computeClippedUVRect(
			float64(pl.Rect2D.Origin.X),
			float64(pl.Rect2D.Origin.Y),
			float64(pl.Rect2D.Size.Width),
			float64(pl.Rect2D.Size.Height),
			float64(rootW),
			float64(rootH),
		)
		if !ok {
			continue
		}
		name := pl.Slot
		if name == "" {
			name = n.tree.Meta(pl.Node).ID
		}
		if name == "" {
			name = fmt.Sprintf("panel_%d", i)
		}
		pl.Slot = name
		panels = append(panels, projectedPanel{
			name:      name,
			placement: pl,
			uvRect:    uv,
		})
		kept = append(kept, pl)
	}
	return panels, kept, nil
}

func projectFromBoxesPayload(
	boxes LayoutBoxesPayload,
	surf spatial.Surface,
) ([]projectedPanel, []spatial.PanelPlacement) {
	rootSize := ntlayout.NewSize(float32(boxes.Width), float32(boxes.Height))
	panels := make([]projectedPanel, 0, len(boxes.Slots))
	placements := make([]spatial.PanelPlacement, 0, len(boxes.Slots))

	for i, s := range boxes.Slots {
		x0 := math.Max(0.0, math.Min(boxes.Width, s.X))
		y0 := math.Max(0.0, math.Min(boxes.Height, s.Y))
		x1 := math.Max(0.0, math.Min(boxes.Width, s.X+s.Width))
		y1 := math.Max(0.0, math.Min(boxes.Height, s.Y+s.Height))
		w := x1 - x0
		h := y1 - y0
		if w <= 0 || h <= 0 {
			continue
		}
		uv, ok := computeClippedUVRect(x0, y0, w, h, boxes.Width, boxes.Height)
		if !ok {
			continue
		}
		name := s.Slot
		if name == "" {
			name = s.ID
		}
		if name == "" {
			name = fmt.Sprintf("panel_%d", i)
		}
		rect := ntlayout.Rect{
			Origin: ntlayout.Point{X: float32(x0), Y: float32(y0)},
			Size:   ntlayout.NewSize(float32(w), float32(h)),
		}
		pl := surf.Project(ntlayout.NodeID(i), name, rect, rootSize)
		panels = append(panels, projectedPanel{
			name:      name,
			placement: pl,
			uvRect:    uv,
		})
		placements = append(placements, pl)
	}
	return panels, placements
}

func computeClippedUVRect(x, y, w, h, rootW, rootH float64) ([4]float64, bool) {
	if rootW <= 0 || rootH <= 0 || w <= 0 || h <= 0 {
		return [4]float64{}, false
	}
	u0 := math.Max(0.0, math.Min(1.0, x/rootW))
	v0 := math.Max(0.0, math.Min(1.0, y/rootH))
	u1 := math.Max(0.0, math.Min(1.0, (x+w)/rootW))
	v1 := math.Max(0.0, math.Min(1.0, (y+h)/rootH))
	if u1-u0 < 1e-4 || v1-v0 < 1e-4 {
		return [4]float64{}, false
	}
	return [4]float64{u0, v0, u1, v1}, true
}

func (n *SpatialLayoutNode) buildScenePayload(
	panels []projectedPanel,
	yawOvr, pitchOvr *float64,
) Scene3DPayload {
	objects := make([]Scene3DObject, 0, len(panels))
	textured := true
	unlit := n.cfg.unlit

	for _, p := range panels {
		pl := p.placement
		wMeters := max(pl.SizeMeters.Width*n.cfg.panelScale, 0.025)
		hMeters := max(pl.SizeMeters.Height*n.cfg.panelScale, 0.025)
		mat := spatial.BasisTransform(pl.Position, pl.Right, pl.Up, pl.Normal, wMeters, hMeters, 1.0)
		var m16 [16]float64
		for k := range 16 {
			m16[k] = float64(mat[k])
		}
		m16[3], m16[7], m16[11], m16[15] = 0, 0, 0, 1
		uv := p.uvRect
		tCopy := textured
		uCopy := unlit
		objects = append(objects, Scene3DObject{
			Name:      p.name,
			Shape:     n.cfg.shape,
			Transform: &m16,
			UVRect:    &uv,
			Textured:  &tCopy,
			Unlit:     &uCopy,
		})
	}

	return Scene3DPayload{
		Yaw:     yawOvr,
		Pitch:   pitchOvr,
		Objects: objects,
	}
}

func buildPlacementsTable(panels []projectedPanel) (*nebula.Table, error) {
	rows := len(panels)
	slots := make([]string, rows)
	xm := make([]float64, rows)
	ym := make([]float64, rows)
	zm := make([]float64, rows)
	wm := make([]float64, rows)
	hm := make([]float64, rows)
	u0s := make([]float64, rows)
	v0s := make([]float64, rows)
	u1s := make([]float64, rows)
	v1s := make([]float64, rows)
	texW := make([]float64, rows)
	texH := make([]float64, rows)

	for i, p := range panels {
		pl := p.placement
		slots[i] = p.name
		xm[i] = float64(pl.Position.X)
		ym[i] = float64(pl.Position.Y)
		zm[i] = float64(pl.Position.Z)
		wm[i] = float64(pl.SizeMeters.Width)
		hm[i] = float64(pl.SizeMeters.Height)
		u0s[i] = p.uvRect[0]
		v0s[i] = p.uvRect[1]
		u1s[i] = p.uvRect[2]
		v1s[i] = p.uvRect[3]
		texW[i] = float64(pl.TexturePixels.X)
		texH[i] = float64(pl.TexturePixels.Y)
	}

	return nebula.NewTable("spatial_placements", "", []nebula.Column{
		{Name: "slot", Kind: nebula.ColumnString, Strings: slots},
		{Name: "x_m", Kind: nebula.ColumnNumber, Numbers: xm},
		{Name: "y_m", Kind: nebula.ColumnNumber, Numbers: ym},
		{Name: "z_m", Kind: nebula.ColumnNumber, Numbers: zm},
		{Name: "width_m", Kind: nebula.ColumnNumber, Numbers: wm},
		{Name: "height_m", Kind: nebula.ColumnNumber, Numbers: hm},
		{Name: "u0", Kind: nebula.ColumnNumber, Numbers: u0s},
		{Name: "v0", Kind: nebula.ColumnNumber, Numbers: v0s},
		{Name: "u1", Kind: nebula.ColumnNumber, Numbers: u1s},
		{Name: "v1", Kind: nebula.ColumnNumber, Numbers: v1s},
		{Name: "tex_w", Kind: nebula.ColumnNumber, Numbers: texW},
		{Name: "tex_h", Kind: nebula.ColumnNumber, Numbers: texH},
	})
}

func (n *SpatialLayoutNode) buildNebulaScene(
	panels []projectedPanel,
	placements []spatial.PanelPlacement,
) (*nebula.Scene, error) {
	panelsCopy := append([]projectedPanel(nil), panels...)
	placementsCopy := append([]spatial.PanelPlacement(nil), placements...)
	panelScale := n.cfg.panelScale
	shape := n.cfg.shape
	unlit := n.cfg.unlit

	hint := len(panelsCopy)
	if shape == "panel" {
		hint *= 2
	}

	return nebula.NewLazyScene(nebula.SceneOptions{
		Format:          "nt3d",
		Name:            "spatial_wall",
		Payload:         placementsCopy,
		ObjectCountHint: hint,
	}, func(ctx context.Context) ([]nebula.SceneObject, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var bezelG nt3d.Geometry
		if shape == "panel" {
			var err error
			bezelG, err = nt3d.BuildCuboid(nt3d.Cuboid{
				Size:     nt3dmath.Vec3{X: 1.03, Y: 1.03, Z: 0.04},
				Color:    color.RGBA{R: 30, G: 41, B: 59, A: 255},
				Material: &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.55, Shininess: 64}},
			})
			if err != nil {
				return nil, err
			}
		}

		objs := make([]nebula.SceneObject, 0, hint)
		panelCol := color.RGBA{R: 94, G: 212, B: 255, A: 255}
		for _, p := range panelsCopy {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pl := p.placement
			wMeters := max(pl.SizeMeters.Width*panelScale, 0.025)
			hMeters := max(pl.SizeMeters.Height*panelScale, 0.025)
			mat := spatial.BasisTransform(pl.Position, pl.Right, pl.Up, pl.Normal, wMeters, hMeters, 1.0)
			xform := nt3dmath.Mat4{
				mat[0], mat[1], mat[2], 0,
				mat[4], mat[5], mat[6], 0,
				mat[8], mat[9], mat[10], 0,
				mat[12], mat[13], mat[14], 1,
			}

			geom, err := buildShapeGeometry("quad", panelCol)
			if err != nil {
				return nil, err
			}
			geom = remapGeometryUVRect(geom, p.uvRect)
			if unlit {
				if geom.Material == nil {
					geom.Material = &nt3d.Material{Shading: nt3d.ShadeUnlit}
				} else {
					cp := *geom.Material
					cp.Shading = nt3d.ShadeUnlit
					cp.Phong = nt3d.PhongStyle{}
					cp.PBR = nt3d.PBRStyle{}
					geom.Material = &cp
				}
			}

			objs = append(objs, nebula.SceneObject{
				Name:      p.name,
				Geometry:  geom,
				Transform: xform,
				Color:     panelCol,
				Textured:  true,
			})
			if shape == "panel" {
				bezelXform := xform.Mul(nt3dmath.Translation(nt3dmath.Vec3{Z: -0.024}))
				objs = append(objs, nebula.SceneObject{
					Name:      p.name + "_bezel",
					Geometry:  bezelG,
					Transform: bezelXform,
					Color:     color.RGBA{R: 30, G: 41, B: 59, A: 255},
					Textured:  false,
				})
			}
		}
		return objs, nil
	})
}
