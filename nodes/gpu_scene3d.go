// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/nt3d"
	nt3dmath "nimbleterminal.dev/nt3d/math"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// GPUScene3DID is the node type identifier for the offscreen 3D WebGPU scene node.
var GPUScene3DID = nodegraph.MustParseTypeID("gpu/scene3d@1")

const (
	maxScene3DJSONBytes = 128 * 1024
	maxScene3DObjects   = 128
	maxScene3DJSONDepth = 10
)

// Scene3DPayload is the bounded, declarative JSON schema accepted on the
// "scene" inlet of gpu/scene3d@1 and surface/nt3d@1.
type Scene3DPayload struct {
	Mesh       string          `json:"mesh,omitempty"`
	Yaw        *float64        `json:"yaw,omitempty"`
	Pitch      *float64        `json:"pitch,omitempty"`
	Distance   *float64        `json:"distance,omitempty"`
	FOV        *float64        `json:"fov,omitempty"`
	Target     *[3]float64     `json:"target,omitempty"`
	CameraPos  *[3]float64     `json:"camera_pos,omitempty"`
	Background string          `json:"background,omitempty"`
	Grid       *bool           `json:"grid,omitempty"`
	Objects    []Scene3DObject `json:"objects,omitempty"`
}

// Scene3DObject declares a single positioned 3D primitive in Scene3DPayload.
type Scene3DObject struct {
	Name      string       `json:"name,omitempty"`
	Shape     string       `json:"shape"`
	Position  *[3]float64  `json:"position,omitempty"`
	Scale     *[3]float64  `json:"scale,omitempty"`
	RotateZ   *float64     `json:"rotate_z,omitempty"`
	Transform *[16]float64 `json:"transform,omitempty"`
	UVRect    *[4]float64  `json:"uv_rect,omitempty"`
	Color     string       `json:"color,omitempty"`
	Textured  *bool        `json:"textured,omitempty"`
	Unlit     *bool        `json:"unlit,omitempty"`
}

