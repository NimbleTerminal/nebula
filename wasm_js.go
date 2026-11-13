// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nebula

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall/js"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/internal/wasmabi"
)

const (
	// maxExtismArenaBytes bounds total live host-handle bytes per WASM call in JSNodeHost.
	maxExtismArenaBytes = 32 << 20 // 32 MiB
	maxExtismBlockBytes = 1 << 28  // 256 MiB (28-bit intra-block offset mask)
	extismOffsetMask    = maxExtismBlockBytes - 1

	// WASI preview 1 errnos.
	wasiESuccess = 0
	wasiEBadf    = 8
	wasiEInval   = 28
	wasiENosys   = 52
)

var (
	defaultJSHostOnce sync.Once
	defaultJSHostInst *JSNodeHost
)

// DefaultNodeHost returns the lazily initialized browser/JS WebAssembly NodeHost
// backed by globalThis.WebAssembly. Compiled WebAssembly.Module objects are
// cached by SHA-256 digest and memory ceiling while each graph node receives an
// isolated WebAssembly.Instance, linear memory, and confined WASI sandbox.
func DefaultNodeHost() NodeHost {
	defaultJSHostOnce.Do(func() {
		defaultJSHostInst = NewJSNodeHost()
	})
	return defaultJSHostInst
}

type jsWASMCacheKey struct {
	sha256Hex      string
	maxMemoryPages uint32
}

// JSNodeHost implements NodeHost under GOOS=js GOARCH=wasm using the host
// JavaScript engine's WebAssembly API, exposing confined WASI preview 1,
// Extism memory handles ("extism:host/env"), and Nebula's "nebula:host/v1" ABI.
type JSNodeHost struct {
	mu     sync.Mutex
	closed bool
	cache  map[jsWASMCacheKey]*jsCompiledModule
}

// NewJSNodeHost constructs a fresh JSNodeHost with its own compiled-module cache.
func NewJSNodeHost() *JSNodeHost {
	return &JSNodeHost{
		cache: make(map[jsWASMCacheKey]*jsCompiledModule),
	}
}

// Compile validates, memory-caps, and compiles (or returns a cached compilation
// of) cfg into a WebAssembly.Module.
func (h *JSNodeHost) Compile(_ context.Context, cfg WASMModuleConfig) (WASMCompiledModule, error) {
	wasmBytes, err := cfg.ResolveBytes()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(wasmBytes)
	sumHex := hex.EncodeToString(sum[:])
	if cfg.SHA256 != "" && !strings.EqualFold(cfg.SHA256, sumHex) {
		return nil, fmt.Errorf("nebula: WASM module %q SHA-256 mismatch: got %s, want %s", cfg.Name, sumHex, cfg.SHA256)
	}

	maxPages := cfg.MaxMemoryPages
	if maxPages == 0 {
		maxPages = DefaultWASMMaxMemoryPages
	}
	callTimeout := cfg.CallTimeout
	if callTimeout <= 0 {
		callTimeout = DefaultWASMCallTimeout
	}

	key := jsWASMCacheKey{sha256Hex: sumHex, maxMemoryPages: maxPages}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrEngineStopped
	}
	if existing, ok := h.cache[key]; ok {
		h.mu.Unlock()
		return existing.withCallTimeout(callTimeout), nil
	}
	h.mu.Unlock()

	cappedBytes, funcImports, err := inspectAndCapWASMModule(wasmBytes, maxPages)
	if err != nil {
		return nil, fmt.Errorf("nebula: validate WASM module %q: %w", cfg.Name, err)
	}

	wasmNS := js.Global().Get("WebAssembly")
	if wasmNS.Type() != js.TypeObject && wasmNS.Type() != js.TypeFunction {
		return nil, fmt.Errorf("%w: globalThis.WebAssembly missing", ErrWASMHostUnavailable)
	}

	modCtor := wasmNS.Get("Module")
	u8 := js.Global().Get("Uint8Array").New(len(cappedBytes))
	js.CopyBytesToJS(u8, cappedBytes)

	var jsMod js.Value
	if err := recoverJS(func() {
		jsMod = modCtor.New(u8)
	}); err != nil {
		return nil, fmt.Errorf("nebula: compile WASM module %q: %w", cfg.Name, err)
	}

	bridgeBytes, bridged, stubs := buildABIBridgeWASM(funcImports)
	var (
		jsBridgeMod js.Value
		hasBridge   bool
	)
	if len(bridgeBytes) > 0 {
		bu8 := js.Global().Get("Uint8Array").New(len(bridgeBytes))
		js.CopyBytesToJS(bu8, bridgeBytes)
		if err := recoverJS(func() {
			jsBridgeMod = modCtor.New(bu8)
		}); err != nil {
			return nil, fmt.Errorf("nebula: compile ABI bridge for WASM module %q: %w", cfg.Name, err)
		}
		hasBridge = true
	}

	exports := make(map[string]bool)
	expList := modCtor.Call("exports", jsMod)
	for idx := 0; idx < expList.Length(); idx++ {
		item := expList.Index(idx)
		if item.Get("kind").String() == "function" {
			exports[item.Get("name").String()] = true
		}
	}

	mod := &jsCompiledModule{
		name:        cfg.Name,
		jsMod:       jsMod,
		jsBridgeMod: jsBridgeMod,
		hasBridge:   hasBridge,
		funcImports: funcImports,
		bridged:     bridged,
		stubs:       stubs,
		exports:     exports,
		maxPages:    maxPages,
		callTimeout: callTimeout,
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrEngineStopped
	}
	if raced, ok := h.cache[key]; ok {
		return raced.withCallTimeout(callTimeout), nil
	}
	h.cache[key] = mod
	return mod, nil
}

// Close clears all cached WebAssembly.Module references on h.
func (h *JSNodeHost) Close(_ context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	h.cache = nil
	return nil
}

type jsCompiledModule struct {
	name        string
	jsMod       js.Value
	jsBridgeMod js.Value
	hasBridge   bool
	funcImports []wasmFuncImport
	bridged     []wasmFuncImport
	stubs       []wasmStubImport
	exports     map[string]bool
	maxPages    uint32
	callTimeout time.Duration
}

func (m *jsCompiledModule) withCallTimeout(d time.Duration) WASMCompiledModule {
	if d == m.callTimeout {
		return m
	}
	cp := *m
	cp.callTimeout = d
	return &cp
}

