// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nimbleterminal.dev/ntmediabox"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

var (
	errFFmpegUnavailable = errors.New("ffmpeg binary unavailable")
	errMPVUnavailable    = errors.New("libmpv shared library unavailable")

	mediaSandboxOnce sync.Once
	mediaSandboxOK   bool
)

func openPlatformVideoDecoder(ctx context.Context, cfg platformVideoConfig) (videoFrameStream, error) {
	if strings.HasPrefix(cfg.source, "http://") || strings.HasPrefix(cfg.source, "https://") {
		if cfg.decoder == "ffmpeg" || cfg.decoder == "mpv" {
			return nil, fmt.Errorf("%w: %s decoder accepts confined local files only; use decoder=auto or go for http(s) media", nodegraph.ErrInvalidParam, cfg.decoder)
		}
		resp, err := cfg.host.FetchHTTP(ctx, http.MethodGet, cfg.source)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("video http status %d from %s", resp.StatusCode, cfg.source)
		}
		return openPureGoBytesVideoStream(cfg.source, resp.ContentType, resp.Body, cfg.width, cfg.height)
	}

	f, realPath, err := cfg.host.FS().OpenRead(cfg.source)
	if err != nil {
		return nil, err
	}

	var magic [12]byte
	n, _ := io.ReadFull(f, magic[:])
	_, _ = f.Seek(0, io.SeekStart)
	head := magic[:n]
	ext := strings.ToLower(filepath.Ext(realPath))

	isY4M := bytes.HasPrefix(head, []byte("YUV4MPEG2")) || ext == ".y4m"
	isGIF := bytes.HasPrefix(head, []byte("GIF87a")) || bytes.HasPrefix(head, []byte("GIF89a")) || ext == ".gif"

	switch cfg.decoder {
	case "go":
		if isY4M {
			return newY4MVideoStreamFromReader(f, cfg.width, cfg.height)
		}
		defer func() { _ = f.Close() }()
		if isGIF {
			return newGIFVideoStream(f, cfg.width, cfg.height)
		}
		return nil, fmt.Errorf("%w: pure-Go video decoder supports .y4m, .gif, and synth:* (got %q)", nodegraph.ErrInvalidParam, cfg.source)

	case "ffmpeg":
		_ = f.Close()
		return newFFmpegVideoStream(ctx, realPath, cfg.width, cfg.height, cfg.fps)

	case "mpv":
		_ = f.Close()
		return newMPVVideoStream(ctx, realPath, cfg.width, cfg.height, cfg.fps)

	default: // "auto"
		if isY4M {
			return newY4MVideoStreamFromReader(f, cfg.width, cfg.height)
		}
		if isGIF {
			defer func() { _ = f.Close() }()
			return newGIFVideoStream(f, cfg.width, cfg.height)
		}
		_ = f.Close()

		ffStream, ffErr := newFFmpegVideoStream(ctx, realPath, cfg.width, cfg.height, cfg.fps)
		if ffErr == nil {
			return ffStream, nil
		}
		if !errors.Is(ffErr, errFFmpegUnavailable) {
			return nil, ffErr
		}
		mpvStream, mpvErr := newMPVVideoStream(ctx, realPath, cfg.width, cfg.height, cfg.fps)
		if mpvErr == nil {
			return mpvStream, nil
		}
		return nil, fmt.Errorf("no native video decoder available for %q (ffmpeg: %v; mpv: %v)", cfg.source, ffErr, mpvErr)
	}
}

func openPureGoBytesVideoStream(source, contentType string, body []byte, width, height int) (videoFrameStream, error) {
	lowerSrc := strings.ToLower(source)
	lowerCT := strings.ToLower(contentType)
	switch {
	case bytes.HasPrefix(body, []byte("YUV4MPEG2")) || strings.HasSuffix(lowerSrc, ".y4m") || strings.Contains(lowerCT, "yuv4mpeg"):
		return newY4MVideoStreamFromBytes(body, width, height)
	case bytes.HasPrefix(body, []byte("GIF87a")) || bytes.HasPrefix(body, []byte("GIF89a")) || strings.HasSuffix(lowerSrc, ".gif") || strings.Contains(lowerCT, "image/gif"):
		return newGIFVideoStream(bytes.NewReader(body), width, height)
	default:
		return nil, fmt.Errorf("unsupported HTTP video container from %s (pure-Go HTTP stream expects .y4m or .gif)", source)
	}
}