// ParseScene3DPayload strictly parses and bounds untrusted JSON scene payloads,
// rejecting oversized inputs, duplicate keys, unknown fields, and non-finite numbers.
func ParseScene3DPayload(raw []byte) (Scene3DPayload, error) {
	var out Scene3DPayload
	if len(raw) > maxScene3DJSONBytes {
		return out, fmt.Errorf("%w: scene JSON exceeds %d bytes", nebula.ErrInvalidValue, maxScene3DJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return out, fmt.Errorf("%w: empty scene JSON", nebula.ErrInvalidValue)
	}
	if err := checkJSONDepthAndUniqueKeys(trimmed, maxScene3DJSONDepth); err != nil {
		return out, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: invalid scene JSON: %v", nebula.ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return out, fmt.Errorf("%w: trailing tokens in scene JSON", nebula.ErrInvalidValue)
	}
	if len(out.Objects) > maxScene3DObjects {
		return out, fmt.Errorf("%w: scene objects (%d) exceed max %d", nebula.ErrInvalidValue, len(out.Objects), maxScene3DObjects)
	}
	if out.Mesh != "" && !isValidSceneMeshName(out.Mesh) {
		return out, fmt.Errorf("%w: unsupported scene mesh %q", nebula.ErrInvalidValue, out.Mesh)
	}
	if out.Background != "" {
		if _, err := parseHexColor(out.Background); err != nil {
			return out, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
		}
	}
	if out.Target != nil {
		for axis, v := range *out.Target {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 100.0 {
				return out, fmt.Errorf("%w: target[%d]=%v outside -100..100", nebula.ErrInvalidValue, axis, v)
			}
		}
	}
	if out.CameraPos != nil {
		for axis, v := range *out.CameraPos {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 100.0 {
				return out, fmt.Errorf("%w: camera_pos[%d]=%v outside -100..100", nebula.ErrInvalidValue, axis, v)
			}
		}
		var tgt [3]float64
		if out.Target != nil {
			tgt = *out.Target
		}
		dx := out.CameraPos[0] - tgt[0]
		dy := out.CameraPos[1] - tgt[1]
		dz := out.CameraPos[2] - tgt[2]
		distSq := dx*dx + dy*dy + dz*dz
		if distSq < 0.04 || distSq > 10000.0 {
			return out, fmt.Errorf("%w: camera_pos distance from target outside 0.2..100", nebula.ErrInvalidValue)
		}
	}
	var (
		probeScene *nt3d.Scene
		probeNode  nt3d.NodeID
	)
	if len(out.Objects) > 0 {
		probeScene = nt3d.NewScene()
		probeGeom, _ := buildShapeGeometry("quad", color.RGBA{R: 255, G: 255, B: 255, A: 255})
		var err error
		probeNode, err = probeScene.SetGeometry("probe", probeGeom)
		if err != nil {
			return out, fmt.Errorf("%w: %v", nebula.ErrInvalidValue, err)
		}
	}
	for i, obj := range out.Objects {
		if !isValidObjectShapeName(obj.Shape) {
			return out, fmt.Errorf("%w: objects[%d] unsupported shape %q", nebula.ErrInvalidValue, i, obj.Shape)
		}
		if obj.Color != "" {
			if _, err := parseHexColor(obj.Color); err != nil {
				return out, fmt.Errorf("%w: objects[%d]: %v", nebula.ErrInvalidValue, i, err)
			}
		}
		if obj.Scale != nil {
			for axis, s := range *obj.Scale {
				if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0.01 || s > 20.0 {
					return out, fmt.Errorf("%w: objects[%d] scale[%d]=%v outside 0.01..20", nebula.ErrInvalidValue, i, axis, s)
				}
			}
		}
		if obj.Position != nil {
			for axis, p := range *obj.Position {
				if math.IsNaN(p) || math.IsInf(p, 0) || math.Abs(p) > 100.0 {
					return out, fmt.Errorf("%w: objects[%d] position[%d]=%v outside -100..100", nebula.ErrInvalidValue, i, axis, p)
				}
			}
		}
		if obj.RotateZ != nil {
			if math.IsNaN(*obj.RotateZ) || math.IsInf(*obj.RotateZ, 0) || math.Abs(*obj.RotateZ) > 36000.0 {
				return out, fmt.Errorf("%w: objects[%d] rotate_z=%v outside -36000..36000", nebula.ErrInvalidValue, i, *obj.RotateZ)
			}
		}
		if obj.Transform != nil {
			if err := validateAffineTransform16(*obj.Transform); err != nil {
				return out, fmt.Errorf("%w: objects[%d] transform: %v", nebula.ErrInvalidValue, i, err)
			}
		}
		xform := composeScene3DObjectMat4(obj)
		if err := probeScene.SetTransform(probeNode, xform); err != nil {
			return out, fmt.Errorf("%w: objects[%d] transform: %v", nebula.ErrInvalidValue, i, err)
		}
		if obj.Shape == "panel" {
			if err := probeScene.SetTransform(probeNode, xform.Mul(nt3dmath.Translation(nt3dmath.Vec3{Z: -0.024}))); err != nil {
				return out, fmt.Errorf("%w: objects[%d] bezel transform: %v", nebula.ErrInvalidValue, i, err)
			}
		}
		if obj.UVRect != nil {
			uv := *obj.UVRect
			for k, v := range uv {
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0.0 || v > 1.0 {
					return out, fmt.Errorf("%w: objects[%d] uv_rect[%d]=%v outside 0..1", nebula.ErrInvalidValue, i, k, v)
				}
			}
			if uv[2]-uv[0] < 1e-4 || uv[3]-uv[1] < 1e-4 {
				return out, fmt.Errorf("%w: objects[%d] uv_rect %v must have u0 < u1 and v0 < v1", nebula.ErrInvalidValue, i, uv)
			}
		}
	}
	return out, nil
}

func validateAffineTransform16(m [16]float64) error {
	for k, v := range m {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 200.0 {
			return fmt.Errorf("entry[%d]=%v outside -200..200", k, v)
		}
	}
	if m[3] != 0 || m[7] != 0 || m[11] != 0 || m[15] != 1 {
		return errors.New("non-affine bottom row (expected [0, 0, 0, 1])")
	}
	a00, a01, a02 := m[0], m[4], m[8]
	a10, a11, a12 := m[1], m[5], m[9]
	a20, a21, a22 := m[2], m[6], m[10]
	det := a00*(a11*a22-a12*a21) - a01*(a10*a22-a12*a20) + a02*(a10*a21-a11*a20)
	if math.IsNaN(det) || math.IsInf(det, 0) || det < 1e-4 || det > 1e5 {
		return fmt.Errorf("3x3 determinant %v outside 1e-4..1e5", det)
	}
	return nil
}

func composeScene3DObjectMat4(obj Scene3DObject) nt3dmath.Mat4 {
	xform := nt3dmath.Identity()
	if obj.Transform != nil {
		m := *obj.Transform
		xform = nt3dmath.Mat4{
			float32(m[0]), 0, float32(m[2]), 0,
			float32(m[4]), float32(m[5]), float32(m[6]), 0,
			float32(m[8]), float32(m[9]), float32(m[10]), 0,
			float32(m[12]), float32(m[13]), float32(m[14]), 1,
		}
		xform[1] = float32(m[1])
	}
	if obj.Position != nil {
		xform = xform.Mul(nt3dmath.Translation(nt3dmath.Vec3{
			X: float32(obj.Position[0]),
			Y: float32(obj.Position[1]),
			Z: float32(obj.Position[2]),
		}))
	}
	if obj.RotateZ != nil && !math.IsNaN(*obj.RotateZ) && !math.IsInf(*obj.RotateZ, 0) {
		xform = xform.Mul(nt3dmath.RotationZ(*obj.RotateZ * math.Pi / 180.0))
	}
	if obj.Scale != nil {
		xform = xform.Mul(nt3dmath.Scaling(nt3dmath.Vec3{
			X: float32(obj.Scale[0]),
			Y: float32(obj.Scale[1]),
			Z: float32(obj.Scale[2]),
		}))
	}
	return xform
}

// GPUScene3DDescriptor returns the NodeDescriptor for gpu/scene3d@1.
func GPUScene3DDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          GPUScene3DID,
			Description: "Renders lit 3D nt3d scenes offscreen on WebGPU into a GPU-resident RGBA8 texture with zero CPU readback.",
			Inlets: []nodegraph.PortDef{
				{Name: "albedo", Type: textureRGBA8Type, Description: "Optional GPU-resident RGBA8 texture mapped onto 3D geometry (hot)."},
				{Name: "geometry", Type: nodegraph.TypeScene, Description: "Optional 3D Nebula Scene geometry override (hot)."},
				{Name: "camera", Type: nodegraph.TypeJSON, Description: "Interactive 3D orbit/pan/zoom Camera3DPose JSON override (hot)."},
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances camera orbit and renders a 3D frame (hot)."},
				{Name: "scene", Type: nodegraph.TypeJSON, Description: "Optional declarative JSON camera/mesh/objects override (hot)."},
				{Name: "yaw", Type: nodegraph.TypeNumber, Description: "Camera azimuth angle override in degrees (cold)."},
				{Name: "pitch", Type: nodegraph.TypeNumber, Description: "Camera elevation angle override in degrees -89..89 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Description: "Rendered 3D scene as a GPU-resident RGBA8 texture."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "mesh",
					Type:        nodegraph.ParamString,
					Default:     "torus",
					Enum:        []string{"torus", "sphere", "cube", "cylinder", "cone", "diorama"},
					Description: "Built-in 3D procedural geometry preset.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     320,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "Render target width in pixels.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     200,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "Render target height in pixels.",
				},
				{
					Name:        "fov",
					Type:        nodegraph.ParamNumber,
					Default:     45.0,
					Min:         nodegraph.FloatBound(15.0),
					Max:         nodegraph.FloatBound(110.0),
					Description: "Vertical perspective field of view in degrees.",
				},
				{
					Name:        "distance",
					Type:        nodegraph.ParamNumber,
					Default:     3.2,
					Min:         nodegraph.FloatBound(0.5),
					Max:         nodegraph.FloatBound(50.0),
					Description: "Camera orbit distance from origin.",
				},
				{
					Name:        "yaw",
					Type:        nodegraph.ParamNumber,
					Default:     32.0,
					Min:         nodegraph.FloatBound(-360.0),
					Max:         nodegraph.FloatBound(360.0),
					Description: "Initial camera azimuth angle in degrees.",
				},
				{
					Name:        "pitch",
					Type:        nodegraph.ParamNumber,
					Default:     24.0,
					Min:         nodegraph.FloatBound(-89.0),
					Max:         nodegraph.FloatBound(89.0),
					Description: "Initial camera elevation angle in degrees.",
				},
				{
					Name:        "spin",
					Type:        nodegraph.ParamNumber,
					Default:     12.0,
					Min:         nodegraph.FloatBound(-360.0),
					Max:         nodegraph.FloatBound(360.0),
					Description: "Camera azimuth step per rendered frame in degrees.",
				},
				{
					Name:        "background",
					Type:        nodegraph.ParamString,
					Default:     "#0b1020",
					Description: "Scene background hex color (#RRGGBB).",
				},
				{
					Name:        "grid",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Draw a 3D reference floor grid beneath the scene.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "Offscreen WebGPU 3D rendering and GPU-resident texture output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"albedo":   true,
			"geometry": true,
			"camera":   true,
			"trigger":  true,
			"scene":    true,
			"yaw":      false,
			"pitch":    false,
		},
		FrameBound: true,
		Factory:    newGPUScene3DNode,
	}
}