func (m *jsCompiledModule) Instantiate(ctx context.Context, init NodeInit) (WASMInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cfgJSON := make(map[string][]byte)
	if len(init.Params.values) > 0 {
		for _, k := range slices.Sorted(maps.Keys(init.Params.values)) {
			if raw, err := json.Marshal(init.Params.values[k]); err == nil {
				cfgJSON[k] = raw
			}
		}
	}

	inst := &jsInstance{
		name:        m.name,
		exports:     maps.Clone(m.exports),
		maxPages:    m.maxPages,
		callTimeout: m.callTimeout,
		configJSON:  cfgJSON,
		vars:        make(map[string][]byte),
		arena: extismHandleArena{
			nextID: 1,
			blocks: make(map[uint64][]byte),
		},
	}

	wasmInstCtor := js.Global().Get("WebAssembly").Get("Instance")
	importObj, err := inst.buildImports(m, wasmInstCtor)
	if err != nil {
		_ = inst.Close(ctx)
		return nil, fmt.Errorf("nebula: instantiate ABI bridge for %q: %w", m.name, err)
	}

	var jsInst js.Value
	if err := recoverJS(func() {
		jsInst = wasmInstCtor.New(m.jsMod, importObj)
	}); err != nil {
		_ = inst.Close(ctx)
		return nil, fmt.Errorf("nebula: instantiate WASM module %q: %w", m.name, err)
	}

	inst.jsInst = jsInst
	inst.jsExports = jsInst.Get("exports")
	mem := inst.jsExports.Get("memory")
	if mem.Type() == js.TypeObject {
		inst.jsMemory = mem
		inst.hasMemory = true
	}

	if m.exports["_initialize"] {
		var initErr error
		trapErr := recoverJS(func() {
			inst.jsExports.Get("_initialize").Invoke()
		})
		if trapErr != nil {
			initErr = trapErr
		} else if inst.fatalErr != nil {
			initErr = inst.fatalErr
		} else if inst.procExited {
			initErr = fmt.Errorf("wasi proc_exit(%d) during _initialize", inst.procExitCode)
		}
		inst.arena.reset()
		if initErr != nil {
			_ = inst.Close(ctx)
			return nil, fmt.Errorf("nebula: initialize WASM module %q: %w", m.name, initErr)
		}
	}

	return inst, nil
}

func (m *jsCompiledModule) Close(_ context.Context) error {
	return nil
}

type extismHandleArena struct {
	nextID    uint64
	liveBytes int
	blocks    map[uint64][]byte
}

func (a *extismHandleArena) reset() {
	clear(a.blocks)
	a.liveBytes = 0
}

func (a *extismHandleArena) alloc(n int) (uint64, error) {
	if n <= 0 {
		n = 1
	}
	if n >= maxExtismBlockBytes || a.liveBytes+n > maxExtismArenaBytes {
		return 0, fmt.Errorf("nebula: Extism handle allocation (%d bytes) exceeds %d-byte arena limit", n, maxExtismArenaBytes)
	}
	id := a.nextID
	a.nextID++
	a.blocks[id] = make([]byte, n)
	a.liveBytes += n
	return id << 28, nil
}

func (a *extismHandleArena) allocBytes(b []byte) (uint64, error) {
	if len(b) == 0 {
		return 0, nil
	}
	ptr, err := a.alloc(len(b))
	if err != nil {
		return 0, err
	}
	copy(a.blocks[ptr>>28], b)
	return ptr, nil
}

func (a *extismHandleArena) resolve(addr uint64, width int) ([]byte, int, bool) {
	if addr == 0 {
		return nil, 0, false
	}
	id := addr >> 28
	off := int(addr & extismOffsetMask)
	blk, ok := a.blocks[id]
	if !ok || off < 0 || off+width > len(blk) {
		return nil, 0, false
	}
	return blk, off, true
}

func (a *extismHandleArena) length(ptr uint64) (uint64, bool) {
	if ptr == 0 || (ptr&extismOffsetMask) != 0 {
		return 0, false
	}
	blk, ok := a.blocks[ptr>>28]
	if !ok {
		return 0, false
	}
	return uint64(len(blk)), true
}

func (a *extismHandleArena) free(ptr uint64) {
	if ptr == 0 || (ptr&extismOffsetMask) != 0 {
		return
	}
	id := ptr >> 28
	if blk, ok := a.blocks[id]; ok {
		a.liveBytes -= len(blk)
		delete(a.blocks, id)
	}
}

func (a *extismHandleArena) readAndFree(ptr uint64, maxBytes int) ([]byte, error) {
	if ptr == 0 || (ptr&extismOffsetMask) != 0 {
		return nil, errors.New("nebula: invalid Extism handle pointer")
	}
	id := ptr >> 28
	blk, ok := a.blocks[id]
	if !ok {
		return nil, errors.New("nebula: unknown or freed Extism handle")
	}
	a.liveBytes -= len(blk)
	delete(a.blocks, id)
	if len(blk) > maxBytes {
		return nil, fmt.Errorf("nebula: WASM handle length %d exceeds %d-byte limit", len(blk), maxBytes)
	}
	cp := make([]byte, len(blk))
	copy(cp, blk)
	return cp, nil
}

type jsInstance struct {
	mu          sync.Mutex
	name        string
	exports     map[string]bool
	maxPages    uint32
	callTimeout time.Duration
	configJSON  map[string][]byte
	vars        map[string][]byte
	varBytes    int

	jsBridgeInst js.Value
	retView      js.Value
	hasRetView   bool

	jsInst    js.Value
	jsExports js.Value
	jsMemory  js.Value
	hasMemory bool
	jsFuncs   []js.Func
	closed    bool

	arena         extismHandleArena
	activeCtx     context.Context
	activeEnv     WASMCallEnv
	activeTrigger []byte
	guestErrMsg   string
	hostErr       error
	fatalErr      error
	procExited    bool
	procExitCode  int32
}

func (i *jsInstance) HasExport(name string) bool {
	return i.exports[name]
}

func withSyncWASMCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, syncWASMCallCtxKey{}, true)
}

func (i *jsInstance) Invoke(
	ctx context.Context,
	export string,
	trigger []byte,
	env WASMCallEnv,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fmt.Errorf("%w: WASM instance %q is closed", ErrFatalNode, i.name)
	}
	if !i.exports[export] {
		return fmt.Errorf("%w: WASM instance %q missing export %q", ErrFatalNode, i.name, export)
	}

	callCtx := withSyncWASMCall(ctx)
	var cancel context.CancelFunc
	if i.callTimeout > 0 {
		callCtx, cancel = context.WithTimeout(callCtx, i.callTimeout)
		defer cancel()
	}

	i.arena.reset()
	i.activeCtx = callCtx
	i.activeEnv = env
	i.activeTrigger = trigger
	i.guestErrMsg = ""
	i.hostErr = nil
	i.fatalErr = nil
	i.procExited = false
	i.procExitCode = 0

	var rc int32
	jsCallErr := recoverJS(func() {
		res := i.jsExports.Get(export).Invoke()
		if res.Type() == js.TypeNumber {
			rc = int32(res.Int())
		}
	})

	// Scrub per-call references immediately.
	i.arena.reset()
	i.activeCtx = nil
	i.activeEnv = nil
	i.activeTrigger = nil

	if ctx.Err() != nil {
		_ = i.closeLocked()
		return ctx.Err()
	}

	if i.fatalErr != nil {
		_ = i.closeLocked()
		return i.fatalErr
	}

	if i.procExited || jsCallErr != nil {
		_ = i.closeLocked()
		if i.procExited {
			return fmt.Errorf("%w: WASM %s.%s exited via proc_exit(%d)", ErrFatalNode, i.name, export, i.procExitCode)
		}
		return fmt.Errorf("%w: WASM %s.%s trap: %w", ErrFatalNode, i.name, export, jsCallErr)
	}

	if rc == wasmabi.StatusOK && i.hostErr == nil {
		return nil
	}

	switch rc {
	case wasmabi.StatusCapabilityDenied:
		if i.hostErr != nil && errors.Is(i.hostErr, ErrCapabilityDenied) {
			return i.hostErr
		}
		if i.guestErrMsg != "" {
			return fmt.Errorf("%w: %s", ErrCapabilityDenied, i.guestErrMsg)
		}
		return ErrCapabilityDenied

	case wasmabi.StatusError, wasmabi.StatusUnknownPort:
		if i.hostErr != nil {
			return i.hostErr
		}
		if i.guestErrMsg != "" {
			return errors.New(i.guestErrMsg)
		}
		return fmt.Errorf("WASM guest %s.%s failed with status %d", i.name, export, rc)
	}

	_ = i.closeLocked()
	if i.guestErrMsg != "" {
		return fmt.Errorf("%w: WASM %s.%s fault (rc=%d): %s", ErrFatalNode, i.name, export, rc, i.guestErrMsg)
	}
	if i.hostErr != nil {
		return fmt.Errorf("%w: WASM %s.%s fault: %w", ErrFatalNode, i.name, export, i.hostErr)
	}
	return fmt.Errorf("%w: WASM %s.%s fault (rc=%d)", ErrFatalNode, i.name, export, rc)
}

