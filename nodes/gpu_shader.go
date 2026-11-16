// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// GPUShaderID is the node type identifier for the programmable Shadertoy-style
// composable WGSL GPU shader node.
var GPUShaderID = nodegraph.MustParseTypeID("gpu/shader@1")

const (
	maxGPUShaderUniformJSONBytes = 64 * 1024
	shaderToyUniformBytes        = 112
)

const defaultShaderSnippet = `let p = (uv - vec2<f32>(0.5)) * vec2<f32>(uni.resolution.x / max(1.0, uni.resolution.y), 1.0) * 2.0;
let t = uni.time;
let d = length(p);
let rings = 0.5 + 0.5 * cos(10.0 * d - t * 3.0 + fbm(p * 2.5 + vec2<f32>(t * 0.25)) * 4.0);
let col = palette(rings * 0.65 + d * 0.25 - t * 0.08);
let prev = sampleFeedback(uv).rgb;
return vec4<f32>(mix(col, prev, clamp(uni.params[0].w, 0.0, 0.95)), 1.0);`

const shaderSnippetWrapper = `
struct ShaderUniforms {
	time: f32,
	dt: f32,
	frame: u32,
	flags: u32,
	resolution: vec4<f32>,
	mouse: vec4<f32>,
	params: array<vec4<f32>, 4>,
};

@group(0) @binding(0) var<uniform> uni: ShaderUniforms;
@group(1) @binding(0) var ch0Tex: texture_2d<f32>;
@group(1) @binding(1) var ch0Samp: sampler;
@group(2) @binding(0) var ch1Tex: texture_2d<f32>;
@group(2) @binding(1) var ch1Samp: sampler;
@group(3) @binding(0) var ch2Tex: texture_2d<f32>;
@group(3) @binding(1) var ch2Samp: sampler;

struct VSOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) uv: vec2<f32>,
};

@vertex
fn vs_main(@builtin(vertex_index) i: u32) -> VSOut {
	let pos = array<vec2<f32>, 6>(
		vec2<f32>(-1.0, 1.0), vec2<f32>(1.0, 1.0), vec2<f32>(1.0, -1.0),
		vec2<f32>(-1.0, 1.0), vec2<f32>(1.0, -1.0), vec2<f32>(-1.0, -1.0)
	);
	let uv = array<vec2<f32>, 6>(
		vec2<f32>(0.0, 0.0), vec2<f32>(1.0, 0.0), vec2<f32>(1.0, 1.0),
		vec2<f32>(0.0, 0.0), vec2<f32>(1.0, 1.0), vec2<f32>(0.0, 1.0)
	);
	var out: VSOut;
	out.pos = vec4<f32>(pos[i], 0.0, 1.0);
	out.uv = uv[i];
	return out;
}

fn sample0(uv: vec2<f32>) -> vec4<f32> {
	return textureSampleLevel(ch0Tex, ch0Samp, clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
}

fn sample1(uv: vec2<f32>) -> vec4<f32> {
	return textureSampleLevel(ch1Tex, ch1Samp, clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
}

fn sample2(uv: vec2<f32>) -> vec4<f32> {
	return textureSampleLevel(ch2Tex, ch2Samp, clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
}

fn sampleFeedback(uv: vec2<f32>) -> vec4<f32> {
	return sample2(uv);
}

fn hash(p: vec2<f32>) -> f32 {
	return fract(sin(dot(p, vec2<f32>(127.1, 311.7))) * 43758.5453123);
}

fn noise(p: vec2<f32>) -> f32 {
	let i = floor(p);
	let f = fract(p);
	let u = f * f * (3.0 - 2.0 * f);
	return mix(
		mix(hash(i), hash(i + vec2<f32>(1.0, 0.0)), u.x),
		mix(hash(i + vec2<f32>(0.0, 1.0)), hash(i + vec2<f32>(1.0, 1.0)), u.x),
		u.y
	);
}

fn fbm(p: vec2<f32>) -> f32 {
	var q = p;
	var v = 0.0;
	var a = 0.5;
	for (var i = 0; i < 5; i = i + 1) {
		v = v + a * noise(q);
		q = q * 2.03 + vec2<f32>(7.1, 3.8);
		a = a * 0.5;
	}
	return v;
}

fn palette(t: f32) -> vec3<f32> {
	return 0.5 + 0.5 * cos(6.2831853 * (vec3<f32>(t) + vec3<f32>(0.0, 0.33, 0.67)));
}

fn rot2d(a: f32) -> mat2x2<f32> {
	let c = cos(a);
	let s = sin(a);
	return mat2x2<f32>(c, s, -s, c);
}

%USER_CODE%

@fragment
fn fs_main(in: VSOut) -> @location(0) vec4<f32> {
	return shade(in.uv);
}
`

