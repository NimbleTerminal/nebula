// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"

	"github.com/gogpu/gputypes"
	"github.com/gogpu/naga"
	"github.com/gogpu/naga/valid"
	"github.com/gogpu/naga/wgsl"
	"github.com/gogpu/wgpu"
	"nimbleterminal.dev/ntgpuimage"
)

const (
	// MaxWGSLShaderBytes bounds untrusted/LLM-generated WGSL module size.
	MaxWGSLShaderBytes = 256 * 1024
	// MaxShaderUniformBytes bounds uniform buffer uploads per RunShader pass.
	MaxShaderUniformBytes = 4096

	maxCachedUserShaders = 16
)

// GPUShaderMode selects between a fullscreen fragment pass (sampling up to 3
// GPU-resident input textures at @group(1..3)) and a @compute pixel-buffer pass.
type GPUShaderMode string

const (
	GPUShaderFragment GPUShaderMode = "fragment"
	GPUShaderCompute  GPUShaderMode = "compute"
)

// GPUShaderSpec configures a programmable WGSL shader pass producing a
// GPU-resident RGBA8 TextureHandle.
type GPUShaderSpec struct {
	// Mode selects "fragment" (default when empty) or "compute".
	Mode GPUShaderMode

	// WGSL is a complete WGSL module containing either:
	//   - Mode="fragment": vs_main (@vertex) and fs_main (@fragment), with
	//     @group(0) @binding(0) uniform buffer and optional @group(1..3)
	//     sampled input textures (binding 0 = texture_2d<f32>, binding 1 = sampler).
	//   - Mode="compute": cs_main or main (@compute @workgroup_size(8,8,1)),
	//     with @group(0) @binding(0) uniform buffer and @group(0) @binding(1)
	//     var<storage, read_write> pixels: array<u32>.
	WGSL string

	// EntryPoint overrides the fragment ("fs_main") or compute ("main") entry point.
	EntryPoint string

	// VertexEntryPoint overrides the vertex entry point ("vs_main") in fragment mode.
	VertexEntryPoint string

	Width  int
	Height int

	// Uniforms holds raw 16-byte-aligned uniform bytes uploaded to @group(0) @binding(0).
	// If empty, 16 zero bytes are bound.
	Uniforms []byte

	// Channels optionally binds up to 3 GPU-resident input TextureHandles at
	// @group(1), @group(2), and @group(3) in fragment mode. Zero handles bind a
	// shared 1x1 transparent-black texture automatically.
	Channels [3]TextureHandle

	// SoftwareFallback optionally renders into dst when GPURuntime is running in
	// deterministic CPU software mode (--gpu-backend software or headless CI).
	// inputs contains the backing *image.NRGBA for any bound Channels (or nil).
	SoftwareFallback func(dst *image.NRGBA, inputs [3]*image.NRGBA) error
}

// ValidateWGSL statically parses, lowers, and validates a WGSL shader module
// in pure Go via naga, returning line/column diagnostics without requiring a
// hardware GPU adapter.
func ValidateWGSL(wgslSrc string) error {
	if len(wgslSrc) == 0 {
		return fmt.Errorf("%w: empty WGSL shader source", ErrInvalidValue)
	}
	if len(wgslSrc) > MaxWGSLShaderBytes {
		return fmt.Errorf("%w: WGSL shader (%d B) exceeds max %d B", ErrInvalidValue, len(wgslSrc), MaxWGSLShaderBytes)
	}
	mod, _, err := wgsl.Parse(wgslSrc, wgsl.ParseOptions{})
	if err != nil {
		var pe *wgsl.ParseError
		if errors.As(err, &pe) {
			if loc, ok := pe.Location(wgslSrc); ok {
				return fmt.Errorf("WGSL parse error (%d:%d): %w", loc.Line, loc.Column, err)
			}
		}
		return fmt.Errorf("WGSL parse error: %w", err)
	}
	info, err := valid.Validate(mod, valid.Options{})
	if err != nil {
		return fmt.Errorf("WGSL validation failed: %w", err)
	}
	if _, _, err := naga.ProcessOverrides(mod, info, naga.OverrideOptions{}); err != nil {
		return fmt.Errorf("WGSL override validation failed: %w", err)
	}
	return nil
}