type scene3DConfig struct {
	mesh       string
	width      int
	height     int
	fovDeg     float64
	distance   float64
	yawDeg     float64
	pitchDeg   float64
	spinDeg    float64
	background color.RGBA
	grid       bool
}

// GPUScene3DNode is the runtime instance for gpu/scene3d@1.
type GPUScene3DNode struct {
	host nebula.HostServices
	cfg  scene3DConfig

	mu          sync.RWMutex
	step        uint64
	renderCount uint64
	lastTex     nebula.TextureHandle
}

func newGPUScene3DNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	cfg, err := parseScene3DConfig(init.Params, false)
	if err != nil {
		return nil, err
	}
	return &GPUScene3DNode{
		host: init.Host,
		cfg:  cfg,
	}, nil
}

func parseScene3DConfig(p nebula.Params, allowQuad bool) (scene3DConfig, error) {
	defaultMesh := "torus"
	if allowQuad {
		defaultMesh = "quad"
	}
	mesh := p.String("mesh", defaultMesh)
	if !(allowQuad && mesh == "quad") && !isValidSceneMeshName(mesh) {
		return scene3DConfig{}, fmt.Errorf("%w: unsupported mesh %q", nodegraph.ErrInvalidParam, mesh)
	}
	w := int(p.Int("width", 320))
	h := int(p.Int("height", 200))
	if w < 16 || w > 2048 || h < 16 || h > 2048 {
		return scene3DConfig{}, fmt.Errorf("%w: dimensions %dx%d outside 16..2048", nodegraph.ErrInvalidParam, w, h)
	}
	fov := p.Float("fov", 45.0)
	if math.IsNaN(fov) || math.IsInf(fov, 0) || fov < 15 || fov > 110 {
		return scene3DConfig{}, fmt.Errorf("%w: fov %v outside 15..110", nodegraph.ErrInvalidParam, fov)
	}
	dist := p.Float("distance", 3.2)
	if math.IsNaN(dist) || math.IsInf(dist, 0) || dist < 0.5 || dist > 50 {
		return scene3DConfig{}, fmt.Errorf("%w: distance %v outside 0.5..50", nodegraph.ErrInvalidParam, dist)
	}
	yaw := p.Float("yaw", 32.0)
	if math.IsNaN(yaw) || math.IsInf(yaw, 0) || yaw < -360 || yaw > 360 {
		return scene3DConfig{}, fmt.Errorf("%w: yaw %v outside -360..360", nodegraph.ErrInvalidParam, yaw)
	}
	pitch := p.Float("pitch", 24.0)
	if math.IsNaN(pitch) || math.IsInf(pitch, 0) || pitch < -89 || pitch > 89 {
		return scene3DConfig{}, fmt.Errorf("%w: pitch %v outside -89..89", nodegraph.ErrInvalidParam, pitch)
	}
	spin := p.Float("spin", 12.0)
	if math.IsNaN(spin) || math.IsInf(spin, 0) || spin < -360 || spin > 360 {
		return scene3DConfig{}, fmt.Errorf("%w: spin %v outside -360..360", nodegraph.ErrInvalidParam, spin)
	}
	bg, err := parseHexColor(p.String("background", "#0b1020"))
	if err != nil {
		return scene3DConfig{}, fmt.Errorf("%w: %v", nodegraph.ErrInvalidParam, err)
	}
	return scene3DConfig{
		mesh:       mesh,
		width:      w,
		height:     h,
		fovDeg:     fov,
		distance:   dist,
		yawDeg:     yaw,
		pitchDeg:   pitch,
		spinDeg:    spin,
		background: bg,
		grid:       p.Bool("grid", true),
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (n *GPUScene3DNode) OnFrame(
	ctx context.Context,
	_ nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	n.mu.Lock()
	step := n.step
	n.step++
	n.mu.Unlock()

	var albedo nebula.TextureHandle
	if av, ok := state.Get("albedo"); ok {
		if t, ok := av.Texture(); ok && t.ID != 0 {
			albedo = t
		}
	}

	var customScene *nebula.Scene
	if gv, ok := state.Get("geometry"); ok {
		if scn, ok := gv.Scene(); ok && scn != nil {
			customScene = scn
		}
	}

	var camPose *nebula.Camera3DPose
	if cv, ok := state.Get("camera"); ok {
		if raw, ok := cv.Bytes(); ok && len(raw) > 0 {
			parsedCam, err := nebula.ParseCamera3DPose(raw)
			if err != nil {
				return err
			}
			camPose = &parsedCam
		}
	}

	var payload *Scene3DPayload
	if sv, ok := state.Get("scene"); ok {
		if raw, ok := sv.Bytes(); ok && len(raw) > 0 {
			parsed, err := ParseScene3DPayload(raw)
			if err != nil {
				return err
			}
			payload = &parsed
		}
	}

	var yawOvr, pitchOvr *float64
	if yv, ok := state.Get("yaw"); ok {
		if num, ok := yv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			yawOvr = &num
		}
	}
	if pv, ok := state.Get("pitch"); ok {
		if num, ok := pv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			pitchOvr = &num
		}
	}

	litFrame, uvFrame, err := buildNT3DSceneFramesWithScene(ctx, n.cfg, step, payload, customScene, camPose, yawOvr, pitchOvr, albedo.ID != 0, nil)
	if err != nil {
		return err
	}

	spec := nebula.GPUScene3DSpec{
		LitFrame: litFrame,
		UVFrame:  uvFrame,
		Albedo:   albedo,
		AlbedoSoftware: func(albedoImg *image.NRGBA) (nt3d.Frame, error) {
			tex3d, tErr := nt3d.NewTexture(albedoImg)
			if tErr != nil {
				return nt3d.Frame{}, tErr
			}
			frm, _, bErr := buildNT3DSceneFramesWithScene(ctx, n.cfg, step, payload, customScene, camPose, yawOvr, pitchOvr, false, tex3d)
			return frm, bErr
		},
	}

	outTex, err := n.host.GPU().RenderScene3D(ctx, "texture", spec)
	if err != nil {
		return err
	}

	n.mu.Lock()
	n.renderCount++
	n.lastTex = outTex
	n.mu.Unlock()

	val, err := nebula.TextureValue(outTex)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "texture", val)
}

