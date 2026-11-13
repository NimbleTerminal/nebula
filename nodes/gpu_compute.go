// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// GPUComputeID is the node type identifier for the GPU compute texture generator.
var GPUComputeID = nodegraph.MustParseTypeID("gpu/compute@1")

const maxGPUComputeJSONBytes = 64 * 1024

var textureRGBA8Type = nodegraph.MustParseDataType("texture<rgba8>")

// GPUComputeDescriptor returns the NodeDescriptor for gpu/compute@1.
func GPUComputeDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          GPUComputeID,
			Description: "Generates GPU-resident RGBA8 textures via curated WebGPU @compute kernels (or deterministic CPU fallback).",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Advances animation phase and dispatches compute pass (hot)."},
				{Name: "phase", Type: nodegraph.TypeNumber, Description: "Explicit animation phase override in radians (hot)."},
				{Name: "data", Type: nodegraph.TypeJSON, Description: "Optional JSON array/object driving heatmap or parameter values (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Description: "GPU-resident RGBA8 output texture."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "kernel",
					Type:        nodegraph.ParamString,
					Default:     "plasma",
					Enum:        []string{"plasma", "waves", "cellular", "mandelbrot", "heatmap"},
					Description: "Curated WGSL compute kernel preset.",
				},
				{
					Name:        "palette",
					Type:        nodegraph.ParamString,
					Default:     "nebula",
					Enum:        []string{"nebula", "amber", "viridis", "mono"},
					Description: "Color ramp applied to computed field values.",
				},
				{
					Name:        "width",
					Type:        nodegraph.ParamInt,
					Default:     256,
					Min:         nodegraph.FloatBound(16),
					Max:         nodegraph.FloatBound(2048),
					Description: "Output texture width in pixels.",
				},
				{
					Name:        "height",
					Type:        nodegraph.ParamInt,
					Default:     256,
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
					Description: "Phase progression multiplier per frame tick.",
				},
				{
					Name:        "scale",
					Type:        nodegraph.ParamNumber,
					Default:     4.0,
					Min:         nodegraph.FloatBound(0.25),
					Max:         nodegraph.FloatBound(64.0),
					Description: "Spatial frequency / zoom scale.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "GPU compute execution and GPU-resident texture allocation.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"trigger": true,
			"phase":   true,
			"data":    true,
		},
		FrameBound: true,
		Factory:    newGPUComputeNode,
	}
}

// GPUComputeNode is the runtime instance for gpu/compute@1.
type GPUComputeNode struct {
	host    nebula.HostServices
	kernel  string
	palette string
	width   int
	height  int
	speed   float64
	scale   float64

	mu           sync.RWMutex
	step         uint64
	computeCount uint64
	lastTex      nebula.TextureHandle
}

func newGPUComputeNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	kernel := init.Params.String("kernel", "plasma")
	switch kernel {
	case "plasma", "waves", "cellular", "mandelbrot", "heatmap":
	default:
		return nil, fmt.Errorf("%w: unsupported kernel %q", nodegraph.ErrInvalidParam, kernel)
	}
	palette := init.Params.String("palette", "nebula")
	switch palette {
	case "nebula", "amber", "viridis", "mono":
	default:
		return nil, fmt.Errorf("%w: unsupported palette %q", nodegraph.ErrInvalidParam, palette)
	}
	w := int(init.Params.Int("width", 256))
	h := int(init.Params.Int("height", 256))
	if w < 16 || w > 2048 || h < 16 || h > 2048 {
		return nil, fmt.Errorf("%w: dimensions %dx%d outside 16..2048", nodegraph.ErrInvalidParam, w, h)
	}
	speed := init.Params.Float("speed", 1.0)
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed < 0 || speed > 20 {
		return nil, fmt.Errorf("%w: speed %v outside 0..20", nodegraph.ErrInvalidParam, speed)
	}
	scale := init.Params.Float("scale", 4.0)
	if math.IsNaN(scale) || math.IsInf(scale, 0) || scale < 0.25 || scale > 64 {
		return nil, fmt.Errorf("%w: scale %v outside 0.25..64", nodegraph.ErrInvalidParam, scale)
	}

	return &GPUComputeNode{
		host:    init.Host,
		kernel:  kernel,
		palette: palette,
		width:   w,
		height:  h,
		speed:   speed,
		scale:   scale,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (n *GPUComputeNode) OnFrame(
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

	phase := float64(step) * 0.15 * n.speed
	scale := n.scale

	if pv, ok := state.Get("phase"); ok {
		if num, ok := pv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			phase = num
		}
	}

	var values [16]float32
	dataCount := 8
	for i := range dataCount {
		values[i] = float32(0.25 + 0.65*(0.5+0.5*math.Sin(phase+float64(i)*0.7)))
	}

	if dv, ok := state.Get("data"); ok {
		if raw, ok := dv.Bytes(); ok && len(raw) > 0 {
			parsedVals, parsedCount, phaseOvr, scaleOvr, err := parseComputeDataJSON(raw)
			if err != nil {
				return err
			}
			if parsedCount > 0 {
				values = parsedVals
				dataCount = parsedCount
			}
			if phaseOvr != nil {
				phase = *phaseOvr
			}
			if scaleOvr != nil {
				scale = *scaleOvr
			}
		}
	}

	tex, err := n.host.GPU().RunCompute(ctx, "texture", nebula.GPUComputeSpec{
		Kernel:    n.kernel,
		Palette:   n.palette,
		Width:     n.width,
		Height:    n.height,
		Phase:     float32(phase),
		Scale:     float32(scale),
		DataCount: dataCount,
		Values:    values,
	})
	if err != nil {
		return err
	}

	n.mu.Lock()
	n.computeCount++
	n.lastTex = tex
	n.mu.Unlock()

	val, err := nebula.TextureValue(tex)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "texture", val)
}