type cachedShaderKey struct {
	mode       GPUShaderMode
	hash       [32]byte
	entryPoint string
	vsEntry    string
}

type cachedUserShader struct {
	key        cachedShaderKey
	module     *wgpu.ShaderModule
	renderPipe *wgpu.RenderPipeline
	compPipe   *wgpu.ComputePipeline
	lastUsed   uint64
}

func (c *cachedUserShader) release() {
	if c.renderPipe != nil {
		c.renderPipe.Release()
		c.renderPipe = nil
	}
	if c.compPipe != nil {
		c.compPipe.Release()
		c.compPipe = nil
	}
	if c.module != nil {
		c.module.Release()
		c.module = nil
	}
}

type wgpuShaderState struct {
	dummyTex *ntgpuimage.Texture

	fragUniLayout  *wgpu.BindGroupLayout
	fragPipeLayout *wgpu.PipelineLayout
	fragUniBuf     *wgpu.Buffer
	fragUniCap     uint64
	fragUniBind    *wgpu.BindGroup

	compLayout     *wgpu.BindGroupLayout
	compPipeLayout *wgpu.PipelineLayout
	compUniBuf     *wgpu.Buffer
	compUniCap     uint64
	compStorageBuf *wgpu.Buffer
	compWords      int
	compBind       *wgpu.BindGroup

	resolveShader  *wgpu.ShaderModule
	resolveLayout  *wgpu.BindGroupLayout
	resolvePipeLay *wgpu.PipelineLayout
	resolvePipe    *wgpu.RenderPipeline
	resolveDimsBuf *wgpu.Buffer
	resolveBind    *wgpu.BindGroup

	useTick uint64
	cache   map[cachedShaderKey]*cachedUserShader
}

func releaseShaderState(s *wgpuShaderState) {
	for k, entry := range s.cache {
		if entry != nil {
			entry.release()
		}
		delete(s.cache, k)
	}
	s.cache = nil

	if s.fragUniBind != nil {
		s.fragUniBind.Release()
	}
	if s.fragUniBuf != nil {
		s.fragUniBuf.Release()
	}
	if s.fragPipeLayout != nil {
		s.fragPipeLayout.Release()
	}
	if s.fragUniLayout != nil {
		s.fragUniLayout.Release()
	}

	if s.compBind != nil {
		s.compBind.Release()
	}
	if s.compStorageBuf != nil {
		s.compStorageBuf.Release()
	}
	if s.compUniBuf != nil {
		s.compUniBuf.Release()
	}
	if s.compPipeLayout != nil {
		s.compPipeLayout.Release()
	}
	if s.compLayout != nil {
		s.compLayout.Release()
	}

	if s.resolveBind != nil {
		s.resolveBind.Release()
	}
	if s.resolveDimsBuf != nil {
		s.resolveDimsBuf.Release()
	}
	if s.resolvePipe != nil {
		s.resolvePipe.Release()
	}
	if s.resolvePipeLay != nil {
		s.resolvePipeLay.Release()
	}
	if s.resolveLayout != nil {
		s.resolveLayout.Release()
	}
	if s.resolveShader != nil {
		s.resolveShader.Release()
	}
	*s = wgpuShaderState{}
}

const customComputeResolveWGSL = `
struct ResolveDims {
	dims: vec4<u32>,
};

@group(0) @binding(0) var<uniform> u: ResolveDims;
@group(0) @binding(1) var<storage, read> pixels: array<u32>;

struct VSOut {
	@builtin(position) pos: vec4<f32>,
};

@vertex
fn vs_main(@builtin(vertex_index) i: u32) -> VSOut {
	let pos = array<vec2<f32>, 6>(
		vec2<f32>(-1.0, 1.0), vec2<f32>(1.0, 1.0), vec2<f32>(1.0, -1.0),
		vec2<f32>(-1.0, 1.0), vec2<f32>(1.0, -1.0), vec2<f32>(-1.0, -1.0)
	);
	var out: VSOut;
	out.pos = vec4<f32>(pos[i], 0.0, 1.0);
	return out;
}

@fragment
fn fs_main(in: VSOut) -> @location(0) vec4<f32> {
	let x = min(u.dims.x - 1u, u32(max(0.0, floor(in.pos.x))));
	let y = min(u.dims.y - 1u, u32(max(0.0, floor(in.pos.y))));
	let packed = pixels[y * u.dims.x + x];
	let r = f32(packed & 255u) / 255.0;
	let g = f32((packed >> 8u) & 255u) / 255.0;
	let b = f32((packed >> 16u) & 255u) / 255.0;
	let a = f32((packed >> 24u) & 255u) / 255.0;
	return vec4<f32>(r, g, b, a);
}
`

