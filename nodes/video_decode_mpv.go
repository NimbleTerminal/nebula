// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build (darwin || linux || windows) && (amd64 || arm64)

package nodes

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/go-webgpu/goffi/ffi"
	"github.com/go-webgpu/goffi/types"
)

type mpvABIFunc struct {
	symbol unsafe.Pointer
	cif    types.CallInterface
}

func (f *mpvABIFunc) call(result unsafe.Pointer, args ...unsafe.Pointer) error {
	_, err := ffi.CallFunction(&f.cif, f.symbol, result, args)
	runtime.KeepAlive(args)
	if err != nil {
		return fmt.Errorf("libmpv ABI call failed: %w", err)
	}
	return nil
}

func (f *mpvABIFunc) integer(args ...unsafe.Pointer) (int32, error) {
	var res int32
	err := f.call(unsafe.Pointer(&res), args...)
	return res, err
}

type mpvDynLib struct {
	handle unsafe.Pointer
	fns    map[string]*mpvABIFunc
}

var (
	mpvLibOnce sync.Once
	mpvLibInst *mpvDynLib
	mpvLibErr  error
)

func candidateMPVLibraries() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"/opt/homebrew/lib/libmpv.2.dylib",
			"/usr/local/lib/libmpv.2.dylib",
			"libmpv.2.dylib",
			"libmpv.dylib",
		}
	case "windows":
		return []string{"libmpv-2.dll", "mpv-2.dll", "libmpv.dll"}
	default:
		return []string{"libmpv.so.2", "libmpv.so.1", "libmpv.so"}
	}
}

func getMPVDynLib() (*mpvDynLib, error) {
	mpvLibOnce.Do(func() {
		var handle unsafe.Pointer
		var loadErr error
		for _, name := range candidateMPVLibraries() {
			handle, loadErr = ffi.LoadLibrary(name)
			if loadErr == nil && handle != nil {
				break
			}
		}
		if handle == nil {
			mpvLibErr = fmt.Errorf("%w: %v", errMPVUnavailable, loadErr)
			return
		}
		ptr, sint32, voidT := types.PointerTypeDescriptor, types.SInt32TypeDescriptor, types.VoidTypeDescriptor
		specs := []struct {
			name   string
			result *types.TypeDescriptor
			args   []*types.TypeDescriptor
		}{
			{"mpv_create", ptr, nil},
			{"mpv_initialize", sint32, []*types.TypeDescriptor{ptr}},
			{"mpv_terminate_destroy", voidT, []*types.TypeDescriptor{ptr}},
			{"mpv_set_option_string", sint32, []*types.TypeDescriptor{ptr, ptr, ptr}},
			{"mpv_get_property", sint32, []*types.TypeDescriptor{ptr, ptr, sint32, ptr}},
			{"mpv_command", sint32, []*types.TypeDescriptor{ptr, ptr}},
			{"mpv_wait_event", ptr, []*types.TypeDescriptor{ptr, types.DoubleTypeDescriptor}},
			{"mpv_error_string", ptr, []*types.TypeDescriptor{sint32}},
			{"mpv_render_context_create", sint32, []*types.TypeDescriptor{ptr, ptr, ptr}},
			{"mpv_render_context_update", types.UInt64TypeDescriptor, []*types.TypeDescriptor{ptr}},
			{"mpv_render_context_render", sint32, []*types.TypeDescriptor{ptr, ptr}},
			{"mpv_render_context_report_swap", voidT, []*types.TypeDescriptor{ptr}},
			{"mpv_render_context_free", voidT, []*types.TypeDescriptor{ptr}},
		}
		lib := &mpvDynLib{
			handle: handle,
			fns:    make(map[string]*mpvABIFunc, len(specs)),
		}
		for _, sp := range specs {
			fn := &mpvABIFunc{}
			sym, err := ffi.GetSymbol(handle, sp.name)
			if err == nil {
				fn.symbol = sym
				err = ffi.PrepareCallInterface(&fn.cif, types.DefaultCall, sp.result, sp.args)
			}
			if err != nil {
				mpvLibErr = fmt.Errorf("%w: symbol %s: %v", errMPVUnavailable, sp.name, err)
				return
			}
			lib.fns[sp.name] = fn
		}
		mpvLibInst = lib
	})
	return mpvLibInst, mpvLibErr
}

