// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nodes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"path"
	"strings"
	"syscall/js"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func openPlatformVideoDecoder(ctx context.Context, cfg platformVideoConfig) (videoFrameStream, error) {
	if cfg.decoder == "ffmpeg" || cfg.decoder == "mpv" {
		return nil, fmt.Errorf("%w: %s decoder is unavailable on js/wasm; use decoder=auto or go", nodegraph.ErrInvalidParam, cfg.decoder)
	}

	if strings.HasPrefix(cfg.source, "http://") || strings.HasPrefix(cfg.source, "https://") {
		resp, err := cfg.host.FetchHTTP(ctx, http.MethodGet, cfg.source)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("video http status %d from %s", resp.StatusCode, cfg.source)
		}
		lowerSrc := strings.ToLower(cfg.source)
		lowerCT := strings.ToLower(resp.ContentType)
		switch {
		case bytes.HasPrefix(resp.Body, []byte("YUV4MPEG2")) || strings.HasSuffix(lowerSrc, ".y4m") || strings.Contains(lowerCT, "yuv4mpeg"):
			return newY4MVideoStreamFromBytes(resp.Body, cfg.width, cfg.height)
		case bytes.HasPrefix(resp.Body, []byte("GIF87a")) || bytes.HasPrefix(resp.Body, []byte("GIF89a")) || strings.HasSuffix(lowerSrc, ".gif") || strings.Contains(lowerCT, "image/gif"):
			return newGIFVideoStream(bytes.NewReader(resp.Body), cfg.width, cfg.height)
		}
		if cfg.decoder == "go" {
			return nil, fmt.Errorf("%w: pure-Go decoder supports .y4m, .gif, and synth:* on js/wasm", nodegraph.ErrInvalidParam)
		}
		return newBrowserHTMLVideoStream(ctx, cfg.source, resp.ContentType, resp.Body, cfg.width, cfg.height, cfg.fps)
	}

	f, _, err := cfg.host.FS().OpenRead(cfg.source)
	if err != nil {
		return nil, err
	}
	var magic [12]byte
	n, _ := io.ReadFull(f, magic[:])
	_, _ = f.Seek(0, io.SeekStart)
	head := magic[:n]
	ext := strings.ToLower(path.Ext(cfg.source))
	if bytes.HasPrefix(head, []byte("YUV4MPEG2")) || ext == ".y4m" {
		return newY4MVideoStreamFromReader(f, cfg.width, cfg.height)
	}
	defer func() { _ = f.Close() }()
	if bytes.HasPrefix(head, []byte("GIF87a")) || bytes.HasPrefix(head, []byte("GIF89a")) || ext == ".gif" {
		return newGIFVideoStream(f, cfg.width, cfg.height)
	}
	return nil, fmt.Errorf("%w: unsupported local js/wasm video container %q (expected .y4m or .gif)", nodegraph.ErrInvalidParam, cfg.source)
}

type browserHTMLVideoStream struct {
	blobURL  string
	videoEl  js.Value
	canvasEl js.Value
	ctx2d    js.Value
	width    int
	height   int
	stepHz   float64
	duration float64
	index    int
	curPTS   float64
	closed   bool
}

func inferBrowserVideoMIME(source, contentType string) string {
	ct := strings.TrimSpace(strings.Split(contentType, ";")[0])
	if strings.HasPrefix(strings.ToLower(ct), "video/") {
		return ct
	}
	lower := strings.ToLower(source)
	switch {
	case strings.HasSuffix(lower, ".webm"):
		return "video/webm"
	case strings.HasSuffix(lower, ".ogg"), strings.HasSuffix(lower, ".ogv"):
		return "video/ogg"
	default:
		return "video/mp4"
	}
}