func alignUniformBytes(src []byte) []byte {
	n := max(16, (len(src)+15)&^15)
	out := make([]byte, n)
	copy(out, src)
	return out
}

// RunShader compiles (or reuses a cached pipeline for) spec.WGSL and dispatches
// it into a GPU-resident RGBA8 TextureHandle with zero CPU readback.
func (g *GPURuntime) RunShader(ctx context.Context, producer string, spec GPUShaderSpec) (TextureHandle, error) {
	if err := ValidateGPUTextureDims(spec.Width, spec.Height); err != nil {
		return TextureHandle{}, err
	}
	mode := spec.Mode
	if mode == "" {
		mode = GPUShaderFragment
	}
	if mode != GPUShaderFragment && mode != GPUShaderCompute {
		return TextureHandle{}, fmt.Errorf("%w: unsupported shader mode %q", ErrInvalidValue, mode)
	}
	if len(spec.Uniforms) > MaxShaderUniformBytes {
		return TextureHandle{}, fmt.Errorf("%w: shader uniforms (%d B) exceed max %d B", ErrInvalidValue, len(spec.Uniforms), MaxShaderUniformBytes)
	}
	if err := ValidateWGSL(spec.WGSL); err != nil {
		return TextureHandle{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureInitLocked(ctx); err != nil {
		return TextureHandle{}, err
	}

	var chEntries [3]*gpuTextureEntry
	for i, ch := range spec.Channels {
		if ch.ID == 0 {
			continue
		}
		entry, err := g.lookupLocked(ch)
		if err != nil {
			return TextureHandle{}, err
		}
		chEntries[i] = entry
	}

	if g.activeMode == GPUBackendSoftware {
		dst := g.acquireSoftNRGBALocked(spec.Width, spec.Height)
		var softIn [3]*image.NRGBA
		for i, entry := range chEntries {
			if entry != nil {
				softIn[i] = entry.softImg
			}
		}
		if spec.SoftwareFallback != nil {
			if err := spec.SoftwareFallback(dst, softIn); err != nil {
				return TextureHandle{}, err
			}
		} else {
			fillSoftwareShaderFallback(dst, spec.WGSL, spec.Uniforms, softIn)
		}
		if mode == GPUShaderCompute {
			g.computePasses.Add(1)
		} else {
			g.renderPasses.Add(1)
		}
		return g.registerTextureLocked(producer, DefaultProducerRingDepth, spec.Width, spec.Height, "rgba8", true, nil, dst), nil
	}

	if g.shaderState.dummyTex == nil {
		blank := image.NewNRGBA(image.Rect(0, 0, 1, 1))
		dt, err := g.renderer.UploadTexture(blank, ntgpuimage.TextureOptions{})
		if err != nil {
			return TextureHandle{}, fmt.Errorf("nebula: allocate shader fallback texture: %w", err)
		}
		g.shaderState.dummyTex = dt
	}

	outTex, err := g.acquireRenderTargetLocked(spec.Width, spec.Height, "shader")
	if err != nil {
		return TextureHandle{}, err
	}

	uniBytes := alignUniformBytes(spec.Uniforms)
	var chTex [3]*ntgpuimage.Texture
	for i := range 3 {
		if chEntries[i] != nil && chEntries[i].gpuTex != nil {
			chTex[i] = chEntries[i].gpuTex
		} else {
			chTex[i] = g.shaderState.dummyTex
		}
	}

	if mode == GPUShaderFragment {
		fsEntry := spec.EntryPoint
		if fsEntry == "" {
			fsEntry = "fs_main"
		}
		vsEntry := spec.VertexEntryPoint
		if vsEntry == "" {
			vsEntry = "vs_main"
		}
		_, err = g.renderer.RenderToTexture(ctx, func(f *ntgpuimage.Frame) error {
			return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
				pipe, pErr := ensureUserFragmentShader(
					sub.Device,
					&g.shaderState,
					chTex[0].BindGroupLayout(),
					spec.WGSL,
					vsEntry,
					fsEntry,
					uint64(len(uniBytes)),
				)
				if pErr != nil {
					return pErr
				}
				if wErr := sub.Device.Queue().WriteBuffer(g.shaderState.fragUniBuf, 0, uniBytes); wErr != nil {
					return wErr
				}
				rpass, rErr := sub.Encoder.BeginRenderPass(&wgpu.RenderPassDescriptor{
					Label: "nebula gpu/shader fragment",
					ColorAttachments: []wgpu.RenderPassColorAttachment{{
						View:    sub.Color,
						LoadOp:  gputypes.LoadOpClear,
						StoreOp: gputypes.StoreOpStore,
					}},
				})
				if rErr != nil {
					return rErr
				}
				rpass.SetPipeline(pipe)
				rpass.SetBindGroup(0, g.shaderState.fragUniBind, nil)
				rpass.SetBindGroup(1, chTex[0].BindGroup(), nil)
				rpass.SetBindGroup(2, chTex[1].BindGroup(), nil)
				rpass.SetBindGroup(3, chTex[2].BindGroup(), nil)
				rpass.Draw(gputypes.DrawArgs{VertexCount: 6, InstanceCount: 1})
				return rpass.End()
			})
		})
		if err != nil {
			_ = outTex.Close()
			return TextureHandle{}, fmt.Errorf("nebula: GPU fragment shader failed: %w", err)
		}
		g.renderPasses.Add(1)
		return g.registerTextureLocked(producer, DefaultProducerRingDepth, spec.Width, spec.Height, "rgba8", true, outTex, nil), nil
	}

	csEntry := spec.EntryPoint
	if csEntry == "" {
		csEntry = "main"
	}
	wordsNeeded := spec.Width * spec.Height
	var dimsBytes [16]byte
	binary.LittleEndian.PutUint32(dimsBytes[0:4], uint32(spec.Width))
	binary.LittleEndian.PutUint32(dimsBytes[4:8], uint32(spec.Height))

	_, err = g.renderer.RenderToTexture(ctx, func(f *ntgpuimage.Frame) error {
		return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
			pipe, pErr := ensureUserComputeShader(
				sub.Device,
				&g.shaderState,
				spec.WGSL,
				csEntry,
				uint64(len(uniBytes)),
				wordsNeeded,
			)
			if pErr != nil {
				return pErr
			}
			if wErr := sub.Device.Queue().WriteBuffer(g.shaderState.compUniBuf, 0, uniBytes); wErr != nil {
				return wErr
			}
			if wErr := sub.Device.Queue().WriteBuffer(g.shaderState.resolveDimsBuf, 0, dimsBytes[:]); wErr != nil {
				return wErr
			}

			cpass, cErr := sub.Encoder.BeginComputePass(&wgpu.ComputePassDescriptor{Label: "nebula gpu/shader compute"})
			if cErr != nil {
				return cErr
			}
			cpass.SetPipeline(pipe)
			cpass.SetBindGroup(0, g.shaderState.compBind, nil)
			cpass.Dispatch(uint32((spec.Width+7)/8), uint32((spec.Height+7)/8), 1)
			if cErr := cpass.End(); cErr != nil {
				return cErr
			}

			rpass, rErr := sub.Encoder.BeginRenderPass(&wgpu.RenderPassDescriptor{
				Label: "nebula gpu/shader compute resolve",
				ColorAttachments: []wgpu.RenderPassColorAttachment{{
					View:    sub.Color,
					LoadOp:  gputypes.LoadOpClear,
					StoreOp: gputypes.StoreOpStore,
				}},
			})
			if rErr != nil {
				return rErr
			}
			rpass.SetPipeline(g.shaderState.resolvePipe)
			rpass.SetBindGroup(0, g.shaderState.resolveBind, nil)
			rpass.Draw(gputypes.DrawArgs{VertexCount: 6, InstanceCount: 1})
			return rpass.End()
		})
	})
	if err != nil {
		_ = outTex.Close()
		return TextureHandle{}, fmt.Errorf("nebula: GPU compute shader failed: %w", err)
	}
	g.computePasses.Add(1)
	return g.registerTextureLocked(producer, DefaultProducerRingDepth, spec.Width, spec.Height, "rgba8", true, outTex, nil), nil
}