func mpvCString(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return &b[0]
}

func mpvGoString(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	var sb strings.Builder
	for i := range 4096 {
		ch := *(*byte)(unsafe.Add(p, i))
		if ch == 0 {
			break
		}
		sb.WriteByte(ch)
	}
	return sb.String()
}

func (l *mpvDynLib) checkCode(code int32, callErr error) error {
	if callErr != nil {
		return callErr
	}
	if code >= 0 {
		return nil
	}
	var p unsafe.Pointer
	if err := l.fns["mpv_error_string"].call(unsafe.Pointer(&p), unsafe.Pointer(&code)); err != nil {
		return err
	}
	return fmt.Errorf("libmpv: %s", mpvGoString(p))
}

const (
	mpvEventNone            = 0
	mpvEventEndFile         = 7
	mpvEventFileLoaded      = 8
	mpvEventPlaybackRestart = 21

	mpvFormatFlag   = 3
	mpvFormatDouble = 5

	mpvRenderParamAPIType            = 1
	mpvRenderParamBlockForTargetTime = 12
	mpvRenderParamSWSize             = 17
	mpvRenderParamSWFormat           = 18
	mpvRenderParamSWStride           = 19
	mpvRenderParamSWPointer          = 20
)

type mpvRawEvent struct {
	ID       int32
	Error    int32
	Userdata uint64
	Data     unsafe.Pointer
}

type mpvRawEndFile struct {
	Reason int32
	Error  int32
}

type mpvRawRenderParam struct {
	Kind int32
	Data unsafe.Pointer
}

type mpvReqKind int

const (
	mpvReqNext mpvReqKind = iota
	mpvReqSeek
)

type mpvReq struct {
	kind    mpvReqKind
	seekSec float64
	resp    chan mpvResp
}

type mpvResp struct {
	frame decodedVideoFrame
	err   error
}

type mpvVideoStream struct {
	reqCh     chan mpvReq
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newMPVVideoStream(ctx context.Context, realPath string, width, height int, fps float64) (*mpvVideoStream, error) {
	lib, err := getMPVDynLib()
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(realPath, 0) {
		return nil, errors.New("libmpv: invalid NUL in path")
	}

	s := &mpvVideoStream{
		reqCh:  make(chan mpvReq),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	readyCh := make(chan error, 1)
	go s.workerLoop(ctx, lib, realPath, width, height, fps, readyCh)

	select {
	case err := <-readyCh:
		if err != nil {
			_ = s.Close()
			return nil, err
		}
		return s, nil
	case <-ctx.Done():
		_ = s.Close()
		return nil, ctx.Err()
	}
}

func (s *mpvVideoStream) Backend() string { return "mpv" }

func (s *mpvVideoStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.stopCh)
	})
	<-s.doneCh
	return nil
}

func (s *mpvVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	respCh := make(chan mpvResp, 1)
	select {
	case s.reqCh <- mpvReq{kind: mpvReqNext, resp: respCh}:
	case <-s.doneCh:
		return decodedVideoFrame{}, errVideoStreamEOF
	case <-ctx.Done():
		return decodedVideoFrame{}, ctx.Err()
	}
	select {
	case out := <-respCh:
		return out.frame, out.err
	case <-s.doneCh:
		return decodedVideoFrame{}, errVideoStreamEOF
	case <-ctx.Done():
		return decodedVideoFrame{}, ctx.Err()
	}
}