// Close implements nebula.Node.
func (n *GPUComputeNode) Close() error { return nil }

// ComputeCount returns the number of completed GPU compute dispatches.
func (n *GPUComputeNode) ComputeCount() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.computeCount
}

// LastTexture returns the most recently emitted GPU TextureHandle.
func (n *GPUComputeNode) LastTexture() nebula.TextureHandle {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.lastTex
}

func parseComputeDataJSON(raw []byte) (vals [16]float32, count int, phaseOvr, scaleOvr *float64, err error) {
	if len(raw) > maxGPUComputeJSONBytes {
		return vals, 0, nil, nil, fmt.Errorf("%w: gpu/compute data JSON exceeds %d bytes", nebula.ErrInvalidValue, maxGPUComputeJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return vals, 0, nil, nil, nil
	}

	var extracted []float64
	if trimmed[0] == '[' {
		var arr []any
		if uErr := json.Unmarshal(trimmed, &arr); uErr != nil {
			return vals, 0, nil, nil, fmt.Errorf("%w: invalid gpu/compute JSON array: %v", nebula.ErrInvalidValue, uErr)
		}
		for _, elem := range arr {
			if len(extracted) >= 16 {
				break
			}
			switch x := elem.(type) {
			case float64:
				if !math.IsNaN(x) && !math.IsInf(x, 0) {
					extracted = append(extracted, x)
				}
			case map[string]any:
				if s, ok := x["score"].(float64); ok && !math.IsNaN(s) && !math.IsInf(s, 0) {
					extracted = append(extracted, s)
				} else if v, ok := x["value"].(float64); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
					extracted = append(extracted, v)
				}
			}
		}
	} else if trimmed[0] == '{' {
		var obj struct {
			Values []float64 `json:"values"`
			Phase  *float64  `json:"phase"`
			Scale  *float64  `json:"scale"`
		}
		if uErr := json.Unmarshal(trimmed, &obj); uErr != nil {
			return vals, 0, nil, nil, fmt.Errorf("%w: invalid gpu/compute JSON object: %v", nebula.ErrInvalidValue, uErr)
		}
		for _, x := range obj.Values {
			if len(extracted) >= 16 {
				break
			}
			if !math.IsNaN(x) && !math.IsInf(x, 0) {
				extracted = append(extracted, x)
			}
		}
		if obj.Phase != nil && !math.IsNaN(*obj.Phase) && !math.IsInf(*obj.Phase, 0) {
			p := math.Max(-1e6, math.Min(1e6, *obj.Phase))
			phaseOvr = &p
		}
		if obj.Scale != nil && !math.IsNaN(*obj.Scale) && !math.IsInf(*obj.Scale, 0) {
			s := math.Max(0.25, math.Min(64.0, *obj.Scale))
			scaleOvr = &s
		}
	}

	if len(extracted) > 0 {
		minV, maxV := extracted[0], extracted[0]
		for _, v := range extracted[1:] {
			minV = min(minV, v)
			maxV = max(maxV, v)
		}
		span := maxV - minV
		for i, v := range extracted {
			var norm float64
			switch {
			case minV >= 0 && maxV <= 1.0:
				norm = v
			case span > 1e-9:
				norm = 0.12 + 0.82*((v-minV)/span)
			default:
				norm = 0.5
			}
			vals[i] = float32(math.Max(0.0, math.Min(1.0, norm)))
		}
		count = len(extracted)
	}
	return vals, count, phaseOvr, scaleOvr, nil
}