// Close implements nebula.Node.
func (n *GPUScene3DNode) Close() error { return nil }

// RenderCount returns the number of completed 3D scene renders.
func (n *GPUScene3DNode) RenderCount() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.renderCount
}

// LastTexture returns the most recently emitted GPU TextureHandle.
func (n *GPUScene3DNode) LastTexture() nebula.TextureHandle {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.lastTex
}

// -----------------------------------------------------------------------------
// Shared 3D Scene Builder (used by gpu/scene3d@1 and surface/nt3d@1)
// -----------------------------------------------------------------------------

func buildNT3DSceneFrames(
	cfg scene3DConfig,
	step uint64,
	payload *Scene3DPayload,
	yawOvr, pitchOvr *float64,
	buildUVPass bool,
	softTex *nt3d.Texture,
) (nt3d.Frame, *nt3d.Frame, error) {
	return buildNT3DSceneFramesWithScene(context.Background(), cfg, step, payload, nil, nil, yawOvr, pitchOvr, buildUVPass, softTex)
}

func buildNT3DSceneFramesWithScene(
	ctx context.Context,
	cfg scene3DConfig,
	step uint64,
	payload *Scene3DPayload,
	customScene *nebula.Scene,
	camPose *nebula.Camera3DPose,
	yawOvr, pitchOvr *float64,
	buildUVPass bool,
	softTex *nt3d.Texture,
) (nt3d.Frame, *nt3d.Frame, error) {
	meshName := cfg.mesh
	if meshName == "" || meshName == "quad" {
		meshName = "torus"
	}
	yaw := cfg.yawDeg + float64(step)*cfg.spinDeg
	pitch := cfg.pitchDeg
	dist := cfg.distance
	fov := cfg.fovDeg
	bg := cfg.background
	showGrid := cfg.grid

	if payload != nil {
		if payload.Mesh != "" {
			meshName = payload.Mesh
		}
		if payload.Yaw != nil && !math.IsNaN(*payload.Yaw) && !math.IsInf(*payload.Yaw, 0) {
			yaw = *payload.Yaw
		}
		if payload.Pitch != nil && !math.IsNaN(*payload.Pitch) && !math.IsInf(*payload.Pitch, 0) {
			pitch = *payload.Pitch
		}
		if payload.Distance != nil && !math.IsNaN(*payload.Distance) && !math.IsInf(*payload.Distance, 0) {
			dist = math.Max(0.5, math.Min(50.0, *payload.Distance))
		}
		if payload.FOV != nil && !math.IsNaN(*payload.FOV) && !math.IsInf(*payload.FOV, 0) {
			fov = math.Max(15.0, math.Min(110.0, *payload.FOV))
		}
		if payload.Background != "" {
			if c, err := parseHexColor(payload.Background); err == nil {
				bg = c
			}
		}
		if payload.Grid != nil {
			showGrid = *payload.Grid
		}
	}
	if yawOvr != nil {
		yaw = *yawOvr
	}
	if pitchOvr != nil {
		pitch = math.Max(-89.0, math.Min(89.0, *pitchOvr))
	}
	hasOrbitOverride := false
	if camPose != nil {
		if camPose.Yaw != nil {
			yaw = *camPose.Yaw
			hasOrbitOverride = true
		}
		if camPose.Pitch != nil {
			pitch = *camPose.Pitch
			hasOrbitOverride = true
		}
		if camPose.Distance != nil {
			dist = *camPose.Distance
			hasOrbitOverride = true
		}
		if camPose.Zoom != nil && *camPose.Zoom > 0 {
			dist *= *camPose.Zoom
			hasOrbitOverride = true
		}
		if camPose.FOV != nil {
			fov = *camPose.FOV
		}
		dist = math.Max(0.25, math.Min(120.0, dist))
	}

	var camTarget nt3dmath.Vec3
	if payload != nil && payload.Target != nil {
		camTarget = nt3dmath.Vec3{
			X: float32(payload.Target[0]),
			Y: float32(payload.Target[1]),
			Z: float32(payload.Target[2]),
		}
	}
	if camPose != nil && (camPose.PanX != nil || camPose.PanY != nil) {
		var px, py float64
		if camPose.PanX != nil {
			px = *camPose.PanX
		}
		if camPose.PanY != nil {
			py = *camPose.PanY
		}
		yawRad := yaw * math.Pi / 180.0
		right := nt3dmath.Vec3{X: float32(-math.Sin(yawRad)), Y: float32(math.Cos(yawRad)), Z: 0}
		up := nt3dmath.Vec3{X: 0, Y: 0, Z: 1}
		scalePan := float32(0.35 * dist)
		camTarget = camTarget.Add(right.Scale(float32(-px) * scalePan)).Add(up.Scale(float32(-py) * scalePan))
	}

	cam := nt3d.Camera{
		Elevation:  math.Max(-89.0, math.Min(89.0, pitch)),
		Azimuth:    yaw,
		Distance:   dist,
		Target:     camTarget,
		FOV:        fov,
		Projection: nt3d.Perspective,
	}
	if payload != nil && payload.CameraPos != nil && !hasOrbitOverride {
		cam = cam.LookAt(nt3dmath.Vec3{
			X: float32(payload.CameraPos[0]),
			Y: float32(payload.CameraPos[1]),
			Z: float32(payload.CameraPos[2]),
		}, camTarget)
		cam.FOV = fov
	}

	lighting := nt3d.Lighting{
		Ambient: nt3d.Ambient{
			Sky:       color.RGBA{R: 72, G: 88, B: 124, A: 255},
			Ground:    color.RGBA{R: 28, G: 32, B: 48, A: 255},
			Intensity: 1.0,
		},
		Lights: []nt3d.Light{
			{
				Kind:      nt3d.DirectionalLight,
				Direction: nt3dmath.Vec3{X: 1.1, Y: -0.9, Z: 1.8}.Normalize(),
				Color:     color.RGBA{R: 255, G: 248, B: 236, A: 255},
				Intensity: 0.95,
			},
			{
				Kind:      nt3d.DirectionalLight,
				Direction: nt3dmath.Vec3{X: -1.3, Y: 1.1, Z: 0.5}.Normalize(),
				Color:     color.RGBA{R: 96, G: 196, B: 255, A: 255},
				Intensity: 0.45,
			},
		},
	}

	litScene := nt3d.NewScene()
	var uvScene *nt3d.Scene
	if buildUVPass {
		uvScene = nt3d.NewScene()
	}

	addItem := func(name string, g nt3d.Geometry, xform nt3dmath.Mat4, textured, unlit bool) error {
		litG := g
		if textured && (buildUVPass || softTex != nil) {
			// Neutral white diffuse base so albedo composite / software texture carries true hue + specular.
			verts := make([]nt3d.Vertex, len(g.Vertices))
			copy(verts, g.Vertices)
			for i := range verts {
				verts[i].Color = color.RGBA{R: 255, G: 255, B: 255, A: 255}
			}
			litG.Vertices = verts
			var mat *nt3d.Material
			if unlit {
				mat = &nt3d.Material{
					Shading: nt3d.ShadeUnlit,
					Texture: softTex,
				}
			} else {
				mat = &nt3d.Material{
					Phong:   nt3d.PhongStyle{Specular: 0.45, Shininess: 48},
					Texture: softTex,
				}
			}
			litG.Material = mat
		} else if unlit {
			if litG.Material == nil {
				litG.Material = &nt3d.Material{Shading: nt3d.ShadeUnlit}
			} else if litG.Material.Shading != nt3d.ShadeUnlit {
				cp := *litG.Material
				cp.Shading = nt3d.ShadeUnlit
				cp.Phong = nt3d.PhongStyle{}
				cp.PBR = nt3d.PBRStyle{}
				litG.Material = &cp
			}
		}
		id, err := litScene.SetGeometry(name, litG)
		if err != nil {
			return err
		}
		if err := litScene.SetTransform(id, xform); err != nil {
			return err
		}

		if uvScene != nil && len(g.Indices) > 0 {
			uvG := encodeGeometryUVMask(g, textured, unlit)
			uid, err := uvScene.SetGeometry(name, uvG)
			if err != nil {
				return err
			}
			if err := uvScene.SetTransform(uid, xform); err != nil {
				return err
			}
		}
		return nil
	}

	var customObjs []nebula.SceneObject
	if customScene != nil {
		var err error
		customObjs, err = customScene.Objects(ctx)
		if err != nil {
			return nt3d.Frame{}, nil, err
		}
	}

	gridZ := float32(-1.15)
	customNorm := nt3dmath.Identity()
	if len(customObjs) > 0 && customScene != nil && customScene.NormalizeToUnit() {
		bb := nebula.SceneObjectsBounds(customObjs)
		if bb.IsValid() {
			customNorm, _, _ = bb.Normalization()
			nb := bb.Transformed(customNorm)
			if nb.IsValid() {
				gridZ = nb.Min.Z - 0.04
			}
		}
	}

	if showGrid {
		gridGeom := buildFloorGrid(gridZ)
		if _, err := litScene.SetGeometry("__floor_grid", gridGeom); err != nil {
			return nt3d.Frame{}, nil, err
		}
	}

	if len(customObjs) > 0 {
		for i, obj := range customObjs {
			if camPose != nil && camPose.Object != "" && obj.Name != "" && obj.Name != camPose.Object {
				continue
			}
			name := obj.Name
			if name == "" {
				name = fmt.Sprintf("scene_obj_%d", i)
			} else {
				name = fmt.Sprintf("scene_obj_%d_%s", i, sanitizeSceneNodeName(name))
			}
			xf := obj.Transform
			if xf == (nt3dmath.Mat4{}) {
				xf = nt3dmath.Identity()
			}
			objUnlit := obj.Geometry.Material != nil && obj.Geometry.Material.Shading == nt3d.ShadeUnlit
			if err := addItem(name, obj.Geometry, customNorm.Mul(xf), obj.Textured, objUnlit); err != nil {
				return nt3d.Frame{}, nil, err
			}
		}
	} else if payload != nil && len(payload.Objects) > 0 {
		bezelG, bezelErr := nt3d.BuildCuboid(nt3d.Cuboid{
			Size:     nt3dmath.Vec3{X: 1.03, Y: 1.03, Z: 0.04},
			Color:    color.RGBA{R: 30, G: 41, B: 59, A: 255},
			Material: &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.55, Shininess: 64}},
		})
		if bezelErr != nil {
			return nt3d.Frame{}, nil, bezelErr
		}
		for i, obj := range payload.Objects {
			name := obj.Name
			if name == "" {
				name = fmt.Sprintf("obj_%d", i)
			} else {
				name = fmt.Sprintf("obj_%d_%s", i, sanitizeSceneNodeName(name))
			}
			col := color.RGBA{R: 94, G: 212, B: 255, A: 255}
			if obj.Color != "" {
				if parsedCol, err := parseHexColor(obj.Color); err == nil {
					col = parsedCol
				}
			}
			textured := true
			if obj.Textured != nil {
				textured = *obj.Textured
			}
			unlit := obj.Shape == "panel"
			if obj.Unlit != nil {
				unlit = *obj.Unlit
			}
			geomShape := obj.Shape
			if geomShape == "panel" {
				geomShape = "quad"
			}
			geom, err := buildShapeGeometry(geomShape, col)
			if err != nil {
				return nt3d.Frame{}, nil, err
			}
			if obj.UVRect != nil && len(geom.UV) > 0 {
				geom = remapGeometryUVRect(geom, *obj.UVRect)
			}
			xform := composeScene3DObjectMat4(obj)
			if err := addItem(name, geom, xform, textured, unlit); err != nil {
				return nt3d.Frame{}, nil, err
			}
			if obj.Shape == "panel" {
				bezelXform := xform.Mul(nt3dmath.Translation(nt3dmath.Vec3{Z: -0.024}))
				if err := addItem(name+"_bezel", bezelG, bezelXform, false, false); err != nil {
					return nt3d.Frame{}, nil, err
				}
			}
		}
	} else if meshName == "diorama" {
		spinRad := float64(step) * 0.08
		torusG, err := buildShapeGeometry("torus", color.RGBA{R: 120, G: 220, B: 255, A: 255})
		if err != nil {
			return nt3d.Frame{}, nil, err
		}
		if err := addItem("hero_torus", torusG, nt3dmath.Translation(nt3dmath.Vec3{Z: 0.15}).Mul(nt3dmath.RotationZ(spinRad)), true, false); err != nil {
			return nt3d.Frame{}, nil, err
		}

		pedG, err := nt3d.BuildCylinder(nt3d.Cylinder{
			BottomRadius: 1.05,
			TopRadius:    0.92,
			Height:       0.28,
			Segments:     40,
			Color:        color.RGBA{R: 48, G: 62, B: 92, A: 255},
			Material:     &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.35, Shininess: 32}},
		})
		if err != nil {
			return nt3d.Frame{}, nil, err
		}
		if err := addItem("pedestal", pedG, nt3dmath.Translation(nt3dmath.Vec3{Z: -0.98}), false, false); err != nil {
			return nt3d.Frame{}, nil, err
		}

		orbG, err := nt3d.BuildSphere(nt3d.Sphere{
			Radius:   0.26,
			Segments: 28,
			Rings:    18,
			Color:    color.RGBA{R: 255, G: 168, B: 76, A: 255},
			Material: &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.75, Shininess: 96}},
		})
		if err != nil {
			return nt3d.Frame{}, nil, err
		}
		orbPos := nt3dmath.Vec3{
			X: float32(1.48 * math.Cos(spinRad*1.4)),
			Y: float32(1.48 * math.Sin(spinRad*1.4)),
			Z: float32(0.25 * math.Sin(spinRad*2.1)),
		}
		if err := addItem("orbiter", orbG, nt3dmath.Translation(orbPos), false, false); err != nil {
			return nt3d.Frame{}, nil, err
		}
	} else {
		geom, err := buildShapeGeometry(meshName, color.RGBA{R: 110, G: 214, B: 255, A: 255})
		if err != nil {
			return nt3d.Frame{}, nil, err
		}
		if err := addItem("primary", geom, nt3dmath.Identity(), true, false); err != nil {
			return nt3d.Frame{}, nil, err
		}
	}

	litFrame, err := litScene.Frame(cam, cfg.width, cfg.height)
	if err != nil {
		return nt3d.Frame{}, nil, err
	}
	litFrame.Background = bg
	litFrame.Lighting = lighting
	litFrame.Complete = true

	if uvScene == nil {
		return litFrame, nil, nil
	}

	uvFrame, err := uvScene.Frame(cam, cfg.width, cfg.height)
	if err != nil {
		return nt3d.Frame{}, nil, err
	}
	uvFrame.Background = color.RGBA{R: 0, G: 0, B: 0, A: 255}
	uvFrame.Linear = false
	uvFrame.Complete = true
	return litFrame, &uvFrame, nil
}