func (i *jsInstance) Close(_ context.Context) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.closeLocked()
}

func (i *jsInstance) closeLocked() error {
	if i.closed {
		return nil
	}
	i.closed = true
	i.arena.reset()
	for _, fn := range i.jsFuncs {
		fn.Release()
	}
	i.jsFuncs = nil
	i.jsBridgeInst = js.Undefined()
	i.retView = js.Undefined()
	i.hasRetView = false
	i.jsInst = js.Undefined()
	i.jsExports = js.Undefined()
	i.jsMemory = js.Undefined()
	i.hasMemory = false
	return nil
}

// bindFunc wraps fn in a panic-safe js.Func so a Go panic inside a synchronous
// host import can never unwind across Go's js/wasm resume boundary.
func (i *jsInstance) bindFunc(defaultRet any, fn func(this js.Value, args []js.Value) any) js.Value {
	jf := js.FuncOf(func(this js.Value, args []js.Value) (ret any) {
		defer func() {
			if r := recover(); r != nil {
				if i.fatalErr == nil {
					i.fatalErr = fmt.Errorf("%w: host callback panic: %v", ErrFatalNode, r)
				}
				if i.hasRetView {
					var zero [8]byte
					js.CopyBytesToJS(i.retView, zero[:])
				}
				ret = defaultRet
			}
		}()
		return fn(this, args)
	})
	i.jsFuncs = append(i.jsFuncs, jf)
	return jf.Value
}

func (i *jsInstance) retU64(val uint64) any {
	if i.hasRetView {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], val)
		js.CopyBytesToJS(i.retView, b[:])
	}
	return nil
}

func (i *jsInstance) memWrite(offset int, data []byte) bool {
	if !i.hasMemory || offset < 0 {
		return false
	}
	if len(data) == 0 {
		return true
	}
	buf := i.jsMemory.Get("buffer")
	byteLen := buf.Get("byteLength").Int()
	if offset+len(data) > byteLen {
		return false
	}
	view := js.Global().Get("Uint8Array").New(buf, offset, len(data))
	js.CopyBytesToJS(view, data)
	return true
}

func (i *jsInstance) memRead(offset, length int) ([]byte, bool) {
	if !i.hasMemory || offset < 0 || length < 0 {
		return nil, false
	}
	if length == 0 {
		return nil, true
	}
	buf := i.jsMemory.Get("buffer")
	byteLen := buf.Get("byteLength").Int()
	if offset+length > byteLen {
		return nil, false
	}
	out := make([]byte, length)
	view := js.Global().Get("Uint8Array").New(buf, offset, length)
	js.CopyBytesToGo(out, view)
	return out, true
}

func (i *jsInstance) memWriteU32(offset int, val uint32) bool {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], val)
	return i.memWrite(offset, b[:])
}

func (i *jsInstance) memWriteU64(offset int, val uint64) bool {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], val)
	return i.memWrite(offset, b[:])
}

func (i *jsInstance) buildImports(m *jsCompiledModule, wasmInstCtor js.Value) (js.Value, error) {
	goHandlers := i.buildGoHandlers()
	objCtor := js.Global().Get("Object")

	var bridgeExports js.Value
	if m.hasBridge {
		bridgeImports := objCtor.New()
		goNS := objCtor.New()
		for _, imp := range m.bridged {
			key := bridgeExportKey(imp.module, imp.name)
			if fn, ok := goHandlers[key]; ok {
				goNS.Set(key, fn)
			}
		}
		bridgeImports.Set("go", goNS)

		var bridgeInst js.Value
		if err := recoverJS(func() {
			bridgeInst = wasmInstCtor.New(m.jsBridgeMod, bridgeImports)
		}); err != nil {
			return js.Undefined(), err
		}
		i.jsBridgeInst = bridgeInst
		bridgeExports = bridgeInst.Get("exports")
		bridgeMemBuf := bridgeExports.Get("memory").Get("buffer")
		i.retView = js.Global().Get("Uint8Array").New(bridgeMemBuf, 0, 8)
		i.hasRetView = true
	}

	imports := objCtor.New()
	nsMap := make(map[string]js.Value, 3)
	ensureNS := func(modName string) js.Value {
		if ns, ok := nsMap[modName]; ok {
			return ns
		}
		ns := objCtor.New()
		nsMap[modName] = ns
		imports.Set(modName, ns)
		return ns
	}

	bridgedSet := make(map[string]bool, len(m.bridged))
	for _, imp := range m.bridged {
		key := bridgeExportKey(imp.module, imp.name)
		bridgedSet[key] = true
		ensureNS(imp.module).Set(imp.name, bridgeExports.Get(key))
	}
	stubSet := make(map[string]bool, len(m.stubs))
	for _, st := range m.stubs {
		key := bridgeExportKey(st.module, st.name)
		stubSet[key] = true
		ensureNS(st.module).Set(st.name, bridgeExports.Get(key))
	}
	for _, imp := range m.funcImports {
		key := bridgeExportKey(imp.module, imp.name)
		if bridgedSet[key] || stubSet[key] {
			continue
		}
		if fn, ok := goHandlers[key]; ok {
			ensureNS(imp.module).Set(imp.name, fn)
		}
	}

	return imports, nil
}

