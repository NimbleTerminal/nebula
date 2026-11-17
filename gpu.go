// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/gogpu/gputypes"
	"github.com/gogpu/wgpu"
	"nimbleterminal.dev/nt3d"
	"nimbleterminal.dev/ntgpuimage"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// GPU safety bounds for untrusted graph specifications and frame loops.
const (
	MaxGPUTextureDim         = 4096
	MaxGPUTexturePixels      = 4096 * 2160
	DefaultProducerRingDepth = 4
	DefaultBridgeRingDepth   = 16
	DefaultMaxGPUTextures    = 256
	defaultMaxPooledTextures = 32
)

// GPUStats reports live adapter telemetry, texture residency, and CPU<->GPU
// boundary transfer counts for an Engine's GPURuntime.
type GPUStats struct {
	Backend         GPUBackendMode `json:"backend"`
	AdapterName     string         `json:"adapter_name"`
	LiveTextures    int            `json:"live_textures"`
	CreatedTextures uint64         `json:"created_textures"`
	RetiredTextures uint64         `json:"retired_textures"`
	ReusedTextures  uint64         `json:"reused_textures"`
	ComputePasses   uint64         `json:"compute_passes"`
	RenderPasses    uint64         `json:"render_passes"`
	Uploads         uint64         `json:"uploads"`
	Downloads       uint64         `json:"downloads"`
	PreviewReads    uint64         `json:"preview_reads"`
}

// GPUComputeSpec configures a curated GPU compute kernel dispatch producing an
// RGBA8 GPU-resident texture.
type GPUComputeSpec struct {
	Kernel    string
	Palette   string
	Width     int
	Height    int
	Phase     float32
	Scale     float32
	DataCount int
	Values    [16]float32
}

// GPUFilterSpec configures a GPU post-processing pass reading one or two
// GPU-resident textures and writing a new GPU-resident RGBA8 texture without
// CPU readback.
type GPUFilterSpec struct {
	Effect    string
	Input     TextureHandle
	Aux       TextureHandle
	Strength  float32
	Threshold float32
	Phase     float32
}

// GPUScene3DSpec configures an offscreen 3D scene pass via nt3d into a
// GPU-resident RGBA8 texture, with optional zero-copy GPU albedo mapping.
type GPUScene3DSpec struct {
	LitFrame       nt3d.Frame
	UVFrame        *nt3d.Frame
	Albedo         TextureHandle
	AlbedoSoftware func(albedo *image.NRGBA) (nt3d.Frame, error)
}

// GPUHost provides capability-scoped GPU compute, shader, 3D rendering, and
// texture boundary services to a single instantiated node.
type GPUHost interface {
	// Authorized returns nil when both the node's declared capabilities and the
	// Engine's Policy grant "gpu", or ErrCapabilityDenied otherwise.
	Authorized() error

	// Stats snapshots the Engine's GPU telemetry counters (requires "gpu").
	Stats() (GPUStats, error)

	// RunCompute dispatches a curated GPU compute kernel into a new TextureHandle.
	RunCompute(ctx context.Context, outlet string, spec GPUComputeSpec) (TextureHandle, error)

	// RunFilter runs a GPU post-processing pass from spec.Input into a new TextureHandle.
	RunFilter(ctx context.Context, outlet string, spec GPUFilterSpec) (TextureHandle, error)

	// RenderScene3D renders an nt3d 3D scene into a new GPU-resident TextureHandle.
	RenderScene3D(ctx context.Context, outlet string, spec GPUScene3DSpec) (TextureHandle, error)

	// ValidateShader statically validates WGSL syntax, lowering, and types via naga.
	ValidateShader(wgsl string) error

	// RunShader compiles/caches and dispatches a custom WGSL fragment or compute
	// shader into a new GPU-resident TextureHandle.
	RunShader(ctx context.Context, outlet string, spec GPUShaderSpec) (TextureHandle, error)

	// UploadFrame uploads an immutable CPU Frame into a GPU-resident TextureHandle.
	UploadFrame(ctx context.Context, outlet string, frm *Frame) (TextureHandle, error)

	// ReadTexture downloads a GPU-resident TextureHandle into an immutable CPU Frame.
	ReadTexture(ctx context.Context, tex TextureHandle) (*Frame, error)
}

// ValidateGPUTextureDims enforces bounded GPU texture dimensions.
func ValidateGPUTextureDims(width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("%w: GPU texture dimensions %dx%d must be positive", ErrInvalidValue, width, height)
	}
	if width > MaxGPUTextureDim || height > MaxGPUTextureDim {
		return fmt.Errorf("%w: GPU texture dimensions %dx%d exceed max %d", ErrInvalidValue, width, height, MaxGPUTextureDim)
	}
	if int64(width)*int64(height) > MaxGPUTexturePixels {
		return fmt.Errorf("%w: GPU texture %dx%d exceeds max area %d pixels", ErrInvalidValue, width, height, MaxGPUTexturePixels)
	}
	return nil
}

type gpuTextureEntry struct {
	handle       TextureHandle
	producer     string
	renderTarget bool
	gpuTex       *ntgpuimage.Texture
	softImg      *image.NRGBA
}

type pooledGPUTexture struct {
	width        int
	height       int
	renderTarget bool
	gpuTex       *ntgpuimage.Texture
}

type wgpuComputeState struct {
	computeShader   *wgpu.ShaderModule
	computeLayout   *wgpu.BindGroupLayout
	computePipeLay  *wgpu.PipelineLayout
	computePipeline *wgpu.ComputePipeline

	resolveShader   *wgpu.ShaderModule
	resolveLayout   *wgpu.BindGroupLayout
	resolvePipeLay  *wgpu.PipelineLayout
	resolvePipeline *wgpu.RenderPipeline

	uniformBuf   *wgpu.Buffer
	storageBuf   *wgpu.Buffer
	storageWords int
	computeBind  *wgpu.BindGroup
	resolveBind  *wgpu.BindGroup
}

type wgpuFilterState struct {
	shader      *wgpu.ShaderModule
	uniformLay  *wgpu.BindGroupLayout
	pipeLayout  *wgpu.PipelineLayout
	pipeline    *wgpu.RenderPipeline
	uniformBuf  *wgpu.Buffer
	uniformBind *wgpu.BindGroup
}

type wgpuCompositeState struct {
	shader     *wgpu.ShaderModule
	pipeLayout *wgpu.PipelineLayout
	pipeline   *wgpu.RenderPipeline
	litScratch *ntgpuimage.Texture
	uvScratch  *ntgpuimage.Texture
	scratchW   int
	scratchH   int
}

// GPURuntime manages a shared WebGPU device (via ntgpuimage and nt3d) or
// deterministic CPU fallback, maintains bounded GPU-resident TextureHandles,
// and implements TextureBridge for coerced frame<->texture edges.
type GPURuntime struct {
	requestedMode GPUBackendMode

	mu            sync.Mutex
	initialized   bool
	closed        bool
	activeMode    GPUBackendMode
	adapterName   string
	renderer      *ntgpuimage.Renderer
	sceneSession  *nt3d.GPUSession
	uvSession     *nt3d.GPUSession
	softSceneRend nt3d.Renderer
	compState     wgpuComputeState
	filtState     wgpuFilterState
	uvCompState   wgpuCompositeState
	shaderState   wgpuShaderState

	textures      map[uint64]*gpuTextureEntry
	producerRings map[string][]uint64
	globalOrder   []uint64
	maxTextures   int
	texPool       []pooledGPUTexture
	softPool      []*image.NRGBA

	nextID          atomic.Uint64
	createdTextures atomic.Uint64
	retiredTextures atomic.Uint64
	reusedTextures  atomic.Uint64
	computePasses   atomic.Uint64
	renderPasses    atomic.Uint64
	uploads         atomic.Uint64
	downloads       atomic.Uint64
	previewReads    atomic.Uint64
}

// NewGPURuntime constructs an Engine-scoped GPU manager with lazy device
// initialization under mode ("auto", "wgpu", or "software").
func NewGPURuntime(mode GPUBackendMode) *GPURuntime {
	return &GPURuntime{
		requestedMode: mode.Effective(),
		textures:      make(map[uint64]*gpuTextureEntry),
		producerRings: make(map[string][]uint64),
		maxTextures:   DefaultMaxGPUTextures,
	}
}

func (g *GPURuntime) ensureInitLocked(ctx context.Context) error {
	if g.closed {
		return fmt.Errorf("%w: GPU runtime closed", ErrEngineStopped)
	}
	if g.initialized {
		return nil
	}

	mode := g.requestedMode.Effective()
	if mode == GPUBackendSoftware {
		g.activeMode = GPUBackendSoftware
		g.adapterName = "software-cpu"
		g.softSceneRend = nt3d.NewSoftwareRenderer()
		g.initialized = true
		return nil
	}

	r, err := ntgpuimage.New(ctx, ntgpuimage.Options{
		Width:           16,
		Height:          16,
		Label:           "nebula",
		PowerPreference: gputypes.PowerPreferenceHighPerformance,
	})
	if err != nil {
		if mode == GPUBackendWGPU {
			return fmt.Errorf("%w: %w", ErrGPUUnavailable, err)
		}
		// GPUBackendAuto transparently falls back to deterministic CPU software
		// execution when no WebGPU adapter is available (e.g., headless CI).
		g.activeMode = GPUBackendSoftware
		g.adapterName = "software-cpu"
		g.softSceneRend = nt3d.NewSoftwareRenderer()
		g.initialized = true
		return nil
	}

	info := r.AdapterInfo()
	if mode == GPUBackendAuto && info.DeviceType == gputypes.DeviceTypeCPU {
		// Reject CPU Vulkan emulators (such as Mesa llvmpipe/lavapipe on headless
		// Linux CI VMs) in auto mode and fall back to Nebula's deterministic pure-Go
		// software backend, matching nt3d's GPU setup policy.
		_ = r.Close()
		g.activeMode = GPUBackendSoftware
		g.adapterName = "software-cpu"
		g.softSceneRend = nt3d.NewSoftwareRenderer()
		g.initialized = true
		return nil
	}
	name := info.Name
	if name == "" {
		name = "wgpu-adapter"
	}
	g.renderer = r
	g.activeMode = GPUBackendWGPU
	g.adapterName = name
	g.initialized = true
	return nil
}

// Stats returns an atomic and lock-synchronized snapshot of GPU telemetry.
func (g *GPURuntime) Stats() GPUStats {
	g.mu.Lock()
	mode := g.activeMode
	adapter := g.adapterName
	live := len(g.textures)
	g.mu.Unlock()

	return GPUStats{
		Backend:         mode,
		AdapterName:     adapter,
		LiveTextures:    live,
		CreatedTextures: g.createdTextures.Load(),
		RetiredTextures: g.retiredTextures.Load(),
		ReusedTextures:  g.reusedTextures.Load(),
		ComputePasses:   g.computePasses.Load(),
		RenderPasses:    g.renderPasses.Load(),
		Uploads:         g.uploads.Load(),
		Downloads:       g.downloads.Load(),
		PreviewReads:    g.previewReads.Load(),
	}
}

