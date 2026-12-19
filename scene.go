// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"context"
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

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// SceneObject describes an immutable 3D geometry item within a Nebula Scene.
type SceneObject struct {
	Name      string
	Geometry  nt3d.Geometry
	Transform nt3dmath.Mat4
	Color     color.RGBA
	Textured  bool
}

// Scene is an immutable 3D geometry payload matching nodegraph's "scene" (and
// parameterized "scene<format>") base type.
//
// Like Document, Scene supports both eager polygon scenes and lazy mesh
// materialization (for example "scene<sdf>", which carries an analytical SDF
// Payload for exact GPU raymarching / 2D cross-sections and only octree-marches
// triangles on first Objects(ctx) demand).
type Scene struct {
	format    string
	name      string
	countHint int
	payload   any
	normalize bool

	mu       sync.Mutex
	resolved bool
	objects  []SceneObject
	resolve  func(context.Context) ([]SceneObject, error)
}

// SceneOptions configures optional metadata on a constructed Scene.
type SceneOptions struct {
	Format          string
	Name            string
	Payload         any
	ObjectCountHint int
	// NormalizeToUnit scales and centers resolved meshes into [-1, 1] when
	// rendered by generic 3D nodes (gpu/scene3d@1, surface/nt3d@1).
	NormalizeToUnit bool
}

// NewScene constructs an immutable Scene from eager 3D SceneObjects.
func NewScene(opts SceneOptions, objects []SceneObject) (*Scene, error) {
	if err := validateSceneFormat(opts.Format); err != nil {
		return nil, err
	}
	cloned := cloneSceneObjects(objects)
	hint := opts.ObjectCountHint
	if hint <= 0 {
		hint = len(cloned)
	}
	return &Scene{
		format:    opts.Format,
		name:      opts.Name,
		countHint: hint,
		payload:   opts.Payload,
		normalize: opts.NormalizeToUnit,
		resolved:  true,
		objects:   cloned,
	}, nil
}

// NewLazyScene constructs an immutable Scene whose polygon SceneObjects are
// materialized on first Objects(ctx) call and cached thereafter (context
// cancellation errors are never cached).
func NewLazyScene(opts SceneOptions, resolve func(context.Context) ([]SceneObject, error)) (*Scene, error) {
	if resolve == nil {
		return nil, fmt.Errorf("%w: nil lazy scene resolver", ErrInvalidValue)
	}
	if err := validateSceneFormat(opts.Format); err != nil {
		return nil, err
	}
	return &Scene{
		format:    opts.Format,
		name:      opts.Name,
		countHint: max(0, opts.ObjectCountHint),
		payload:   opts.Payload,
		normalize: opts.NormalizeToUnit,
		resolve:   resolve,
	}, nil
}

func validateSceneFormat(format string) error {
	if format == "" {
		return nil
	}
	if _, err := nodegraph.ParseDataType("scene<" + format + ">"); err != nil {
		return fmt.Errorf("%w: invalid scene format %q: %v", ErrInvalidValue, format, err)
	}
	return nil
}

// Format returns the optional scene specialization parameter (e.g. "sdf", "nt3d", "gltf").
func (s *Scene) Format() string {
	if s == nil {
		return ""
	}
	return s.format
}

// Name returns the optional human-readable scene or part name.
func (s *Scene) Name() string {
	if s == nil {
		return ""
	}
	return s.name
}

// Payload returns the optional format-specific immutable representation (such
// as an analytical SDF world snapshot for "scene<sdf>").
func (s *Scene) Payload() any {
	if s == nil {
		return nil
	}
	return s.payload
}

// NormalizeToUnit reports whether generic 3D renderers should auto-fit the
// scene's world bounding box into the canonical [-1, 1] stage volume.
func (s *Scene) NormalizeToUnit() bool {
	if s == nil {
		return false
	}
	return s.normalize
}

// ObjectCountHint returns the known or hinted object count without forcing lazy
// mesh extraction.
func (s *Scene) ObjectCountHint() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resolved {
		return len(s.objects)
	}
	return s.countHint
}

// ResolvedObjects returns cached SceneObjects if already materialized without
// triggering a lazy resolver.
func (s *Scene) ResolvedObjects() ([]SceneObject, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.resolved {
		return nil, false
	}
	return cloneSceneObjects(s.objects), true
}

