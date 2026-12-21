// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"strings"
	"sync"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output/offline"
)

var (
	synthSF2Once sync.Once
	synthSF2Raw  []byte
)

// builtinSynthSoundFontBytes returns a deterministic, self-contained SoundFont 2.01
// ("sfbk") bank generated in pure Go with three presets on Bank 0:
//   - Patch 0: Warm Electric Grand (fundamental + 2nd/3rd/4th harmonics, 0.55s release)
//   - Patch 1: Analog Pulse Lead/Arp (odd/even rich harmonics, crisp 0.25s release)
//   - Patch 2: Deep Sub & Pad (warm fundamental + octave overtone, 0.90s release)
func builtinSynthSoundFontBytes() []byte {
	synthSF2Once.Do(func() {
		synthSF2Raw = buildProceduralSoundFont()
	})
	return synthSF2Raw
}

func buildProceduralSoundFont() []byte {
	const cycle = 184 // 48,000 / 184 ≈ 260.87 Hz (rootKey 60 = C4)
	const cyclesPerWave = 24
	const activeSamples = cycle * cyclesPerWave
	const guardSamples = 48
	const waveStride = activeSamples + guardSamples

	type waveDef struct {
		presetName string
		instName   string
		sampleName string
		patch      uint16
		releaseTC  int16
		harmonics  [][2]float64 // (multiple, amplitude)
	}
	waves := []waveDef{
		{
			presetName: "Nebula Electric Grand",
			instName:   "ElectricGrandInst",
			sampleName: "ElectricGrandWave",
			patch:      0,
			releaseTC:  -1100, // ~0.53s decay
			harmonics:  [][2]float64{{1, 0.62}, {2, 0.24}, {3, 0.10}, {4, 0.04}},
		},
		{
			presetName: "Nebula Pulse Arp",
			instName:   "PulseArpInst",
			sampleName: "PulseArpWave",
			patch:      1,
			releaseTC:  -2200, // ~0.28s snappy decay
			harmonics:  [][2]float64{{1, 0.52}, {2, 0.20}, {3, 0.16}, {5, 0.08}, {7, 0.04}},
		},
		{
			presetName: "Nebula Sub Pad",
			instName:   "SubPadInst",
			sampleName: "SubPadWave",
			patch:      2,
			releaseTC:  -200, // ~0.89s lush decay
			harmonics:  [][2]float64{{1, 0.74}, {2, 0.18}, {3, 0.08}},
		},
		{
			presetName: "Nebula Bell Pluck",
			instName:   "BellPluckInst",
			sampleName: "BellPluckWave",
			patch:      3,
			releaseTC:  -1650, // ~0.38s glassy chime decay
			harmonics:  [][2]float64{{1, 0.56}, {2, 0.14}, {3, 0.18}, {6, 0.08}, {9, 0.04}},
		},
	}

	totalSamples := len(waves) * waveStride
	smplBytes := make([]byte, totalSamples*2)
	for wIdx, w := range waves {
		base := wIdx * waveStride
		for i := range activeSamples {
			phase := 2.0 * math.Pi * float64(i%cycle) / float64(cycle)
			var val float64
			for _, h := range w.harmonics {
				val += h[1] * math.Sin(h[0]*phase)
			}
			s16 := int16(math.Round(min(max(val, -0.98), 0.98) * 19000.0))
			off := (base + i) * 2
			binary.LittleEndian.PutUint16(smplBytes[off:off+2], uint16(s16))
		}
	}

	var infoBody bytes.Buffer
	sfWriteSubchunk(&infoBody, "ifil", []byte{2, 0, 1, 0})
	sfWriteSubchunk(&infoBody, "isng", sfPadEven([]byte("EMU8000\x00")))
	sfWriteSubchunk(&infoBody, "INAM", sfPadEven([]byte("NebulaSynthBank\x00")))

	var sdtaBody bytes.Buffer
	sfWriteSubchunk(&sdtaBody, "smpl", smplBytes)

	nPresets := len(waves)
	var pdtaBody bytes.Buffer

	// phdr: (nPresets + 1) * 38 bytes
	phdr := make([]byte, (nPresets+1)*38)
	for i, w := range waves {
		off := i * 38
		copy(phdr[off:off+20], w.presetName)
		binary.LittleEndian.PutUint16(phdr[off+20:off+22], w.patch)
		binary.LittleEndian.PutUint16(phdr[off+22:off+24], 0) // bank 0
		binary.LittleEndian.PutUint16(phdr[off+24:off+26], uint16(i))
	}
	copy(phdr[nPresets*38:nPresets*38+20], "EOP")
	binary.LittleEndian.PutUint16(phdr[nPresets*38+24:nPresets*38+26], uint16(nPresets))
	sfWriteSubchunk(&pdtaBody, "phdr", phdr)

	// pbag: (nPresets + 1) * 4 bytes
	pbag := make([]byte, (nPresets+1)*4)
	for i := 0; i <= nPresets; i++ {
		binary.LittleEndian.PutUint16(pbag[i*4:i*4+2], uint16(i))
	}
	sfWriteSubchunk(&pdtaBody, "pbag", pbag)

	// pmod: 1 * 10 bytes
	sfWriteSubchunk(&pdtaBody, "pmod", make([]byte, 10))

	// pgen: (nPresets + 1) * 4 bytes (gen_Instrument = 41 -> inst i)
	pgen := make([]byte, (nPresets+1)*4)
	for i := range nPresets {
		binary.LittleEndian.PutUint16(pgen[i*4:i*4+2], 41)
		binary.LittleEndian.PutUint16(pgen[i*4+2:i*4+4], uint16(i))
	}
	sfWriteSubchunk(&pdtaBody, "pgen", pgen)

	// inst: (nPresets + 1) * 22 bytes
	instBuf := make([]byte, (nPresets+1)*22)
	for i, w := range waves {
		off := i * 22
		copy(instBuf[off:off+20], w.instName)
		binary.LittleEndian.PutUint16(instBuf[off+20:off+22], uint16(i))
	}
	copy(instBuf[nPresets*22:nPresets*22+20], "EOI")
	binary.LittleEndian.PutUint16(instBuf[nPresets*22+20:nPresets*22+22], uint16(nPresets))
	sfWriteSubchunk(&pdtaBody, "inst", instBuf)

	// ibag: (nPresets + 1) * 4 bytes (3 generators per zone)
	ibag := make([]byte, (nPresets+1)*4)
	for i := 0; i <= nPresets; i++ {
		binary.LittleEndian.PutUint16(ibag[i*4:i*4+2], uint16(i*3))
	}
	sfWriteSubchunk(&pdtaBody, "ibag", ibag)

	// imod: 1 * 10 bytes
	sfWriteSubchunk(&pdtaBody, "imod", make([]byte, 10))

	// igen: (nPresets*3 + 1) * 4 bytes
	igen := make([]byte, (nPresets*3+1)*4)
	for i, w := range waves {
		off := i * 12
		// ReleaseVolEnv = 38
		binary.LittleEndian.PutUint16(igen[off:off+2], 38)
		binary.LittleEndian.PutUint16(igen[off+2:off+4], uint16(w.releaseTC))
		// SampleModes = 54 (1 = continuous loop)
		binary.LittleEndian.PutUint16(igen[off+4:off+6], 54)
		binary.LittleEndian.PutUint16(igen[off+6:off+8], 1)
		// SampleID = 53 -> sample i
		binary.LittleEndian.PutUint16(igen[off+8:off+10], 53)
		binary.LittleEndian.PutUint16(igen[off+10:off+12], uint16(i))
	}
	sfWriteSubchunk(&pdtaBody, "igen", igen)

	// shdr: (nPresets + 1) * 46 bytes
	shdr := make([]byte, (nPresets+1)*46)
	for i, w := range waves {
		off := i * 46
		base := uint32(i * waveStride)
		copy(shdr[off:off+20], w.sampleName)
		binary.LittleEndian.PutUint32(shdr[off+20:off+24], base)
		binary.LittleEndian.PutUint32(shdr[off+24:off+28], base+activeSamples)
		binary.LittleEndian.PutUint32(shdr[off+28:off+32], base+cycle)
		binary.LittleEndian.PutUint32(shdr[off+32:off+36], base+cycle*21)
		binary.LittleEndian.PutUint32(shdr[off+36:off+40], 48000)
		shdr[off+40] = 60 // root C4
		shdr[off+41] = 0
		binary.LittleEndian.PutUint16(shdr[off+42:off+44], 0)
		binary.LittleEndian.PutUint16(shdr[off+44:off+46], 1) // monoSample
	}
	copy(shdr[nPresets*46:nPresets*46+20], "EOS")
	sfWriteSubchunk(&pdtaBody, "shdr", shdr)

	var sfbkBody bytes.Buffer
	sfWriteList(&sfbkBody, "INFO", infoBody.Bytes())
	sfWriteList(&sfbkBody, "sdta", sdtaBody.Bytes())
	sfWriteList(&sfbkBody, "pdta", pdtaBody.Bytes())

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+sfbkBody.Len()))
	out.WriteString("sfbk")
	out.Write(sfbkBody.Bytes())
	return out.Bytes()
}