func buildShapeGeometry(shape string, col color.RGBA) (nt3d.Geometry, error) {
	mat := &nt3d.Material{
		Phong: nt3d.PhongStyle{Specular: 0.45, Shininess: 48},
	}
	switch shape {
	case "quad":
		n := nt3dmath.Vec3{X: 0, Y: 0, Z: 1}
		g := nt3d.Geometry{
			Vertices: []nt3d.Vertex{
				{Position: nt3dmath.Vec3{X: -0.5, Y: -0.5, Z: 0}, Normal: n, Color: col},
				{Position: nt3dmath.Vec3{X: +0.5, Y: -0.5, Z: 0}, Normal: n, Color: col},
				{Position: nt3dmath.Vec3{X: +0.5, Y: +0.5, Z: 0}, Normal: n, Color: col},
				{Position: nt3dmath.Vec3{X: -0.5, Y: +0.5, Z: 0}, Normal: n, Color: col},
			},
			UV: []nt3d.UV{
				{U: 0, V: 1},
				{U: 1, V: 1},
				{U: 1, V: 0},
				{U: 0, V: 0},
			},
			Indices:  []uint32{0, 1, 2, 0, 2, 3},
			Material: mat,
		}
		g.Bounds = nt3d.GeometryBounds(g)
		return g, nil
	case "torus":
		return nt3d.BuildTorus(nt3d.Torus{
			MajorRadius: 0.90,
			MinorRadius: 0.34,
			Segments:    56,
			Sides:       24,
			Color:       col,
			Material:    mat,
		})
	case "sphere":
		return nt3d.BuildSphere(nt3d.Sphere{
			Radius:   0.95,
			Segments: 48,
			Rings:    28,
			Color:    col,
			Material: mat,
		})
	case "cube":
		return nt3d.BuildCuboid(nt3d.Cuboid{
			Size:     nt3dmath.Vec3{X: 1.35, Y: 1.35, Z: 1.35},
			Color:    col,
			Material: mat,
		})
	case "cylinder":
		return nt3d.BuildCylinder(nt3d.Cylinder{
			BottomRadius: 0.72,
			TopRadius:    0.72,
			Height:       1.45,
			Segments:     40,
			Color:        col,
			Material:     mat,
		})
	case "cone":
		return nt3d.BuildCylinder(nt3d.Cylinder{
			BottomRadius: 0.85,
			TopRadius:    0.0,
			Height:       1.55,
			Segments:     40,
			Color:        col,
			Material:     mat,
		})
	default:
		return nt3d.Geometry{}, fmt.Errorf("unsupported 3D shape %q", shape)
	}
}