func canRunMediaSandbox(verifiedTool string) bool {
	mediaSandboxOnce.Do(func() {
		if !ntmediabox.Available() {
			return
		}
		pol := ntmediabox.DefaultPolicy(verifiedTool)
		cmd, _, err := ntmediabox.Command(ntmediabox.HelperConfig{
			Policy:     pol,
			WorkerPath: verifiedTool,
			WorkerArgs: []string{"-version"},
		})
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probe := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
		probe.Env = cmd.Env
		probe.SysProcAttr = cmd.SysProcAttr
		probe.ExtraFiles = cmd.ExtraFiles
		defer func() {
			for _, ef := range probe.ExtraFiles {
				_ = ef.Close()
			}
		}()
		if err := probe.Run(); err == nil {
			mediaSandboxOK = true
		}
	})
	return mediaSandboxOK
}

type ffmpegVideoStream struct {
	toolPath string
	realPath string
	width    int
	height   int
	fps      float64
	streamHz float64
	confined bool

	cmd        *exec.Cmd
	cancel     context.CancelFunc
	stdout     io.ReadCloser
	stderr     bytes.Buffer
	extraFiles []*os.File
	frameBuf   []byte
	index      int
	seekOffset float64
}

func newFFmpegVideoStream(ctx context.Context, realPath string, width, height int, fps float64) (*ffmpegVideoStream, error) {
	rawTool, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errFFmpegUnavailable, err)
	}
	absTool, err := filepath.Abs(rawTool)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errFFmpegUnavailable, err)
	}
	verifiedTool, err := ntmediabox.VerifyBinary(absTool)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg binary verification failed: %w", err)
	}

	effHz := fps
	if effHz <= 0 {
		effHz = 24.0
	}
	s := &ffmpegVideoStream{
		toolPath: verifiedTool,
		realPath: realPath,
		width:    width,
		height:   height,
		fps:      fps,
		streamHz: effHz,
		confined: canRunMediaSandbox(verifiedTool),
		frameBuf: make([]byte, width*height*4),
	}
	if err := s.start(ctx, 0); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ffmpegVideoStream) Backend() string {
	if s.confined {
		return "ffmpeg+mediabox"
	}
	return "ffmpeg"
}

func (s *ffmpegVideoStream) start(ctx context.Context, seekSec float64) error {
	s.stopProc()
	if err := ctx.Err(); err != nil {
		return err
	}

	var args []string
	args = append(args, "-hide_banner", "-loglevel", "error", "-nostdin", "-protocol_whitelist", "file", "-threads", "1")
	if seekSec > 0 && !math.IsNaN(seekSec) && !math.IsInf(seekSec, 0) {
		args = append(args, "-ss", fmt.Sprintf("%.4f", seekSec))
	}
	vf := fmt.Sprintf("scale=%d:%d:flags=bilinear", s.width, s.height)
	if s.fps > 0 {
		vf = fmt.Sprintf("fps=%.4f,%s", s.fps, vf)
	}
	args = append(args, "-i", s.realPath, "-an", "-sn", "-dn", "-vf", vf, "-pix_fmt", "rgba", "-f", "rawvideo", "pipe:1")

	procCtx, cancel := context.WithCancel(context.Background())
	var runCmd *exec.Cmd
	var extra []*os.File

	if s.confined {
		pol := ntmediabox.DefaultPolicy(s.toolPath, s.realPath)
		baseCmd, _, err := ntmediabox.Command(ntmediabox.HelperConfig{
			Policy:     pol,
			WorkerPath: s.toolPath,
			WorkerArgs: args,
		})
		if err != nil {
			cancel()
			return fmt.Errorf("ffmpeg sandbox setup: %w", err)
		}
		runCmd = exec.CommandContext(procCtx, baseCmd.Path, baseCmd.Args[1:]...)
		runCmd.Env = baseCmd.Env
		runCmd.SysProcAttr = baseCmd.SysProcAttr
		runCmd.ExtraFiles = baseCmd.ExtraFiles
		extra = baseCmd.ExtraFiles
		runCmd.Cancel = func() error {
			if runCmd.Process != nil {
				ntmediabox.KillHelper(runCmd.Process.Pid)
			}
			return nil
		}
	} else {
		runCmd = exec.CommandContext(procCtx, s.toolPath, args...)
		runCmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	}

	s.stderr.Reset()
	runCmd.Stderr = &s.stderr
	stdout, err := runCmd.StdoutPipe()
	if err != nil {
		cancel()
		for _, ef := range extra {
			_ = ef.Close()
		}
		return err
	}
	if err := runCmd.Start(); err != nil {
		cancel()
		for _, ef := range extra {
			_ = ef.Close()
		}
		return fmt.Errorf("ffmpeg start failed: %w", err)
	}
	// Parent closes its copy of any inherited stage files once child is spawned.
	for _, ef := range extra {
		_ = ef.Close()
	}

	s.cmd = runCmd
	s.cancel = cancel
	s.stdout = stdout
	s.extraFiles = nil
	s.index = 0
	s.seekOffset = math.Max(0, seekSec)
	return nil
}