func (s *mpvVideoStream) Seek(ctx context.Context, seconds float64) error {
	respCh := make(chan mpvResp, 1)
	select {
	case s.reqCh <- mpvReq{kind: mpvReqSeek, seekSec: math.Max(0, seconds), resp: respCh}:
	case <-s.doneCh:
		return errVideoStreamEOF
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case out := <-respCh:
		return out.err
	case <-s.doneCh:
		return errVideoStreamEOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *mpvVideoStream) Rewind(ctx context.Context) error {
	return s.Seek(ctx, 0)
}

func (s *mpvVideoStream) workerLoop(
	initCtx context.Context,
	lib *mpvDynLib,
	realPath string,
	width, height int,
	targetFPS float64,
	readyCh chan<- error,
) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(s.doneCh)

	var handle unsafe.Pointer
	if err := lib.fns["mpv_create"].call(unsafe.Pointer(&handle)); err != nil || handle == nil {
		readyCh <- fmt.Errorf("libmpv: mpv_create failed: %v", err)
		return
	}
	defer func() {
		_ = lib.fns["mpv_terminate_destroy"].call(nil, unsafe.Pointer(&handle))
	}()

	setOpt := func(k, v string) error {
		ck, cv := mpvCString(k), mpvCString(v)
		code, err := lib.fns["mpv_set_option_string"].integer(unsafe.Pointer(&handle), unsafe.Pointer(&ck), unsafe.Pointer(&cv))
		runtime.KeepAlive(ck)
		runtime.KeepAlive(cv)
		return lib.checkCode(code, err)
	}

	lockedOpts := [][2]string{
		{"config", "no"},
		{"load-scripts", "no"},
		{"ytdl", "no"},
		{"access-references", "no"},
		{"demuxer-lavf-o", "protocol_whitelist=file"},
		{"stream-lavf-o", "protocol_whitelist=file"},
		{"sub-auto", "no"},
		{"audio-file-auto", "no"},
		{"terminal", "no"},
		{"input-default-bindings", "no"},
		{"input-vo-keyboard", "no"},
		{"osc", "no"},
		{"osd-level", "0"},
		{"vo", "libmpv"},
		{"hwdec", "no"},
		{"ao", "null"},
		{"aid", "no"},
		{"keep-open", "yes"},
		{"idle", "yes"},
		{"pause", "yes"},
	}
	for _, kv := range lockedOpts {
		if err := setOpt(kv[0], kv[1]); err != nil {
			readyCh <- err
			return
		}
	}
	if code, err := lib.fns["mpv_initialize"].integer(unsafe.Pointer(&handle)); lib.checkCode(code, err) != nil {
		readyCh <- lib.checkCode(code, err)
		return
	}

	var renderCtx unsafe.Pointer
	renderCtxPtr := unsafe.Pointer(&renderCtx)
	swAPI := mpvCString("sw")
	createParams := []mpvRawRenderParam{
		{Kind: mpvRenderParamAPIType, Data: unsafe.Pointer(swAPI)},
		{},
	}
	createParamsPtr := unsafe.Pointer(&createParams[0])
	code, callErr := lib.fns["mpv_render_context_create"].integer(
		unsafe.Pointer(&renderCtxPtr),
		unsafe.Pointer(&handle),
		unsafe.Pointer(&createParamsPtr),
	)
	runtime.KeepAlive(createParams)
	runtime.KeepAlive(swAPI)
	if err := lib.checkCode(code, callErr); err != nil {
		readyCh <- err
		return
	}
	defer func() {
		_ = lib.fns["mpv_render_context_free"].call(nil, unsafe.Pointer(&renderCtx))
	}()

	runCmd := func(words ...string) error {
		cargs := make([]*byte, len(words)+1)
		for i, w := range words {
			cargs[i] = mpvCString(w)
		}
		p := unsafe.Pointer(&cargs[0])
		rc, err := lib.fns["mpv_command"].integer(unsafe.Pointer(&handle), unsafe.Pointer(&p))
		runtime.KeepAlive(cargs)
		return lib.checkCode(rc, err)
	}
	getDouble := func(prop string) (float64, bool) {
		cp := mpvCString(prop)
		fmtCode := int32(mpvFormatDouble)
		var out float64
		outPtr := unsafe.Pointer(&out)
		rc, err := lib.fns["mpv_get_property"].integer(
			unsafe.Pointer(&handle),
			unsafe.Pointer(&cp),
			unsafe.Pointer(&fmtCode),
			unsafe.Pointer(&outPtr),
		)
		runtime.KeepAlive(cp)
		return out, err == nil && rc >= 0
	}
	getFlag := func(prop string) bool {
		cp := mpvCString(prop)
		fmtCode := int32(mpvFormatFlag)
		var out int32
		outPtr := unsafe.Pointer(&out)
		rc, err := lib.fns["mpv_get_property"].integer(
			unsafe.Pointer(&handle),
			unsafe.Pointer(&cp),
			unsafe.Pointer(&fmtCode),
			unsafe.Pointer(&outPtr),
		)
		runtime.KeepAlive(cp)
		return err == nil && rc >= 0 && out != 0
	}
	pollEvents := func(timeoutSec float64) (loaded, restarted, ended bool, eventErr error) {
		var evPtr unsafe.Pointer
		if err := lib.fns["mpv_wait_event"].call(unsafe.Pointer(&evPtr), unsafe.Pointer(&handle), unsafe.Pointer(&timeoutSec)); err != nil {
			return false, false, false, err
		}
		for evPtr != nil {
			ev := (*mpvRawEvent)(evPtr)
			if ev.ID == mpvEventNone {
				break
			}
			if ev.Error < 0 {
				return loaded, restarted, ended, lib.checkCode(ev.Error, nil)
			}
			switch ev.ID {
			case mpvEventFileLoaded:
				loaded = true
			case mpvEventPlaybackRestart:
				restarted = true
			case mpvEventEndFile:
				ended = true
				if ev.Data != nil {
					ef := (*mpvRawEndFile)(ev.Data)
					if ef.Error < 0 {
						return loaded, restarted, ended, lib.checkCode(ef.Error, nil)
					}
				}
			}
			zero := 0.0
			evPtr = nil
			if err := lib.fns["mpv_wait_event"].call(unsafe.Pointer(&evPtr), unsafe.Pointer(&handle), unsafe.Pointer(&zero)); err != nil {
				return loaded, restarted, ended, err
			}
		}
		return loaded, restarted, ended, nil
	}
	waitRenderReady := func(maxWait time.Duration) error {
		deadline := time.Now().Add(maxWait)
		for time.Now().Before(deadline) {
			select {
			case <-s.stopCh:
				return context.Canceled
			default:
			}
			_, restarted, ended, evErr := pollEvents(0.01)
			if evErr != nil {
				return evErr
			}
			var flags uint64
			if err := lib.fns["mpv_render_context_update"].call(unsafe.Pointer(&flags), unsafe.Pointer(&renderCtx)); err != nil {
				return err
			}
			if flags&1 != 0 || restarted {
				return nil
			}
			if ended || getFlag("eof-reached") {
				return errVideoStreamEOF
			}
		}
		return nil
	}

	if err := runCmd("loadfile", realPath, "replace"); err != nil {
		readyCh <- err
		return
	}

	loadDeadline := time.Now().Add(8 * time.Second)
	fileLoaded := false
	for !fileLoaded {
		if initCtx.Err() != nil {
			readyCh <- initCtx.Err()
			return
		}
		if time.Now().After(loadDeadline) {
			readyCh <- fmt.Errorf("libmpv: timed out loading %q", realPath)
			return
		}
		loaded, restarted, ended, evErr := pollEvents(0.02)
		if evErr != nil {
			readyCh <- evErr
			return
		}
		if ended && !loaded {
			readyCh <- fmt.Errorf("libmpv: failed to open media stream %q", realPath)
			return
		}
		if loaded || restarted {
			fileLoaded = true
		}
	}
	_ = waitRenderReady(750 * time.Millisecond)

	streamFPS, okFPS := getDouble("container-fps")
	if !okFPS || streamFPS <= 0 || math.IsNaN(streamFPS) || math.IsInf(streamFPS, 0) {
		if targetFPS > 0 {
			streamFPS = targetFPS
		} else {
			streamFPS = 24.0
		}
	}
	readyCh <- nil

	frameIdx := 0
	needStep := false

	renderCurrent := func() (decodedVideoFrame, error) {
		var flags uint64
		_ = lib.fns["mpv_render_context_update"].call(unsafe.Pointer(&flags), unsafe.Pointer(&renderCtx))

		pix := make([]byte, width*height*4)
		size := [2]int32{int32(width), int32(height)}
		stride := uintptr(width * 4)
		swFmt := mpvCString("rgb0")
		block := int32(0)
		rparams := []mpvRawRenderParam{
			{Kind: mpvRenderParamSWSize, Data: unsafe.Pointer(&size[0])},
			{Kind: mpvRenderParamSWFormat, Data: unsafe.Pointer(swFmt)},
			{Kind: mpvRenderParamSWStride, Data: unsafe.Pointer(&stride)},
			{Kind: mpvRenderParamSWPointer, Data: unsafe.Pointer(&pix[0])},
			{Kind: mpvRenderParamBlockForTargetTime, Data: unsafe.Pointer(&block)},
			{},
		}
		rpPtr := unsafe.Pointer(&rparams[0])
		rc, cErr := lib.fns["mpv_render_context_render"].integer(unsafe.Pointer(&renderCtx), unsafe.Pointer(&rpPtr))
		runtime.KeepAlive(rparams)
		runtime.KeepAlive(pix)
		runtime.KeepAlive(swFmt)
		if err := lib.checkCode(rc, cErr); err != nil {
			return decodedVideoFrame{}, err
		}
		_ = lib.fns["mpv_render_context_report_swap"].call(nil, unsafe.Pointer(&renderCtx))
		for i := 3; i < len(pix); i += 4 {
			pix[i] = 255
		}
		pts, okPTS := getDouble("time-pos")
		if !okPTS || pts < 0 || math.IsNaN(pts) {
			pts = float64(frameIdx) / streamFPS
		}
		idx := frameIdx
		frameIdx++
		return decodedVideoFrame{
			Image: &image.RGBA{
				Pix:    pix,
				Stride: width * 4,
				Rect:   image.Rect(0, 0, width, height),
			},
			Index:     idx,
			PTSSec:    pts,
			Backend:   "mpv",
			StreamFPS: streamFPS,
		}, nil
	}

	for {
		select {
		case <-s.stopCh:
			return
		case req := <-s.reqCh:
			switch req.kind {
			case mpvReqSeek:
				err := runCmd("seek", fmt.Sprintf("%.4f", req.seekSec), "absolute+exact")
				if err == nil {
					if wErr := waitRenderReady(750 * time.Millisecond); wErr != nil && !errors.Is(wErr, errVideoStreamEOF) {
						err = wErr
					}
					frameIdx = int(math.Round(req.seekSec * streamFPS))
					needStep = false
				}
				req.resp <- mpvResp{err: err}

			case mpvReqNext:
				if needStep {
					if getFlag("eof-reached") {
						req.resp <- mpvResp{err: errVideoStreamEOF}
						continue
					}
					prevPTS, hasPrev := getDouble("time-pos")
					if err := runCmd("frame-step"); err != nil {
						req.resp <- mpvResp{err: err}
						continue
					}
					if err := waitRenderReady(600 * time.Millisecond); err != nil {
						req.resp <- mpvResp{err: err}
						continue
					}
					curPTS, hasCur := getDouble("time-pos")
					if getFlag("eof-reached") && (!hasPrev || !hasCur || math.Abs(curPTS-prevPTS) < 1e-4) {
						req.resp <- mpvResp{err: errVideoStreamEOF}
						continue
					}
				}
				frm, err := renderCurrent()
				if err == nil {
					needStep = true
				}
				req.resp <- mpvResp{frame: frm, err: err}
			}
		}
	}
}