func newBrowserHTMLVideoStream(
	ctx context.Context,
	source, contentType string,
	body []byte,
	width, height int,
	fps float64,
) (*browserHTMLVideoStream, error) {
	global := js.Global()
	doc := global.Get("document")
	blobCtor := global.Get("Blob")
	urlObj := global.Get("URL")
	u8Ctor := global.Get("Uint8Array")
	if !doc.Truthy() || !blobCtor.Truthy() || !urlObj.Truthy() || !u8Ctor.Truthy() {
		return nil, errors.New("browser HTMLVideoElement DOM APIs unavailable in headless JS runtime")
	}

	u8 := u8Ctor.New(len(body))
	js.CopyBytesToJS(u8, body)
	parts := global.Get("Array").New(1)
	parts.SetIndex(0, u8)
	opts := global.Get("Object").New()
	opts.Set("type", inferBrowserVideoMIME(source, contentType))
	blob := blobCtor.New(parts, opts)
	blobURL := urlObj.Call("createObjectURL", blob).String()

	video := doc.Call("createElement", "video")
	video.Set("muted", true)
	video.Set("playsInline", true)
	video.Set("preload", "auto")

	readyCh := make(chan error, 1)
	var onLoaded, onErr js.Func
	onLoaded = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		select {
		case readyCh <- nil:
		default:
		}
		return nil
	})
	onErr = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		select {
		case readyCh <- fmt.Errorf("browser HTMLVideoElement failed to decode %s", source):
		default:
		}
		return nil
	})
	video.Call("addEventListener", "loadeddata", onLoaded, map[string]any{"once": true})
	video.Call("addEventListener", "error", onErr, map[string]any{"once": true})
	video.Set("src", blobURL)
	video.Call("load")

	cleanupInit := func() {
		onLoaded.Release()
		onErr.Release()
	}

	select {
	case err := <-readyCh:
		cleanupInit()
		if err != nil {
			urlObj.Call("revokeObjectURL", blobURL)
			return nil, err
		}
	case <-ctx.Done():
		cleanupInit()
		urlObj.Call("revokeObjectURL", blobURL)
		return nil, ctx.Err()
	}

	dur := video.Get("duration").Float()
	if math.IsNaN(dur) || math.IsInf(dur, 0) || dur <= 0 {
		dur = 0
	}
	stepHz := fps
	if stepHz <= 0 {
		stepHz = 24.0
	}

	canvas := doc.Call("createElement", "canvas")
	canvas.Set("width", width)
	canvas.Set("height", height)
	ctx2d := canvas.Call("getContext", "2d")
	if !ctx2d.Truthy() {
		urlObj.Call("revokeObjectURL", blobURL)
		return nil, errors.New("browser 2D canvas context unavailable")
	}

	return &browserHTMLVideoStream{
		blobURL:  blobURL,
		videoEl:  video,
		canvasEl: canvas,
		ctx2d:    ctx2d,
		width:    width,
		height:   height,
		stepHz:   stepHz,
		duration: dur,
	}, nil
}

func (s *browserHTMLVideoStream) Backend() string { return "html5:video" }

func (s *browserHTMLVideoStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.videoEl.Truthy() {
		s.videoEl.Call("pause")
		s.videoEl.Set("src", "")
	}
	if s.blobURL != "" {
		if urlObj := js.Global().Get("URL"); urlObj.Truthy() {
			urlObj.Call("revokeObjectURL", s.blobURL)
		}
		s.blobURL = ""
	}
	return nil
}

func (s *browserHTMLVideoStream) Rewind(ctx context.Context) error {
	return s.Seek(ctx, 0)
}

func (s *browserHTMLVideoStream) Seek(ctx context.Context, seconds float64) error {
	if s.closed {
		return errVideoStreamEOF
	}
	target := math.Max(0, seconds)
	if s.duration > 0 && target > s.duration {
		target = s.duration
	}
	if err := s.seekElement(ctx, target); err != nil {
		return err
	}
	s.curPTS = target
	s.index = int(math.Round(target * s.stepHz))
	return nil
}

func (s *browserHTMLVideoStream) seekElement(ctx context.Context, target float64) error {
	cur := s.videoEl.Get("currentTime").Float()
	if math.Abs(cur-target) < 1e-3 {
		return nil
	}
	done := make(chan error, 1)
	var onSeeked, onErr js.Func
	onSeeked = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		select {
		case done <- nil:
		default:
		}
		return nil
	})
	onErr = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		select {
		case done <- errors.New("HTMLVideoElement seek error"):
		default:
		}
		return nil
	})
	s.videoEl.Call("addEventListener", "seeked", onSeeked, map[string]any{"once": true})
	s.videoEl.Call("addEventListener", "error", onErr, map[string]any{"once": true})
	s.videoEl.Set("currentTime", target)
	defer func() {
		onSeeked.Release()
		onErr.Release()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *browserHTMLVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	if err := ctx.Err(); err != nil {
		return decodedVideoFrame{}, err
	}
	if s.closed {
		return decodedVideoFrame{}, errVideoStreamEOF
	}
	if s.duration > 0 && s.curPTS > s.duration+1e-3 {
		return decodedVideoFrame{}, errVideoStreamEOF
	}
	if err := s.seekElement(ctx, s.curPTS); err != nil {
		return decodedVideoFrame{}, err
	}

	s.ctx2d.Call("drawImage", s.videoEl, 0, 0, s.width, s.height)
	imgData := s.ctx2d.Call("getImageData", 0, 0, s.width, s.height).Get("data")
	pix := make([]byte, s.width*s.height*4)
	js.CopyBytesToGo(pix, imgData)
	for i := 3; i < len(pix); i += 4 {
		pix[i] = 255
	}

	idx := s.index
	pts := s.curPTS
	s.index++
	s.curPTS += 1.0 / s.stepHz
	return decodedVideoFrame{
		Image: &image.RGBA{
			Pix:    pix,
			Stride: s.width * 4,
			Rect:   image.Rect(0, 0, s.width, s.height),
		},
		Index:     idx,
		PTSSec:    pts,
		Backend:   s.Backend(),
		StreamFPS: s.stepHz,
	}, nil
}
