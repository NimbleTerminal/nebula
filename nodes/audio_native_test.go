// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js

package nodes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/ntaudio/output/offline"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

func TestAudioAndMediaProbeConfinedWAVFileAndSymlinkBlocked(t *testing.T) {
	allowedDir := t.TempDir()
	secretDir := t.TempDir()

	// Synthesize a 0.25 s stereo WAV fixture (220 Hz left, 660 Hz right).
	const sr = 24000
	const frames = sr / 4
	left := make([]float32, frames)
	right := make([]float32, frames)
	for i := range frames {
		env := float32(math.Sin(math.Pi * float64(i) / float64(frames)))
		left[i] = env * float32(0.6*math.Sin(2*math.Pi*220*float64(i)/sr))
		right[i] = env * float32(0.5*math.Sin(2*math.Pi*660*float64(i)/sr))
	}
	var wavBuf bytes.Buffer
	if err := offline.WriteWAV(&wavBuf, sr, left, right, offline.WAVPCM16); err != nil {
		t.Fatalf("offline.WriteWAV: %v", err)
	}
	wavBytes := wavBuf.Bytes()

	legitWAV := filepath.Join(allowedDir, "clip.wav")
	if err := os.WriteFile(legitWAV, wavBytes, 0o600); err != nil {
		t.Fatalf("write clip.wav: %v", err)
	}
	secretWAV := filepath.Join(secretDir, "secret.wav")
	if err := os.WriteFile(secretWAV, wavBytes, 0o600); err != nil {
		t.Fatalf("write secret.wav: %v", err)
	}
	escapeWAV := filepath.Join(allowedDir, "escape.wav")
	if err := os.Symlink(secretWAV, escapeWAV); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	scope := filepath.ToSlash(allowedDir) + "/*"
	fsCap := nodegraph.Capability{Kind: "fs", Scope: scope}

	// 1. Symlink escape in source/audio@1 MUST fail closed at construction.
	badSpec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: audio-symlink-escape
nodes:
  wav:
    type: source/audio@1
    capabilities:
      - fs:%s
    params:
      autoplay: false
      fps: 0
      source: %s
`, scope, filepath.ToSlash(escapeWAV))))
	if err != nil {
		t.Fatalf("ParseYAML badSpec: %v", err)
	}
	_, err = nebula.NewEngine(badSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{Grants: []nodegraph.Capability{fsCap}},
	})
	if !errors.Is(err, nebula.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied on symlink escape WAV, got %v", err)
	}

	// 2. Confined clip.wav probed via source/media-probe@1 and played via source/audio@1 succeeds.
	goodSpec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: confined-wav-probe-and-play
nodes:
  probe:
    type: source/media-probe@1
    capabilities:
      - fs:%s
    params:
      columns: 24
      max_cover_size: 80
      source: %s
  player:
    type: source/audio@1
    capabilities:
      - fs:%s
    params:
      autoplay: false
      block_frames: 512
      fps: 0
      sample_rate: 24000
      source: %s
  analyze:
    type: transform/audio-analyze@1
    params:
      bands: 8
      fft_size: 512
edges:
  - from: player.pcm
    to: analyze.pcm
`, scope, filepath.ToSlash(legitWAV), scope, filepath.ToSlash(legitWAV))))
	if err != nil {
		t.Fatalf("ParseYAML goodSpec: %v", err)
	}

	var (
		mu           sync.Mutex
		probed       nodes.MediaProbeInfo
		waveformRows int
		coverReady   bool
		spectrumRows int
		playerRMS    float64
	)
	eng, err := nebula.NewEngine(goodSpec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{Grants: []nodegraph.Capability{fsCap}},
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{
				"probe":   "*",
				"player":  "meta",
				"analyze": "spectrum",
			},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.NodeID + "." + ev.Outlet {
			case "probe.info":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &probed)
				}
			case "probe.cover":
				if frm, ok := ev.Value.Frame(); ok && frm.Width() > 0 && frm.Height() > 0 {
					coverReady = true
				}
			case "probe.waveform":
				if tbl, ok := ev.Value.Table(); ok {
					waveformRows = tbl.NumRows()
				}
			case "player.meta":
				if raw, ok := ev.Value.JSON(); ok {
					var m nodes.AudioSourceMeta
					if json.Unmarshal(raw, &m) == nil && m.RMS > playerRMS {
						playerRMS = m.RMS
					}
				}
			case "analyze.spectrum":
				if tbl, ok := ev.Value.Table(); ok {
					spectrumRows = tbl.NumRows()
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine goodSpec: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- eng.Run(ctx) }()

	waitForCondition(t, 5*time.Second, func() bool {
		_ = eng.Barrier(ctx)
		mu.Lock()
		defer mu.Unlock()
		return probed.HasAudio && coverReady && waveformRows == 24
	}, "confined WAV probe outputs")

	for range 3 {
		if err := eng.SendInput(ctx, "player", "trigger", nebula.BangValue()); err != nil {
			t.Fatalf("SendInput player trigger: %v", err)
		}
		if err := eng.Barrier(ctx); err != nil {
			t.Fatalf("Barrier: %v", err)
		}
	}
	waitForCondition(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return spectrumRows == 8 && playerRMS > 0.05
	}, "confined WAV playback and FFT spectrum")

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}
}

