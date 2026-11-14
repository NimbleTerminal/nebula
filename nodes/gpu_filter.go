// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"math"
	"sync"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// GPUFilterID is the node type identifier for the GPU post-processing filter node.
var GPUFilterID = nodegraph.MustParseTypeID("gpu/filter@1")

// GPUFilterEffects lists the 16 curated WGSL + CPU-fallback post-processing
// shader presets supported by gpu/filter@1.
var GPUFilterEffects = []string{
	"bloom",
	"sobel",
	"crt",
	"tonemap",
	"vignette",
	"invert",
	"blend",
	"chromatic",
	"pixelate",
	"grade",
	"sharpen",
	"kaleidoscope",
	"chroma_key",
	"glitch",
	"swirl",
	"wipe_down",
}

// GPUFilterDescriptor returns the NodeDescriptor for gpu/filter@1.
func GPUFilterDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          GPUFilterID,
			Description: "Applies curated WGSL post-processing shaders across GPU-resident RGBA8 textures without CPU readback.",
			Inlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Required: true, Description: "Primary GPU-resident RGBA8 texture (hot)."},
				{Name: "aux", Type: textureRGBA8Type, Description: "Optional secondary GPU texture for blend, chroma_key, or temporal feedback compositing (cold)."},
				{Name: "strength", Type: nodegraph.TypeNumber, Description: "Dynamic effect strength override 0..2 (cold)."},
				{Name: "phase", Type: nodegraph.TypeNumber, Description: "Optional animation phase override for swirl, kaleidoscope, and glitch (cold; defaults to elapsed seconds)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "texture", Type: textureRGBA8Type, Description: "Post-processed GPU-resident RGBA8 texture."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "effect",
					Type:        nodegraph.ParamString,
					Default:     "bloom",
					Enum:        append([]string(nil), GPUFilterEffects...),
					Description: "Curated GPU post-processing shader preset.",
				},
				{
					Name:        "strength",
					Type:        nodegraph.ParamNumber,
					Default:     0.65,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(2.0),
					Description: "Effect intensity, mosaic scale, or composite weight.",
				},
				{
					Name:        "threshold",
					Type:        nodegraph.ParamNumber,
					Default:     0.55,
					Min:         nodegraph.FloatBound(0.0),
					Max:         nodegraph.FloatBound(1.0),
					Description: "Luminance / gradient / coring / chroma-key threshold.",
				},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:        "gpu",
					Description: "GPU shader execution and GPU-resident texture output.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		InletHot: map[string]bool{
			"texture":  true,
			"aux":      false,
			"strength": false,
			"phase":    false,
		},
		FrameBound: true,
		Factory:    newGPUFilterNode,
	}
}

// GPUFilterNode is the runtime instance for gpu/filter@1.
type GPUFilterNode struct {
	host      nebula.HostServices
	effect    string
	strength  float64
	threshold float64

	mu        sync.RWMutex
	passCount uint64
	lastTex   nebula.TextureHandle
}

func newGPUFilterNode(init nebula.NodeInit) (nebula.Node, error) {
	if err := init.Host.GPU().Authorized(); err != nil {
		return nil, err
	}
	effect := init.Params.String("effect", "bloom")
	validEffect := false
	for _, allowed := range GPUFilterEffects {
		if effect == allowed {
			validEffect = true
			break
		}
	}
	if !validEffect {
		return nil, fmt.Errorf("%w: unsupported effect %q", nodegraph.ErrInvalidParam, effect)
	}
	strength := init.Params.Float("strength", 0.65)
	if math.IsNaN(strength) || math.IsInf(strength, 0) || strength < 0 || strength > 2 {
		return nil, fmt.Errorf("%w: strength %v outside 0..2", nodegraph.ErrInvalidParam, strength)
	}
	threshold := init.Params.Float("threshold", 0.55)
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1 {
		return nil, fmt.Errorf("%w: threshold %v outside 0..1", nodegraph.ErrInvalidParam, threshold)
	}

	return &GPUFilterNode{
		host:      init.Host,
		effect:    effect,
		strength:  strength,
		threshold: threshold,
	}, nil
}

// OnFrame implements nebula.FrameNode.
func (n *GPUFilterNode) OnFrame(
	ctx context.Context,
	tick nebula.FrameTick,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	inVal, ok := state.Get("texture")
	if !ok {
		return nil
	}
	inTex, ok := inVal.Texture()
	if !ok || inTex.ID == 0 {
		return fmt.Errorf("%w: gpu/filter expected texture<rgba8> handle", nebula.ErrInvalidValue)
	}

	var auxTex nebula.TextureHandle
	if av, ok := state.Get("aux"); ok {
		if t, ok := av.Texture(); ok && t.ID != 0 {
			auxTex = t
		}
	}

	strength := n.strength
	if sv, ok := state.Get("strength"); ok {
		if num, ok := sv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			strength = math.Max(0.0, math.Min(2.0, num))
		}
	}

	phase := float64(tick.Seq) / nebula.DefaultFPS
	if pv, ok := state.Get("phase"); ok {
		if num, ok := pv.Number(); ok && !math.IsNaN(num) && !math.IsInf(num, 0) {
			phase = math.Mod(num, 10000.0)
		}
	}

	outTex, err := n.host.GPU().RunFilter(ctx, "texture", nebula.GPUFilterSpec{
		Effect:    n.effect,
		Input:     inTex,
		Aux:       auxTex,
		Strength:  float32(strength),
		Threshold: float32(n.threshold),
		Phase:     float32(phase),
	})
	if err != nil {
		return err
	}

	n.mu.Lock()
	n.passCount++
	n.lastTex = outTex
	n.mu.Unlock()

	val, err := nebula.TextureValue(outTex)
	if err != nil {
		return err
	}
	return out.Emit(ctx, "texture", val)
}

// Close implements nebula.Node.
func (n *GPUFilterNode) Close() error { return nil }

// PassCount returns the number of completed filter passes.
func (n *GPUFilterNode) PassCount() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.passCount
}

// LastTexture returns the most recently emitted GPU TextureHandle.
func (n *GPUFilterNode) LastTexture() nebula.TextureHandle {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.lastTex
}