func remapGeometryUVRect(g nt3d.Geometry, rect [4]float64) nt3d.Geometry {
	u0, v0, u1, v1 := float32(rect[0]), float32(rect[1]), float32(rect[2]), float32(rect[3])
	du := u1 - u0
	dv := v1 - v0
	out := g
	uvs := make([]nt3d.UV, len(g.UV))
	for i, uv := range g.UV {
		uvs[i] = nt3d.UV{
			U: u0 + uv.U*du,
			V: v0 + uv.V*dv,
		}
	}
	out.UV = uvs
	return out
}

func encodeGeometryUVMask(g nt3d.Geometry, textured, unlit bool) nt3d.Geometry {
	out := g
	verts := make([]nt3d.Vertex, len(g.Vertices))
	copy(verts, g.Vertices)
	modeByte := uint8(255)
	if unlit {
		modeByte = 128
	}
	for i := range verts {
		if textured && i < len(g.UV) {
			u := math.Max(0.0, math.Min(1.0, float64(g.UV[i].U)))
			v := math.Max(0.0, math.Min(1.0, float64(g.UV[i].V)))
			verts[i].Color = color.RGBA{
				R: uint8(math.Round(u * 255.0)),
				G: uint8(math.Round(v * 255.0)),
				B: modeByte,
				A: 255,
			}
		} else {
			// Untextured foreground occluders write B=0 into the Z-tested UV target.
			verts[i].Color = color.RGBA{R: 0, G: 0, B: 0, A: 255}
		}
	}
	out.Vertices = verts
	out.Material = &nt3d.Material{Shading: nt3d.ShadeUnlit}
	out.Lines = nil
	out.Points = nil
	out.Boxes = nil
	return out
}