// buildGoHandlers registers all host-backed WASI, Extism, and Nebula functions
// using i32-lowered signatures (every WASM i64 parameter arrives as two i32
// arguments lo, hi; every WASM i64 return is written to i.retView via retU64)
// so JavaScript BigInt values never cross Go's syscall/js bridge.
func (i *jsInstance) buildGoHandlers() map[string]js.Value {
	handlers := make(map[string]js.Value, 40)
	reg := func(mod, name string, defaultRet any, fn func(this js.Value, args []js.Value) any) {
		handlers[bridgeExportKey(mod, name)] = i.bindFunc(defaultRet, fn)
	}

	// 1. Confined WASI preview 1 ("wasi_snapshot_preview1"): empty FS, empty env/args, discarded stdio.
	const wasiNS = "wasi_snapshot_preview1"
	noopOKFn := i.bindFunc(wasiESuccess, func(js.Value, []js.Value) any {
		return wasiESuccess
	})
	zeroPairFn := i.bindFunc(wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return wasiEInval
		}
		if !i.memWriteU32(args[0].Int(), 0) || !i.memWriteU32(args[1].Int(), 0) {
			return wasiEInval
		}
		return wasiESuccess
	})
	handlers[bridgeExportKey(wasiNS, "args_sizes_get")] = zeroPairFn
	handlers[bridgeExportKey(wasiNS, "environ_sizes_get")] = zeroPairFn
	handlers[bridgeExportKey(wasiNS, "args_get")] = noopOKFn
	handlers[bridgeExportKey(wasiNS, "environ_get")] = noopOKFn
	handlers[bridgeExportKey(wasiNS, "sched_yield")] = noopOKFn

	reg(wasiNS, "proc_exit", nil, func(_ js.Value, args []js.Value) any {
		i.procExited = true
		if len(args) > 0 {
			i.procExitCode = int32(args[0].Int())
		}
		return nil
	})

	// Lowered from (id: i32, precision: i64, timePtr: i32) -> i32 to (id, precLo, precHi, timePtr).
	reg(wasiNS, "clock_time_get", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return wasiEInval
		}
		if !i.memWriteU64(args[3].Int(), uint64(time.Now().UnixNano())) {
			return wasiEInval
		}
		return wasiESuccess
	})

	reg(wasiNS, "clock_res_get", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || !i.memWriteU64(args[1].Int(), 1000) {
			return wasiEInval
		}
		return wasiESuccess
	})

	reg(wasiNS, "random_get", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return wasiEInval
		}
		bufPtr := args[0].Int()
		bufLen := args[1].Int()
		if bufLen < 0 || bufLen > (1<<20) {
			return wasiEInval
		}
		rnd := make([]byte, bufLen)
		if _, err := rand.Read(rnd); err != nil {
			return wasiEInval
		}
		if !i.memWrite(bufPtr, rnd) {
			return wasiEInval
		}
		return wasiESuccess
	})

	reg(wasiNS, "fd_write", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return wasiEInval
		}
		fd := args[0].Int()
		if fd != 1 && fd != 2 {
			return wasiEBadf
		}
		iovsPtr := args[1].Int()
		iovsLen := args[2].Int()
		nwrittenPtr := args[3].Int()
		if iovsLen < 0 || iovsLen > 4096 {
			return wasiEInval
		}
		rawIOVs, ok := i.memRead(iovsPtr, iovsLen*8)
		if !ok {
			return wasiEInval
		}
		var total uint32
		for idx := 0; idx < iovsLen; idx++ {
			total += binary.LittleEndian.Uint32(rawIOVs[idx*8+4 : idx*8+8])
		}
		if !i.memWriteU32(nwrittenPtr, total) {
			return wasiEInval
		}
		return wasiESuccess
	})

	reg(wasiNS, "fd_read", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return wasiEInval
		}
		if args[0].Int() != 0 {
			return wasiEBadf
		}
		if !i.memWriteU32(args[3].Int(), 0) {
			return wasiEInval
		}
		return wasiESuccess
	})

	reg(wasiNS, "fd_fdstat_get", wasiEInval, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return wasiEInval
		}
		fd := args[0].Int()
		if fd < 0 || fd > 2 {
			return wasiEBadf
		}
		var stat [24]byte
		stat[0] = 2 // CHARACTER_DEVICE
		if !i.memWrite(args[1].Int(), stat[:]) {
			return wasiEInval
		}
		return wasiESuccess
	})

	// 2. Extism memory handle kernel ("extism:host/env").
	const extNS = "extism:host/env"
	reg(extNS, "alloc", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		n := u64FromArgs(args, 0)
		if n > uint64(maxExtismArenaBytes) {
			i.fatalErr = fmt.Errorf("%w: Extism alloc(%d) exceeds %d-byte limit", ErrFatalNode, n, maxExtismArenaBytes)
			return i.retU64(0)
		}
		ptr, err := i.arena.alloc(int(n))
		if err != nil {
			i.fatalErr = fmt.Errorf("%w: %v", ErrFatalNode, err)
			return i.retU64(0)
		}
		return i.retU64(ptr)
	})

	reg(extNS, "free", nil, func(_ js.Value, args []js.Value) any {
		if len(args) >= 2 {
			i.arena.free(u64FromArgs(args, 0))
		}
		return nil
	})

	lenFn := i.bindFunc(nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		n, _ := i.arena.length(u64FromArgs(args, 0))
		return i.retU64(n)
	})
	handlers[bridgeExportKey(extNS, "length")] = lenFn
	handlers[bridgeExportKey(extNS, "length_unsafe")] = lenFn

	reg(extNS, "load_u64", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		blk, off, ok := i.arena.resolve(u64FromArgs(args, 0), 8)
		if !ok {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism load_u64", ErrFatalNode)
			return i.retU64(0)
		}
		return i.retU64(binary.LittleEndian.Uint64(blk[off : off+8]))
	})

	reg(extNS, "load_u8", 0, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return 0
		}
		blk, off, ok := i.arena.resolve(u64FromArgs(args, 0), 1)
		if !ok {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism load_u8", ErrFatalNode)
			return 0
		}
		return int(blk[off])
	})

	reg(extNS, "store_u64", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return nil
		}
		blk, off, ok := i.arena.resolve(u64FromArgs(args, 0), 8)
		if !ok {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism store_u64", ErrFatalNode)
			return nil
		}
		binary.LittleEndian.PutUint64(blk[off:off+8], u64FromArgs(args, 2))
		return nil
	})

	reg(extNS, "store_u8", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 3 {
			return nil
		}
		blk, off, ok := i.arena.resolve(u64FromArgs(args, 0), 1)
		if !ok {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism store_u8", ErrFatalNode)
			return nil
		}
		blk[off] = byte(args[2].Int() & 0xff)
		return nil
	})

	reg(extNS, "input_length", nil, func(js.Value, []js.Value) any {
		return i.retU64(uint64(len(i.activeTrigger)))
	})

	reg(extNS, "input_load_u64", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		off := u64FromArgs(args, 0)
		if off+8 > uint64(len(i.activeTrigger)) {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism input_load_u64", ErrFatalNode)
			return i.retU64(0)
		}
		return i.retU64(binary.LittleEndian.Uint64(i.activeTrigger[off : off+8]))
	})

	reg(extNS, "input_load_u8", 0, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return 0
		}
		off := u64FromArgs(args, 0)
		if off >= uint64(len(i.activeTrigger)) {
			i.fatalErr = fmt.Errorf("%w: out-of-bounds Extism input_load_u8", ErrFatalNode)
			return 0
		}
		return int(i.activeTrigger[off])
	})

	reg(extNS, "output_set", nil, func(_ js.Value, args []js.Value) any {
		// Nebula guests emit via nebula:host/v1 write_outlet; consume handle if passed.
		if len(args) >= 2 {
			i.arena.free(u64FromArgs(args, 0))
		}
		return nil
	})

	reg(extNS, "error_set", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return nil
		}
		msgBytes, err := i.arena.readAndFree(u64FromArgs(args, 0), 16<<10)
		if err == nil {
			i.guestErrMsg = string(msgBytes)
		}
		return nil
	})

	reg(extNS, "config_get", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		keyBytes, err := i.arena.readAndFree(u64FromArgs(args, 0), 1024)
		if err != nil {
			return i.retU64(0)
		}
		raw, ok := i.configJSON[string(keyBytes)]
		if !ok {
			return i.retU64(0)
		}
		ptr, err := i.arena.allocBytes(raw)
		if err != nil {
			return i.retU64(0)
		}
		return i.retU64(ptr)
	})

	reg(extNS, "var_get", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return i.retU64(0)
		}
		keyBytes, err := i.arena.readAndFree(u64FromArgs(args, 0), 1024)
		if err != nil {
			return i.retU64(0)
		}
		val, ok := i.vars[string(keyBytes)]
		if !ok {
			return i.retU64(0)
		}
		ptr, err := i.arena.allocBytes(val)
		if err != nil {
			return i.retU64(0)
		}
		return i.retU64(ptr)
	})

	reg(extNS, "var_set", nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return nil
		}
		keyBytes, err := i.arena.readAndFree(u64FromArgs(args, 0), 1024)
		if err != nil {
			return nil
		}
		valPtr := u64FromArgs(args, 2)
		if valPtr == 0 {
			if old, ok := i.vars[string(keyBytes)]; ok {
				i.varBytes -= len(old)
				delete(i.vars, string(keyBytes))
			}
			return nil
		}
		valBytes, err := i.arena.readAndFree(valPtr, 1<<20)
		if err != nil {
			return nil
		}
		oldLen := len(i.vars[string(keyBytes)])
		if i.varBytes-oldLen+len(valBytes) > (1 << 20) {
			i.fatalErr = fmt.Errorf("%w: Extism var_set exceeds 1 MiB limit", ErrFatalNode)
			return nil
		}
		i.varBytes = i.varBytes - oldLen + len(valBytes)
		i.vars[string(keyBytes)] = valBytes
		return nil
	})

	// Block Extism's raw built-in HTTP import; all network I/O must use capability-scoped nebula:host/v1.
	reg(extNS, "http_request", nil, func(_ js.Value, args []js.Value) any {
		if len(args) >= 2 {
			i.arena.free(u64FromArgs(args, 0))
		}
		if len(args) >= 4 {
			i.arena.free(u64FromArgs(args, 2))
		}
		i.fatalErr = fmt.Errorf("%w: direct extism:host/env http_request forbidden by Nebula sandbox", ErrFatalNode)
		return i.retU64(0)
	})
	reg(extNS, "http_status_code", 0, func(js.Value, []js.Value) any { return 0 })

	discardExtLog := i.bindFunc(nil, func(_ js.Value, args []js.Value) any {
		if len(args) >= 2 {
			i.arena.free(u64FromArgs(args, 0))
		}
		return nil
	})
	for _, ln := range []string{"log_info", "log_warn", "log_error", "log_debug", "log_trace"} {
		handlers[bridgeExportKey(extNS, ln)] = discardExtLog
	}

	// 3. Nebula host ABI v1 ("nebula:host/v1").
	const nebNS = wasmabi.HostNamespace
	reg(nebNS, wasmabi.HostFuncReadInlet, nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || i.activeEnv == nil {
			return i.retU64(0)
		}
		namePtr := u64FromArgs(args, 0)
		if namePtr == 0 {
			return i.retU64(0)
		}
		nameBytes, err := i.arena.readAndFree(namePtr, 1024)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		val, exists := i.activeEnv.ReadInlet(string(nameBytes))
		if !exists {
			return i.retU64(0)
		}
		wv, err := ValueToWire(val)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		encoded, err := wasmabi.EncodeWireValue(wv)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		outPtr, err := i.arena.allocBytes(encoded)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		return i.retU64(outPtr)
	})

	reg(nebNS, wasmabi.HostFuncWriteOutlet, int(wasmabi.StatusError), func(_ js.Value, args []js.Value) any {
		if len(args) < 4 || i.activeEnv == nil {
			return int(wasmabi.StatusError)
		}
		namePtr := u64FromArgs(args, 0)
		valPtr := u64FromArgs(args, 2)
		if namePtr == 0 || valPtr == 0 {
			return int(wasmabi.StatusError)
		}
		nameBytes, nameErr := i.arena.readAndFree(namePtr, 1024)
		valBytes, valErr := i.arena.readAndFree(valPtr, wasmabi.MaxWireBytes)
		if nameErr != nil {
			i.hostErr = nameErr
			return int(wasmabi.StatusError)
		}
		if valErr != nil {
			i.hostErr = valErr
			return int(wasmabi.StatusError)
		}
		wv, err := wasmabi.DecodeWireValue(valBytes)
		if err != nil {
			i.hostErr = err
			return int(wasmabi.StatusError)
		}
		val, err := WireToValue(wv)
		if err != nil {
			i.hostErr = err
			return int(wasmabi.StatusError)
		}
		if err := i.activeEnv.WriteOutlet(i.activeCtx, string(nameBytes), val); err != nil {
			i.hostErr = err
			if errors.Is(err, nodegraph.ErrUnknownPort) {
				return int(wasmabi.StatusUnknownPort)
			}
			return int(wasmabi.StatusError)
		}
		return int(wasmabi.StatusOK)
	})

	reg(nebNS, wasmabi.HostFuncGetParam, nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || i.activeEnv == nil {
			return i.retU64(0)
		}
		namePtr := u64FromArgs(args, 0)
		if namePtr == 0 {
			return i.retU64(0)
		}
		nameBytes, err := i.arena.readAndFree(namePtr, 1024)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		rawJSON, exists := i.activeEnv.GetParamJSON(string(nameBytes))
		if !exists || len(rawJSON) == 0 {
			return i.retU64(0)
		}
		outPtr, err := i.arena.allocBytes(rawJSON)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		return i.retU64(outPtr)
	})

	reg(nebNS, wasmabi.HostFuncLog, nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 3 || i.activeEnv == nil {
			return nil
		}
		rawLevel := int32(args[0].Int())
		msgPtr := u64FromArgs(args, 1)
		if msgPtr == 0 {
			return nil
		}
		msgBytes, err := i.arena.readAndFree(msgPtr, 16<<10)
		if err != nil {
			i.hostErr = err
			return nil
		}
		level := DiagInfo
		switch rawLevel {
		case wasmabi.LogWarn:
			level = DiagWarn
		case wasmabi.LogError:
			level = DiagError
		}
		i.activeEnv.Log(level, strings.TrimSpace(string(msgBytes)))
		return nil
	})

	reg(nebNS, wasmabi.HostFuncFetchHTTP, nil, func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || i.activeEnv == nil {
			return i.retU64(0)
		}
		reqPtr := u64FromArgs(args, 0)
		if reqPtr == 0 {
			return i.retU64(0)
		}
		reqBytes, err := i.arena.readAndFree(reqPtr, wasmabi.MaxHTTPReqBytes)
		if err != nil {
			i.hostErr = err
			respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, err.Error())
			if outPtr, wErr := i.arena.allocBytes(respBytes); wErr == nil {
				return i.retU64(outPtr)
			}
			return i.retU64(0)
		}

		var req wasmabi.HTTPRequestWire
		if err := json.Unmarshal(reqBytes, &req); err != nil {
			i.hostErr = err
			respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, "invalid HTTP request JSON")
			if outPtr, wErr := i.arena.allocBytes(respBytes); wErr == nil {
				return i.retU64(outPtr)
			}
			return i.retU64(0)
		}

		resp, err := i.activeEnv.FetchHTTP(i.activeCtx, req.Method, req.URL)
		if err != nil {
			i.hostErr = err
			code := wasmabi.StatusError
			if errors.Is(err, ErrCapabilityDenied) {
				code = wasmabi.StatusCapabilityDenied
			}
			respBytes := wasmabi.EncodeHTTPError(code, err.Error())
			if outPtr, wErr := i.arena.allocBytes(respBytes); wErr == nil {
				return i.retU64(outPtr)
			}
			return i.retU64(0)
		}

		encoded, err := wasmabi.EncodeHTTPSuccess(wasmabi.HTTPResponseWire{
			StatusCode:  resp.StatusCode,
			ContentType: resp.ContentType,
			FinalURL:    resp.FinalURL,
			Body:        resp.Body,
		})
		if err != nil {
			i.hostErr = err
			respBytes := wasmabi.EncodeHTTPError(wasmabi.StatusError, err.Error())
			if outPtr, wErr := i.arena.allocBytes(respBytes); wErr == nil {
				return i.retU64(outPtr)
			}
			return i.retU64(0)
		}
		outPtr, err := i.arena.allocBytes(encoded)
		if err != nil {
			i.hostErr = err
			return i.retU64(0)
		}
		return i.retU64(outPtr)
	})

	return handlers
}