func ensureUserFragmentShader(
	dev *wgpu.Device,
	s *wgpuShaderState,
	sampledLayout *wgpu.BindGroupLayout,
	wgslSrc, vsEntry, fsEntry string,
	uniSize uint64,
) (*wgpu.RenderPipeline, error) {
	var err error
	if s.fragPipeLayout == nil {
		s.fragUniLayout, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
			Label: "nebula shader frag uniform layout",
			Entries: []gputypes.BindGroupLayoutEntry{{
				Binding:    0,
				Visibility: wgpu.ShaderStageVertex | wgpu.ShaderStageFragment,
				Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeUniform},
			}},
		})
		if err != nil {
			return nil, err
		}
		s.fragPipeLayout, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
			BindGroupLayouts: []*wgpu.BindGroupLayout{
				s.fragUniLayout,
				sampledLayout,
				sampledLayout,
				sampledLayout,
			},
		})
		if err != nil {
			return nil, err
		}
	}

	if uniSize > s.fragUniCap || s.fragUniBuf == nil || s.fragUniBind == nil {
		if s.fragUniBind != nil {
			s.fragUniBind.Release()
			s.fragUniBind = nil
		}
		if s.fragUniBuf != nil {
			s.fragUniBuf.Release()
			s.fragUniBuf = nil
		}
		capBytes := max(uint64(256), uniSize)
		s.fragUniBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula shader frag uniforms",
			Size:  capBytes,
			Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst,
		})
		if err != nil {
			return nil, err
		}
		s.fragUniCap = capBytes
		s.fragUniBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
			Layout: s.fragUniLayout,
			Entries: []wgpu.BindGroupEntry{{
				Binding: 0,
				Buffer:  s.fragUniBuf,
				Size:    capBytes,
			}},
		})
		if err != nil {
			return nil, err
		}
	}

	// Note: if the bind group binds s.fragUniCap bytes while a shader declares a
	// smaller struct, WebGPU allows binding >= struct size!
	key := cachedShaderKey{
		mode:       GPUShaderFragment,
		hash:       sha256.Sum256([]byte(wgslSrc)),
		entryPoint: fsEntry,
		vsEntry:    vsEntry,
	}
	if s.cache == nil {
		s.cache = make(map[cachedShaderKey]*cachedUserShader)
	}
	s.useTick++
	if hit := s.cache[key]; hit != nil && hit.renderPipe != nil {
		hit.lastUsed = s.useTick
		return hit.renderPipe, nil
	}

	mod, err := dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		Label: "nebula user fragment shader",
		WGSL:  wgslSrc,
	})
	if err != nil {
		return nil, err
	}
	pipe, err := dev.CreateRenderPipeline(&wgpu.RenderPipelineDescriptor{
		Label:       "nebula user fragment pipeline",
		Layout:      s.fragPipeLayout,
		Vertex:      wgpu.VertexState{Module: mod, EntryPoint: vsEntry},
		Fragment:    &wgpu.FragmentState{Module: mod, EntryPoint: fsEntry, Targets: []gputypes.ColorTargetState{{Format: gputypes.TextureFormatRGBA8Unorm, WriteMask: gputypes.ColorWriteMaskAll}}},
		Primitive:   gputypes.PrimitiveState{Topology: gputypes.PrimitiveTopologyTriangleList, CullMode: gputypes.CullModeNone},
		Multisample: gputypes.DefaultMultisampleState(),
	})
	if err != nil {
		mod.Release()
		return nil, err
	}

	evictOldestShaderIfFull(s)
	s.cache[key] = &cachedUserShader{
		key:        key,
		module:     mod,
		renderPipe: pipe,
		lastUsed:   s.useTick,
	}
	return pipe, nil
}