func (s *ffmpegVideoStream) stopProc() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if s.cmd != nil && s.cmd.Process != nil {
		ntmediabox.KillHelper(s.cmd.Process.Pid)
	}
	if s.stdout != nil {
		_ = s.stdout.Close()
		s.stdout = nil
	}
	if s.cmd != nil {
		_ = s.cmd.Wait()
		s.cmd = nil
	}
	for _, ef := range s.extraFiles {
		_ = ef.Close()
	}
	s.extraFiles = nil
}

func (s *ffmpegVideoStream) Close() error {
	s.stopProc()
	return nil
}

func (s *ffmpegVideoStream) Rewind(ctx context.Context) error {
	return s.start(ctx, 0)
}

func (s *ffmpegVideoStream) Seek(ctx context.Context, seconds float64) error {
	return s.start(ctx, math.Max(0, seconds))
}

func (s *ffmpegVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	if err := ctx.Err(); err != nil {
		return decodedVideoFrame{}, err
	}
	if s.stdout == nil {
		return decodedVideoFrame{}, errVideoStreamEOF
	}

	type readRes struct {
		n   int
		err error
	}
	done := make(chan readRes, 1)
	go func(r io.Reader, buf []byte) {
		n, err := io.ReadFull(r, buf)
		done <- readRes{n: n, err: err}
	}(s.stdout, s.frameBuf)

	var res readRes
	select {
	case <-ctx.Done():
		s.stopProc()
		return decodedVideoFrame{}, ctx.Err()
	case res = <-done:
	}

	if res.err != nil {
		waitErr := error(nil)
		if s.cmd != nil {
			waitErr = s.cmd.Wait()
			s.cmd = nil
		}
		errMsg := strings.TrimSpace(s.stderr.String())
		s.stopProc()
		if errors.Is(res.err, io.EOF) && (waitErr == nil || s.index > 0) && errMsg == "" {
			return decodedVideoFrame{}, errVideoStreamEOF
		}
		if errMsg != "" {
			return decodedVideoFrame{}, fmt.Errorf("ffmpeg decode error: %s", errMsg)
		}
		if errors.Is(res.err, io.EOF) || errors.Is(res.err, io.ErrUnexpectedEOF) {
			if s.index > 0 && waitErr == nil {
				return decodedVideoFrame{}, errVideoStreamEOF
			}
		}
		if waitErr != nil {
			return decodedVideoFrame{}, fmt.Errorf("ffmpeg decode failed: %w", waitErr)
		}
		return decodedVideoFrame{}, res.err
	}

	pix := make([]byte, len(s.frameBuf))
	copy(pix, s.frameBuf)
	// Ensure opaque alpha channel on RGB video streams.
	for i := 3; i < len(pix); i += 4 {
		pix[i] = 255
	}
	rgba := &image.RGBA{
		Pix:    pix,
		Stride: s.width * 4,
		Rect:   image.Rect(0, 0, s.width, s.height),
	}
	idx := s.index
	s.index++
	pts := s.seekOffset + float64(idx)/s.streamHz
	return decodedVideoFrame{
		Image:     rgba,
		Index:     idx,
		PTSSec:    pts,
		Backend:   s.Backend(),
		StreamFPS: s.streamHz,
	}, nil
}
