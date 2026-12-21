# Milestone 20 — Max/MSP/Jitter Generative Control, SVF Dub Delay & Vector Scope

**Date:** 2026-12-21  
**Status:** Implemented (`nodes`, `examples/m20-maxmsp`, `examples/m9-browser`)

## Summary

Milestone 20 adds Cycling '74 Max/MSP/Jitter-inspired control-rate sequencing, LFO modulation, multi-channel live SoundFont 2 fan-in synthesis, and stereo state-variable filter + ping-pong dub delay DSP to `nebula/nodes`, preserving Principle 1 (*the spec is a declarative document, never a programming language*):

- **`source/metro@1` (`nodes/metro_source.go`):** Master `[metro]` + `[transport]` BPM (`20..300`) and MPC shuffle-swing (`0.0..0.45`) clock emitting monotonic `step`, normalized bar `phase`, downbeat `bar` bangs, and subdivision `tick` bangs.
- **`transform/step-seq@1` (`nodes/step_seq.go`):** `[live.step]`-style Euclidean polyrhythm (`E(hits, steps)` with `rotate`) and scale-quantized (`dorian`, `minor_pentatonic`, `natural_minor`, `major`, `phrygian`, `lydian`, `mixolydian`, `chromatic`) step sequencer supporting diatonic chord voicings (`single`, `fifth`, `triad`, `seventh`), 6 melodic contours (`euclidean`, `arp_up`, `arp_down`, `arp_pendulum`, `pattern`, `fifth_pulse`), cold `transpose`/`hits`/`pan` modulation inlets, and a live 2-line Unicode LED step strip (`grid`) for on-card Studio preview drawers (`o`).
- **`transform/lfo@1` (`nodes/control_lfo.go`):** Tempo-locked control-rate oscillator & range scaler (`[cycle~]` + `[scale]`) with `sine`, `triangle`, `saw_up`, `saw_down`, `square`, and deterministic splitmix64 `sample_hold` shapes.
- **`source/audio@1` `synth:live` (`nodes/audio_source.go`, `nodes/audio_fixtures.go`):** Multi-channel live SoundFont 2 instrument rack mode (`Ch 0`: Electric Grand, `Ch 1`: Pulse Arp, `Ch 2`: Sub Pad, `Ch 3`: Bell Pluck) accepting multi-wire fan-in on `note` (`notes`, `vel`, `chan`, `prog`, `pan`, `dur_ms`) over `ntaudio`'s lock-free SPSC event ring.
- **`transform/audio-delay@1` (`nodes/audio_delay.go`):** MSP-style Cytomic/Simper trapezoidal resonant state-variable filter (`lowpass`, `bandpass`, `highpass`, `bypass` with per-sample cutoff/delay smoothing) feeding a fractional-interpolated stereo ping-pong dub delay (`10..1500 ms`) with `tanh` soft-clip tape saturation inside the feedback loop.

## Key Decisions

1. **Multi-Wire Fan-In Into `source/audio@1.note` Over Separate Synth Instances**
   - **Choice:** Leveraged `ntnodegraph`'s native multi-edge inlet fan-in (`seq_chords.note`, `seq_arp.note`, `seq_bass.note` -> `synth.note`) paired with per-channel `ProgramEvent` and `CC10` stereo pan events on a single `synth:live` 4-channel SoundFont 2 instance, and removed implicit block-stepping from `OnInput("note")`.
   - **Why:** Matches Max/MSP's idiomatic patch-cord fan-in onto `[poly~]` / `[fluid~]`, keeps simultaneous chord/arp/bass hits sample-aligned at the exact same audio frame, and avoids multiplying SoundFont voice/reverb memory by N tracks.

2. **Phase-Locked `metro.step` Sequencing Over Independent Timers**
   - **Choice:** `source/metro@1` emits `step` (`number`) ahead of `tick` (`event`), and `transform/step-seq@1` + `transform/lfo@1` accept `step` directly as a hot inlet.
   - **Why:** Multiple Euclidean/polyrhythmic sequencers and LFOs remain 100% phase-locked across live inline parameter slider edits (`w`) and surgical hot-reloads without cumulative tick drift.

3. **Unconditionally Stable Trapezoidal SVF + Soft-Saturated Feedback Loop**
   - **Choice:** Implemented Andrew Simper's linear trapezoidal state-variable filter (`g = tan(pi * fc / sr)`) with per-sample 1-pole cutoff and delay-time smoothing and normalized `tanh(x * drive) / tanh(drive)` feedback saturation (`FuzzMaxMSPNodes`).
   - **Why:** Classic Chamberlin digital SVFs diverge at high cutoff/resonance under rapid LFO modulation; the trapezoidal formulation is unconditionally stable up to Nyquist and zero-allocation per block.

## Rejected Alternatives

- **Adding inline arithmetic/LFO/Euclidean expressions to `ntnodegraph` YAML:** *Rejected.* Violates Principle 1 ("The spec is a document, never a programming language").
- **Spawning one OS audio device per voice track:** *Rejected.* Mixes belong in `ntaudio`'s polyphonic `Synth` / `audio/pcm` graph before a single capability-gated `[dac~]` (`surface/audio@1`).