// Close releases all retained GPU textures, WebGPU pipelines, nt3d sessions,
// and the underlying WebGPU device. Idempotent.
func (g *GPURuntime) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true

	// Release tracked textures in deterministic ID order.
	ids := make([]uint64, 0, len(g.textures))
	for id := range g.textures {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		entry := g.textures[id]
		if entry != nil && entry.gpuTex != nil {
			_ = entry.gpuTex.Close()
			entry.gpuTex = nil
		}
	}
	clear(g.textures)
	clear(g.producerRings)
	g.globalOrder = nil
	for i := range g.texPool {
		if g.texPool[i].gpuTex != nil {
			_ = g.texPool[i].gpuTex.Close()
			g.texPool[i].gpuTex = nil
		}
	}
	g.texPool = nil
	g.softPool = nil

	if g.uvCompState.litScratch != nil {
		_ = g.uvCompState.litScratch.Close()
		g.uvCompState.litScratch = nil
	}
	if g.uvCompState.uvScratch != nil {
		_ = g.uvCompState.uvScratch.Close()
		g.uvCompState.uvScratch = nil
	}
	if g.shaderState.dummyTex != nil {
		_ = g.shaderState.dummyTex.Close()
		g.shaderState.dummyTex = nil
	}

	r := g.renderer
	sceneSess := g.sceneSession
	uvSess := g.uvSession
	softRend := g.softSceneRend
	comp := g.compState
	filt := g.filtState
	uvComp := g.uvCompState
	shState := g.shaderState

	g.renderer = nil
	g.sceneSession = nil
	g.uvSession = nil
	g.softSceneRend = nil
	g.compState = wgpuComputeState{}
	g.filtState = wgpuFilterState{}
	g.uvCompState = wgpuCompositeState{}
	g.shaderState = wgpuShaderState{}
	g.mu.Unlock()

	if softRend != nil {
		_ = softRend.Close()
	}
	if r != nil {
		_ = r.Do(func(_ *wgpu.Device) error {
			releaseComputeState(&comp)
			releaseFilterState(&filt)
			releaseCompositeState(&uvComp)
			releaseShaderState(&shState)
			if uvSess != nil {
				_ = uvSess.Close()
			}
			if sceneSess != nil {
				_ = sceneSess.Close()
			}
			return nil
		})
		return r.Close()
	}
	return nil
}

func releaseComputeState(s *wgpuComputeState) {
	if s.computeBind != nil {
		s.computeBind.Release()
	}
	if s.resolveBind != nil {
		s.resolveBind.Release()
	}
	if s.storageBuf != nil {
		s.storageBuf.Release()
	}
	if s.uniformBuf != nil {
		s.uniformBuf.Release()
	}
	if s.computePipeline != nil {
		s.computePipeline.Release()
	}
	if s.computePipeLay != nil {
		s.computePipeLay.Release()
	}
	if s.computeLayout != nil {
		s.computeLayout.Release()
	}
	if s.computeShader != nil {
		s.computeShader.Release()
	}
	if s.resolvePipeline != nil {
		s.resolvePipeline.Release()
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
	*s = wgpuComputeState{}
}

func releaseFilterState(s *wgpuFilterState) {
	if s.uniformBind != nil {
		s.uniformBind.Release()
	}
	if s.uniformBuf != nil {
		s.uniformBuf.Release()
	}
	if s.pipeline != nil {
		s.pipeline.Release()
	}
	if s.pipeLayout != nil {
		s.pipeLayout.Release()
	}
	if s.uniformLay != nil {
		s.uniformLay.Release()
	}
	if s.shader != nil {
		s.shader.Release()
	}
	*s = wgpuFilterState{}
}

func releaseCompositeState(s *wgpuCompositeState) {
	if s.pipeline != nil {
		s.pipeline.Release()
	}
	if s.pipeLayout != nil {
		s.pipeLayout.Release()
	}
	if s.shader != nil {
		s.shader.Release()
	}
	*s = wgpuCompositeState{}
}

func (g *GPURuntime) registerTextureLocked(
	producer string,
	ringDepth int,
	width, height int,
	format string,
	renderTarget bool,
	gpuTex *ntgpuimage.Texture,
	softImg *image.NRGBA,
) TextureHandle {
	if format == "" {
		format = "rgba8"
	}
	if ringDepth <= 0 {
		ringDepth = DefaultProducerRingDepth
	}

	id := g.nextID.Add(1)
	h := TextureHandle{
		ID:     id,
		Width:  width,
		Height: height,
		Format: format,
	}
	entry := &gpuTextureEntry{
		handle:       h,
		producer:     producer,
		renderTarget: renderTarget,
		gpuTex:       gpuTex,
		softImg:      softImg,
	}
	g.textures[id] = entry
	g.globalOrder = append(g.globalOrder, id)
	g.createdTextures.Add(1)

	g.producerRings[producer] = append(g.producerRings[producer], id)
	for len(g.producerRings[producer]) > ringDepth {
		evictID := g.producerRings[producer][0]
		if _, ok := g.textures[evictID]; !ok {
			g.producerRings[producer] = slices.Delete(g.producerRings[producer], 0, 1)
			continue
		}
		g.retireTextureLocked(evictID)
	}

	for len(g.textures) > g.maxTextures && len(g.globalOrder) > 0 {
		evictID := g.globalOrder[0]
		if _, ok := g.textures[evictID]; !ok {
			g.globalOrder = slices.Delete(g.globalOrder, 0, 1)
			continue
		}
		g.retireTextureLocked(evictID)
	}
	return h
}

func (g *GPURuntime) retireTextureLocked(id uint64) {
	entry, ok := g.textures[id]
	if !ok {
		return
	}
	delete(g.textures, id)
	g.globalOrder = slices.DeleteFunc(g.globalOrder, func(x uint64) bool { return x == id })
	if ring, hasRing := g.producerRings[entry.producer]; hasRing {
		ring = slices.DeleteFunc(ring, func(x uint64) bool { return x == id })
		if len(ring) == 0 {
			delete(g.producerRings, entry.producer)
		} else {
			g.producerRings[entry.producer] = ring
		}
	}
	if entry.gpuTex != nil {
		if !g.closed && len(g.texPool) < defaultMaxPooledTextures {
			g.texPool = append(g.texPool, pooledGPUTexture{
				width:        entry.handle.Width,
				height:       entry.handle.Height,
				renderTarget: entry.renderTarget,
				gpuTex:       entry.gpuTex,
			})
		} else {
			_ = entry.gpuTex.Close()
		}
		entry.gpuTex = nil
	}
	if entry.softImg != nil {
		if !g.closed && len(g.softPool) < defaultMaxPooledTextures {
			g.softPool = append(g.softPool, entry.softImg)
		}
		entry.softImg = nil
	}
	g.retiredTextures.Add(1)
}

func (g *GPURuntime) popPooledGPUTextureLocked(width, height int, renderTarget bool) *ntgpuimage.Texture {
	for i := len(g.texPool) - 1; i >= 0; i-- {
		p := g.texPool[i]
		if p.width == width && p.height == height && p.renderTarget == renderTarget {
			g.texPool = slices.Delete(g.texPool, i, i+1)
			return p.gpuTex
		}
	}
	return nil
}

func (g *GPURuntime) acquireRenderTargetLocked(width, height int, label string) (*ntgpuimage.Texture, error) {
	if pooled := g.popPooledGPUTextureLocked(width, height, true); pooled != nil {
		g.reusedTextures.Add(1)
		return pooled, nil
	}
	tex, err := g.renderer.NewTexture(width, height, ntgpuimage.TextureOptions{
		RenderTarget: true,
	})
	if err != nil {
		return nil, fmt.Errorf("nebula: allocate %s target: %w", label, err)
	}
	return tex, nil
}

func (g *GPURuntime) acquireSoftNRGBALocked(width, height int) *image.NRGBA {
	for i := len(g.softPool) - 1; i >= 0; i-- {
		img := g.softPool[i]
		if img != nil && img.Rect.Min == (image.Point{}) && img.Rect.Dx() == width && img.Rect.Dy() == height && img.Stride == width*4 {
			g.softPool = slices.Delete(g.softPool, i, i+1)
			g.reusedTextures.Add(1)
			return img
		}
	}
	return image.NewNRGBA(image.Rect(0, 0, width, height))
}

func (g *GPURuntime) lookupLocked(h TextureHandle) (*gpuTextureEntry, error) {
	if h.ID == 0 {
		return nil, fmt.Errorf("%w: zero texture handle ID", ErrInvalidValue)
	}
	entry, ok := g.textures[h.ID]
	if !ok || entry == nil {
		return nil, fmt.Errorf("%w: texture handle %d is unknown or expired", ErrInvalidValue, h.ID)
	}
	return entry, nil
}

// UploadFrame implements TextureBridge, uploading a CPU *Frame into a
// GPU-resident TextureHandle on coerced frame->texture edges.
func (g *GPURuntime) UploadFrame(frm *Frame, targetFormat string) (TextureHandle, error) {
	if frm == nil {
		return TextureHandle{}, fmt.Errorf("%w: nil frame upload", ErrInvalidValue)
	}
	if targetFormat == "" {
		targetFormat = frm.Format()
	}
	if targetFormat == "" {
		targetFormat = "rgba8"
	}
	if targetFormat != "rgba8" {
		return TextureHandle{}, fmt.Errorf("%w: unsupported GPU texture format %q", ErrCoercionFailed, targetFormat)
	}
	if err := ValidateGPUTextureDims(frm.Width(), frm.Height()); err != nil {
		return TextureHandle{}, err
	}

	rgba := frm.RGBA()
	w, h := frm.Width(), frm.Height()

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureInitLocked(context.Background()); err != nil {
		return TextureHandle{}, err
	}

	g.uploads.Add(1)
	if g.activeMode == GPUBackendSoftware {
		nrgba := g.acquireSoftNRGBALocked(w, h)
		rgbaToNRGBAInto(nrgba, rgba)
		return g.registerTextureLocked("bridge:upload", DefaultBridgeRingDepth, w, h, "rgba8", false, nil, nrgba), nil
	}

	var uploadSrc image.Image
	if rgba.Opaque() && rgba.Stride == w*4 && rgba.Rect.Min == (image.Point{}) {
		uploadSrc = &image.NRGBA{
			Pix:    rgba.Pix,
			Stride: rgba.Stride,
			Rect:   rgba.Rect,
		}
	} else {
		uploadSrc = rgbaToNRGBA(rgba)
	}

	if pooled := g.popPooledGPUTextureLocked(w, h, false); pooled != nil {
		if err := pooled.Update(uploadSrc); err != nil {
			_ = pooled.Close()
			return TextureHandle{}, fmt.Errorf("nebula: GPU texture update failed: %w", err)
		}
		g.reusedTextures.Add(1)
		return g.registerTextureLocked("bridge:upload", DefaultBridgeRingDepth, w, h, "rgba8", false, pooled, nil), nil
	}

	tex, err := g.renderer.UploadTexture(uploadSrc, ntgpuimage.TextureOptions{})
	if err != nil {
		return TextureHandle{}, fmt.Errorf("nebula: GPU texture upload failed: %w", err)
	}
	return g.registerTextureLocked("bridge:upload", DefaultBridgeRingDepth, w, h, "rgba8", false, tex, nil), nil
}

// DownloadTexture implements TextureBridge, reading back a GPU-resident
// TextureHandle into an immutable CPU *Frame on coerced texture->frame edges.
func (g *GPURuntime) DownloadTexture(tex TextureHandle, targetFormat string) (*Frame, error) {
	if targetFormat != "" && targetFormat != "rgba8" {
		return nil, fmt.Errorf("%w: unsupported frame download format %q", ErrCoercionFailed, targetFormat)
	}
	return g.readTextureWithContext(context.Background(), tex)
}

func (g *GPURuntime) readTextureWithContext(ctx context.Context, tex TextureHandle) (*Frame, error) {
	nrgba, err := g.readNRGBAWithContext(ctx, tex)
	if err != nil {
		return nil, err
	}
	return NewRGBAFrame(nrgbaToRGBA(nrgba))
}

// ReadTexturePreview reads back a GPU-resident TextureHandle for non-intrusive
// Studio or inspector outlet taps without incrementing GPUStats.Downloads
// (recording GPUStats.PreviewReads instead). When maxWidth or maxHeight is
// positive and smaller than tex's native dimensions, the returned Frame is
// box-downscaled while preserving aspect ratio.
func (g *GPURuntime) ReadTexturePreview(ctx context.Context, tex TextureHandle, maxWidth, maxHeight int) (*Frame, error) {
	g.mu.Lock()
	entry, err := g.lookupLocked(tex)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	g.previewReads.Add(1)
	srcW, srcH := entry.handle.Width, entry.handle.Height
	dstW, dstH := fitPreviewDims(srcW, srcH, maxWidth, maxHeight)

	if g.activeMode == GPUBackendSoftware {
		if entry.softImg == nil {
			g.mu.Unlock()
			return nil, fmt.Errorf("%w: software texture %d missing backing pixels", ErrInvalidValue, tex.ID)
		}
		var rgba *image.RGBA
		if dstW == srcW && dstH == srcH {
			rgba = nrgbaToRGBA(entry.softImg)
		} else {
			rgba = downscaleNRGBAToRGBA(entry.softImg, dstW, dstH)
		}
		g.mu.Unlock()
		return NewRGBAFrame(rgba)
	}

	if entry.gpuTex == nil {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: GPU texture %d missing device allocation", ErrInvalidValue, tex.ID)
	}
	img, readErr := entry.gpuTex.ReadPixels(ctx)
	g.mu.Unlock()
	if readErr != nil {
		return nil, fmt.Errorf("nebula: GPU preview readback failed: %w", readErr)
	}
	if dstW == srcW && dstH == srcH {
		return NewRGBAFrame(nrgbaToRGBA(img))
	}
	return NewRGBAFrame(downscaleNRGBAToRGBA(img, dstW, dstH))
}

func fitPreviewDims(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return 1, 1
	}
	scale := 1.0
	if maxW > 0 && srcW > maxW {
		if s := float64(maxW) / float64(srcW); s < scale {
			scale = s
		}
	}
	if maxH > 0 && srcH > maxH {
		if s := float64(maxH) / float64(srcH); s < scale {
			scale = s
		}
	}
	if scale >= 1.0 {
		return srcW, srcH
	}
	dstW := max(1, int(math.Round(float64(srcW)*scale)))
	dstH := max(1, int(math.Round(float64(srcH)*scale)))
	return dstW, dstH
}