// u64FromArgs reconstructs a 64-bit unsigned integer from two lowered i32 JS
// Number arguments (lo = args[idx], hi = args[idx+1]).
func u64FromArgs(args []js.Value, idx int) uint64 {
	if idx+1 >= len(args) {
		return 0
	}
	lo := uint32(int32(args[idx].Int()))
	hi := uint32(int32(args[idx+1].Int()))
	return uint64(lo) | (uint64(hi) << 32)
}

func recoverJS(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			switch x := r.(type) {
			case error:
				err = x
			default:
				err = fmt.Errorf("%v", x)
			}
		}
	}()
	fn()
	return nil
}

const (
	wasmValI32 byte = 0x7f
	wasmValI64 byte = 0x7e
	wasmValF32 byte = 0x7d
	wasmValF64 byte = 0x7c
)

type wasmFuncType struct {
	params  []byte
	results []byte
}

type wasmFuncImport struct {
	module string
	name   string
	sig    wasmFuncType
}

type wasmStubImport struct {
	module string
	name   string
	sig    wasmFuncType
	errno  byte
}

func bridgeExportKey(mod, name string) string {
	return mod + "::" + name
}

func isGoWASIImport(name string) bool {
	switch name {
	case "args_sizes_get", "environ_sizes_get", "args_get", "environ_get",
		"sched_yield", "proc_exit", "clock_time_get", "clock_res_get",
		"random_get", "fd_write", "fd_read", "fd_fdstat_get":
		return true
	default:
		return false
	}
}