// GPUShaderDescriptor returns the NodeDescriptor for gpu/shader@1.
func GPUShaderDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          GPUShaderID,
			Description: "Executes composable Shadertoy-style WGSL fragment or compute shaders with multi-channel GPU texture inputs, ping-pong feedback, and live naga error diagnostics.",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances animation clock and dispatches shader pass (hot)."},
				{Name: "wgsl", Type: nodegraph.TypeString, Description: "Live WGSL shade(uv) snippet or complete @fragment/@compute module override (hot)."},
				{Name: "ch0", Type: textureRGBA8Type, Description: "Upstream GPU RGBA8 input channel 0 via sample0(uv) (hot)."},
				{Name: "ch1", Type: textureRGBA8Type, Description: "Upstream GPU RGBA8 input channel 1 via sample1(uv) (hot)."},
				{Name: "ch2", Type: textureRGBA8Type, Description: "Upstream GPU RGBA8 input channel 2 via sample2(uv) (hot)."},
				{Name: "feedback", Type: textureRGBA8Type, Description: "Cycle-breaking cold feedback texture bound to sampleFeedback(uv) / sample2(uv) when ch2 is unconnected (cold)."},
				{Name: "time", Type: nodegraph.TypeNumber, Description: "Explicit animation time override in seconds (cold)."},
				{Name: "uniforms", Type: nodegraph.TypeJSON, Description: "Optional JSON uniform overrides {\"params\":[...], \"mouse\":[x,y,cx,cy]} (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Description: "Rendered GPU-resident RGBA8 output texture."},
				{Name: "error", Type: nodegraph.TypeString, Description: "Emits WGSL naga/pipeline compile diagnostics when live shader compilation fails."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "code",
					Type:        nodegraph.ParamString,
					Default:     defaultShaderSnippet,
					Description: "WGSL shade(uv) body, fn shade(uv: vec2<f32>) -> vec4<f32> definition, or full @fragment/@compute module.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     320,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "Output texture width in pixels.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     200,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "Output texture height in pixels.",
				},
				{
					Name:        "speed",
					Type:        nodegraph.ParamNumber,
					Default:     1.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(20.0),
					Description: "Animation time multiplier.",
				},
				{
					Name:        "p0",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-100.0),
					Max:         nodegraph.FloatBound(100.0),
					Description: "Shader parameter slot uni.params[0].x.",
				},
				{
					Name:        "p1",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-100.0),
					Max:         nodegraph.FloatBound(100.0),
					Description: "Shader parameter slot uni.params[0].y.",
				},
				{
					Name:        "p2",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(-100.0),
					Max:         nodegraph.FloatBound(100.0),
					Description: "Shader parameter slot uni.params[0].z.",
				},
				{
					Name:        "feedback_mix",
					Type:        nodegraph.ParamNumber,
					Default:     0.0,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(0.98),
					Description: "Feedback blend factor exposed at uni.params[0].w.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "Programmable WGSL shader execution and GPU-resident texture output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger":  true,
			"wgsl":     true,
			"ch0":      true,
			"ch1":      true,
			"ch2":      true,
			"feedback": false,
			"time":     false,
			"uniforms": true,
		},
		FrameBound: true,
		Factory:    newGPUShaderNode,
	}
}

// GPUShaderNode is the runtime instance for gpu/shader@1.
type GPUShaderNode struct {
	host        nebula.HostServices
	defaultCode string
	width       int
	height      int
	speed       float64
	baseParams  [4]float32

	mu          sync.RWMutex
	frameIndex  uint32
	lastTimeSec float32
	renderCount uint64
	lastTex     nebula.TextureHandle
}

func newGPUShaderNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	w := int(init.Params.Int("width", 320))
	h := int(init.Params.Int("height", 200))
	if w < 16 || w > 2048 || h < 16 || h > 2048 {
		return nil, fmt.Errorf("%w: dimensions %dx%d outside 16..2048", nodegraph.ErrInvalidParam, w, h)
	}
	speed := init.Params.Float("speed", 1.0)
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed < 0 || speed > 20 {
		return nil, fmt.Errorf("%w: speed %v outside 0..20", nodegraph.ErrInvalidParam, speed)
	}
	code := init.Params.String("code", defaultShaderSnippet)
	if strings.TrimSpace(code) == "" {
		code = defaultShaderSnippet
	}
	mode, expanded := ExpandShaderSource(code)
	_ = mode
	if err := init.Host.GPU().ValidateShader(expanded); err != nil {
		return nil, fmt.Errorf("%w: initial shader code invalid: %v", nodegraph.ErrInvalidParam, err)
	}

	return &GPUShaderNode{
		host:        init.Host,
		defaultCode: code,
		width:       w,
		height:      h,
		speed:       speed,
		baseParams: [4]float32{
			float32(init.Params.Float("p0", 0)),
			float32(init.Params.Float("p1", 0)),
			float32(init.Params.Float("p2", 0)),
			float32(init.Params.Float("feedback_mix", 0)),
		},
	}, nil
}

// ExpandShaderSource expands a Shadertoy-style snippet into a complete Nebula
// WGSL fragment module, or passes through a full @fragment / @compute module.
func ExpandShaderSource(raw string) (nebula.GPUShaderMode, string) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "@compute") {
		return nebula.GPUShaderCompute, raw
	}
	if strings.Contains(trimmed, "@fragment") {
		return nebula.GPUShaderFragment, raw
	}
	var userBlock string
	if strings.Contains(trimmed, "fn shade(") {
		userBlock = raw
	} else {
		userBlock = "fn shade(uv: vec2<f32>) -> vec4<f32> {\n" + raw + "\n}"
	}
	return nebula.GPUShaderFragment, strings.Replace(shaderSnippetWrapper, "%USER_CODE%", userBlock, 1)
}

// OnFrame implements nebula.FrameNode.
func (n *GPUShaderNode) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	rawCode := n.defaultCode
	if wv, ok := state.Get("wgsl"); ok {
		if s, ok := wv.StringVal(); ok && strings.TrimSpace(s) != "" {
			rawCode = s
		}
	}

	mode, fullWGSL := ExpandShaderSource(rawCode)
	if err := n.host.GPU().ValidateShader(fullWGSL); err != nil {
		msgVal, _ := nebula.StringValue(err.Error())
		return out.Emit(ctx, "error", msgVal)
	}

	var ch [3]nebula.TextureHandle
	for idx, name := range []string{"ch0", "ch1", "ch2"} {
		if tv, ok := state.Get(name); ok {
			if t, ok := tv.Texture(); ok && t.ID != 0 {
				ch[idx] = t
			}
		}
	}
	if ch[2].ID == 0 {
		if fv, ok := state.Get("feedback"); ok {
			if t, ok := fv.Texture(); ok && t.ID != 0 {
				ch[2] = t
			}
		}
	}

	n.mu.Lock()
	frameIdx := n.frameIndex
	n.frameIndex++
	var dt float32
	if tick.Delta > 0 {
		dt = float32(tick.Delta.Seconds() * n.speed)
	} else {
		dt = float32((1.0 / 60.0) * n.speed)
	}
	tSec := n.lastTimeSec + dt
	if frameIdx == 0 {
		tSec = 0
	}
	n.lastTimeSec = tSec
	n.mu.Unlock()

	if tv, ok := state.Get("time"); ok {
		if num, ok := tv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			tSec = float32(num)
		}
	}

	var params [16]float32
	params[0] = n.baseParams[0]
	params[1] = n.baseParams[1]
	params[2] = n.baseParams[2]
	params[3] = n.baseParams[3]
	var mouse [4]float32

	if uv, ok := state.Get("uniforms"); ok {
		if raw, ok := uv.Bytes(); ok && len(raw) > 0 {
			pOvr, mOvr, tOvr, err := parseShaderUniformJSON(raw, params)
			if err != nil {
				msgVal, _ := nebula.StringValue(err.Error())
				return out.Emit(ctx, "error", msgVal)
			}
			params = pOvr
			mouse = mOvr
			if tOvr != nil {
				tSec = *tOvr
			}
		}
	}

	var flags uint32
	for i := range 3 {
		if ch[i].ID != 0 {
			flags |= 1 << i
		}
	}
	uniBytes := encodeShaderToyUniforms(tSec, dt, frameIdx, flags, n.width, n.height, mouse, params)

	entryPoint := "fs_main"
	if mode == nebula.GPUShaderCompute {
		entryPoint = "main"
		if !strings.Contains(fullWGSL, "fn main(") && strings.Contains(fullWGSL, "fn cs_main(") {
			entryPoint = "cs_main"
		}
	}

	tex, err := n.host.GPU().RunShader(ctx, "texture", nebula.GPUShaderSpec{
		Mode:       mode,
		WGSL:       fullWGSL,
		EntryPoint: entryPoint,
		Width:      n.width,
		Height:     n.height,
		Uniforms:   uniBytes[:],
		Channels:   ch,
	})
	if err != nil {
		msgVal, _ := nebula.StringValue(err.Error())
		return out.Emit(ctx, "error", msgVal)
	}

	n.mu.Lock()
	n.renderCount++
	n.lastTex = tex
	n.mu.Unlock()

	val, err := nebula.TextureValue(tex)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "texture", val)
}