func sfWriteSubchunk(dst *bytes.Buffer, id string, payload []byte) {
	dst.WriteString(id[:4])
	_ = binary.Write(dst, binary.LittleEndian, uint32(len(payload)))
	dst.Write(payload)
	if len(payload)%2 != 0 {
		dst.WriteByte(0)
	}
}

func sfWriteList(dst *bytes.Buffer, listType string, body []byte) {
	dst.WriteString("LIST")
	_ = binary.Write(dst, binary.LittleEndian, uint32(4+len(body)))
	dst.WriteString(listType[:4])
	dst.Write(body)
}

func sfPadEven(b []byte) []byte {
	if len(b)%2 != 0 {
		return append(b, 0)
	}
	return b
}

// builtinSynthMIDIBytes synthesizes a deterministic Standard MIDI File for the
// named synth pattern ("chords", "arp", "bass", or "ambient").
func builtinSynthMIDIBytes(pattern string) (raw []byte, tempoBPM float64, presetName string) {
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track

	switch strings.ToLower(strings.TrimSpace(pattern)) {
	case "live":
		tempoBPM = 120.0
		presetName = "Nebula Multi-Channel SF2 Rack"
		tr.Add(0, smf.MetaTempo(tempoBPM))
		tr.Add(0, smf.Message{0xC0, 0}) // Ch 0 -> Patch 0: Nebula Electric Grand
		tr.Add(0, smf.Message{0xC1, 1}) // Ch 1 -> Patch 1: Nebula Pulse Arp
		tr.Add(0, smf.Message{0xC2, 2}) // Ch 2 -> Patch 2: Nebula Sub Pad
		tr.Add(0, smf.Message{0xC3, 3}) // Ch 3 -> Patch 3: Nebula Bell Pluck
		tr.Close(480)

	case "arp":
		tempoBPM = 132.0
		presetName = "Nebula Pulse Arp"
		tr.Add(0, smf.MetaTempo(tempoBPM))
		tr.Add(0, smf.Message{0xC0, 1}) // Patch 1
		notes := []uint8{48, 55, 60, 63, 67, 72, 67, 63, 53, 60, 65, 68, 72, 77, 72, 68}
		for i, k := range notes {
			vel := uint8(92 + (i%4)*8)
			if i == 0 {
				tr.Add(0, smf.Message{0x90, k, vel})
			} else {
				tr.Add(20, smf.Message{0x90, k, vel})
			}
			tr.Add(100, smf.Message{0x90, k, 0})
		}
		tr.Close(20)

	case "bass":
		tempoBPM = 118.0
		presetName = "Nebula Sub Pad"
		tr.Add(0, smf.MetaTempo(tempoBPM))
		tr.Add(0, smf.Message{0xC0, 2}) // Patch 2
		groove := [][3]uint8{
			{36, 118, 220}, {36, 96, 100}, {43, 108, 220}, {39, 112, 220},
			{41, 116, 220}, {41, 92, 100}, {43, 110, 220}, {46, 114, 220},
		}
		for i, g := range groove {
			gap := uint32(20)
			if i == 0 {
				gap = 0
			}
			tr.Add(gap, smf.Message{0x90, g[0], g[1]})
			tr.Add(uint32(g[2]), smf.Message{0x90, g[0], 0})
		}
		tr.Close(20)

	case "ambient":
		tempoBPM = 84.0
		presetName = "Nebula Sub Pad"
		tr.Add(0, smf.MetaTempo(tempoBPM))
		tr.Add(0, smf.Message{0xC0, 2}) // Patch 2
		tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
		chords := [][]uint8{{48, 55, 62, 67}, {45, 52, 59, 64}}
		for cIdx, ch := range chords {
			for i, k := range ch {
				delta := uint32(0)
				if cIdx > 0 && i == 0 {
					delta = 60
				} else if i > 0 {
					delta = 40
				}
				tr.Add(delta, smf.Message{0x90, k, 88})
			}
			tr.Add(720, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
			for _, k := range ch {
				tr.Add(0, smf.Message{0x90, k, 0})
			}
			if cIdx+1 < len(chords) {
				tr.Add(20, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
			}
		}
		tr.Close(60)

	default: // "chords" / "album"
		tempoBPM = 112.0
		presetName = "Nebula Electric Grand"
		tr.Add(0, smf.MetaTempo(tempoBPM))
		tr.Add(0, smf.Message{0xC0, 0}) // Patch 0: Electric Grand
		tr.Add(0, smf.Message{0xC1, 2}) // Ch 1 Patch 2: Sub bass
		prog := []struct {
			bass  uint8
			chord [3]uint8
		}{
			{36, [3]uint8{60, 63, 67}}, // Cm
			{44, [3]uint8{56, 60, 63}}, // Ab
			{39, [3]uint8{58, 63, 67}}, // Eb
			{46, [3]uint8{58, 62, 65}}, // Bb
		}
		for idx, bar := range prog {
			gap := uint32(20)
			if idx == 0 {
				gap = 0
			}
			tr.Add(gap, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
			tr.Add(0, smf.Message{0x91, bar.bass, 112})
			tr.Add(0, smf.Message{0x90, bar.chord[0], 102})
			tr.Add(60, smf.Message{0x90, bar.chord[1], 96})
			tr.Add(60, smf.Message{0x90, bar.chord[2], 104})
			tr.Add(340, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
			tr.Add(0, smf.Message{0x91, bar.bass, 0})
			tr.Add(0, smf.Message{0x90, bar.chord[0], 0})
			tr.Add(0, smf.Message{0x90, bar.chord[1], 0})
			tr.Add(0, smf.Message{0x90, bar.chord[2], 0})
		}
		tr.Close(40)
	}

	_ = s.Add(tr)
	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	return buf.Bytes(), tempoBPM, presetName
}

// renderSynthWaveformEnvelope synthesizes the named built-in MIDI pattern via
// ntaudio/inst/sf2 + ntaudio/output/offline and computes a normalized 0..1
// loudness envelope across columns slices.
func renderSynthWaveformEnvelope(pattern string, columns int) (levels []float32, durSec float64) {
	if columns < 1 {
		columns = 1
	}
	sf, err := sf2.ParseSoundFont(builtinSynthSoundFontBytes())
	if err != nil {
		return make([]float32, columns), 2.0
	}
	cfg := sf2.DefaultSynthConfig()
	cfg.SampleRate = 24000
	cfg.MaxPolyphony = 64
	cfg.EnableReverbAndChorus = false
	sy, err := sf2.NewSynth(sf, cfg)
	if err != nil {
		return make([]float32, columns), 2.0
	}
	rawMID, _, _ := builtinSynthMIDIBytes(pattern)
	song, err := midi.Parse(rawMID)
	if err != nil {
		return make([]float32, columns), 2.0
	}
	left, right, stats, err := offline.RenderSongBuffers(song, sy, offline.RenderOptions{
		SampleRate:  24000,
		BlockFrames: 512,
		NoTail:      true,
	})
	if err != nil || len(left) == 0 {
		return make([]float32, columns), 2.0
	}
	return computeNormalizedWaveform(left, right, columns), stats.Duration.Seconds()
}

func computeNormalizedWaveform(left, right []float32, columns int) []float32 {
	if columns < 1 {
		columns = 1
	}
	n := min(len(left), len(right))
	levels := make([]float32, columns)
	if n == 0 {
		return levels
	}
	var top float32
	for c := range columns {
		lo := (c * n) / columns
		hi := max(((c+1)*n)/columns, lo+1)
		var peak float32
		for i := lo; i < hi && i < n; i++ {
			lv := math.Abs(float64(left[i]))
			rv := math.Abs(float64(right[i]))
			v := float32(0.5 * (lv + rv))
			if !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v > peak {
				peak = v
			}
		}
		levels[c] = peak
		if peak > top {
			top = peak
		}
	}
	if top > 0 {
		for i := range levels {
			levels[i] = min(levels[i]/top, 1.0)
		}
	}
	return levels
}

// renderProceduralAlbumCover renders a crisp deterministic RGBA8 vinyl/sleeve
// album cover image parameterized by variant ("album", "podcast", "ambient",
// or filename seed) and waveform levels.
func renderProceduralAlbumCover(edge int, variant string, levels []float32) *image.RGBA {
	if edge < 64 {
		edge = 64
	}
	if edge > 2048 {
		edge = 2048
	}
	img := image.NewRGBA(image.Rect(0, 0, edge, edge))

	var bgA, bgB, ringCol, labelCol color.NRGBA
	switch strings.ToLower(strings.TrimSpace(variant)) {
	case "podcast":
		bgA = color.NRGBA{R: 22, G: 16, B: 42, A: 255}
		bgB = color.NRGBA{R: 88, G: 28, B: 135, A: 255}
		ringCol = color.NRGBA{R: 244, G: 114, B: 182, A: 255}
		labelCol = color.NRGBA{R: 251, G: 191, B: 36, A: 255}
	case "ambient":
		bgA = color.NRGBA{R: 8, G: 28, B: 36, A: 255}
		bgB = color.NRGBA{R: 15, G: 118, B: 110, A: 255}
		ringCol = color.NRGBA{R: 45, G: 212, B: 191, A: 255}
		labelCol = color.NRGBA{R: 167, G: 243, B: 208, A: 255}
	default: // "album" / fallback
		bgA = color.NRGBA{R: 14, G: 22, B: 46, A: 255}
		bgB = color.NRGBA{R: 30, G: 64, B: 175, A: 255}
		ringCol = color.NRGBA{R: 56, G: 189, B: 248, A: 255}
		labelCol = color.NRGBA{R: 249, G: 115, B: 22, A: 255}
	}

	cx := float64(edge) * 0.5
	cy := float64(edge) * 0.5
	invEdge := 1.0 / float64(edge)

	for y := range edge {
		fy := float64(y) * invEdge
		dy := (float64(y) - cy) * invEdge * 2.0
		for x := range edge {
			fx := float64(x) * invEdge
			dx := (float64(x) - cx) * invEdge * 2.0
			r := math.Hypot(dx, dy)
			ang := math.Atan2(dy, dx)

			t := min(max(0.55*fy+0.45*fx, 0), 1)
			cr := float64(bgA.R)*(1-t) + float64(bgB.R)*t
			cg := float64(bgA.G)*(1-t) + float64(bgB.G)*t
			cb := float64(bgA.B)*(1-t) + float64(bgB.B)*t

			if r <= 0.80 {
				// Vinyl disc with concentric grooves & specular sheen.
				sheen := math.Pow(max(0, math.Cos(ang*2.0-0.9)), 6.0) * 0.38
				groove := 0.5 + 0.5*math.Sin(r*160.0)
				if r > 0.27 {
					base := 18.0 + 16.0*groove + 95.0*sheen
					cr = base + float64(ringCol.R)*sheen*0.35
					cg = base + float64(ringCol.G)*sheen*0.35
					cb = base + float64(ringCol.B)*sheen*0.45
					if math.Abs(r-0.78) < 0.014 {
						cr, cg, cb = float64(ringCol.R), float64(ringCol.G), float64(ringCol.B)
					}
				} else if r > 0.055 {
					// Center record label with radial waveform modulation.
					waveMod := 0.0
					if len(levels) > 0 {
						normA := (ang + math.Pi) / (2.0 * math.Pi)
						idx := min(max(int(normA*float64(len(levels))), 0), len(levels)-1)
						waveMod = float64(levels[idx]) * 0.06
					}
					if r > 0.17+waveMod {
						cr, cg, cb = float64(labelCol.R), float64(labelCol.G), float64(labelCol.B)
					} else {
						cr, cg, cb = float64(ringCol.R)*0.9, float64(ringCol.G)*0.9, float64(ringCol.B)*0.9
					}
				} else {
					// Spindle hole.
					cr, cg, cb = 10, 12, 20
				}
			} else if fy > 0.86 && len(levels) > 0 {
				// Bottom sleeve waveform bar motif.
				bIdx := min(max(int(fx*float64(len(levels))), 0), len(levels)-1)
				barH := 0.02 + float64(levels[bIdx])*0.09
				if (0.97-fy) >= 0 && (0.97-fy) <= barH {
					cr, cg, cb = float64(ringCol.R), float64(ringCol.G), float64(ringCol.B)
				}
			}

			off := y*img.Stride + x*4
			img.Pix[off] = uint8(min(max(math.Round(cr), 0), 255))
			img.Pix[off+1] = uint8(min(max(math.Round(cg), 0), 255))
			img.Pix[off+2] = uint8(min(max(math.Round(cb), 0), 255))
			img.Pix[off+3] = 255
		}
	}
	return img
}