func wasiStubErrno(name string) byte {
	if name == "poll_oneoff" || strings.HasPrefix(name, "fd_") || strings.HasPrefix(name, "path_") {
		return wasiEBadf
	}
	return wasiENosys
}

func isKnownHostImport(mod, name string) bool {
	switch mod {
	case "extism:host/env":
		switch name {
		case "alloc", "free", "length", "length_unsafe", "load_u64", "load_u8",
			"store_u64", "store_u8", "input_length", "input_load_u64", "input_load_u8",
			"output_set", "error_set", "config_get", "var_get", "var_set",
			"http_request", "http_status_code",
			"log_info", "log_warn", "log_error", "log_debug", "log_trace":
			return true
		}
	case wasmabi.HostNamespace:
		switch name {
		case wasmabi.HostFuncReadInlet, wasmabi.HostFuncWriteOutlet,
			wasmabi.HostFuncGetParam, wasmabi.HostFuncLog, wasmabi.HostFuncFetchHTTP:
			return true
		}
	}
	return false
}

func sigUsesI64(sig wasmFuncType) bool {
	return bytes.IndexByte(sig.params, wasmValI64) >= 0 || bytes.IndexByte(sig.results, wasmValI64) >= 0
}

// buildABIBridgeWASM synthesizes a tiny, deterministic pure-WebAssembly v1
// trampoline module that lowers i64 parameters/results into (i32, i32) pairs
// and 8-byte memory loads so JavaScript BigInt values never cross Go's
// syscall/js bridge (which lacks BigInt type flags in wasm_exec.js), and emits
// zero-crossing pure-WASM stubs for confined WASI syscalls.
func buildABIBridgeWASM(funcImports []wasmFuncImport) ([]byte, []wasmFuncImport, []wasmStubImport) {
	var (
		bridged []wasmFuncImport
		stubs   []wasmStubImport
		seen    = make(map[string]bool, len(funcImports))
	)
	for _, imp := range funcImports {
		key := bridgeExportKey(imp.module, imp.name)
		if seen[key] {
			continue
		}
		seen[key] = true

		if imp.module == "wasi_snapshot_preview1" && !isGoWASIImport(imp.name) {
			stubs = append(stubs, wasmStubImport{
				module: imp.module,
				name:   imp.name,
				sig:    imp.sig,
				errno:  wasiStubErrno(imp.name),
			})
			continue
		}
		known := (imp.module == "wasi_snapshot_preview1" && isGoWASIImport(imp.name)) ||
			isKnownHostImport(imp.module, imp.name)
		if known && sigUsesI64(imp.sig) && len(imp.sig.results) <= 1 {
			bridged = append(bridged, imp)
		}
	}

	if len(bridged) == 0 && len(stubs) == 0 {
		return nil, nil, nil
	}

	var mod bytes.Buffer
	mod.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})

	// Section 1: Type section (2*len(bridged) + len(stubs) function types).
	var typeSec bytes.Buffer
	writeULEB128U32(&typeSec, uint32(2*len(bridged)+len(stubs)))
	for _, imp := range bridged {
		var loweredParams []byte
		for _, pt := range imp.sig.params {
			if pt == wasmValI64 {
				loweredParams = append(loweredParams, wasmValI32, wasmValI32)
			} else {
				loweredParams = append(loweredParams, pt)
			}
		}
		var loweredResults []byte
		if len(imp.sig.results) == 1 && imp.sig.results[0] == wasmValI64 {
			loweredResults = nil // written into bridge memory[0..8]
		} else {
			loweredResults = imp.sig.results
		}
		writeWASMFuncType(&typeSec, loweredParams, loweredResults)
		writeWASMFuncType(&typeSec, imp.sig.params, imp.sig.results)
	}
	for _, st := range stubs {
		writeWASMFuncType(&typeSec, st.sig.params, st.sig.results)
	}
	writeWASMSection(&mod, 1, typeSec.Bytes())

	// Section 2: Import section (lowered Go callbacks).
	if len(bridged) > 0 {
		var impSec bytes.Buffer
		writeULEB128U32(&impSec, uint32(len(bridged)))
		for k, imp := range bridged {
			writeWASMName(&impSec, "go")
			writeWASMName(&impSec, bridgeExportKey(imp.module, imp.name))
			impSec.WriteByte(0x00) // func import
			writeULEB128U32(&impSec, uint32(2*k))
		}
		writeWASMSection(&mod, 2, impSec.Bytes())
	}

	// Section 3: Function section (len(bridged) + len(stubs) defined functions).
	var fnSec bytes.Buffer
	writeULEB128U32(&fnSec, uint32(len(bridged)+len(stubs)))
	for k := range bridged {
		writeULEB128U32(&fnSec, uint32(2*k+1))
	}
	for s := range stubs {
		writeULEB128U32(&fnSec, uint32(2*len(bridged)+s))
	}
	writeWASMSection(&mod, 3, fnSec.Bytes())

	// Section 5: Memory section (1 fixed 64 KiB page for the 8-byte i64 return cell).
	writeWASMSection(&mod, 5, []byte{0x01, 0x01, 0x01, 0x01})

	// Section 7: Export section ("memory" + bridged trampolines + WASI stubs).
	var expSec bytes.Buffer
	writeULEB128U32(&expSec, uint32(1+len(bridged)+len(stubs)))
	writeWASMName(&expSec, "memory")
	expSec.WriteByte(0x02) // mem export
	writeULEB128U32(&expSec, 0)
	for k, imp := range bridged {
		writeWASMName(&expSec, bridgeExportKey(imp.module, imp.name))
		expSec.WriteByte(0x00) // func export
		writeULEB128U32(&expSec, uint32(len(bridged)+k))
	}
	for s, st := range stubs {
		writeWASMName(&expSec, bridgeExportKey(st.module, st.name))
		expSec.WriteByte(0x00) // func export
		writeULEB128U32(&expSec, uint32(2*len(bridged)+s))
	}
	writeWASMSection(&mod, 7, expSec.Bytes())

	// Section 10: Code section.
	var codeSec bytes.Buffer
	writeULEB128U32(&codeSec, uint32(len(bridged)+len(stubs)))
	for k, imp := range bridged {
		var body bytes.Buffer
		body.WriteByte(0x00) // 0 local declarations
		for pIdx, pt := range imp.sig.params {
			if pt == wasmValI64 {
				// Low 32 bits: i32.wrap_i64(local.get $pIdx)
				body.WriteByte(0x20)
				writeULEB128U32(&body, uint32(pIdx))
				body.WriteByte(0xa7)
				// High 32 bits: i32.wrap_i64(i64.shr_u(local.get $pIdx, 32))
				body.WriteByte(0x20)
				writeULEB128U32(&body, uint32(pIdx))
				body.WriteByte(0x42)
				body.WriteByte(0x20)
				body.WriteByte(0x88)
				body.WriteByte(0xa7)
			} else {
				body.WriteByte(0x20)
				writeULEB128U32(&body, uint32(pIdx))
			}
		}
		body.WriteByte(0x10) // call $k
		writeULEB128U32(&body, uint32(k))
		if len(imp.sig.results) == 1 && imp.sig.results[0] == wasmValI64 {
			body.WriteByte(0x41) // i32.const 0
			body.WriteByte(0x00)
			body.WriteByte(0x29) // i64.load align=8 offset=0
			body.WriteByte(0x03)
			body.WriteByte(0x00)
		}
		body.WriteByte(0x0b) // end
		writeULEB128U32(&codeSec, uint32(body.Len()))
		codeSec.Write(body.Bytes())
	}
	for _, st := range stubs {
		var body bytes.Buffer
		body.WriteByte(0x00) // 0 local declarations
		for _, rt := range st.sig.results {
			switch rt {
			case wasmValI32:
				body.WriteByte(0x41)
				body.WriteByte(st.errno)
			case wasmValI64:
				body.WriteByte(0x42)
				body.WriteByte(st.errno)
			case wasmValF32:
				body.Write([]byte{0x43, 0, 0, 0, 0})
			case wasmValF64:
				body.Write([]byte{0x44, 0, 0, 0, 0, 0, 0, 0, 0})
			}
		}
		body.WriteByte(0x0b) // end
		writeULEB128U32(&codeSec, uint32(body.Len()))
		codeSec.Write(body.Bytes())
	}
	writeWASMSection(&mod, 10, codeSec.Bytes())

	return mod.Bytes(), bridged, stubs
}