func TestMediaProbeNTVideoTaggedContainerWithCoverWhenFFmpegAvailable(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed; skipping tagged container ntvideo.Cover/Probe test")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed; skipping tagged container ntvideo.Probe test")
	}

	dir := t.TempDir()
	trackPath := filepath.Join(dir, "tagged.mp3")
	coverPNG := filepath.Join(dir, "cover.png")

	// Generate a tiny 64x64 solid-color cover PNG + 0.4s 440 Hz tagged MP3 with attached cover via ffmpeg.
	cmdCover := exec.Command(ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=0x22d3ee:s=64x64:d=0.1",
		"-frames:v", "1", coverPNG,
	)
	if out, err := cmdCover.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg lavfi cover generation unavailable: %v (%s)", err, string(out))
	}

	cmdMP3 := exec.Command(ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-i", coverPNG,
		"-map", "0:a", "-map", "1:v",
		"-c:v", "mjpeg",
		"-id3v2_version", "3",
		"-metadata", "title=Nebula Pulse",
		"-metadata", "artist=NimbleTerminal",
		"-metadata", "album=Milestone 19",
		"-metadata:s:v", "comment=Cover (front)",
		trackPath,
	)
	if out, err := cmdMP3.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg tagged mp3 encode unavailable: %v (%s)", err, string(out))
	}

	scope := filepath.ToSlash(dir) + "/*"
	spec, err := nodegraph.ParseYAML([]byte(fmt.Sprintf(`version: 1
name: ntvideo-tagged-mp3-probe
nodes:
  probe:
    type: source/media-probe@1
    capabilities:
      - fs:%s
    params:
      columns: 16
      max_cover_size: 64
      source: %s
`, scope, filepath.ToSlash(trackPath))))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	var (
		mu       sync.Mutex
		info     nodes.MediaProbeInfo
		gotCover bool
		wfRows   int
	)
	eng, err := nebula.NewEngine(spec, nodes.DefaultCatalog(), nebula.EngineOptions{
		Policy: nebula.Policy{
			Grants: []nodegraph.Capability{{Kind: "fs", Scope: scope}},
		},
		Tap: nebula.TapConfig{
			WatchedNodes: map[string]string{"probe": "*"},
		},
		OnTap: func(ev nebula.OutletTapEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.Outlet {
			case "info":
				if raw, ok := ev.Value.JSON(); ok {
					_ = json.Unmarshal(raw, &info)
				}
			case "cover":
				if frm, ok := ev.Value.Frame(); ok && frm.Width() == 64 && frm.Height() == 64 {
					gotCover = true
				}
			case "waveform":
				if tbl, ok := ev.Value.Table(); ok {
					wfRows = tbl.NumRows()
				}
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

	waitForCondition(t, 10*time.Second, func() bool {
		_ = eng.Barrier(ctx)
		mu.Lock()
		defer mu.Unlock()
		return info.HasAudio && gotCover && wfRows == 16
	}, "ntvideo tagged MP3 Probe + Cover + Waveform")

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Engine.Run error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if info.Backend != "ntvideo" || !info.HasCover {
		t.Fatalf("expected backend=ntvideo and has_cover=true, got %+v", info)
	}
	if info.Tags.Title != "Nebula Pulse" || info.Tags.Artist != "NimbleTerminal" {
		t.Fatalf("expected ID3 tags from ntvideo.Probe, got %+v", info.Tags)
	}
}
