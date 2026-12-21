# Milestone 19 — Audio & Media Dataflow (`ntvideo` Container Probe + `ntaudio` Synth, FFT & Speaker Surface)

**Date:** 2026-12-21  
**Status:** Implemented (`nebula`, `nodes`, `studio`, `examples/m19-audio`, `examples/m9-browser`)

## Summary

Milestone 19 adds first-class stereo PCM audio dataflow (`audio/pcm`, `nebula.AudioBuffer`) and media container inspection to Nebula, backed by MIT-licensed [`nimbleterminal.dev/ntvideo`](../../ntvideo) (`v0.9.0`) and [`nimbleterminal.dev/ntaudio`](../../ntaudio) (`v0.2.0`):

- **`nebula.AudioBuffer` & `audio:<device>` Policy (`audio.go`, `value.go`, `tap.go`, `policy.go`):** Immutable, NaN/Inf-sanitized stereo/mono `float32` PCM blocks (`8..192 kHz`, `1..65536` frames) carrying PTS and RMS/peak/dBFS metrics, Studio sparkline + stereo meter tap previews, cyan `audio/pcm` wire accents (`studio/studio.go`), and fail-closed two-tier `audio:<device>` / `audio:*` speaker authorization (`HostServices.Audio()`, `ErrAudioBlocked`).
- **`source/media-probe@1` (`nodes/media_probe_*.go`):** Inspects audio/video containers under `Host.FS()` confinement via `ntvideo.Probe` (descriptive tags & stream metadata), `ntvideo.Cover` (attached album artwork as `frame<rgba8>`), and `ntvideo.Waveform` (normalized loudness table for `surface/ntcharts@1`), with pure-Go RIFF WAVE fallback (`ntaudio/output/offline.ReadWAV`) and zero-capability `synth:<album|podcast|ambient>` tracks.
- **`source/audio@1` (`nodes/audio_source.go`, `nodes/audio_fixtures.go`):** Synthesizes or streams `audio/pcm` blocks in pure Go via `ntaudio/inst/sf2.Synth` + `ntaudio/output/offline.SongRenderer` + `ntaudio/seq.Sequencer` (including an embedded pure-Go SoundFont 2.01 bank, procedural MIDI arrangements `synth:<chords|arp|bass|ambient>`, formant/sine oscillators, live `note` JSON chord injection via SPSC event ring, and confined `.mid`/`.midi`/`.wav`/`.sf2` files).
- **`transform/audio-analyze@1` (`nodes/audio_analyze.go`):** Computes Hann-windowed radix-2 FFT log-frequency `spectrum` tables (`band`, `label`, `freq_hz`, `magnitude`, `db`), smoothed `energy`/`bass` scalars, refractory `beat` events, and Shadertoy-compatible `uniforms` JSON (`params[0..15]`) wiring directly into `gpu/shader@1.uniforms`.
- **`surface/audio@1` (`nodes/audio_surface.go`, `nodes/audio_driver_*.go`):** Frame-bound terminal stereo peak-hold VU + EQ monitor HUD with optional 16-bit stereo RIFF WAVE emission (`emit_wav: true`), browser WebAudio output (`ntaudio/output/webaudio` under `js/wasm`), and opt-in desktop speaker playback (`ntaudio/output/miniaudio` behind `-tags nebula_miniaudio`).

## Key Decisions

1. **Namespaced `audio/pcm` Port Type Without Modifying `ntnodegraph`**
   - **Choice:** Declared `nebula.BaseAudioPCM = nodegraph.BaseType("audio/pcm")` in `nebula`, leveraging `ntnodegraph`'s existing namespaced `BaseType` grammar (`namespace/name`) rather than modifying `ntnodegraph` to add audio-specific primitives.
   - **Why:** Keeps `ntnodegraph` domain-neutral and MIT-clean (Principle 2) while giving the static validator, visual editor, and runtime full port type safety.

2. **Pure-Go Default (`CGO_ENABLED=0`) with Tag-Isolated Desktop `miniaudio`**
   - **Choice:** Default native builds (`CGO_ENABLED=0`), race-detector builds (`CGO_ENABLED=1 go test -race`), and `GOOS=js GOARCH=wasm` builds compile zero C code: SoundFont 2 synthesis (`go-meltysynth`), SMF MIDI sequencing (`gomidi/midi/v2`), WAV decode/encode, Hann FFT, and WebAudio output are 100% pure Go. Native OS speaker output via `ntaudio/output/miniaudio` is isolated behind `//go:build (darwin || linux || windows) && !ios && cgo && nebula_miniaudio`.
   - **Why:** Preserves Principle 5 (`CGO_ENABLED=0` and `js/wasm` gates at every milestone) and keeps `task test-race` free of C audio driver hardware dependencies on headless CI runners.

3. **Zero-Glue `transform/audio-analyze@1.uniforms` -> `gpu/shader@1.uniforms` Contract**
   - **Choice:** `AudioUniformsPayload` packs `[bass, mid, treble, feedback_mix, rms, peak, beat_env, centroid_norm, band0..band7]` into `"params"` alongside named diagnostic fields (`rms`, `dbfs`, `centroid_hz`, `beat`).
   - **Why:** Wires directly into `gpu/shader@1.uniforms` (`uni.params[0..3]`) without expressions or adapter nodes in YAML (Principle 1), while preserving `uni.params[0].w` (`feedback_mix`) for temporal ping-pong shader trails.

4. **Two-Tier Fail-Closed `audio:<device>` & `fs:<path>` Confinement**
   - **Choice:** Local `.mp3`/`.flac`/`.mp4`/`.wav`/`.mid`/`.sf2` reads go exclusively through `Host.FS()` (`filepath.EvalSymlinks` + regular-file verification), and `surface/audio@1` only opens a speaker backend when `device != "none"` and both `NodeSpec.Capabilities` and `Policy.Grants` authorize `audio:<device>` or `audio:*` (rejecting `/dev/dsp`, `../`, `*`, and whitespace/control runes with `ErrAudioBlocked`).
   - **Why:** Upholds Principle 4 (`Policy{}` grants nothing) while allowing `synth:*` tracks and `device: "none"` VU/WAV monitoring to run hermetically in tests, sandboxes, and headless WASM smoke checks.

## Rejected Alternatives

- **Enabling `ntaudio/output/miniaudio` unconditionally whenever `cgo` is active:** *Rejected.* `go test -race` requires `CGO_ENABLED=1`; unconditional C `miniaudio` compilation would pull CoreAudio/ALSA/WASAPI C headers into race tests and violate Nebula's pure-Go core discipline.
- **Passing raw PCM float arrays as JSON between nodes:** *Rejected.* At `48 kHz` stereo, JSON serialization allocates megabytes per second and loses typed port validation and Studio VU/sparkline tap previews.
- **Adding audio FFT or MIDI expressions to `ntnodegraph` YAML:** *Rejected.* Violates Principle 1 ("The spec is a document, never a programming language").