func writeWASMFuncType(buf *bytes.Buffer, params, results []byte) {
	buf.WriteByte(0x60)
	writeULEB128U32(buf, uint32(len(params)))
	buf.Write(params)
	writeULEB128U32(buf, uint32(len(results)))
	buf.Write(results)
}

func writeWASMName(buf *bytes.Buffer, s string) {
	writeULEB128U32(buf, uint32(len(s)))
	buf.WriteString(s)
}

func writeWASMSection(buf *bytes.Buffer, secID byte, payload []byte) {
	buf.WriteByte(secID)
	writeULEB128U32(buf, uint32(len(payload)))
	buf.Write(payload)
}

// inspectAndCapWASMModule validates the WASM v1 binary header, extracts function
// import signatures from Sections 1 & 2, and rewrites any Memory section (id=5)
// limits so linear memory cannot grow past maxPages.
func inspectAndCapWASMModule(raw []byte, maxPages uint32) ([]byte, []wasmFuncImport, error) {
	if len(raw) < 8 || !bytes.Equal(raw[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		return nil, nil, errors.New("invalid WebAssembly binary header")
	}
	if len(raw) == 8 {
		return raw, nil, nil
	}

	var (
		out         bytes.Buffer
		funcTypes   []wasmFuncType
		funcImports []wasmFuncImport
	)
	out.Grow(len(raw) + 8)
	out.Write(raw[:8])

	pos := 8
	for pos < len(raw) {
		secStart := pos
		secID := raw[pos]
		pos++
		secLen, n, err := readULEB128U32(raw[pos:])
		if err != nil {
			return nil, nil, fmt.Errorf("malformed section %d length: %w", secID, err)
		}
		pos += n
		if int(secLen) < 0 || pos+int(secLen) > len(raw) {
			return nil, nil, fmt.Errorf("truncated section %d", secID)
		}
		payload := raw[pos : pos+int(secLen)]
		pos += int(secLen)

		switch secID {
		case 1:
			parsedTypes, tErr := parseWASMTypeSection(payload)
			if tErr != nil {
				return nil, nil, tErr
			}
			funcTypes = parsedTypes
			out.Write(raw[secStart:pos])

		case 2:
			parsedImps, iErr := parseWASMImportSection(payload, funcTypes)
			if iErr != nil {
				return nil, nil, iErr
			}
			funcImports = parsedImps
			out.Write(raw[secStart:pos])

		case 5:
			rewritten, mErr := rewriteMemorySection(payload, maxPages)
			if mErr != nil {
				return nil, nil, mErr
			}
			out.WriteByte(5)
			writeULEB128U32(&out, uint32(len(rewritten)))
			out.Write(rewritten)

		default:
			out.Write(raw[secStart:pos])
		}
	}
	return out.Bytes(), funcImports, nil
}

func parseWASMTypeSection(payload []byte) ([]wasmFuncType, error) {
	count, n, err := readULEB128U32(payload)
	if err != nil {
		return nil, fmt.Errorf("malformed type count: %w", err)
	}
	cur := payload[n:]
	types := make([]wasmFuncType, 0, count)
	for idx := uint32(0); idx < count; idx++ {
		if len(cur) == 0 || cur[0] != 0x60 {
			return nil, errors.New("unsupported or truncated WASM functype")
		}
		cur = cur[1:]
		pCount, pn, pErr := readULEB128U32(cur)
		if pErr != nil || int(pCount) < 0 || pn+int(pCount) > len(cur) {
			return nil, errors.New("malformed WASM functype params")
		}
		cur = cur[pn:]
		params := bytes.Clone(cur[:pCount])
		cur = cur[pCount:]

		rCount, rn, rErr := readULEB128U32(cur)
		if rErr != nil || int(rCount) < 0 || rn+int(rCount) > len(cur) {
			return nil, errors.New("malformed WASM functype results")
		}
		cur = cur[rn:]
		results := bytes.Clone(cur[:rCount])
		cur = cur[rCount:]

		types = append(types, wasmFuncType{params: params, results: results})
	}
	return types, nil
}

func parseWASMImportSection(payload []byte, funcTypes []wasmFuncType) ([]wasmFuncImport, error) {
	count, n, err := readULEB128U32(payload)
	if err != nil {
		return nil, fmt.Errorf("malformed import count: %w", err)
	}
	cur := payload[n:]
	var imports []wasmFuncImport
	for idx := uint32(0); idx < count; idx++ {
		modName, mn, mErr := readWASMString(cur)
		if mErr != nil {
			return nil, mErr
		}
		cur = cur[mn:]
		fieldName, fn, fErr := readWASMString(cur)
		if fErr != nil {
			return nil, fErr
		}
		cur = cur[fn:]
		if len(cur) == 0 {
			return nil, errors.New("truncated WASM import descriptor")
		}
		kind := cur[0]
		cur = cur[1:]
		switch kind {
		case 0x00: // func
			typeIdx, tn, tErr := readULEB128U32(cur)
			if tErr != nil || int(typeIdx) >= len(funcTypes) {
				return nil, errors.New("invalid WASM function import type index")
			}
			cur = cur[tn:]
			imports = append(imports, wasmFuncImport{
				module: modName,
				name:   fieldName,
				sig:    funcTypes[typeIdx],
			})
		case 0x01: // table
			if len(cur) == 0 {
				return nil, errors.New("truncated WASM table import")
			}
			cur = cur[1:]
			ln, lErr := skipWASMLimits(cur)
			if lErr != nil {
				return nil, lErr
			}
			cur = cur[ln:]
		case 0x02: // mem
			ln, lErr := skipWASMLimits(cur)
			if lErr != nil {
				return nil, lErr
			}
			cur = cur[ln:]
		case 0x03: // global
			if len(cur) < 2 {
				return nil, errors.New("truncated WASM global import")
			}
			cur = cur[2:]
		default:
			return nil, fmt.Errorf("unsupported WASM import descriptor kind 0x%x", kind)
		}
	}
	return imports, nil
}

func readWASMString(b []byte) (string, int, error) {
	n, hdr, err := readULEB128U32(b)
	if err != nil || int(n) < 0 || hdr+int(n) > len(b) {
		return "", 0, errors.New("malformed WASM name")
	}
	return string(b[hdr : hdr+int(n)]), hdr + int(n), nil
}

func skipWASMLimits(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, errors.New("truncated WASM limits")
	}
	flags := b[0]
	pos := 1
	_, mn, err := readULEB128U32(b[pos:])
	if err != nil {
		return 0, err
	}
	pos += mn
	if flags&0x01 != 0 {
		_, xn, xErr := readULEB128U32(b[pos:])
		if xErr != nil {
			return 0, xErr
		}
		pos += xn
	}
	return pos, nil
}