func buildFloorGrid(z float32) nt3d.Geometry {
	const half = 2.0
	const steps = 8
	var lines []nt3d.Vertex
	colMajor := color.RGBA{R: 56, G: 84, B: 128, A: 255}
	colMinor := color.RGBA{R: 32, G: 46, B: 74, A: 255}
	for i := -steps; i <= steps; i++ {
		t := float32(i) * (half / float32(steps))
		col := colMinor
		if i == 0 || i == -steps || i == steps {
			col = colMajor
		}
		lines = append(lines,
			nt3d.Vertex{Position: nt3dmath.Vec3{X: -half, Y: t, Z: z}, Color: col},
			nt3d.Vertex{Position: nt3dmath.Vec3{X: half, Y: t, Z: z}, Color: col},
			nt3d.Vertex{Position: nt3dmath.Vec3{X: t, Y: -half, Z: z}, Color: col},
			nt3d.Vertex{Position: nt3dmath.Vec3{X: t, Y: half, Z: z}, Color: col},
		)
	}
	g := nt3d.Geometry{
		Lines:     lines,
		LineWidth: 1.0,
	}
	g.Bounds = nt3d.GeometryBounds(g)
	return g
}

func isValidSceneMeshName(s string) bool {
	switch s {
	case "torus", "sphere", "cube", "cylinder", "cone", "diorama":
		return true
	default:
		return false
	}
}