// Objects resolves (or returns the cached) 3D SceneObjects for s.
func (s *Scene) Objects(ctx context.Context) ([]SceneObject, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: nil scene", ErrInvalidValue)
	}
	s.mu.Lock()
	if s.resolved {
		out := cloneSceneObjects(s.objects)
		s.mu.Unlock()
		return out, nil
	}
	fn := s.resolve
	s.mu.Unlock()

	if fn == nil {
		return nil, nil
	}
	built, err := fn(ctx)
	if err != nil {
		return nil, err
	}
	cloned := cloneSceneObjects(built)

	s.mu.Lock()
	if !s.resolved {
		s.objects = cloned
		s.countHint = len(cloned)
		s.resolved = true
	}
	out := cloneSceneObjects(s.objects)
	s.mu.Unlock()
	return out, nil
}

// Bounds computes the combined world-space AABB across objects.
func SceneObjectsBounds(objects []SceneObject) nt3dmath.AABB {
	var total nt3dmath.AABB
	for _, obj := range objects {
		gb := obj.Geometry.Bounds
		if !gb.IsValid() {
			gb = nt3d.GeometryBounds(obj.Geometry)
		}
		if !gb.IsValid() {
			continue
		}
		xf := obj.Transform
		if xf == (nt3dmath.Mat4{}) {
			xf = nt3dmath.Identity()
		}
		tb := gb.Transformed(xf)
		if tb.IsValid() {
			total.Include(tb.Min)
			total.Include(tb.Max)
		}
	}
	return total
}

func cloneSceneObjects(src []SceneObject) []SceneObject {
	if len(src) == 0 {
		return nil
	}
	out := make([]SceneObject, len(src))
	for i, obj := range src {
		cp := obj
		if cp.Transform == (nt3dmath.Mat4{}) {
			cp.Transform = nt3dmath.Identity()
		}
		g := obj.Geometry
		if len(g.Vertices) > 0 {
			g.Vertices = append([]nt3d.Vertex(nil), g.Vertices...)
		}
		if len(g.Indices) > 0 {
			g.Indices = append([]uint32(nil), g.Indices...)
		}
		if len(g.UV) > 0 {
			g.UV = append([]nt3d.UV(nil), g.UV...)
		}
		if len(g.Lines) > 0 {
			g.Lines = append([]nt3d.Vertex(nil), g.Lines...)
		}
		if len(g.Points) > 0 {
			g.Points = append([]nt3d.Point(nil), g.Points...)
		}
		if len(g.Boxes) > 0 {
			g.Boxes = append([]nt3d.Box(nil), g.Boxes...)
		}
		if !g.Bounds.IsValid() {
			g.Bounds = nt3d.GeometryBounds(g)
		}
		cp.Geometry = g
		out[i] = cp
	}
	return out
}

// RenderPreviewFrame rasterizes a compact lit 3D software preview of s suitable
// for Nebula Studio wire taps and inspector thumbnails.
func (s *Scene) RenderPreviewFrame(ctx context.Context, width, height int) (*Frame, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: nil scene", ErrInvalidValue)
	}
	objs, err := s.Objects(ctx)
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, nil
	}
	if width <= 0 {
		width = 256
	}
	if height <= 0 {
		height = 160
	}
	scn := nt3d.NewScene()
	norm := nt3dmath.Identity()
	if s.normalize {
		bb := SceneObjectsBounds(objs)
		if bb.IsValid() {
			norm, _, _ = bb.Normalization()
		}
	}
	for i, obj := range objs {
		name := obj.Name
		if name == "" {
			name = fmt.Sprintf("obj_%d", i)
		} else {
			name = fmt.Sprintf("obj_%d_%s", i, name)
		}
		g := obj.Geometry
		if g.Material == nil {
			g.Material = &nt3d.Material{Phong: nt3d.PhongStyle{Specular: 0.4, Shininess: 40}}
		}
		id, sErr := scn.SetGeometry(name, g)
		if sErr != nil {
			continue
		}
		xf := obj.Transform
		if xf == (nt3dmath.Mat4{}) {
			xf = nt3dmath.Identity()
		}
		_ = scn.SetTransform(id, norm.Mul(xf))
	}
	cam := nt3d.Camera{
		Elevation:  26,
		Azimuth:    35,
		Distance:   3.2,
		FOV:        45.0,
		Projection: nt3d.Perspective,
	}
	frm3d, err := scn.Frame(cam, width, height)
	if err != nil {
		return nil, err
	}
	frm3d.Background = color.RGBA{R: 15, G: 20, B: 32, A: 255}
	frm3d.Lighting = nt3d.Lighting{
		Ambient: nt3d.Ambient{
			Sky:       color.RGBA{R: 78, G: 94, B: 132, A: 255},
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
				Direction: nt3dmath.Vec3{X: -1.2, Y: 1.0, Z: 0.5}.Normalize(),
				Color:     color.RGBA{R: 96, G: 196, B: 255, A: 255},
				Intensity: 0.45,
			},
		},
	}
	frm3d.Complete = true

	rend := nt3d.NewSoftwareRenderer()
	defer func() { _ = rend.Close() }()
	img, err := rend.Render(frm3d)
	if err != nil {
		return nil, err
	}
	return frameFromStdImage(img)
}