// Close implements nebula.Node.
func (n *GPUShaderNode) Close() error { return nil }

// RenderCount returns the number of completed shader passes.
func (n *GPUShaderNode) RenderCount() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.renderCount
}

func encodeShaderToyUniforms(
	timeSec, dt float32,
	frameIdx, flags uint32,
	width, height int,
	mouse [4]float32,
	params [16]float32,
) [shaderToyUniformBytes]byte {
	var b [shaderToyUniformBytes]byte
	putF32 := func(off int, v float32) {
		binary.LittleEndian.PutUint32(b[off:off+4], math.Float32bits(v))
	}
	putU32 := func(off int, v uint32) {
		binary.LittleEndian.PutUint32(b[off:off+4], v)
	}
	putF32(0, timeSec)
	putF32(4, dt)
	putU32(8, frameIdx)
	putU32(12, flags)

	wf, hf := float32(width), float32(height)
	putF32(16, wf)
	putF32(20, hf)
	putF32(24, 1.0/max(1.0, wf))
	putF32(28, 1.0/max(1.0, hf))

	for i := range 4 {
		putF32(32+i*4, mouse[i])
	}
	for i := range 16 {
		putF32(48+i*4, params[i])
	}
	return b
}

func parseShaderUniformJSON(raw []byte, defaults [16]float32) ([16]float32, [4]float32, *float32, error) {
	params := defaults
	var mouse [4]float32
	if len(raw) > maxGPUShaderUniformJSONBytes {
		return params, mouse, nil, fmt.Errorf("%w: shader uniforms JSON exceeds %d B", nebula.ErrInvalidValue, maxGPUShaderUniformJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return params, mouse, nil, nil
	}
	if trimmed[0] != '{' {
		return params, mouse, nil, fmt.Errorf("%w: shader uniforms JSON must be an object", nebula.ErrInvalidValue)
	}
	var obj struct {
		Params []float64 `json:"params"`
		Mouse  []float64 `json:"mouse"`
		Time   *float64  `json:"time"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&obj); err != nil {
		return params, mouse, nil, fmt.Errorf("%w: invalid shader uniforms JSON: %v", nebula.ErrInvalidValue, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return params, mouse, nil, fmt.Errorf("%w: trailing tokens in shader uniforms JSON", nebula.ErrInvalidValue)
	}
	finiteF32 := func(v float64) (float32, bool) {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		f := float32(v)
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return 0, false
		}
		return f, true
	}
	for i := 0; i < len(obj.Params) && i < 16; i++ {
		if f, ok := finiteF32(obj.Params[i]); ok {
			params[i] = f
		}
	}
	for i := 0; i < len(obj.Mouse) && i < 4; i++ {
		if f, ok := finiteF32(obj.Mouse[i]); ok {
			mouse[i] = f
		}
	}
	var timeOvr *float32
	if obj.Time != nil {
		if f, ok := finiteF32(*obj.Time); ok {
			timeOvr = &f
		}
	}
	return params, mouse, timeOvr, nil
}