func isValidObjectShapeName(s string) bool {
	switch s {
	case "torus", "sphere", "cube", "cylinder", "cone", "quad", "panel":
		return true
	default:
		return false
	}
}

func sanitizeSceneNodeName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 32; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "item"
	}
	return b.String()
}

func parseHexColor(raw string) (color.RGBA, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return color.RGBA{}, fmt.Errorf("invalid hex color %q (expected #RRGGBB)", raw)
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 3 {
		return color.RGBA{}, fmt.Errorf("invalid hex color %q: %w", raw, err)
	}
	return color.RGBA{R: b[0], G: b[1], B: b[2], A: 255}, nil
}

func checkJSONDepthAndUniqueKeys(raw []byte, maxDepth int) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type container struct {
		isObj     bool
		expectKey bool
		seenKeys  map[string]struct{}
	}
	var stack []container

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		// Record object key if top of stack is an object awaiting a key.
		if len(stack) > 0 && stack[len(stack)-1].isObj && stack[len(stack)-1].expectKey {
			if d, isDelim := tok.(json.Delim); isDelim && d == '}' {
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].isObj {
					stack[len(stack)-1].expectKey = true
				}
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			top := &stack[len(stack)-1]
			if _, dup := top.seenKeys[key]; dup {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			top.seenKeys[key] = struct{}{}
			top.expectKey = false
			continue
		}

		if d, isDelim := tok.(json.Delim); isDelim {
			switch d {
			case '{':
				if len(stack)+1 > maxDepth {
					return fmt.Errorf("JSON nesting exceeds max depth %d", maxDepth)
				}
				stack = append(stack, container{isObj: true, expectKey: true, seenKeys: make(map[string]struct{})})
			case '[':
				if len(stack)+1 > maxDepth {
					return fmt.Errorf("JSON nesting exceeds max depth %d", maxDepth)
				}
				stack = append(stack, container{isObj: false})
			case ']', '}':
				if len(stack) == 0 {
					return errors.New("mismatched JSON closing delimiter")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].isObj {
					stack[len(stack)-1].expectKey = true
				}
			}
			continue
		}

		if len(stack) > 0 && stack[len(stack)-1].isObj {
			stack[len(stack)-1].expectKey = true
		}
	}
}