func frameFromStdImage(src image.Image) (*Frame, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("%w: non-positive preview dimensions %dx%d", ErrInvalidValue, w, h)
	}
	pix := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			off := (y*w + x) * 4
			pix[off] = uint8(r >> 8)
			pix[off+1] = uint8(g >> 8)
			pix[off+2] = uint8(bl >> 8)
			pix[off+3] = uint8(a >> 8)
		}
	}
	return &Frame{
		format: "rgba8",
		width:  w,
		height: h,
		pix:    pix,
		stride: w * 4,
	}, nil
}

// Camera3DPose is the canonical JSON wire contract for interactive 3D orbit,
// pan, zoom, projection, and settle-quality signaling across Nebula Studio,
// Experience shells, surface/nt3d@1, gpu/scene3d@1, and CAD renderers.
type Camera3DPose struct {
	Yaw        *float64 `json:"yaw,omitempty"`
	Pitch      *float64 `json:"pitch,omitempty"`
	Zoom       *float64 `json:"zoom,omitempty"`
	Distance   *float64 `json:"distance,omitempty"`
	PanX       *float64 `json:"pan_x,omitempty"`
	PanY       *float64 `json:"pan_y,omitempty"`
	FOV        *float64 `json:"fov,omitempty"`
	Projection string   `json:"projection,omitempty"`
	Object     string   `json:"object,omitempty"`
	Settled    *bool    `json:"settled,omitempty"`
	Reset      *bool    `json:"reset,omitempty"`
}

const maxCameraJSONBytes = 8 * 1024

// ParseCamera3DPose strictly parses and bounds a JSON Camera3DPose payload.
func ParseCamera3DPose(raw []byte) (Camera3DPose, error) {
	var out Camera3DPose
	if len(raw) > maxCameraJSONBytes {
		return out, fmt.Errorf("%w: camera JSON exceeds %d bytes", ErrInvalidValue, maxCameraJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return out, fmt.Errorf("%w: empty camera JSON", ErrInvalidValue)
	}
	if trimmed[0] != '{' {
		return out, fmt.Errorf("%w: camera JSON must be an object", ErrInvalidValue)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: invalid camera JSON: %v", ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return out, fmt.Errorf("%w: trailing tokens in camera JSON", ErrInvalidValue)
	}
	checkFinite := func(name string, v *float64, lo, hi float64) error {
		if v == nil {
			return nil
		}
		if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < lo || *v > hi {
			return fmt.Errorf("%w: camera %s=%v outside %g..%g", ErrInvalidValue, name, *v, lo, hi)
		}
		return nil
	}
	for _, chk := range []struct {
		name   string
		val    *float64
		lo, hi float64
	}{
		{"yaw", out.Yaw, -36000, 36000},
		{"pitch", out.Pitch, -89.5, 89.5},
		{"zoom", out.Zoom, 0.05, 25.0},
		{"distance", out.Distance, 0.05, 500.0},
		{"pan_x", out.PanX, -100.0, 100.0},
		{"pan_y", out.PanY, -100.0, 100.0},
		{"fov", out.FOV, 10.0, 120.0},
	} {
		if err := checkFinite(chk.name, chk.val, chk.lo, chk.hi); err != nil {
			return out, err
		}
	}
	out.Projection = strings.ToLower(strings.TrimSpace(out.Projection))
	switch out.Projection {
	case "", "perspective", "3d", "angle", "xy", "xz", "yz", "ortho":
	default:
		return out, fmt.Errorf("%w: unsupported camera projection %q", ErrInvalidValue, out.Projection)
	}
	if len(out.Object) > 128 {
		return out, fmt.Errorf("%w: camera object filter exceeds 128 bytes", ErrInvalidValue)
	}
	return out, nil
}

// Camera3DValue encodes p into a validated Nebula JSON Value.
func Camera3DValue(p Camera3DPose) (Value, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return Value{}, err
	}
	return JSONValue(raw)
}