func ensureUserComputeShader(
	dev *wgpu.Device,
	s *wgpuShaderState,
	wgslSrc, csEntry string,
	uniSize uint64,
	words int,
) (*wgpu.ComputePipeline, error) {
	var err error
	if s.compPipeLayout == nil {
		s.compLayout, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
			Label: "nebula user compute layout",
			Entries: []gputypes.BindGroupLayoutEntry{
				{
					Binding:    0,
					Visibility: wgpu.ShaderStageCompute,
					Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeUniform},
				},
				{
					Binding:    1,
					Visibility: wgpu.ShaderStageCompute,
					Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeStorage},
				},
			},
		})
		if err != nil {
			return nil, err
		}
		s.compPipeLayout, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
			BindGroupLayouts: []*wgpu.BindGroupLayout{s.compLayout},
		})
		if err != nil {
			return nil, err
		}

		s.resolveShader, err = dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
			Label: "nebula custom compute resolve",
			WGSL:  customComputeResolveWGSL,
		})
		if err != nil {
			return nil, err
		}
		s.resolveLayout, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
			Label: "nebula custom compute resolve layout",
			Entries: []gputypes.BindGroupLayoutEntry{
				{
					Binding:    0,
					Visibility: wgpu.ShaderStageFragment,
					Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeUniform},
				},
				{
					Binding:    1,
					Visibility: wgpu.ShaderStageFragment,
					Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeReadOnlyStorage},
				},
			},
		})
		if err != nil {
			return nil, err
		}
		s.resolvePipeLay, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
			BindGroupLayouts: []*wgpu.BindGroupLayout{s.resolveLayout},
		})
		if err != nil {
			return nil, err
		}
		s.resolvePipe, err = dev.CreateRenderPipeline(&wgpu.RenderPipelineDescriptor{
			Label:       "nebula custom compute resolve pipeline",
			Layout:      s.resolvePipeLay,
			Vertex:      wgpu.VertexState{Module: s.resolveShader, EntryPoint: "vs_main"},
			Fragment:    &wgpu.FragmentState{Module: s.resolveShader, EntryPoint: "fs_main", Targets: []gputypes.ColorTargetState{{Format: gputypes.TextureFormatRGBA8Unorm, WriteMask: gputypes.ColorWriteMaskAll}}},
			Primitive:   gputypes.PrimitiveState{Topology: gputypes.PrimitiveTopologyTriangleList, CullMode: gputypes.CullModeNone},
			Multisample: gputypes.DefaultMultisampleState(),
		})
		if err != nil {
			return nil, err
		}
		s.resolveDimsBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula custom compute resolve dims",
			Size:  16,
			Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst,
		})
		if err != nil {
			return nil, err
		}
	}

	rebind := false
	if uniSize > s.compUniCap || s.compUniBuf == nil {
		if s.compUniBuf != nil {
			s.compUniBuf.Release()
			s.compUniBuf = nil
		}
		capBytes := max(uint64(256), uniSize)
		s.compUniBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula user compute uniforms",
			Size:  capBytes,
			Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst,
		})
		if err != nil {
			return nil, err
		}
		s.compUniCap = capBytes
		rebind = true
	}

	if words > s.compWords || s.compStorageBuf == nil {
		if s.compStorageBuf != nil {
			s.compStorageBuf.Release()
			s.compStorageBuf = nil
		}
		bufBytes := uint64(max(16, words*4))
		s.compStorageBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula user compute pixel storage",
			Size:  bufBytes,
			Usage: wgpu.BufferUsageStorage,
		})
		if err != nil {
			return nil, err
		}
		s.compWords = words
		rebind = true
	}

	if rebind || s.compBind == nil || s.resolveBind == nil {
		if s.compBind != nil {
			s.compBind.Release()
			s.compBind = nil
		}
		if s.resolveBind != nil {
			s.resolveBind.Release()
			s.resolveBind = nil
		}
		pixBytes := uint64(max(16, s.compWords*4))
		s.compBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
			Layout: s.compLayout,
			Entries: []wgpu.BindGroupEntry{
				{Binding: 0, Buffer: s.compUniBuf, Size: s.compUniCap},
				{Binding: 1, Buffer: s.compStorageBuf, Size: pixBytes},
			},
		})
		if err != nil {
			return nil, err
		}
		s.resolveBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
			Layout: s.resolveLayout,
			Entries: []wgpu.BindGroupEntry{
				{Binding: 0, Buffer: s.resolveDimsBuf, Size: 16},
				{Binding: 1, Buffer: s.compStorageBuf, Size: pixBytes},
			},
		})
		if err != nil {
			return nil, err
		}
	}

	key := cachedShaderKey{
		mode:       GPUShaderCompute,
		hash:       sha256.Sum256([]byte(wgslSrc)),
		entryPoint: csEntry,
	}
	if s.cache == nil {
		s.cache = make(map[cachedShaderKey]*cachedUserShader)
	}
	s.useTick++
	if hit := s.cache[key]; hit != nil && hit.compPipe != nil {
		hit.lastUsed = s.useTick
		return hit.compPipe, nil
	}

	mod, err := dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		Label: "nebula user compute shader",
		WGSL:  wgslSrc,
	})
	if err != nil {
		return nil, err
	}
	pipe, err := dev.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{
		Label:      "nebula user compute pipeline",
		Layout:     s.compPipeLayout,
		Module:     mod,
		EntryPoint: csEntry,
	})
	if err != nil {
		mod.Release()
		return nil, err
	}

	evictOldestShaderIfFull(s)
	s.cache[key] = &cachedUserShader{
		key:      key,
		module:   mod,
		compPipe: pipe,
		lastUsed: s.useTick,
	}
	return pipe, nil
}