func downscaleNRGBAToRGBA(src *image.NRGBA, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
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
				rowOff := (b.Min.Y+sy-src.Rect.Min.Y)*src.Stride + (b.Min.X+sx0-src.Rect.Min.X)*4
				for sx := sx0; sx < sx1; sx++ {
					nr := uint64(src.Pix[rowOff])
					ng := uint64(src.Pix[rowOff+1])
					nb := uint64(src.Pix[rowOff+2])
					na := uint64(src.Pix[rowOff+3])
					// Premultiply before box-averaging into RGBA.
					rSum += (nr*na + 127) / 255
					gSum += (ng*na + 127) / 255
					bSum += (nb*na + 127) / 255
					aSum += na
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

func (g *GPURuntime) readNRGBAWithContext(ctx context.Context, tex TextureHandle) (*image.NRGBA, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	entry, err := g.lookupLocked(tex)
	if err != nil {
		return nil, err
	}
	g.downloads.Add(1)

	if g.activeMode == GPUBackendSoftware {
		if entry.softImg == nil {
			return nil, fmt.Errorf("%w: software texture %d missing backing pixels", ErrInvalidValue, tex.ID)
		}
		cp := make([]byte, len(entry.softImg.Pix))
		copy(cp, entry.softImg.Pix)
		return &image.NRGBA{
			Pix:    cp,
			Stride: entry.softImg.Stride,
			Rect:   image.Rect(0, 0, entry.handle.Width, entry.handle.Height),
		}, nil
	}

	if entry.gpuTex == nil {
		return nil, fmt.Errorf("%w: GPU texture %d missing device allocation", ErrInvalidValue, tex.ID)
	}
	img, err := entry.gpuTex.ReadPixels(ctx)
	if err != nil {
		return nil, fmt.Errorf("nebula: GPU texture readback failed: %w", err)
	}
	return img, nil
}

// RunCompute executes spec via a WebGPU @compute shader (or deterministic CPU
// fallback) and returns a GPU-resident TextureHandle without CPU readback.
func (g *GPURuntime) RunCompute(ctx context.Context, producer string, spec GPUComputeSpec) (TextureHandle, error) {
	if err := ValidateGPUTextureDims(spec.Width, spec.Height); err != nil {
		return TextureHandle{}, err
	}
	kernelID, err := computeKernelID(spec.Kernel)
	if err != nil {
		return TextureHandle{}, err
	}
	paletteID, err := computePaletteID(spec.Palette)
	if err != nil {
		return TextureHandle{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureInitLocked(ctx); err != nil {
		return TextureHandle{}, err
	}

	if g.activeMode == GPUBackendSoftware {
		dst := g.acquireSoftNRGBALocked(spec.Width, spec.Height)
		img := evalComputeSoftwareInto(dst, spec, kernelID, paletteID)
		g.computePasses.Add(1)
		return g.registerTextureLocked(producer, DefaultProducerRingDepth, spec.Width, spec.Height, "rgba8", true, nil, img), nil
	}

	outTex, err := g.acquireRenderTargetLocked(spec.Width, spec.Height, "compute")
	if err != nil {
		return TextureHandle{}, err
	}

	uniformBytes := encodeComputeUniforms(spec, kernelID, paletteID)
	wordsNeeded := spec.Width * spec.Height

	_, err = g.renderer.RenderToTexture(ctx, func(f *ntgpuimage.Frame) error {
		return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
			if err := ensureWGPUComputeState(sub.Device, &g.compState, wordsNeeded); err != nil {
				return err
			}
			if err := sub.Device.Queue().WriteBuffer(g.compState.uniformBuf, 0, uniformBytes[:]); err != nil {
				return err
			}

			cpass, err := sub.Encoder.BeginComputePass(&wgpu.ComputePassDescriptor{Label: "nebula gpu/compute"})
			if err != nil {
				return err
			}
			cpass.SetPipeline(g.compState.computePipeline)
			cpass.SetBindGroup(0, g.compState.computeBind, nil)
			cpass.Dispatch(uint32((spec.Width+7)/8), uint32((spec.Height+7)/8), 1)
			if err := cpass.End(); err != nil {
				return err
			}

			rpass, err := sub.Encoder.BeginRenderPass(&wgpu.RenderPassDescriptor{
				Label: "nebula gpu/compute resolve",
				ColorAttachments: []wgpu.RenderPassColorAttachment{{
					View:    sub.Color,
					LoadOp:  gputypes.LoadOpClear,
					StoreOp: gputypes.StoreOpStore,
				}},
			})
			if err != nil {
				return err
			}
			rpass.SetPipeline(g.compState.resolvePipeline)
			rpass.SetBindGroup(0, g.compState.resolveBind, nil)
			rpass.Draw(gputypes.DrawArgs{VertexCount: 6, InstanceCount: 1})
			return rpass.End()
		})
	})
	if err != nil {
		_ = outTex.Close()
		return TextureHandle{}, fmt.Errorf("nebula: GPU compute execution failed: %w", err)
	}

	g.computePasses.Add(1)
	return g.registerTextureLocked(producer, DefaultProducerRingDepth, spec.Width, spec.Height, "rgba8", true, outTex, nil), nil
}

// RunFilter executes a WGSL fragment post-processing shader over spec.Input
// (and optional spec.Aux) into a new GPU-resident TextureHandle with zero CPU
// readback.
func (g *GPURuntime) RunFilter(ctx context.Context, producer string, spec GPUFilterSpec) (TextureHandle, error) {
	effectID, err := filterEffectID(spec.Effect)
	if err != nil {
		return TextureHandle{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureInitLocked(ctx); err != nil {
		return TextureHandle{}, err
	}

	srcEntry, err := g.lookupLocked(spec.Input)
	if err != nil {
		return TextureHandle{}, err
	}
	var auxEntry *gpuTextureEntry
	if spec.Aux.ID != 0 {
		auxEntry, err = g.lookupLocked(spec.Aux)
		if err != nil {
			return TextureHandle{}, err
		}
	}

	w, h := srcEntry.handle.Width, srcEntry.handle.Height
	if err := ValidateGPUTextureDims(w, h); err != nil {
		return TextureHandle{}, err
	}

	if g.activeMode == GPUBackendSoftware {
		var auxImg *image.NRGBA
		if auxEntry != nil {
			auxImg = auxEntry.softImg
		}
		dst := g.acquireSoftNRGBALocked(w, h)
		outImg := evalFilterSoftwareInto(dst, srcEntry.softImg, auxImg, effectID, spec.Strength, spec.Threshold, spec.Phase)
		g.renderPasses.Add(1)
		return g.registerTextureLocked(producer, DefaultProducerRingDepth, w, h, "rgba8", true, nil, outImg), nil
	}

	outTex, err := g.acquireRenderTargetLocked(w, h, "filter")
	if err != nil {
		return TextureHandle{}, err
	}

	srcTex := srcEntry.gpuTex
	auxTex := srcTex
	hasAux := float32(0.0)
	if auxEntry != nil && auxEntry.gpuTex != nil {
		auxTex = auxEntry.gpuTex
		hasAux = 1.0
	}
	uniformBytes := encodeFilterUniforms(w, h, effectID, spec.Strength, spec.Threshold, hasAux, spec.Phase)

	_, err = g.renderer.RenderToTexture(ctx, func(f *ntgpuimage.Frame) error {
		return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
			if err := ensureWGPUFilterState(sub.Device, &g.filtState, srcTex.BindGroupLayout()); err != nil {
				return err
			}
			if err := sub.Device.Queue().WriteBuffer(g.filtState.uniformBuf, 0, uniformBytes[:]); err != nil {
				return err
			}
			rpass, err := sub.Encoder.BeginRenderPass(&wgpu.RenderPassDescriptor{
				Label: "nebula gpu/filter",
				ColorAttachments: []wgpu.RenderPassColorAttachment{{
					View:    sub.Color,
					LoadOp:  gputypes.LoadOpClear,
					StoreOp: gputypes.StoreOpStore,
				}},
			})
			if err != nil {
				return err
			}
			rpass.SetPipeline(g.filtState.pipeline)
			rpass.SetBindGroup(0, srcTex.BindGroup(), nil)
			rpass.SetBindGroup(1, auxTex.BindGroup(), nil)
			rpass.SetBindGroup(2, g.filtState.uniformBind, nil)
			rpass.Draw(gputypes.DrawArgs{VertexCount: 6, InstanceCount: 1})
			return rpass.End()
		})
	})
	if err != nil {
		_ = outTex.Close()
		return TextureHandle{}, fmt.Errorf("nebula: GPU filter execution failed: %w", err)
	}

	g.renderPasses.Add(1)
	return g.registerTextureLocked(producer, DefaultProducerRingDepth, w, h, "rgba8", true, outTex, nil), nil
}

// RenderScene3D renders an nt3d 3D scene into a GPU-resident TextureHandle,
// optionally compositing an upstream GPU-resident Albedo TextureHandle onto the
// lit 3D mesh with zero CPU readback.
func (g *GPURuntime) RenderScene3D(ctx context.Context, producer string, spec GPUScene3DSpec) (TextureHandle, error) {
	w, h := spec.LitFrame.Width, spec.LitFrame.Height
	if err := ValidateGPUTextureDims(w, h); err != nil {
		return TextureHandle{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureInitLocked(ctx); err != nil {
		return TextureHandle{}, err
	}

	var albedoEntry *gpuTextureEntry
	if spec.Albedo.ID != 0 {
		var err error
		albedoEntry, err = g.lookupLocked(spec.Albedo)
		if err != nil {
			return TextureHandle{}, err
		}
	}

	if g.activeMode == GPUBackendSoftware {
		frameToRender := spec.LitFrame
		if albedoEntry != nil && albedoEntry.softImg != nil && spec.AlbedoSoftware != nil {
			var err error
			frameToRender, err = spec.AlbedoSoftware(albedoEntry.softImg)
			if err != nil {
				return TextureHandle{}, err
			}
		}
		if g.softSceneRend == nil {
			g.softSceneRend = nt3d.NewSoftwareRenderer()
		}
		rendered, err := g.softSceneRend.Render(frameToRender)
		if err != nil {
			return TextureHandle{}, fmt.Errorf("nebula: software 3D render failed: %w", err)
		}
		dst := g.acquireSoftNRGBALocked(w, h)
		imageToNRGBAInto(dst, rendered)
		g.renderPasses.Add(1)
		return g.registerTextureLocked(producer, DefaultProducerRingDepth, w, h, "rgba8", true, nil, dst), nil
	}

	outTex, err := g.acquireRenderTargetLocked(w, h, "scene3d")
	if err != nil {
		return TextureHandle{}, err
	}

	useAlbedo := albedoEntry != nil && albedoEntry.gpuTex != nil && spec.UVFrame != nil
	if useAlbedo {
		if g.uvCompState.litScratch == nil || g.uvCompState.scratchW != w || g.uvCompState.scratchH != h {
			if g.uvCompState.litScratch != nil {
				_ = g.uvCompState.litScratch.Close()
				g.uvCompState.litScratch = nil
			}
			if g.uvCompState.uvScratch != nil {
				_ = g.uvCompState.uvScratch.Close()
				g.uvCompState.uvScratch = nil
			}
			litScratch, sErr := g.renderer.NewTexture(w, h, ntgpuimage.TextureOptions{RenderTarget: true})
			if sErr != nil {
				_ = outTex.Close()
				return TextureHandle{}, fmt.Errorf("nebula: allocate scene3d lit scratch: %w", sErr)
			}
			uvScratch, sErr := g.renderer.NewTexture(w, h, ntgpuimage.TextureOptions{RenderTarget: true, Float16: true})
			if sErr != nil {
				_ = litScratch.Close()
				_ = outTex.Close()
				return TextureHandle{}, fmt.Errorf("nebula: allocate scene3d uv scratch: %w", sErr)
			}
			g.uvCompState.litScratch = litScratch
			g.uvCompState.uvScratch = uvScratch
			g.uvCompState.scratchW = w
			g.uvCompState.scratchH = h
		}
	}

	_, err = g.renderer.RenderToTexture(ctx, func(f *ntgpuimage.Frame) error {
		if g.sceneSession == nil {
			sess, sErr := nt3d.NewGPUSession(f.Device)
			if sErr != nil {
				return sErr
			}
			g.sceneSession = sess
		}

		if !useAlbedo {
			return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
				return g.sceneSession.Encode(spec.LitFrame, sub.Encoder, nt3d.GPUTarget{
					Color:  sub.Color,
					Format: gputypes.TextureFormatRGBA8Unorm,
					Width:  sub.Width,
					Height: sub.Height,
				})
			})
		}

		if g.uvSession == nil {
			uvSess, sErr := g.sceneSession.NewView()
			if sErr != nil {
				return sErr
			}
			g.uvSession = uvSess
		}

		litScratch := g.uvCompState.litScratch
		uvScratch := g.uvCompState.uvScratch
		albedoTex := albedoEntry.gpuTex

		if err := f.RenderTo(litScratch, func(sub *ntgpuimage.Frame) error {
			return g.sceneSession.Encode(spec.LitFrame, sub.Encoder, nt3d.GPUTarget{
				Color:  sub.Color,
				Format: gputypes.TextureFormatRGBA8Unorm,
				Width:  sub.Width,
				Height: sub.Height,
			})
		}); err != nil {
			return err
		}

		if err := f.RenderTo(uvScratch, func(sub *ntgpuimage.Frame) error {
			return g.uvSession.Encode(*spec.UVFrame, sub.Encoder, nt3d.GPUTarget{
				Color:  sub.Color,
				Format: gputypes.TextureFormatRGBA16Float,
				Width:  sub.Width,
				Height: sub.Height,
			})
		}); err != nil {
			return err
		}

		return f.RenderTo(outTex, func(sub *ntgpuimage.Frame) error {
			if err := ensureWGPUCompositeState(sub.Device, &g.uvCompState, litScratch.BindGroupLayout()); err != nil {
				return err
			}
			rpass, err := sub.Encoder.BeginRenderPass(&wgpu.RenderPassDescriptor{
				Label: "nebula gpu/scene3d uv-albedo composite",
				ColorAttachments: []wgpu.RenderPassColorAttachment{{
					View:    sub.Color,
					LoadOp:  gputypes.LoadOpClear,
					StoreOp: gputypes.StoreOpStore,
				}},
			})
			if err != nil {
				return err
			}
			rpass.SetPipeline(g.uvCompState.pipeline)
			rpass.SetBindGroup(0, litScratch.BindGroup(), nil)
			rpass.SetBindGroup(1, uvScratch.BindGroup(), nil)
			rpass.SetBindGroup(2, albedoTex.BindGroup(), nil)
			rpass.Draw(gputypes.DrawArgs{VertexCount: 6, InstanceCount: 1})
			return rpass.End()
		})
	})
	if err != nil {
		_ = outTex.Close()
		return TextureHandle{}, fmt.Errorf("nebula: GPU scene3d execution failed: %w", err)
	}

	g.renderPasses.Add(1)
	return g.registerTextureLocked(producer, DefaultProducerRingDepth, w, h, "rgba8", true, outTex, nil), nil
}

// scopedGPUHost binds a single node's declared capabilities and the Engine's
// Policy to the shared GPURuntime so nodes without "gpu" fail closed.
type scopedGPUHost struct {
	nodeID  string
	allowed bool
	runtime *GPURuntime
}

func newScopedGPUHost(nodeID string, nodeCaps []nodegraph.Capability, policy Policy, rt *GPURuntime) *scopedGPUHost {
	gpuCap := nodegraph.Capability{Kind: "gpu"}
	nodeDeclaresGPU := false
	for _, c := range nodeCaps {
		if c.Valid() && c.Covers(gpuCap) {
			nodeDeclaresGPU = true
			break
		}
	}
	allowed := nodeDeclaresGPU && policy.Allows(gpuCap) && rt != nil
	return &scopedGPUHost{
		nodeID:  nodeID,
		allowed: allowed,
		runtime: rt,
	}
}

func (h *scopedGPUHost) Authorized() error {
	if h == nil || !h.allowed || h.runtime == nil {
		return fmt.Errorf("node %q: %w: \"gpu\"", h.nodeName(), ErrCapabilityDenied)
	}
	return nil
}

func (h *scopedGPUHost) nodeName() string {
	if h == nil {
		return ""
	}
	return h.nodeID
}

func (h *scopedGPUHost) producerKey(outlet string) string {
	if outlet == "" {
		outlet = "out"
	}
	return "node:" + h.nodeID + ":" + outlet
}

func (h *scopedGPUHost) Stats() (GPUStats, error) {
	if err := h.Authorized(); err != nil {
		return GPUStats{}, err
	}
	return h.runtime.Stats(), nil
}

func (h *scopedGPUHost) RunCompute(ctx context.Context, outlet string, spec GPUComputeSpec) (TextureHandle, error) {
	if err := h.Authorized(); err != nil {
		return TextureHandle{}, err
	}
	return h.runtime.RunCompute(ctx, h.producerKey(outlet), spec)
}

func (h *scopedGPUHost) RunFilter(ctx context.Context, outlet string, spec GPUFilterSpec) (TextureHandle, error) {
	if err := h.Authorized(); err != nil {
		return TextureHandle{}, err
	}
	return h.runtime.RunFilter(ctx, h.producerKey(outlet), spec)
}

func (h *scopedGPUHost) RenderScene3D(ctx context.Context, outlet string, spec GPUScene3DSpec) (TextureHandle, error) {
	if err := h.Authorized(); err != nil {
		return TextureHandle{}, err
	}
	return h.runtime.RenderScene3D(ctx, h.producerKey(outlet), spec)
}

func (h *scopedGPUHost) ValidateShader(wgsl string) error {
	if err := h.Authorized(); err != nil {
		return err
	}
	return ValidateWGSL(wgsl)
}

func (h *scopedGPUHost) RunShader(ctx context.Context, outlet string, spec GPUShaderSpec) (TextureHandle, error) {
	if err := h.Authorized(); err != nil {
		return TextureHandle{}, err
	}
	return h.runtime.RunShader(ctx, h.producerKey(outlet), spec)
}

func (h *scopedGPUHost) UploadFrame(_ context.Context, _ string, frm *Frame) (TextureHandle, error) {
	if err := h.Authorized(); err != nil {
		return TextureHandle{}, err
	}
	return h.runtime.UploadFrame(frm, "rgba8")
}

func (h *scopedGPUHost) ReadTexture(ctx context.Context, tex TextureHandle) (*Frame, error) {
	if err := h.Authorized(); err != nil {
		return nil, err
	}
	return h.runtime.readTextureWithContext(ctx, tex)
}

// -----------------------------------------------------------------------------
// Curated WGSL Shaders & Pipeline Constructors
// -----------------------------------------------------------------------------

const computeWGSL = `
struct ComputeUniforms {
	dims: vec4<u32>,
	params: vec4<f32>,
	data0: vec4<f32>,
	data1: vec4<f32>,
	data2: vec4<f32>,
	data3: vec4<f32>,
};

@group(0) @binding(0) var<uniform> u: ComputeUniforms;
@group(0) @binding(1) var<storage, read_write> pixels: array<u32>;

fn hash2(p: vec2<f32>) -> vec2<f32> {
	let q = vec2<f32>(
		dot(p, vec2<f32>(127.1, 311.7)),
		dot(p, vec2<f32>(269.5, 183.3))
	);
	return fract(sin(q) * 43758.5453);
}

fn dataValue(idx: u32) -> f32 {
	let i = idx & 15u;
	let grp = i / 4u;
	let lane = i & 3u;
	var v = u.data0;
	if grp == 1u { v = u.data1; }
	else if grp == 2u { v = u.data2; }
	else if grp == 3u { v = u.data3; }
	if lane == 0u { return v.x; }
	if lane == 1u { return v.y; }
	if lane == 2u { return v.z; }
	return v.w;
}

fn paletteColor(t_raw: f32, pal: u32) -> vec3<f32> {
	let t = clamp(t_raw, 0.0, 1.0);
	if pal == 1u {
		// amber
		return clamp(vec3<f32>(
			0.08 + 1.05 * pow(t, 0.75),
			0.04 + 0.72 * pow(t, 1.35),
			0.02 + 0.35 * pow(t, 2.4)
		), vec3<f32>(0.0), vec3<f32>(1.0));
	}
	if pal == 2u {
		// viridis-inspired
		return clamp(vec3<f32>(
			0.267 + t * (0.004 + t * (1.78 - 1.06 * t)),
			0.005 + t * (1.02 - 0.12 * t),
			0.329 + t * (0.95 - 1.12 * t * t)
		), vec3<f32>(0.0), vec3<f32>(1.0));
	}
	if pal == 3u {
		// mono
		return vec3<f32>(t, t, t);
	}
	// nebula (deep indigo -> electric cyan -> magenta/gold)
	let r = 0.09 + 0.68 * pow(t, 1.45) + 0.22 * sin(6.2831853 * (t * 0.85 + 0.05));
	let g = 0.07 + 0.78 * pow(t, 0.95) * (0.65 + 0.35 * cos(6.2831853 * (t * 0.7 - 0.2)));
	let b = 0.24 + 0.74 * sin(1.5707963 * clamp(t * 1.15, 0.0, 1.0));
	return clamp(vec3<f32>(r, g, b), vec3<f32>(0.0), vec3<f32>(1.0));
}

@compute @workgroup_size(8, 8, 1)
fn cs_main(@builtin(global_invocation_id) gid: vec3<u32>) {
	if gid.x >= u.dims.x || gid.y >= u.dims.y {
		return;
	}
	let wf = max(1.0, f32(u.dims.x));
	let hf = max(1.0, f32(u.dims.y));
	let uv = (vec2<f32>(f32(gid.x) + 0.5, f32(gid.y) + 0.5)) / vec2<f32>(wf, hf);
	let aspect = wf / hf;
	let p = vec2<f32>((uv.x - 0.5) * aspect, uv.y - 0.5) * u.params.y;
	let phase = u.params.x;
	let kernel = u.dims.z;

	var val = 0.5;
	if kernel == 0u {
		// plasma
		let v1 = sin(p.x * 2.4 + phase);
		let v2 = sin(p.y * 2.7 - phase * 0.8);
		let v3 = sin((p.x + p.y) * 1.9 + phase * 0.6);
		let v4 = cos(length(p) * 3.4 - phase * 1.3);
		val = 0.5 + 0.125 * (v1 + v2 + v3 + v4);
	} else if kernel == 1u {
		// waves
		let r1 = length(p - vec2<f32>(0.35 * cos(phase * 0.7), 0.35 * sin(phase * 0.7)));
		let r2 = length(p + vec2<f32>(0.4 * sin(phase * 0.5), 0.3 * cos(phase * 0.9)));
		val = 0.5 + 0.25 * sin(r1 * 8.0 - phase * 2.2) + 0.25 * cos(r2 * 6.5 - phase * 1.7);
	} else if kernel == 2u {
		// cellular Voronoi distance field
		let st = uv * max(1.0, u.params.y);
		let ist = floor(st);
		let fst = fract(st);
		var minDist = 2.0;
		for (var j: i32 = -1; j <= 1; j = j + 1) {
			for (var i: i32 = -1; i <= 1; i = i + 1) {
				let neighbor = vec2<f32>(f32(i), f32(j));
				let h = hash2(ist + neighbor);
				let pt = 0.5 + 0.42 * sin(phase + 6.2831853 * h);
				let diff = neighbor + pt - fst;
				minDist = min(minDist, length(diff));
			}
		}
		val = 1.0 - clamp(minDist * 1.1, 0.0, 1.0);
	} else if kernel == 3u {
		// mandelbrot zoom / orbit trap
		let c = vec2<f32>(p.x * 0.55 - 0.55, p.y * 0.55);
		var z = vec2<f32>(0.0, 0.0);
		var it: u32 = 0u;
		let maxIt: u32 = 40u;
		for (var k: u32 = 0u; k < maxIt; k = k + 1u) {
			let zx = z.x * z.x - z.y * z.y + c.x;
			let zy = 2.0 * z.x * z.y + c.y;
			z = vec2<f32>(zx, zy);
			if dot(z, z) > 16.0 {
				break;
			}
			it = k + 1u;
		}
		if it >= maxIt {
			val = 0.05;
		} else {
			val = fract(f32(it) / f32(maxIt) + phase * 0.05);
		}
	} else {
		// heatmap driven by up to 16 data values + wave carrier
		let count = max(1u, min(16u, u32(max(1.0, u.params.z))));
		let slotF = uv.x * f32(count);
		let idx0 = min(count - 1u, u32(floor(slotF)));
		let idx1 = min(count - 1u, idx0 + 1u);
		let fracX = fract(slotF);
		let bar = mix(dataValue(idx0), dataValue(idx1), fracX);
		let wave = 0.06 * sin(uv.x * 18.849556 + phase * 1.5);
		let heightLine = 1.0 - uv.y;
		let glow = clamp(1.0 - abs(heightLine - clamp(bar + wave, 0.05, 0.95)) * 4.5, 0.0, 1.0);
		let fill = select(0.12, 0.55 * bar, heightLine <= bar + wave);
		val = clamp(fill + 0.65 * glow, 0.0, 1.0);
	}

	let col = paletteColor(val, u.dims.w);
	let r = u32(clamp(round(col.r * 255.0), 0.0, 255.0));
	let g = u32(clamp(round(col.g * 255.0), 0.0, 255.0));
	let b = u32(clamp(round(col.b * 255.0), 0.0, 255.0));
	pixels[gid.y * u.dims.x + gid.x] = r | (g << 8u) | (b << 16u) | (255u << 24u);
}
`

const computeResolveWGSL = `
struct ComputeUniforms {
	dims: vec4<u32>,
	params: vec4<f32>,
	data0: vec4<f32>,
	data1: vec4<f32>,
	data2: vec4<f32>,
	data3: vec4<f32>,
};

@group(0) @binding(0) var<uniform> u: ComputeUniforms;
@group(0) @binding(1) var<storage, read> pixels: array<u32>;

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

const filterWGSL = `
struct FilterUniforms {
	texel: vec4<f32>,
	params: vec4<f32>,
	extra: vec4<f32>,
};

@group(0) @binding(0) var srcTex: texture_2d<f32>;
@group(0) @binding(1) var srcSamp: sampler;
@group(1) @binding(0) var auxTex: texture_2d<f32>;
@group(1) @binding(1) var auxSamp: sampler;
@group(2) @binding(0) var<uniform> u: FilterUniforms;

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

fn luma(c: vec3<f32>) -> f32 {
	return dot(c, vec3<f32>(0.2126, 0.7152, 0.0722));
}

fn sampleSrc(uv: vec2<f32>) -> vec4<f32> {
	return textureSampleLevel(srcTex, srcSamp, clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
}

fn sampleAux(uv: vec2<f32>) -> vec4<f32> {
	return textureSampleLevel(auxTex, auxSamp, clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
}

@fragment
fn fs_main(in: VSOut) -> @location(0) vec4<f32> {
	let uv = in.uv;
	let tx = u.texel.xy;
	let effect = u32(round(u.params.x));
	let strength = u.params.y;
	let threshold = u.params.z;
	let hasAux = u.params.w;
	let phase = u.extra.x;
	let base = sampleSrc(uv);

	if effect == 0u {
		// bloom
		var glow = vec3<f32>(0.0);
		let offsets = array<vec2<f32>, 9>(
			vec2<f32>(-2.0, -2.0), vec2<f32>(0.0, -2.0), vec2<f32>(2.0, -2.0),
			vec2<f32>(-2.0, 0.0),  vec2<f32>(0.0, 0.0),  vec2<f32>(2.0, 0.0),
			vec2<f32>(-2.0, 2.0),  vec2<f32>(0.0, 2.0),  vec2<f32>(2.0, 2.0)
		);
		for (var k: u32 = 0u; k < 9u; k = k + 1u) {
			let s = sampleSrc(uv + offsets[k] * tx).rgb;
			let bright = max(0.0, luma(s) - threshold);
			glow = glow + s * (bright / max(0.05, 1.0 - threshold));
		}
		glow = glow / 9.0;
		return vec4<f32>(clamp(base.rgb + glow * strength, vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 1u {
		// sobel neon edge
		let tl = luma(sampleSrc(uv + vec2<f32>(-tx.x, -tx.y)).rgb);
		let tc = luma(sampleSrc(uv + vec2<f32>(0.0, -tx.y)).rgb);
		let tr = luma(sampleSrc(uv + vec2<f32>(tx.x, -tx.y)).rgb);
		let ml = luma(sampleSrc(uv + vec2<f32>(-tx.x, 0.0)).rgb);
		let mr = luma(sampleSrc(uv + vec2<f32>(tx.x, 0.0)).rgb);
		let bl = luma(sampleSrc(uv + vec2<f32>(-tx.x, tx.y)).rgb);
		let bc = luma(sampleSrc(uv + vec2<f32>(0.0, tx.y)).rgb);
		let br = luma(sampleSrc(uv + vec2<f32>(tx.x, tx.y)).rgb);
		let gx = -tl - 2.0 * ml - bl + tr + 2.0 * mr + br;
		let gy = -tl - 2.0 * tc - tr + bl + 2.0 * bc + br;
		let mag = clamp(length(vec2<f32>(gx, gy)) * (1.0 + strength), 0.0, 1.0);
		let edgeMask = select(0.0, mag, mag >= threshold * 0.5);
		let neon = vec3<f32>(0.22 * edgeMask, 0.92 * edgeMask, 1.0 * edgeMask);
		let mixed = mix(base.rgb, base.rgb * 0.25 + neon, clamp(strength, 0.0, 1.0));
		return vec4<f32>(clamp(mixed, vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 2u {
		// crt chromatic shift + scanlines
		let shift = tx.x * 1.8 * strength;
		let r = sampleSrc(uv + vec2<f32>(shift, 0.0)).r;
		let g = base.g;
		let b = sampleSrc(uv - vec2<f32>(shift, 0.0)).b;
		let scan = 1.0 - 0.18 * clamp(strength, 0.0, 1.5) * (0.5 + 0.5 * sin(uv.y * u.texel.w * 3.14159265));
		return vec4<f32>(clamp(vec3<f32>(r, g, b) * scan, vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 3u {
		// ACES filmic tonemap
		let x = base.rgb * (0.6 + 0.8 * strength);
		let mapped = clamp((x * (2.51 * x + vec3<f32>(0.03))) / (x * (2.43 * x + vec3<f32>(0.59)) + vec3<f32>(0.14)), vec3<f32>(0.0), vec3<f32>(1.0));
		return vec4<f32>(mix(base.rgb, mapped, clamp(strength, 0.0, 1.0)), base.a);
	}

	if effect == 4u {
		// radial vignette
		let d = length(uv - vec2<f32>(0.5, 0.5)) * 1.41421356;
		let vig = clamp(1.0 - strength * d * d, 0.0, 1.0);
		return vec4<f32>(base.rgb * vig, base.a);
	}

	if effect == 5u {
		// invert
		let inv = vec3<f32>(1.0) - base.rgb;
		return vec4<f32>(mix(base.rgb, inv, clamp(strength, 0.0, 1.0)), base.a);
	}

	if effect == 6u {
		// blend with aux texture
		if hasAux > 0.5 {
			let aux = sampleAux(uv);
			return vec4<f32>(mix(base.rgb, aux.rgb, clamp(strength, 0.0, 1.0)), base.a);
		}
		return base;
	}

	if effect == 7u {
		// chromatic radial lens dispersion
		let delta = uv - vec2<f32>(0.5, 0.5);
		let r2 = dot(delta, delta);
		let off = delta * (0.045 * strength * (0.35 + 2.2 * r2));
		let r = sampleSrc(uv + off).r;
		let g = base.g;
		let b = sampleSrc(uv - off).b;
		return vec4<f32>(r, g, b, base.a);
	}

	if effect == 8u {
		// pixelate mosaic block quantizer
		let blockPx = max(1.0, round(1.0 + strength * 14.0));
		let grid = max(vec2<f32>(1.0, 1.0), u.texel.zw / blockPx);
		let qUV = (floor(uv * grid) + vec2<f32>(0.5, 0.5)) / grid;
		return sampleSrc(qUV);
	}

	if effect == 9u {
		// cinema teal/orange color grade + S-curve contrast
		let lum = luma(base.rgb);
		let mid = clamp(threshold, 0.15, 0.85);
		let contrasted = clamp((base.rgb - vec3<f32>(mid)) * (1.0 + 0.55 * strength) + vec3<f32>(mid), vec3<f32>(0.0), vec3<f32>(1.0));
		let teal = vec3<f32>(-0.08, 0.05, 0.12) * (1.0 - lum);
		let warm = vec3<f32>(0.14, 0.05, -0.09) * lum;
		let graded = clamp(contrasted + (teal + warm) * strength, vec3<f32>(0.0), vec3<f32>(1.0));
		return vec4<f32>(mix(base.rgb, graded, clamp(strength, 0.0, 1.0)), base.a);
	}

	if effect == 10u {
		// 5-tap unsharp mask with threshold coring
		let n = sampleSrc(uv + vec2<f32>(0.0, -tx.y)).rgb;
		let s = sampleSrc(uv + vec2<f32>(0.0, tx.y)).rgb;
		let e = sampleSrc(uv + vec2<f32>(tx.x, 0.0)).rgb;
		let w = sampleSrc(uv + vec2<f32>(-tx.x, 0.0)).rgb;
		let blur = 0.25 * (n + s + e + w);
		var detail = base.rgb - blur;
		if length(detail) < threshold * 0.15 {
			detail = vec3<f32>(0.0);
		}
		return vec4<f32>(clamp(base.rgb + detail * (2.2 * strength), vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 11u {
		// polar N-fold kaleidoscope symmetry
		let aspect = u.texel.z / max(1.0, u.texel.w);
		let p = vec2<f32>((uv.x - 0.5) * aspect, uv.y - 0.5);
		let rad = length(p);
		let segments = max(2.0, round(2.0 + strength * 5.0));
		let segAngle = 6.2831853 / segments;
		let ang = atan2(p.y, p.x) + phase * 0.25;
		let angMod = ang - segAngle * floor(ang / segAngle);
		let folded = abs(angMod - 0.5 * segAngle);
		let kuv = vec2<f32>(0.5 + (rad * cos(folded)) / aspect, 0.5 + rad * sin(folded));
		let ksamp = sampleSrc(kuv);
		let wMix = clamp(strength * 4.0, 0.0, 1.0);
		return vec4<f32>(mix(base.rgb, ksamp.rgb, wMix), base.a);
	}

	if effect == 12u {
		// broadcast green-screen chroma key + spill suppression over aux texture
		let domRB = max(base.r, base.b);
		let greenExcess = base.g - domRB;
		let low = 0.05 + 0.45 * threshold;
		let high = low + max(0.04, 0.22 * max(0.2, strength));
		let matte = smoothstep(low, high, greenExcess) * clamp(strength, 0.0, 1.0);
		let despilled = vec3<f32>(base.r, min(base.g, domRB + 0.04), base.b);
		var bg = vec3<f32>(0.06, 0.08, 0.14) * (0.7 + 0.3 * uv.y);
		if hasAux > 0.5 {
			bg = sampleAux(uv).rgb;
		}
		return vec4<f32>(clamp(mix(despilled, bg, matte), vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 13u {
		// digital broadcast glitch slice tear + RGB split
		let band = floor(uv.y * (14.0 + 10.0 * strength));
		let n = fract(sin(band * 91.7 + floor(phase * 9.0) * 47.3) * 43758.5453);
		let cutoff = max(threshold * 0.85, 1.0 - 0.45 * clamp(strength, 0.0, 1.5));
		var tear = 0.0;
		if n > cutoff {
			tear = (fract(n * 13.7) - 0.5) * 0.18 * strength;
		}
		let split = (0.004 + abs(tear) * 0.35) * strength;
		let guv = vec2<f32>(uv.x + tear, uv.y);
		var outRGB = vec3<f32>(
			sampleSrc(guv + vec2<f32>(split, 0.0)).r,
			sampleSrc(guv).g,
			sampleSrc(guv - vec2<f32>(split, 0.0)).b
		);
		if n > 0.92 && strength > 0.05 {
			outRGB = mix(outRGB, vec3<f32>(1.0) - outRGB.bgr, 0.35 * clamp(strength, 0.0, 1.0));
		}
		return vec4<f32>(clamp(outRGB, vec3<f32>(0.0), vec3<f32>(1.0)), base.a);
	}

	if effect == 14u {
		// inscribed radial bilinear swirl (ntrick parity: angle = strength * sin(phase) * (1 - r)^2)
		let wf = max(1.0, u.texel.z);
		let hf = max(1.0, u.texel.w);
		let cx = 0.5 * wf;
		let cy = 0.5 * hf;
		let radius = max(1.0, min(cx, cy));
		let dx = uv.x * wf - cx;
		let dy = uv.y * hf - cy;
		let r = length(vec2<f32>(dx, dy)) / radius;
		let angle = strength * sin(phase);
		if r >= 1.0 || abs(angle) < 0.0005 {
			return base;
		}
		let falloff = (1.0 - r) * (1.0 - r);
		let theta = angle * falloff;
		let sn = sin(theta);
		let cs = cos(theta);
		let sx = clamp((cx + dx * cs - dy * sn) / wf, 0.0, 1.0);
		let sy = clamp((cy + dx * sn + dy * cs) / hf, 0.0, 1.0);
		return sampleSrc(vec2<f32>(sx, sy));
	}

	// effect == 15u: top-down smooth curtain wipe reveal over aux or dark stage backdrop
	let reveal = clamp(strength, 0.0, 1.0);
	if reveal >= 0.9999 {
		return base;
	}
	var bg = vec3<f32>(0.04, 0.05, 0.09) * (0.75 + 0.25 * (1.0 - uv.y));
	if hasAux > 0.5 {
		bg = sampleAux(uv).rgb;
	}
	if reveal <= 0.0001 {
		return vec4<f32>(bg, base.a);
	}
	let feather = 0.004 + 0.04 * threshold;
	let vis = 1.0 - smoothstep(reveal - feather, reveal + feather, uv.y);
	let hem = exp(-abs(uv.y - reveal) / max(0.006, feather)) * 0.22;
	let outRGB = clamp(mix(bg, base.rgb, vis) + vec3<f32>(0.95, 0.65, 0.30) * hem, vec3<f32>(0.0), vec3<f32>(1.0));
	return vec4<f32>(outRGB, base.a);
}
`

const sceneUVCompositeWGSL = `
@group(0) @binding(0) var litTex: texture_2d<f32>;
@group(0) @binding(1) var litSamp: sampler;
@group(1) @binding(0) var uvTex: texture_2d<f32>;
@group(1) @binding(1) var uvSamp: sampler;
@group(2) @binding(0) var albedoTex: texture_2d<f32>;
@group(2) @binding(1) var albedoSamp: sampler;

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

@fragment
fn fs_main(in: VSOut) -> @location(0) vec4<f32> {
	let px = vec2<i32>(in.pos.xy);
	let lit = textureLoad(litTex, px, 0);
	let maskUV = textureLoad(uvTex, px, 0);
	if maskUV.b < 0.25 {
		return lit;
	}
	let albedo = textureSampleLevel(albedoTex, albedoSamp, clamp(maskUV.rg, vec2<f32>(0.0), vec2<f32>(1.0)), 0.0);
	if maskUV.b < 0.75 {
		return vec4<f32>(albedo.rgb, 1.0);
	}
	let shaded = clamp(lit.rgb * (vec3<f32>(0.15) + 0.95 * albedo.rgb), vec3<f32>(0.0), vec3<f32>(1.0));
	return vec4<f32>(shaded, 1.0);
}
`

const (
	computeUniformBytes = 96
	filterUniformBytes  = 48
)

func ensureWGPUComputeState(dev *wgpu.Device, s *wgpuComputeState, words int) (err error) {
	if s.computePipeline == nil {
		s.computeShader, err = dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
			Label: "nebula compute shader",
			WGSL:  computeWGSL,
		})
		if err != nil {
			return err
		}
		s.resolveShader, err = dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
			Label: "nebula compute resolve shader",
			WGSL:  computeResolveWGSL,
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
		s.computeLayout, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
			Label: "nebula compute bind layout",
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
			releaseComputeState(s)
			return err
		}
		s.resolveLayout, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
			Label: "nebula compute resolve bind layout",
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
			releaseComputeState(s)
			return err
		}
		s.computePipeLay, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
			BindGroupLayouts: []*wgpu.BindGroupLayout{s.computeLayout},
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
		s.resolvePipeLay, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
			BindGroupLayouts: []*wgpu.BindGroupLayout{s.resolveLayout},
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
		s.computePipeline, err = dev.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{
			Label:      "nebula gpu/compute pipeline",
			Layout:     s.computePipeLay,
			Module:     s.computeShader,
			EntryPoint: "cs_main",
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
		s.resolvePipeline, err = dev.CreateRenderPipeline(&wgpu.RenderPipelineDescriptor{
			Label:       "nebula gpu/compute resolve pipeline",
			Layout:      s.resolvePipeLay,
			Vertex:      wgpu.VertexState{Module: s.resolveShader, EntryPoint: "vs_main"},
			Fragment:    &wgpu.FragmentState{Module: s.resolveShader, EntryPoint: "fs_main", Targets: []gputypes.ColorTargetState{{Format: gputypes.TextureFormatRGBA8Unorm, WriteMask: gputypes.ColorWriteMaskAll}}},
			Primitive:   gputypes.PrimitiveState{Topology: gputypes.PrimitiveTopologyTriangleList, CullMode: gputypes.CullModeNone},
			Multisample: gputypes.DefaultMultisampleState(),
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
		s.uniformBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula compute uniforms",
			Size:  computeUniformBytes,
			Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst,
		})
		if err != nil {
			releaseComputeState(s)
			return err
		}
	}

	if words > s.storageWords || s.storageBuf == nil {
		if s.computeBind != nil {
			s.computeBind.Release()
			s.computeBind = nil
		}
		if s.resolveBind != nil {
			s.resolveBind.Release()
			s.resolveBind = nil
		}
		if s.storageBuf != nil {
			s.storageBuf.Release()
			s.storageBuf = nil
		}
		bufBytes := uint64(max(16, words*4))
		s.storageBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "nebula compute pixel storage",
			Size:  bufBytes,
			Usage: wgpu.BufferUsageStorage,
		})
		if err != nil {
			return err
		}
		s.computeBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
			Layout: s.computeLayout,
			Entries: []wgpu.BindGroupEntry{
				{Binding: 0, Buffer: s.uniformBuf, Size: computeUniformBytes},
				{Binding: 1, Buffer: s.storageBuf, Size: bufBytes},
			},
		})
		if err != nil {
			return err
		}
		s.resolveBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
			Layout: s.resolveLayout,
			Entries: []wgpu.BindGroupEntry{
				{Binding: 0, Buffer: s.uniformBuf, Size: computeUniformBytes},
				{Binding: 1, Buffer: s.storageBuf, Size: bufBytes},
			},
		})
		if err != nil {
			return err
		}
		s.storageWords = words
	}
	return nil
}

func ensureWGPUFilterState(dev *wgpu.Device, s *wgpuFilterState, sampledLayout *wgpu.BindGroupLayout) (err error) {
	if s.pipeline != nil {
		return nil
	}
	s.shader, err = dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		Label: "nebula gpu/filter shader",
		WGSL:  filterWGSL,
	})
	if err != nil {
		return err
	}
	s.uniformLay, err = dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{
		Label: "nebula filter uniform layout",
		Entries: []gputypes.BindGroupLayoutEntry{{
			Binding:    0,
			Visibility: wgpu.ShaderStageFragment,
			Buffer:     &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeUniform},
		}},
	})
	if err != nil {
		releaseFilterState(s)
		return err
	}
	s.pipeLayout, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
		BindGroupLayouts: []*wgpu.BindGroupLayout{sampledLayout, sampledLayout, s.uniformLay},
	})
	if err != nil {
		releaseFilterState(s)
		return err
	}
	s.pipeline, err = dev.CreateRenderPipeline(&wgpu.RenderPipelineDescriptor{
		Label:       "nebula gpu/filter pipeline",
		Layout:      s.pipeLayout,
		Vertex:      wgpu.VertexState{Module: s.shader, EntryPoint: "vs_main"},
		Fragment:    &wgpu.FragmentState{Module: s.shader, EntryPoint: "fs_main", Targets: []gputypes.ColorTargetState{{Format: gputypes.TextureFormatRGBA8Unorm, WriteMask: gputypes.ColorWriteMaskAll}}},
		Primitive:   gputypes.PrimitiveState{Topology: gputypes.PrimitiveTopologyTriangleList, CullMode: gputypes.CullModeNone},
		Multisample: gputypes.DefaultMultisampleState(),
	})
	if err != nil {
		releaseFilterState(s)
		return err
	}
	s.uniformBuf, err = dev.CreateBuffer(&wgpu.BufferDescriptor{
		Label: "nebula filter uniforms",
		Size:  filterUniformBytes,
		Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst,
	})
	if err != nil {
		releaseFilterState(s)
		return err
	}
	s.uniformBind, err = dev.CreateBindGroup(&wgpu.BindGroupDescriptor{
		Layout:  s.uniformLay,
		Entries: []wgpu.BindGroupEntry{{Binding: 0, Buffer: s.uniformBuf, Size: filterUniformBytes}},
	})
	if err != nil {
		releaseFilterState(s)
		return err
	}
	return nil
}

func ensureWGPUCompositeState(dev *wgpu.Device, s *wgpuCompositeState, sampledLayout *wgpu.BindGroupLayout) (err error) {
	if s.pipeline != nil {
		return nil
	}
	s.shader, err = dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		Label: "nebula scene3d composite shader",
		WGSL:  sceneUVCompositeWGSL,
	})
	if err != nil {
		return err
	}
	s.pipeLayout, err = dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{
		BindGroupLayouts: []*wgpu.BindGroupLayout{sampledLayout, sampledLayout, sampledLayout},
	})
	if err != nil {
		releaseCompositeState(s)
		return err
	}
	s.pipeline, err = dev.CreateRenderPipeline(&wgpu.RenderPipelineDescriptor{
		Label:       "nebula scene3d composite pipeline",
		Layout:      s.pipeLayout,
		Vertex:      wgpu.VertexState{Module: s.shader, EntryPoint: "vs_main"},
		Fragment:    &wgpu.FragmentState{Module: s.shader, EntryPoint: "fs_main", Targets: []gputypes.ColorTargetState{{Format: gputypes.TextureFormatRGBA8Unorm, WriteMask: gputypes.ColorWriteMaskAll}}},
		Primitive:   gputypes.PrimitiveState{Topology: gputypes.PrimitiveTopologyTriangleList, CullMode: gputypes.CullModeNone},
		Multisample: gputypes.DefaultMultisampleState(),
	})
	if err != nil {
		releaseCompositeState(s)
		return err
	}
	return nil
}

// -----------------------------------------------------------------------------
// Uniform Encoding & Deterministic CPU Software Fallbacks
// -----------------------------------------------------------------------------

func computeKernelID(name string) (uint32, error) {
	switch name {
	case "", "plasma":
		return 0, nil
	case "waves":
		return 1, nil
	case "cellular":
		return 2, nil
	case "mandelbrot":
		return 3, nil
	case "heatmap":
		return 4, nil
	default:
		return 0, fmt.Errorf("%w: unsupported gpu/compute kernel %q", nodegraph.ErrInvalidParam, name)
	}
}

func computePaletteID(name string) (uint32, error) {
	switch name {
	case "", "nebula":
		return 0, nil
	case "amber":
		return 1, nil
	case "viridis":
		return 2, nil
	case "mono":
		return 3, nil
	default:
		return 0, fmt.Errorf("%w: unsupported gpu/compute palette %q", nodegraph.ErrInvalidParam, name)
	}
}

func filterEffectID(name string) (uint32, error) {
	switch name {
	case "", "bloom":
		return 0, nil
	case "sobel":
		return 1, nil
	case "crt":
		return 2, nil
	case "tonemap":
		return 3, nil
	case "vignette":
		return 4, nil
	case "invert":
		return 5, nil
	case "blend":
		return 6, nil
	case "chromatic":
		return 7, nil
	case "pixelate":
		return 8, nil
	case "grade":
		return 9, nil
	case "sharpen":
		return 10, nil
	case "kaleidoscope":
		return 11, nil
	case "chroma_key":
		return 12, nil
	case "glitch":
		return 13, nil
	case "swirl":
		return 14, nil
	case "wipe_down":
		return 15, nil
	default:
		return 0, fmt.Errorf("%w: unsupported gpu/filter effect %q", nodegraph.ErrInvalidParam, name)
	}
}

func encodeComputeUniforms(spec GPUComputeSpec, kernelID, paletteID uint32) [computeUniformBytes]byte {
	var b [computeUniformBytes]byte
	binary.LittleEndian.PutUint32(b[0:4], uint32(spec.Width))
	binary.LittleEndian.PutUint32(b[4:8], uint32(spec.Height))
	binary.LittleEndian.PutUint32(b[8:12], kernelID)
	binary.LittleEndian.PutUint32(b[12:16], paletteID)
	binary.LittleEndian.PutUint32(b[16:20], math.Float32bits(spec.Phase))
	binary.LittleEndian.PutUint32(b[20:24], math.Float32bits(spec.Scale))
	binary.LittleEndian.PutUint32(b[24:28], math.Float32bits(float32(max(1, spec.DataCount))))
	for i, v := range spec.Values {
		binary.LittleEndian.PutUint32(b[32+i*4:36+i*4], math.Float32bits(v))
	}
	return b
}

func encodeFilterUniforms(w, h int, effectID uint32, strength, threshold, hasAux, phase float32) [filterUniformBytes]byte {
	var b [filterUniformBytes]byte
	wf, hf := float32(w), float32(h)
	binary.LittleEndian.PutUint32(b[0:4], math.Float32bits(1.0/wf))
	binary.LittleEndian.PutUint32(b[4:8], math.Float32bits(1.0/hf))
	binary.LittleEndian.PutUint32(b[8:12], math.Float32bits(wf))
	binary.LittleEndian.PutUint32(b[12:16], math.Float32bits(hf))
	binary.LittleEndian.PutUint32(b[16:20], math.Float32bits(float32(effectID)))
	binary.LittleEndian.PutUint32(b[20:24], math.Float32bits(strength))
	binary.LittleEndian.PutUint32(b[24:28], math.Float32bits(threshold))
	binary.LittleEndian.PutUint32(b[28:32], math.Float32bits(hasAux))
	binary.LittleEndian.PutUint32(b[32:36], math.Float32bits(phase))
	return b
}

func evalComputeSoftwareInto(img *image.NRGBA, spec GPUComputeSpec, kernelID, paletteID uint32) *image.NRGBA {
	w, h := spec.Width, spec.Height
	if img == nil || img.Rect.Dx() != w || img.Rect.Dy() != h {
		img = image.NewNRGBA(image.Rect(0, 0, w, h))
	}
	wf := math.Max(1.0, float64(w))
	hf := math.Max(1.0, float64(h))
	aspect := wf / hf
	scale := float64(spec.Scale)
	phase := float64(spec.Phase)
	count := max(1, min(16, spec.DataCount))

	fract := func(x float64) float64 { return x - math.Floor(x) }
	hash2 := func(px, py float64) (float64, float64) {
		qx := px*127.1 + py*311.7
		qy := px*269.5 + py*183.3
		return fract(math.Sin(qx) * 43758.5453), fract(math.Sin(qy) * 43758.5453)
	}

	for y := 0; y < h; y++ {
		uvy := (float64(y) + 0.5) / hf
		py := (uvy - 0.5) * scale
		rowOff := y * img.Stride
		for x := 0; x < w; x++ {
			uvx := (float64(x) + 0.5) / wf
			px := (uvx - 0.5) * aspect * scale

			var val float64
			switch kernelID {
			case 0: // plasma
				v1 := math.Sin(px*2.4 + phase)
				v2 := math.Sin(py*2.7 - phase*0.8)
				v3 := math.Sin((px+py)*1.9 + phase*0.6)
				v4 := math.Cos(math.Hypot(px, py)*3.4 - phase*1.3)
				val = 0.5 + 0.125*(v1+v2+v3+v4)
			case 1: // waves
				r1 := math.Hypot(px-0.35*math.Cos(phase*0.7), py-0.35*math.Sin(phase*0.7))
				r2 := math.Hypot(px+0.4*math.Sin(phase*0.5), py+0.3*math.Cos(phase*0.9))
				val = 0.5 + 0.25*math.Sin(r1*8.0-phase*2.2) + 0.25*math.Cos(r2*6.5-phase*1.7)
			case 2: // cellular
				stx, sty := uvx*math.Max(1.0, scale), uvy*math.Max(1.0, scale)
				istx, isty := math.Floor(stx), math.Floor(sty)
				fstx, fsty := stx-istx, sty-isty
				minDist := 2.0
				for j := -1; j <= 1; j++ {
					for i := -1; i <= 1; i++ {
						hx, hy := hash2(istx+float64(i), isty+float64(j))
						ptx := 0.5 + 0.42*math.Sin(phase+6.2831853*hx)
						pty := 0.5 + 0.42*math.Sin(phase+6.2831853*hy)
						d := math.Hypot(float64(i)+ptx-fstx, float64(j)+pty-fsty)
						if d < minDist {
							minDist = d
						}
					}
				}
				val = 1.0 - clamp01(minDist*1.1)
			case 3: // mandelbrot
				cx, cy := px*0.55-0.55, py*0.55
				zx, zy := 0.0, 0.0
				it := 0
				const maxIt = 40
				for k := 0; k < maxIt; k++ {
					nx := zx*zx - zy*zy + cx
					ny := 2.0*zx*zy + cy
					zx, zy = nx, ny
					if zx*zx+zy*zy > 16.0 {
						break
					}
					it = k + 1
				}
				if it >= maxIt {
					val = 0.05
				} else {
					val = fract(float64(it)/float64(maxIt) + phase*0.05)
				}
			default: // heatmap
				slotF := uvx * float64(count)
				idx0 := min(count-1, int(math.Floor(slotF)))
				idx1 := min(count-1, idx0+1)
				fx := fract(slotF)
				bar := float64(spec.Values[idx0])*(1.0-fx) + float64(spec.Values[idx1])*fx
				wave := 0.06 * math.Sin(uvx*18.849556+phase*1.5)
				heightLine := 1.0 - uvy
				clampedBar := math.Max(0.05, math.Min(0.95, bar+wave))
				glow := clamp01(1.0 - math.Abs(heightLine-clampedBar)*4.5)
				fill := 0.12
				if heightLine <= bar+wave {
					fill = 0.55 * bar
				}
				val = clamp01(fill + 0.65*glow)
			}

			r, g, b := evalPaletteCPU(val, paletteID)
			off := rowOff + x*4
			img.Pix[off] = r
			img.Pix[off+1] = g
			img.Pix[off+2] = b
			img.Pix[off+3] = 255
		}
	}
	return img
}

func evalPaletteCPU(tRaw float64, pal uint32) (uint8, uint8, uint8) {
	t := clamp01(tRaw)
	var r, g, b float64
	switch pal {
	case 1: // amber
		r = clamp01(0.08 + 1.05*math.Pow(t, 0.75))
		g = clamp01(0.04 + 0.72*math.Pow(t, 1.35))
		b = clamp01(0.02 + 0.35*math.Pow(t, 2.4))
	case 2: // viridis
		r = clamp01(0.267 + t*(0.004+t*(1.78-1.06*t)))
		g = clamp01(0.005 + t*(1.02-0.12*t))
		b = clamp01(0.329 + t*(0.95-1.12*t*t))
	case 3: // mono
		r, g, b = t, t, t
	default: // nebula
		r = clamp01(0.09 + 0.68*math.Pow(t, 1.45) + 0.22*math.Sin(6.2831853*(t*0.85+0.05)))
		g = clamp01(0.07 + 0.78*math.Pow(t, 0.95)*(0.65+0.35*math.Cos(6.2831853*(t*0.7-0.2))))
		b = clamp01(0.24 + 0.74*math.Sin(1.5707963*clamp01(t*1.15)))
	}
	return uint8(math.Round(r * 255.0)), uint8(math.Round(g * 255.0)), uint8(math.Round(b * 255.0))
}

func evalFilterSoftwareInto(out, src, aux *image.NRGBA, effectID uint32, strength32, threshold32, phase32 float32) *image.NRGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	if out == nil || out.Rect.Dx() != w || out.Rect.Dy() != h {
		out = image.NewNRGBA(image.Rect(0, 0, w, h))
	}
	strength := float64(strength32)
	threshold := float64(threshold32)
	phase := float64(phase32)
	wf, hf := math.Max(1.0, float64(w)), math.Max(1.0, float64(h))

	sample := func(img *image.NRGBA, x, y int) (float64, float64, float64, float64) {
		iw, ih := img.Rect.Dx(), img.Rect.Dy()
		cx := max(0, min(iw-1, x))
		cy := max(0, min(ih-1, y))
		off := cy*img.Stride + cx*4
		return float64(img.Pix[off]) / 255.0,
			float64(img.Pix[off+1]) / 255.0,
			float64(img.Pix[off+2]) / 255.0,
			float64(img.Pix[off+3]) / 255.0
	}
	sampleUV := func(img *image.NRGBA, u, v float64) (float64, float64, float64, float64) {
		cu := clamp01(u)
		cv := clamp01(v)
		iw, ih := img.Rect.Dx(), img.Rect.Dy()
		return sample(img, int(math.Floor(cu*float64(iw))), int(math.Floor(cv*float64(ih))))
	}
	luma := func(r, g, b float64) float64 {
		return 0.2126*r + 0.7152*g + 0.0722*b
	}
	smoothstep := func(edge0, edge1, v float64) float64 {
		if edge1 <= edge0 {
			if v >= edge0 {
				return 1
			}
			return 0
		}
		t := clamp01((v - edge0) / (edge1 - edge0))
		return t * t * (3.0 - 2.0*t)
	}
	fract := func(v float64) float64 { return v - math.Floor(v) }

	for y := 0; y < h; y++ {
		uvy := (float64(y) + 0.5) / hf
		for x := 0; x < w; x++ {
			uvx := (float64(x) + 0.5) / wf
			br, bg, bb, ba := sample(src, x, y)
			var or, og, ob float64

			switch effectID {
			case 0: // bloom
				var gr, gg, gb float64
				denom := math.Max(0.05, 1.0-threshold)
				for dy := -2; dy <= 2; dy += 2 {
					for dx := -2; dx <= 2; dx += 2 {
						sr, sg, sb, _ := sample(src, x+dx, y+dy)
						bright := math.Max(0.0, luma(sr, sg, sb)-threshold) / denom
						gr += sr * bright
						gg += sg * bright
						gb += sb * bright
					}
				}
				or = clamp01(br + (gr/9.0)*strength)
				og = clamp01(bg + (gg/9.0)*strength)
				ob = clamp01(bb + (gb/9.0)*strength)

			case 1: // sobel
				tl := luma3(sample(src, x-1, y-1))
				tc := luma3(sample(src, x, y-1))
				tr := luma3(sample(src, x+1, y-1))
				ml := luma3(sample(src, x-1, y))
				mr := luma3(sample(src, x+1, y))
				bl := luma3(sample(src, x-1, y+1))
				bc := luma3(sample(src, x, y+1))
				brL := luma3(sample(src, x+1, y+1))
				gx := -tl - 2.0*ml - bl + tr + 2.0*mr + brL
				gy := -tl - 2.0*tc - tr + bl + 2.0*bc + brL
				mag := clamp01(math.Hypot(gx, gy) * (1.0 + strength))
				edgeMask := 0.0
				if mag >= threshold*0.5 {
					edgeMask = mag
				}
				mixW := clamp01(strength)
				or = clamp01(br*(1.0-mixW) + (br*0.25+0.22*edgeMask)*mixW)
				og = clamp01(bg*(1.0-mixW) + (bg*0.25+0.92*edgeMask)*mixW)
				ob = clamp01(bb*(1.0-mixW) + (bb*0.25+1.00*edgeMask)*mixW)

			case 2: // crt
				shift := int(math.Round(1.8 * strength))
				rr, _, _, _ := sample(src, x+shift, y)
				_, _, bShift, _ := sample(src, x-shift, y)
				scan := 1.0 - 0.18*math.Max(0.0, math.Min(1.5, strength))*(0.5+0.5*math.Sin(uvy*hf*math.Pi))
				or = clamp01(rr * scan)
				og = clamp01(bg * scan)
				ob = clamp01(bShift * scan)

			case 3: // tonemap
				aces := func(v float64) float64 {
					xv := v * (0.6 + 0.8*strength)
					return clamp01((xv * (2.51*xv + 0.03)) / (xv*(2.43*xv+0.59) + 0.14))
				}
				mixW := clamp01(strength)
				or = br*(1.0-mixW) + aces(br)*mixW
				og = bg*(1.0-mixW) + aces(bg)*mixW
				ob = bb*(1.0-mixW) + aces(bb)*mixW

			case 4: // vignette
				d := math.Hypot(uvx-0.5, uvy-0.5) * math.Sqrt2
				vig := clamp01(1.0 - strength*d*d)
				or, og, ob = br*vig, bg*vig, bb*vig

			case 5: // invert
				mixW := clamp01(strength)
				or = br*(1.0-mixW) + (1.0-br)*mixW
				og = bg*(1.0-mixW) + (1.0-bg)*mixW
				ob = bb*(1.0-mixW) + (1.0-bb)*mixW

			case 6: // blend
				if aux != nil {
					ar, ag, ab, _ := sampleUV(aux, uvx, uvy)
					mixW := clamp01(strength)
					or = br*(1.0-mixW) + ar*mixW
					og = bg*(1.0-mixW) + ag*mixW
					ob = bb*(1.0-mixW) + ab*mixW
				} else {
					or, og, ob = br, bg, bb
				}

			case 7: // chromatic
				dx, dy := uvx-0.5, uvy-0.5
				r2 := dx*dx + dy*dy
				scale := 0.045 * strength * (0.35 + 2.2*r2)
				ox, oy := dx*scale, dy*scale
				rr, _, _, _ := sampleUV(src, uvx+ox, uvy+oy)
				_, _, bbShift, _ := sampleUV(src, uvx-ox, uvy-oy)
				or, og, ob = rr, bg, bbShift

			case 8: // pixelate
				blockPx := math.Max(1.0, math.Round(1.0+strength*14.0))
				gx := math.Max(1.0, wf/blockPx)
				gy := math.Max(1.0, hf/blockPx)
				qu := (math.Floor(uvx*gx) + 0.5) / gx
				qv := (math.Floor(uvy*gy) + 0.5) / gy
				or, og, ob, ba = sampleUV(src, qu, qv)

			case 9: // grade
				lum := luma(br, bg, bb)
				mid := math.Max(0.15, math.Min(0.85, threshold))
				cScale := 1.0 + 0.55*strength
				cr := clamp01((br-mid)*cScale + mid)
				cg := clamp01((bg-mid)*cScale + mid)
				cb := clamp01((bb-mid)*cScale + mid)
				gr := clamp01(cr + (-0.08*(1.0-lum)+0.14*lum)*strength)
				gg := clamp01(cg + (0.05*(1.0-lum)+0.05*lum)*strength)
				gb := clamp01(cb + (0.12*(1.0-lum)-0.09*lum)*strength)
				mixW := clamp01(strength)
				or = br*(1.0-mixW) + gr*mixW
				og = bg*(1.0-mixW) + gg*mixW
				ob = bb*(1.0-mixW) + gb*mixW

			case 10: // sharpen
				nr, ng, nb, _ := sample(src, x, y-1)
				sr, sg, sb, _ := sample(src, x, y+1)
				er, eg, eb, _ := sample(src, x+1, y)
				wr, wg, wb, _ := sample(src, x-1, y)
				dr := br - 0.25*(nr+sr+er+wr)
				dg := bg - 0.25*(ng+sg+eg+wg)
				db := bb - 0.25*(nb+sb+eb+wb)
				if math.Sqrt(dr*dr+dg*dg+db*db) < threshold*0.15 {
					dr, dg, db = 0, 0, 0
				}
				gain := 2.2 * strength
				or = clamp01(br + dr*gain)
				og = clamp01(bg + dg*gain)
				ob = clamp01(bb + db*gain)

			case 11: // kaleidoscope
				aspect := wf / hf
				px, py := (uvx-0.5)*aspect, uvy-0.5
				rad := math.Hypot(px, py)
				segments := math.Max(2.0, math.Round(2.0+strength*5.0))
				segAngle := (2.0 * math.Pi) / segments
				ang := math.Atan2(py, px) + phase*0.25
				angMod := ang - segAngle*math.Floor(ang/segAngle)
				folded := math.Abs(angMod - 0.5*segAngle)
				ku := 0.5 + (rad*math.Cos(folded))/aspect
				kv := 0.5 + rad*math.Sin(folded)
				kr, kg, kb, _ := sampleUV(src, ku, kv)
				mixW := clamp01(strength * 4.0)
				or = br*(1.0-mixW) + kr*mixW
				og = bg*(1.0-mixW) + kg*mixW
				ob = bb*(1.0-mixW) + kb*mixW

			case 12: // chroma_key
				domRB := math.Max(br, bb)
				greenExcess := bg - domRB
				low := 0.05 + 0.45*threshold
				high := low + math.Max(0.04, 0.22*math.Max(0.2, strength))
				matte := smoothstep(low, high, greenExcess) * clamp01(strength)
				dr, dg, db := br, math.Min(bg, domRB+0.04), bb
				bgr, bgg, bgb := 0.06*(0.7+0.3*uvy), 0.08*(0.7+0.3*uvy), 0.14*(0.7+0.3*uvy)
				if aux != nil {
					bgr, bgg, bgb, _ = sampleUV(aux, uvx, uvy)
				}
				or = clamp01(dr*(1.0-matte) + bgr*matte)
				og = clamp01(dg*(1.0-matte) + bgg*matte)
				ob = clamp01(db*(1.0-matte) + bgb*matte)

			case 13: // glitch
				band := math.Floor(uvy * (14.0 + 10.0*strength))
				n := fract(math.Sin(band*91.7+math.Floor(phase*9.0)*47.3) * 43758.5453)
				cutoff := math.Max(threshold*0.85, 1.0-0.45*math.Max(0.0, math.Min(1.5, strength)))
				tear := 0.0
				if n > cutoff {
					tear = (fract(n*13.7) - 0.5) * 0.18 * strength
				}
				split := (0.004 + math.Abs(tear)*0.35) * strength
				gu := uvx + tear
				rr, _, _, _ := sampleUV(src, gu+split, uvy)
				_, gg, _, _ := sampleUV(src, gu, uvy)
				_, _, bbS, _ := sampleUV(src, gu-split, uvy)
				or, og, ob = rr, gg, bbS
				if n > 0.92 && strength > 0.05 {
					wInv := 0.35 * clamp01(strength)
					ir, ig, ib := 1.0-ob, 1.0-og, 1.0-or
					or = clamp01(or*(1.0-wInv) + ir*wInv)
					og = clamp01(og*(1.0-wInv) + ig*wInv)
					ob = clamp01(ob*(1.0-wInv) + ib*wInv)
				}

			case 14: // swirl
				cx, cy := 0.5*wf, 0.5*hf
				radius := math.Max(1.0, math.Min(cx, cy))
				dx, dy := uvx*wf-cx, uvy*hf-cy
				r := math.Hypot(dx, dy) / radius
				angle := strength * math.Sin(phase)
				if r < 1.0 && math.Abs(angle) >= 0.0005 {
					falloff := (1.0 - r) * (1.0 - r)
					sn, cs := math.Sincos(angle * falloff)
					sx := clamp01((cx + dx*cs - dy*sn) / wf)
					sy := clamp01((cy + dx*sn + dy*cs) / hf)
					sr, sg, sb, sa := sampleUV(src, sx, sy)
					or, og, ob, ba = sr, sg, sb, sa
				}

			default: // 15: wipe_down
				reveal := clamp01(strength)
				if reveal < 0.9999 {
					fade := 0.75 + 0.25*(1.0-uvy)
					bgr, bgg, bgb := 0.04*fade, 0.05*fade, 0.09*fade
					if aux != nil {
						bgr, bgg, bgb, _ = sampleUV(aux, uvx, uvy)
					}
					if reveal <= 0.0001 {
						or, og, ob = bgr, bgg, bgb
					} else {
						feather := 0.004 + 0.04*threshold
						vis := 1.0 - smoothstep(reveal-feather, reveal+feather, uvy)
						hem := math.Exp(-math.Abs(uvy-reveal)/math.Max(0.006, feather)) * 0.22
						or = clamp01(bgr*(1.0-vis) + br*vis + 0.95*hem)
						og = clamp01(bgg*(1.0-vis) + bg*vis + 0.65*hem)
						ob = clamp01(bgb*(1.0-vis) + bb*vis + 0.30*hem)
					}
				}
			}

			off := y*out.Stride + x*4
			out.Pix[off] = uint8(math.Round(or * 255.0))
			out.Pix[off+1] = uint8(math.Round(og * 255.0))
			out.Pix[off+2] = uint8(math.Round(ob * 255.0))
			out.Pix[off+3] = uint8(math.Round(ba * 255.0))
		}
	}
	return out
}

func luma3(r, g, b, _ float64) float64 {
	return 0.2126*r + 0.7152*g + 0.0722*b
}

func clamp01(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

func rgbaToNRGBA(src *image.RGBA) *image.NRGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	rgbaToNRGBAInto(dst, src)
	return dst
}

func rgbaToNRGBAInto(dst *image.NRGBA, src *image.RGBA) {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	if src.Opaque() && src.Stride == dst.Stride && src.Rect.Min == (image.Point{}) {
		copy(dst.Pix, src.Pix)
		return
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.RGBAAt(src.Rect.Min.X+x, src.Rect.Min.Y+y)).(color.NRGBA)
			off := y*dst.Stride + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = c.A
		}
	}
}

func imageToNRGBAInto(dst *image.NRGBA, src image.Image) {
	if n, ok := src.(*image.NRGBA); ok && n.Rect.Min == (image.Point{}) && n.Stride == dst.Stride && len(n.Pix) == len(dst.Pix) {
		copy(dst.Pix, n.Pix)
		return
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			off := y*dst.Stride + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = c.A
		}
	}
}

func nrgbaToRGBA(src *image.NRGBA) *image.RGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if src.Opaque() && src.Stride == dst.Stride && src.Rect.Min == (image.Point{}) {
		copy(dst.Pix, src.Pix)
		return dst
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBAModel.Convert(src.NRGBAAt(src.Rect.Min.X+x, src.Rect.Min.Y+y)).(color.RGBA)
			off := y*dst.Stride + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = c.A
		}
	}
	return dst
}
