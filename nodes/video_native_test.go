// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
	"nimbleterminal.dev/nebula/nodes"
)

func TestFileHostSymlinkEscapeBlocked(t *testing.T) {
	allowedDir := t.TempDir()
	secretDir := t.TempDir()

	frm := nodes.RenderSynthVideoFrame("cyber", 32, 24, 0, 0)
	y4mData, err := nodes.EncodeY4M([]*image.RGBA{frm}, 12, 1)
	if err != nil {
		t.Fatalf("EncodeY4M: %v", err)
	}

	legitPath := filepath.Join(allowedDir, "legit.y4m")
	if err := os.WriteFile(legitPath, y4mData, 0o600); err != nil {
		t.Fatalf("write legit.y4m: %v", err)
	}
	secretPath := filepath.Join(secretDir, "secret.y4m")
	if err := os.WriteFile(secretPath, y4mData, 0o600); err != nil {
		t.Fatalf("write secret.y4m: %v", err)
	}
	escapeLink := filepath.Join(allowedDir, "escape.y4m")
	if err := os.Symlink(secretPath, escapeLink); err != nil {
		t.Skipf("symlink unsupported on host filesystem: %v", err)
	}

	scope := filepath.ToSlash(allowedDir) + "/*"
	grantCap := nodegraph.Capability{Kind: "fs", Scope: scope}

	// 1. Legitimate file inside allowedDir succeeds.
	goodSpec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: legit-fs-read
nodes:
  vid:
    type: source/video@1
    capabilities:
      - fs:%s
    params:
      fps: 0
      height: 24
      source: %s
      width: 32
`, scope, filepath.ToSlash(legitPath))))
	if err != nil {
		t.Fatalf("ParseYAML goodSpec: %v", err)
	}
	goodEng, err := nebula.NewEngine(goodSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{Grants: []nodegraph.Capability{grantCap}},
	})
	if err != nil {
		t.Fatalf("expected legit file inside allowedDir to succeed, got: %v", err)
	}
	goodEng.Stop()

	// 2. Symlink inside allowedDir pointing to secretDir MUST fail closed with ErrCapabilityDenied!
	badSpec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: symlink-escape
nodes:
  vid:
    type: source/video@1
    capabilities:
      - fs:%s
    params:
      fps: 0
      height: 24
      source: %s
      width: 32
`, scope, filepath.ToSlash(escapeLink))))
	if err != nil {
		t.Fatalf("ParseYAML badSpec: %v", err)
	}
	_, err = nebula.NewEngine(badSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{Grants: []nodegraph.Capability{grantCap}},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected symlink escape to fail with ErrCapabilityDenied, got: %v", err)
	}
}

func generateTestMP4(t *testing.T, ffmpegBin, outPath string, w, h, frameCount int) {
	t.Helper()
	var rawRGBA bytes.Buffer
	for i := range frameCount {
		frm := nodes.RenderSynthVideoFrame("cyber", w, h, i, float64(i)/12.0)
		rawRGBA.Write(frm.Pix)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "rawvideo", "-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", w, h),
		"-r", "12",
		"-i", "pipe:0",
		"-pix_fmt", "yuv420p",
		outPath,
	)
	cmd.Stdin = &rawRGBA
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Skipf("ffmpeg test mp4 encode unavailable (%v: %s)", err, strings.TrimSpace(stderr.String()))
	}
}