func evictOldestShaderIfFull(s *wgpuShaderState) {
	if len(s.cache) < maxCachedUserShaders {
		return
	}
	var (
		oldestKey cachedShaderKey
		oldestVal *cachedUserShader
	)
	for k, v := range s.cache {
		if oldestVal == nil || v.lastUsed < oldestVal.lastUsed {
			oldestKey = k
			oldestVal = v
		}
	}
	if oldestVal != nil {
		oldestVal.release()
		delete(s.cache, oldestKey)
	}
}

// fillSoftwareShaderFallback generates a deterministic procedural preview when
// no custom SoftwareFallback is supplied in software mode, hashing WGSL +
// uniforms + upstream channel pixels so downstream tests and headless runs stay
// deterministic and responsive to shader/uniform/channel changes.
func fillSoftwareShaderFallback(dst *image.NRGBA, wgslSrc string, uniforms []byte, inputs [3]*image.NRGBA) {
	sum := sha256.Sum256([]byte(wgslSrc))
	var t float32
	if len(uniforms) >= 4 {
		bits := binary.LittleEndian.Uint32(uniforms[0:4])
		t = float32FromBitsSafe(bits)
	}
	b := dst.Bounds()
	w, h := b.Dx(), b.Dy()
	seedR := int(sum[0])
	seedG := int(sum[1])
	seedB := int(sum[2])
	phase := int(t * 37.0)
	for y := range h {
		for x := range w {
			off := y*dst.Stride + x*4
			r := uint8((seedR + (x*255)/max(1, w) + phase) & 0xff)
			g := uint8((seedG + (y*255)/max(1, h) + phase/2) & 0xff)
			bl := uint8((seedB + ((x^y)*131)/max(1, w) - phase) & 0xff)
			if inputs[0] != nil {
				ib := inputs[0].Bounds()
				ix := ib.Min.X + (x*ib.Dx())/max(1, w)
				iy := ib.Min.Y + (y*ib.Dy())/max(1, h)
				ioff := (iy-inputs[0].Rect.Min.Y)*inputs[0].Stride + (ix-inputs[0].Rect.Min.X)*4
				r = uint8((int(r) + int(inputs[0].Pix[ioff])) / 2)
				g = uint8((int(g) + int(inputs[0].Pix[ioff+1])) / 2)
				bl = uint8((int(bl) + int(inputs[0].Pix[ioff+2])) / 2)
			}
			dst.Pix[off] = r
			dst.Pix[off+1] = g
			dst.Pix[off+2] = bl
			dst.Pix[off+3] = 255
		}
	}
}

func float32FromBitsSafe(bits uint32) float32 {
	// Guard against NaN/Inf bit patterns from arbitrary raw uniform bytes.
	exp := (bits >> 23) & 0xff
	if exp == 0xff {
		return 0
	}
	f := math.Float32frombits(bits)
	if f > 1e5 || f < -1e5 {
		return 0
	}
	return f
}