func rewriteMemorySection(payload []byte, maxPages uint32) ([]byte, error) {
	count, n, err := readULEB128U32(payload)
	if err != nil {
		return nil, fmt.Errorf("malformed memory count: %w", err)
	}
	cur := payload[n:]
	var sec bytes.Buffer
	writeULEB128U32(&sec, count)

	for idx := uint32(0); idx < count; idx++ {
		if len(cur) == 0 {
			return nil, errors.New("truncated memory limits")
		}
		flags := cur[0]
		cur = cur[1:]
		if flags&^0x03 != 0 {
			return nil, fmt.Errorf("unsupported WASM memory limit flags 0x%x", flags)
		}
		minPages, mn, err := readULEB128U32(cur)
		if err != nil {
			return nil, fmt.Errorf("malformed memory min pages: %w", err)
		}
		cur = cur[mn:]
		if minPages > maxPages {
			return nil, fmt.Errorf("WASM initial memory (%d pages) exceeds %d-page ceiling", minPages, maxPages)
		}

		effectiveMax := maxPages
		if flags&0x01 != 0 {
			declMax, xn, err := readULEB128U32(cur)
			if err != nil {
				return nil, fmt.Errorf("malformed memory max pages: %w", err)
			}
			cur = cur[xn:]
			if declMax < effectiveMax {
				effectiveMax = declMax
			}
		}
		sec.WriteByte(flags | 0x01)
		writeULEB128U32(&sec, minPages)
		writeULEB128U32(&sec, effectiveMax)
	}
	if len(cur) != 0 {
		return nil, errors.New("trailing bytes in WASM memory section")
	}
	return sec.Bytes(), nil
}

func readULEB128U32(b []byte) (uint32, int, error) {
	var val uint32
	var shift uint
	for i := 0; i < len(b) && i < 5; i++ {
		byt := b[i]
		if i == 4 && (byt&0xf0) != 0 {
			return 0, 0, errors.New("uleb128 u32 overflow")
		}
		val |= uint32(byt&0x7f) << shift
		if byt&0x80 == 0 {
			return val, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, errors.New("unterminated uleb128")
}

func writeULEB128U32(buf *bytes.Buffer, v uint32) {
	for {
		byt := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			byt |= 0x80
		}
		buf.WriteByte(byt)
		if v == 0 {
			return
		}
	}
}