func TestNativeFFmpegAndMPVVideoDecoders(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on host; skipping native .mp4 decoder integration test")
	}

	tmpDir := t.TempDir()
	mp4Path := filepath.Join(tmpDir, "cinema_test.mp4")
	generateTestMP4(t, ffmpegBin, mp4Path, 96, 64, 6)

	scope := filepath.ToSlash(tmpDir) + "/*"
	slashMP4 := filepath.ToSlash(mp4Path)

	for _, decoder := range []string{"ffmpeg", "mpv"} {
		t.Run(decoder, func(t *testing.T) {
			spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: native-%s-mp4
nodes:
  vid:
    type: source/video@1
    capabilities:
      - fs:%s
    params:
      decoder: %s
      fps: 0
      height: 64
      loop: true
      source: %s
      width: 96
  fx:
    type: gpu/filter@1
    capabilities:
      - gpu
    params:
      effect: chromatic
      strength: 0.8
  mon:
    type: surface/video@1
    capabilities:
      - gpu
    params:
      columns: 36
      fit: contain
      hud: true
      max_rows: 14
      mode: halfblock
      title: NATIVE MP4
edges:
  - from: vid.frame
    to: fx.texture
  - from: fx.texture
    to: mon.texture
  - from: vid.meta
    to: mon.meta
`, decoder, scope, decoder, slashMP4)))
			if err != nil {
				t.Fatalf("ParseYAML: %v", err)
			}

			clk := nebula.NewManualClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))
			var outBuf bytes.Buffer
			var diagErr atomic.Value
			var gotFrame *nebula.Frame

			eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
				Policy: nebula.Policy{
					Grants: []nodegraph.Capability{
						{Kind: "gpu"},
						{Kind: "fs", Scope: scope},
					},
					GPUBackend: nebula.GPUBackendAuto,
				},
				Clock:  clk,
				Output: &outBuf,
				OnDiagnostic: func(d nebula.Diagnostic) {
					if d.Err != nil {
						diagErr.Store(d.Err)
					}
				},
				OnRender: func(ev nebula.FrameRenderEvent) {
					if ev.Frame != nil {
						gotFrame = ev.Frame
					}
				},
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- eng.Run(ctx) }()

			for range 3 {
				if sErr := eng.SendInput(ctx, "vid", "trigger", nebula.BangValue()); sErr != nil {
					if decoder == "mpv" && strings.Contains(sErr.Error(), "libmpv") {
						cancel()
						<-runDone
						t.Skipf("libmpv not installed on host: %v", sErr)
					}
					t.Fatalf("SendInput(%s): %v", decoder, sErr)
				}
				_ = eng.Barrier(ctx)
				if v := diagErr.Load(); v != nil {
					dErr := v.(error)
					if decoder == "mpv" && strings.Contains(dErr.Error(), "libmpv") {
						cancel()
						<-runDone
						t.Skipf("libmpv not installed on host: %v", dErr)
					}
					t.Fatalf("diagnostic error (%s): %v", decoder, dErr)
				}
				_, _ = clk.Advance(ctx, 16*time.Millisecond)
				_ = eng.Barrier(ctx)
			}

			if gotFrame == nil || gotFrame.Width() != 96 || gotFrame.Height() != 64 {
				t.Fatalf("expected 96x64 decoded MP4 frame via %s, got %v", decoder, gotFrame)
			}
			hud := outBuf.String()
			if !strings.Contains(hud, "dec:"+decoder) {
				t.Fatalf("expected HUD decoder badge dec:%s in output:\n%s", decoder, hud)
			}

			cancel()
			if err := <-runDone; err != nil {
				t.Fatalf("Engine.Run(%s): %v", decoder, err)
			}
		})
	}
}

func TestSubtitleSourceFileHostAndSymlinkEscapeBlocked(t *testing.T) {
	allowedDir := t.TempDir()
	secretDir := t.TempDir()

	srtBody := "1\n00:00:00,250 --> 00:00:02,000\nNever gonna give you up\n\n2\n00:00:02,100 --> 00:00:04,000\nNever gonna let you down\n"
	goodSRT := filepath.Join(allowedDir, "lyrics.srt")
	if err := os.WriteFile(goodSRT, []byte(srtBody), 0o600); err != nil {
		t.Fatalf("WriteFile goodSRT: %v", err)
	}
	secretSRT := filepath.Join(secretDir, "secret.srt")
	if err := os.WriteFile(secretSRT, []byte(srtBody), 0o600); err != nil {
		t.Fatalf("WriteFile secretSRT: %v", err)
	}
	escapeLink := filepath.Join(allowedDir, "escape.srt")
	if err := os.Symlink(secretSRT, escapeLink); err != nil {
		t.Skipf("symlink unsupported on host: %v", err)
	}

	grantScope := filepath.ToSlash(allowedDir) + "/*"
	policy := nebula.Policy{
		Grants: []nodegraph.Capability{{Kind: "fs", Scope: grantScope}},
	}

	// 1. Symlink escaping allowedDir is rejected fail-closed at construction.
	specEscape, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: subtitle-symlink-escape
nodes:
  srt:
    type: source/subtitles@1
    capabilities:
      - fs:%s
    params:
      path: %s
`, grantScope, filepath.ToSlash(escapeLink))))
	if err != nil {
		t.Fatalf("ParseYAML escape: %v", err)
	}
	if _, err := nebula.NewEngine(specEscape, nodes.DefaultCatalog(), nebula.EngineOptions{Policy: policy}); !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied on symlink escape, got %v", err)
	}

	// 2. Regular .srt file inside allowedDir loads and emits cue sheet cleanly.
	specGood, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: subtitle-good-fs
nodes:
  srt:
    type: source/subtitles@1
    capabilities:
      - fs:%s
    params:
      path: %s
  log:
    type: surface/log@1
edges:
  - from: srt.meta
    to: log.in
`, grantScope, filepath.ToSlash(goodSRT))))
	if err != nil {
		t.Fatalf("ParseYAML good: %v", err)
	}
	var outBuf bytes.Buffer
	eng, err := nebula.NewEngine(specGood, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy:               policy,
		Output:               &outBuf,
		StopAfterFirstRender: true,
	})
	if err != nil {
		t.Fatalf("NewEngine good: %v", err)
	}
	if err := eng.Run(context.Background()); err != nil {
		t.Fatalf("Engine.Run good: %v", err)
	}
	rawNode, _ := eng.Node("srt")
	subNode := rawNode.(*nodes.SubtitleSourceNode)
	if subNode.LastTable() == nil || subNode.LastTable().NumRows() != 2 {
		t.Fatalf("expected 2 parsed cues from local .srt file, got %v", subNode.LastTable())
	}
}
