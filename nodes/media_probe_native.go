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
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntvideo"
)

const maxProbeWAVBytes = 64 << 20 // 64 MiB safety cap for pure-Go WAV fallback probing

func (n *MediaProbeSourceNode) probeLocalFile(ctx context.Context, src string) (probedMediaResult, error) {
	f, realPath, err := n.host.FS().OpenRead(src)
	if err != nil {
		return probedMediaResult{}, err
	}

	var magic [12]byte
	readN, _ := io.ReadFull(f, magic[:])
	_, _ = f.Seek(0, io.SeekStart)
	isWAV := (readN >= 12 && string(magic[0:4]) == "RIFF" && string(magic[8:12]) == "WAVE") ||
		strings.EqualFold(filepath.Ext(realPath), ".wav")

	// When sandbox=false and ffprobe/ffmpeg are absent on a minimal host, support
	// pure-Go RIFF WAVE inspection directly via ntaudio/output/offline.ReadWAV.
	_, ffprobeErr := exec.LookPath("ffprobe")
	_, ffmpegErr := exec.LookPath("ffmpeg")
	if !n.sandbox && isWAV && (ffprobeErr != nil || ffmpegErr != nil) {
		defer func() { _ = f.Close() }()
		return n.probePureGoWAV(src, realPath, f)
	}
	_ = f.Close()

	opts := ntvideo.HeadlessOptions{
		Timeout:        15 * time.Second,
		MaxFrameWidth:  n.maxCoverSize,
		MaxFrameHeight: n.maxCoverSize,
	}
	if n.sandbox {
		opts.Sandbox = &ntvideo.HeadlessSandbox{}
	}

	info, err := ntvideo.Probe(ctx, realPath, opts)
	if err != nil {
		if !n.sandbox && isWAV {
			wf, _, wOpenErr := n.host.FS().OpenRead(src)
			if wOpenErr == nil {
				defer func() { _ = wf.Close() }()
				if wavRes, wErr := n.probePureGoWAV(src, realPath, wf); wErr == nil {
					return wavRes, nil
				}
			}
		}
		return probedMediaResult{}, err
	}

	backend := "ntvideo"
	if n.sandbox {
		backend = "ntvideo+mediabox"
	}

	var waveform []float32
	if info.HasAudio && info.Duration > 0 {
		wf, wfErr := ntvideo.Waveform(ctx, realPath, n.columns, opts)
		if wfErr != nil {
			return probedMediaResult{}, wfErr
		}
		waveform = wf
	}

	var coverImg *image.RGBA
	if info.HasCover {
		rawCover, cErr := ntvideo.Cover(ctx, realPath, opts)
		if cErr != nil && !errors.Is(cErr, ntvideo.ErrNoCover) {
			return probedMediaResult{}, cErr
		}
		coverImg = imageToRGBA(rawCover)
	}
	if coverImg == nil && n.coverFallback {
		coverImg = renderProceduralAlbumCover(n.maxCoverSize, "album", waveform)
	}

	tags := MediaProbeTags{
		Title:  info.Tags.Title,
		Artist: info.Tags.Artist,
		Album:  info.Tags.Album,
		Track:  info.Tags.Track,
		Date:   info.Tags.Date,
		Genre:  info.Tags.Genre,
	}
	if tags.Title == "" {
		tags.Title = filepath.Base(realPath)
	}

	return probedMediaResult{
		info: MediaProbeInfo{
			Source:          src,
			Backend:         backend,
			DurationSec:     math.Round(info.Duration.Seconds()*1000) / 1000,
			HasAudio:        info.HasAudio,
			HasVideo:        info.Width > 0 && info.Height > 0,
			HasCover:        info.HasCover,
			Width:           info.Width,
			Height:          info.Height,
			VideoCodec:      info.VideoCodec,
			AudioCodec:      info.AudioCodec,
			SampleRate:      info.SampleRate,
			Channels:        info.Channels,
			BitRate:         info.BitRate,
			Tags:            tags,
			SubtitleStreams: len(info.Subtitles),
		},
		cover:    coverImg,
		waveform: waveform,
	}, nil
}

func (n *MediaProbeSourceNode) probePureGoWAV(src, realPath string, r io.Reader) (probedMediaResult, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxProbeWAVBytes+1))
	if err != nil {
		return probedMediaResult{}, err
	}
	if len(raw) > maxProbeWAVBytes {
		return probedMediaResult{}, fmt.Errorf("media-probe: WAV exceeds %d B cap", maxProbeWAVBytes)
	}
	wav, err := offline.ReadWAV(bytes.NewReader(raw), maxProbeWAVBytes)
	if err != nil {
		return probedMediaResult{}, err
	}
	frames := len(wav.Left)
	var durSec float64
	if wav.SampleRate > 0 {
		durSec = float64(frames) / float64(wav.SampleRate)
	}
	waveform := computeNormalizedWaveform(wav.Left, wav.Right, n.columns)
	var coverImg *image.RGBA
	if n.coverFallback {
		coverImg = renderProceduralAlbumCover(n.maxCoverSize, "album", waveform)
	}
	var bitRate int64
	if durSec > 0 {
		bitRate = int64(math.Round((float64(len(raw)) * 8.0) / durSec))
	}
	return probedMediaResult{
		info: MediaProbeInfo{
			Source:      src,
			Backend:     "go-wav",
			DurationSec: math.Round(durSec*1000) / 1000,
			HasAudio:    true,
			HasVideo:    false,
			HasCover:    false,
			AudioCodec:  "pcm_wav",
			SampleRate:  wav.SampleRate,
			Channels:    wav.Channels,
			BitRate:     bitRate,
			Tags: MediaProbeTags{
				Title: filepath.Base(realPath),
			},
		},
		cover:    coverImg,
		waveform: waveform,
	}, nil
}
