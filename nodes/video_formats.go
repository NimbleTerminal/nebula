// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"io"
	"math"
	"strconv"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// Video safety bounds for untrusted container headers and frame streams.
const (
	MinVideoDimension  = 16
	MaxVideoDimension  = 1920
	MaxVideoHeightDim  = 1080
	MaxVideoFileBytes  = 64 << 20 // 64 MiB bounded in-memory container read
	MaxY4MHeaderBytes  = 4096
	MaxY4MStreamDim    = 2048
	MaxY4MStreamPixels = 1920 * 1080
	MaxGIFCanvasPixels = 1920 * 1080
	MaxGIFDecodeFrames = 1024
)

var errVideoStreamEOF = io.EOF

// SynthVideoPresets lists the built-in procedural cinema/broadcast video reels.
var SynthVideoPresets = []string{
	"cyber",
	"smpte",
	"tunnel",
	"scope",
	"greenscreen",
}

type decodedVideoFrame struct {
	Image     *image.RGBA
	Index     int
	PTSSec    float64
	Backend   string
	StreamFPS float64
}

type videoFrameStream interface {
	Next(ctx context.Context) (decodedVideoFrame, error)
	Seek(ctx context.Context, seconds float64) error
	Rewind(ctx context.Context) error
	Backend() string
	Close() error
}

type platformVideoConfig struct {
	host    nebula.HostServices
	source  string
	decoder string
	width   int
	height  int
	fps     float64
}

func parseSynthVideoSource(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "synth" {
		return "cyber", true, nil
	}
	if !strings.HasPrefix(trimmed, "synth:") {
		return "", false, nil
	}
	preset := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "synth:")))
	if preset == "" || preset == "default" {
		return "cyber", true, nil
	}
	for _, allowed := range SynthVideoPresets {
		if preset == allowed {
			return preset, true, nil
		}
	}
	return "", true, fmt.Errorf("%w: unsupported synth video preset %q", nodegraph.ErrInvalidParam, raw)
}

type synthVideoStream struct {
	preset string
	width  int
	height int
	fps    float64
	index  int
}

func newSynthVideoStream(preset string, width, height int, fps float64) *synthVideoStream {
	effFPS := fps
	if effFPS <= 0 {
		effFPS = 24.0
	}
	return &synthVideoStream{
		preset: preset,
		width:  width,
		height: height,
		fps:    effFPS,
	}
}

func (s *synthVideoStream) Backend() string { return "synth:" + s.preset }
func (s *synthVideoStream) Close() error    { return nil }

func (s *synthVideoStream) Rewind(_ context.Context) error {
	s.index = 0
	return nil
}

func (s *synthVideoStream) Seek(_ context.Context, seconds float64) error {
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		s.index = 0
		return nil
	}
	s.index = int(math.Round(seconds * s.fps))
	return nil
}

func (s *synthVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	if err := ctx.Err(); err != nil {
		return decodedVideoFrame{}, err
	}
	idx := s.index
	s.index++
	pts := float64(idx) / s.fps
	img := renderSynthVideoFrame(s.preset, s.width, s.height, idx, pts)
	return decodedVideoFrame{
		Image:     img,
		Index:     idx,
		PTSSec:    pts,
		Backend:   s.Backend(),
		StreamFPS: s.fps,
	}, nil
}

// RenderSynthVideoFrame synthesizes a single deterministic RGBA8 broadcast/cinema
// frame for preset ("cyber", "smpte", "tunnel", "scope", or "greenscreen").
func RenderSynthVideoFrame(preset string, width, height, frameIdx int, ptsSec float64) *image.RGBA {
	return renderSynthVideoFrame(preset, width, height, frameIdx, ptsSec)
}

func renderSynthVideoFrame(preset string, w, h, frameIdx int, pts float64) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	wf := math.Max(1.0, float64(w))
	hf := math.Max(1.0, float64(h))
	aspect := wf / hf

	switch preset {
	case "smpte":
		// Broadcast 75% SMPTE RP 219 bars + animated luma ramp & sync marker.
		bars := [7][3]uint8{
			{191, 191, 191}, // gray
			{191, 191, 0},   // yellow
			{0, 191, 191},   // cyan
			{0, 191, 0},     // green
			{191, 0, 191},   // magenta
			{191, 0, 0},     // red
			{0, 0, 191},     // blue
		}
		markerX := 0.5 + 0.42*math.Sin(pts*2.2)
		for y := 0; y < h; y++ {
			uvy := (float64(y) + 0.5) / hf
			row := y * img.Stride
			for x := 0; x < w; x++ {
				uvx := (float64(x) + 0.5) / wf
				var r, g, b uint8
				switch {
				case uvy < 0.67:
					bi := min(6, int(uvx*7.0))
					r, g, b = bars[bi][0], bars[bi][1], bars[bi][2]
				case uvy < 0.78:
					ramp := uint8(math.Round(255.0 * math.Mod(uvx+pts*0.25, 1.0)))
					r, g, b = ramp, ramp, ramp
				default:
					if math.Abs(uvx-markerX) < 0.045 {
						r, g, b = 255, 140, 24
					} else if uvx < 0.25 {
						r, g, b = 12, 24, 52
					} else if uvx < 0.5 {
						r, g, b = 235, 235, 235
					} else if uvx < 0.75 {
						r, g, b = 36, 12, 58
					} else {
						r, g, b = 16, 16, 16
					}
				}
				off := row + x*4
				img.Pix[off] = r
				img.Pix[off+1] = g
				img.Pix[off+2] = b
				img.Pix[off+3] = 255
			}
		}

	case "greenscreen":
		// Pure broadcast green-screen studio plate (#00D818) with an animated
		// lit geometric craft + telemetry ring in the foreground for chroma_key.
		cx := 0.5 + 0.24*math.Cos(pts*1.6)
		cy := 0.5 + 0.16*math.Sin(pts*2.1)
		ang := pts * 1.35
		ca, sa := math.Cos(ang), math.Sin(ang)
		for y := 0; y < h; y++ {
			uvy := (float64(y) + 0.5) / hf
			row := y * img.Stride
			for x := 0; x < w; x++ {
				uvx := (float64(x) + 0.5) / wf
				dx := (uvx - cx) * aspect
				dy := uvy - cy
				rx := dx*ca - dy*sa
				ry := dx*sa + dy*ca
				dist := math.Hypot(dx, dy)
				diamond := math.Abs(rx)*1.15 + math.Abs(ry)*1.55

				var r, g, b uint8
				switch {
				case diamond < 0.24:
					shade := clampUnit(1.0 - diamond*2.2)
					r = uint8(math.Round(255.0 * (0.28 + 0.70*shade)))
					g = uint8(math.Round(255.0 * (0.14 + 0.42*shade)))
					b = uint8(math.Round(255.0 * (0.45 + 0.52*(1.0-shade*0.4))))
				case math.Abs(dist-0.29) < 0.022:
					r, g, b = 250, 195, 58
				default:
					r, g, b = 0, 216, 24
				}
				off := row + x*4
				img.Pix[off] = r
				img.Pix[off+1] = g
				img.Pix[off+2] = b
				img.Pix[off+3] = 255
			}
		}

	case "tunnel":
		for y := 0; y < h; y++ {
			uvy := (float64(y) + 0.5) / hf
			row := y * img.Stride
			for x := 0; x < w; x++ {
				uvx := (float64(x) + 0.5) / wf
				px := (uvx-0.5)*aspect + 0.12*math.Cos(pts*1.1)
				py := (uvy - 0.5) + 0.10*math.Sin(pts*1.4)
				rad := math.Max(0.03, math.Hypot(px, py))
				ang := math.Atan2(py, px)
				depth := 0.35/rad + pts*1.8
				rings := 0.5 + 0.5*math.Sin(depth*7.0)
				spokes := 0.5 + 0.5*math.Cos(ang*6.0+pts*2.0)
				fade := clampUnit(rad * 2.1)
				r := uint8(math.Round(255.0 * clampUnit((0.12+0.82*rings*spokes)*fade)))
				g := uint8(math.Round(255.0 * clampUnit((0.08+0.68*(1.0-rings)*spokes+0.25*rings)*fade)))
				b := uint8(math.Round(255.0 * clampUnit((0.20+0.78*rings)*fade)))
				off := row + x*4
				img.Pix[off] = r
				img.Pix[off+1] = g
				img.Pix[off+2] = b
				img.Pix[off+3] = 255
			}
		}

	case "scope":
		for y := 0; y < h; y++ {
			uvy := (float64(y) + 0.5) / hf
			row := y * img.Stride
			for x := 0; x < w; x++ {
				uvx := (float64(x) + 0.5) / wf
				wave1 := 0.5 + 0.28*math.Sin(uvx*12.56637+pts*4.2)*math.Cos(uvx*3.14159-pts*1.3)
				wave2 := 0.5 + 0.20*math.Cos(uvx*18.84955-pts*3.1)
				d1 := math.Abs(uvy - wave1)
				d2 := math.Abs(uvy - wave2)
				trace1 := math.Exp(-d1 * 48.0)
				trace2 := math.Exp(-d2 * 56.0)
				grid := 0.0
				if math.Mod(uvx*8.0, 1.0) < 0.025 || math.Mod(uvy*6.0, 1.0) < 0.03 {
					grid = 0.14
				}
				r := uint8(math.Round(255.0 * clampUnit(0.03+grid*0.4+trace2*0.92)))
				g := uint8(math.Round(255.0 * clampUnit(0.06+grid+trace1*0.96+trace2*0.35)))
				b := uint8(math.Round(255.0 * clampUnit(0.09+grid*0.8+trace1*0.52+trace2*0.85)))
				off := row + x*4
				img.Pix[off] = r
				img.Pix[off+1] = g
				img.Pix[off+2] = b
				img.Pix[off+3] = 255
			}
		}

	default: // "cyber"
		sunX := 0.5 + 0.14*math.Sin(pts*0.85)
		sunY := 0.34
		orbX := 0.5 + 0.28*math.Cos(pts*1.9)
		orbY := 0.62 + 0.12*math.Sin(pts*2.4)
		for y := 0; y < h; y++ {
			uvy := (float64(y) + 0.5) / hf
			row := y * img.Stride
			for x := 0; x < w; x++ {
				uvx := (float64(x) + 0.5) / wf
				var rf, gf, bf float64
				if uvy < 0.54 {
					// Twilight synth sky + striped sun disc.
					t := uvy / 0.54
					rf = 0.07 + 0.38*math.Pow(t, 1.6)
					gf = 0.04 + 0.16*t
					bf = 0.18 + 0.36*(1.0-t*0.5)
					sd := math.Hypot((uvx-sunX)*aspect, uvy-sunY)
					if sd < 0.20 {
						stripe := 1.0
						if uvy > sunY && math.Sin((uvy-sunY)*150.0-pts*4.0) < -0.15 {
							stripe = 0.18
						}
						glow := clampUnit((0.20 - sd) / 0.20)
						rf = clampUnit(rf + stripe*(0.92*glow+0.25))
						gf = clampUnit(gf + stripe*(0.52*(1.0-t)+0.18))
						bf = clampUnit(bf + stripe*0.32*glow)
					}
				} else {
					// Perspective neon horizon grid.
					zy := math.Max(0.02, uvy-0.53)
					gx := (uvx - 0.5) * aspect / zy
					gz := 0.45/zy + pts*2.6
					lineX := math.Exp(-math.Abs(math.Sin(gx*math.Pi)) * 14.0)
					lineZ := math.Exp(-math.Abs(math.Sin(gz*math.Pi)) * 12.0)
					grid := math.Max(lineX, lineZ) * clampUnit(zy*3.2)
					rf = 0.05 + 0.22*grid
					gf = 0.06 + 0.88*grid
					bf = 0.16 + 0.95*grid
				}
				// Moving telemetry reticle orb.
				od := math.Hypot((uvx-orbX)*aspect, uvy-orbY)
				if od < 0.075 {
					core := clampUnit((0.075 - od) / 0.075)
					rf = clampUnit(rf + 0.95*core)
					gf = clampUnit(gf + 0.32*core)
					bf = clampUnit(bf + 0.72*core)
				}
				// Bottom frame counter progress bar.
				if uvy > 0.96 && uvx <= math.Mod(float64(frameIdx+1)*0.04, 1.0) {
					rf, gf, bf = 0.98, 0.76, 0.22
				}
				off := row + x*4
				img.Pix[off] = uint8(math.Round(clampUnit(rf) * 255.0))
				img.Pix[off+1] = uint8(math.Round(clampUnit(gf) * 255.0))
				img.Pix[off+2] = uint8(math.Round(clampUnit(bf) * 255.0))
				img.Pix[off+3] = 255
			}
		}
	}
	return img
}

// EncodeY4M encodes non-empty RGBA8 frames into a YUV4MPEG2 (C444 planar BT.601)
// stream suitable for pure-Go, browser WASM, CLI, and fuzz test fixtures.
func EncodeY4M(frames []*image.RGBA, fpsNum, fpsDen int) ([]byte, error) {
	if len(frames) == 0 {
		return nil, errors.New("encode y4m: at least one frame required")
	}
	if fpsNum <= 0 || fpsDen <= 0 {
		fpsNum, fpsDen = 24, 1
	}
	b0 := frames[0].Bounds()
	w, h := b0.Dx(), b0.Dy()
	if w <= 0 || h <= 0 || w > MaxY4MStreamDim || h > MaxY4MStreamDim {
		return nil, fmt.Errorf("encode y4m: invalid dimensions %dx%d", w, h)
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "YUV4MPEG2 W%d H%d F%d:%d Ip A1:1 C444\n", w, h, fpsNum, fpsDen)
	planeSize := w * h
	yPlane := make([]byte, planeSize)
	cbPlane := make([]byte, planeSize)
	crPlane := make([]byte, planeSize)

	for i, frm := range frames {
		if frm == nil || frm.Bounds().Dx() != w || frm.Bounds().Dy() != h {
			return nil, fmt.Errorf("encode y4m: frame %d dimension mismatch", i)
		}
		out.WriteString("FRAME\n")
		idx := 0
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := frm.RGBAAt(frm.Rect.Min.X+x, frm.Rect.Min.Y+y)
				yy, cb, cr := color.RGBToYCbCr(c.R, c.G, c.B)
				yPlane[idx] = yy
				cbPlane[idx] = cb
				crPlane[idx] = cr
				idx++
			}
		}
		out.Write(yPlane)
		out.Write(cbPlane)
		out.Write(crPlane)
	}
	return out.Bytes(), nil
}

type y4mHeader struct {
	width  int
	height int
	fps    float64
	chroma string
}

func parseY4MHeaderLine(line string) (y4mHeader, error) {
	line = strings.TrimSuffix(line, "\r")
	if !strings.HasPrefix(line, "YUV4MPEG2 ") && line != "YUV4MPEG2" {
		return y4mHeader{}, errors.New("y4m: missing YUV4MPEG2 magic")
	}
	hdr := y4mHeader{
		fps:    24.0,
		chroma: "420",
	}
	fields := strings.Fields(line)
	for _, tok := range fields[1:] {
		if len(tok) < 2 {
			continue
		}
		switch tok[0] {
		case 'W':
			v, err := strconv.Atoi(tok[1:])
			if err != nil || v <= 0 || v > MaxY4MStreamDim {
				return y4mHeader{}, fmt.Errorf("y4m: invalid width %q", tok)
			}
			hdr.width = v
		case 'H':
			v, err := strconv.Atoi(tok[1:])
			if err != nil || v <= 0 || v > MaxY4MStreamDim {
				return y4mHeader{}, fmt.Errorf("y4m: invalid height %q", tok)
			}
			hdr.height = v
		case 'F':
			numStr, denStr, ok := strings.Cut(tok[1:], ":")
			if !ok {
				return y4mHeader{}, fmt.Errorf("y4m: invalid frame rate %q", tok)
			}
			num, err1 := strconv.Atoi(numStr)
			den, err2 := strconv.Atoi(denStr)
			if err1 != nil || err2 != nil || num <= 0 || den <= 0 || num > 1000000 || den > 1000000 {
				return y4mHeader{}, fmt.Errorf("y4m: invalid frame rate ratio %q", tok)
			}
			hdr.fps = float64(num) / float64(den)
		case 'C':
			hdr.chroma = strings.ToLower(tok[1:])
		}
	}
	if hdr.width <= 0 || hdr.height <= 0 {
		return y4mHeader{}, errors.New("y4m: missing positive W/H tags")
	}
	if int64(hdr.width)*int64(hdr.height) > MaxY4MStreamPixels {
		return y4mHeader{}, fmt.Errorf("y4m: frame area %dx%d exceeds limit", hdr.width, hdr.height)
	}
	switch hdr.chroma {
	case "420", "420jpeg", "420mpeg2", "420paldv":
		if hdr.width%2 != 0 || hdr.height%2 != 0 {
			return y4mHeader{}, fmt.Errorf("y4m: 4:2:0 chroma requires even dimensions, got %dx%d", hdr.width, hdr.height)
		}
	case "422":
		if hdr.width%2 != 0 {
			return y4mHeader{}, fmt.Errorf("y4m: 4:2:2 chroma requires even width, got %d", hdr.width)
		}
	case "444", "mono":
	default:
		return y4mHeader{}, fmt.Errorf("y4m: unsupported chroma %q", hdr.chroma)
	}
	return hdr, nil
}

func readBoundedLine(br *bufio.Reader, maxBytes int) (string, error) {
	var sb strings.Builder
	for sb.Len() <= maxBytes {
		b, err := br.ReadByte()
		if err != nil {
			if err == io.EOF && sb.Len() == 0 {
				return "", io.EOF
			}
			if err == io.EOF {
				return "", io.ErrUnexpectedEOF
			}
			return "", err
		}
		if b == '\n' {
			return sb.String(), nil
		}
		sb.WriteByte(b)
	}
	return "", errors.New("y4m: header line exceeds safety limit")
}

// DecodeY4MFrames decodes up to maxFrames RGBA8 frames from a bounded YUV4MPEG2
// byte slice. Exported for hermetic tests and fuzzing.
func DecodeY4MFrames(data []byte, maxFrames int) ([]*image.RGBA, float64, error) {
	if len(data) > MaxVideoFileBytes {
		return nil, 0, fmt.Errorf("y4m: input %d bytes exceeds max %d", len(data), MaxVideoFileBytes)
	}
	stream, err := newY4MVideoStreamFromBytes(data, 0, 0)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = stream.Close() }()

	if maxFrames <= 0 || maxFrames > MaxGIFDecodeFrames {
		maxFrames = MaxGIFDecodeFrames
	}
	var out []*image.RGBA
	ctx := context.Background()
	for len(out) < maxFrames {
		frm, err := stream.Next(ctx)
		if errors.Is(err, errVideoStreamEOF) {
			break
		}
		if err != nil {
			return nil, 0, err
		}
		out = append(out, frm.Image)
	}
	if len(out) == 0 {
		return nil, 0, errors.New("y4m: stream contains zero frames")
	}
	return out, stream.hdr.fps, nil
}

type y4mVideoStream struct {
	closer  io.Closer
	seeker  io.ReadSeeker
	rawData []byte
	br      *bufio.Reader
	dataOff int64
	hdr     y4mHeader
	targetW int
	targetH int
	index   int
	yBuf    []byte
	cbBuf   []byte
	crBuf   []byte
}

func newY4MVideoStreamFromReader(r io.ReadSeekCloser, targetW, targetH int) (*y4mVideoStream, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	line, err := readBoundedLine(br, MaxY4MHeaderBytes)
	if err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("y4m: read header: %w", err)
	}
	hdr, err := parseY4MHeaderLine(line)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	dataOff := int64(len(line) + 1)
	s := &y4mVideoStream{
		closer:  r,
		seeker:  r,
		br:      br,
		dataOff: dataOff,
		hdr:     hdr,
		targetW: targetW,
		targetH: targetH,
	}
	s.allocPlanes()
	return s, nil
}

func newY4MVideoStreamFromBytes(data []byte, targetW, targetH int) (*y4mVideoStream, error) {
	rs := bytes.NewReader(data)
	br := bufio.NewReaderSize(rs, 32*1024)
	line, err := readBoundedLine(br, MaxY4MHeaderBytes)
	if err != nil {
		return nil, fmt.Errorf("y4m: read header: %w", err)
	}
	hdr, err := parseY4MHeaderLine(line)
	if err != nil {
		return nil, err
	}
	dataOff := int64(len(line) + 1)
	if int64(len(data)) < dataOff+6+y4mPlaneBytes(hdr) {
		return nil, io.ErrUnexpectedEOF
	}
	s := &y4mVideoStream{
		seeker:  rs,
		rawData: data,
		br:      br,
		dataOff: dataOff,
		hdr:     hdr,
		targetW: targetW,
		targetH: targetH,
	}
	s.allocPlanes()
	return s, nil
}

func y4mPlaneBytes(hdr y4mHeader) int64 {
	yLen := int64(hdr.width) * int64(hdr.height)
	switch hdr.chroma {
	case "420", "420jpeg", "420mpeg2", "420paldv":
		return yLen + 2*int64(hdr.width/2)*int64(hdr.height/2)
	case "422":
		return yLen + 2*int64(hdr.width/2)*int64(hdr.height)
	case "444":
		return 3 * yLen
	default:
		return yLen
	}
}

func (s *y4mVideoStream) allocPlanes() {
	yLen := s.hdr.width * s.hdr.height
	s.yBuf = make([]byte, yLen)
	switch s.hdr.chroma {
	case "420", "420jpeg", "420mpeg2", "420paldv":
		cLen := (s.hdr.width / 2) * (s.hdr.height / 2)
		s.cbBuf = make([]byte, cLen)
		s.crBuf = make([]byte, cLen)
	case "422":
		cLen := (s.hdr.width / 2) * s.hdr.height
		s.cbBuf = make([]byte, cLen)
		s.crBuf = make([]byte, cLen)
	case "444":
		s.cbBuf = make([]byte, yLen)
		s.crBuf = make([]byte, yLen)
	}
}

func (s *y4mVideoStream) Backend() string { return "go:y4m" }

func (s *y4mVideoStream) Close() error {
	if s.closer != nil {
		err := s.closer.Close()
		s.closer = nil
		return err
	}
	return nil
}

func (s *y4mVideoStream) Rewind(_ context.Context) error {
	if s.seeker == nil {
		return errors.New("y4m: stream is not seekable")
	}
	if _, err := s.seeker.Seek(s.dataOff, io.SeekStart); err != nil {
		return err
	}
	s.br.Reset(s.seeker)
	s.index = 0
	return nil
}

func (s *y4mVideoStream) frameBytes() int64 {
	return int64(len(s.yBuf) + len(s.cbBuf) + len(s.crBuf))
}

func (s *y4mVideoStream) Seek(ctx context.Context, seconds float64) error {
	if err := s.Rewind(ctx); err != nil {
		return err
	}
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return nil
	}
	targetIdx := int(math.Floor(seconds * s.hdr.fps))
	for s.index < targetIdx {
		if err := ctx.Err(); err != nil {
			return err
		}
		fLine, err := readBoundedLine(s.br, MaxY4MHeaderBytes)
		if err != nil {
			return err
		}
		if fLine != "FRAME" && !strings.HasPrefix(fLine, "FRAME ") {
			return fmt.Errorf("y4m: malformed FRAME marker %q", fLine)
		}
		if _, err := io.CopyN(io.Discard, s.br, s.frameBytes()); err != nil {
			return err
		}
		s.index++
	}
	return nil
}

func (s *y4mVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	if err := ctx.Err(); err != nil {
		return decodedVideoFrame{}, err
	}
	fLine, err := readBoundedLine(s.br, MaxY4MHeaderBytes)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return decodedVideoFrame{}, errVideoStreamEOF
		}
		return decodedVideoFrame{}, err
	}
	fLine = strings.TrimSuffix(fLine, "\r")
	if fLine != "FRAME" && !strings.HasPrefix(fLine, "FRAME ") {
		return decodedVideoFrame{}, fmt.Errorf("y4m: invalid FRAME header %q", fLine)
	}
	if _, err := io.ReadFull(s.br, s.yBuf); err != nil {
		return decodedVideoFrame{}, io.ErrUnexpectedEOF
	}
	if len(s.cbBuf) > 0 {
		if _, err := io.ReadFull(s.br, s.cbBuf); err != nil {
			return decodedVideoFrame{}, io.ErrUnexpectedEOF
		}
		if _, err := io.ReadFull(s.br, s.crBuf); err != nil {
			return decodedVideoFrame{}, io.ErrUnexpectedEOF
		}
	}

	w, h := s.hdr.width, s.hdr.height
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	switch s.hdr.chroma {
	case "mono":
		for y := 0; y < h; y++ {
			row := y * rgba.Stride
			yRow := y * w
			for x := 0; x < w; x++ {
				yy := s.yBuf[yRow+x]
				off := row + x*4
				rgba.Pix[off] = yy
				rgba.Pix[off+1] = yy
				rgba.Pix[off+2] = yy
				rgba.Pix[off+3] = 255
			}
		}
	case "444":
		for y := 0; y < h; y++ {
			row := y * rgba.Stride
			yRow := y * w
			for x := 0; x < w; x++ {
				i := yRow + x
				r, g, b := color.YCbCrToRGB(s.yBuf[i], s.cbBuf[i], s.crBuf[i])
				off := row + x*4
				rgba.Pix[off] = r
				rgba.Pix[off+1] = g
				rgba.Pix[off+2] = b
				rgba.Pix[off+3] = 255
			}
		}
	case "422":
		cw := w / 2
		for y := 0; y < h; y++ {
			row := y * rgba.Stride
			yRow := y * w
			cRow := y * cw
			for x := 0; x < w; x++ {
				ci := cRow + x/2
				r, g, b := color.YCbCrToRGB(s.yBuf[yRow+x], s.cbBuf[ci], s.crBuf[ci])
				off := row + x*4
				rgba.Pix[off] = r
				rgba.Pix[off+1] = g
				rgba.Pix[off+2] = b
				rgba.Pix[off+3] = 255
			}
		}
	default: // 420 variants
		cw := w / 2
		for y := 0; y < h; y++ {
			row := y * rgba.Stride
			yRow := y * w
			cRow := (y / 2) * cw
			for x := 0; x < w; x++ {
				ci := cRow + x/2
				r, g, b := color.YCbCrToRGB(s.yBuf[yRow+x], s.cbBuf[ci], s.crBuf[ci])
				off := row + x*4
				rgba.Pix[off] = r
				rgba.Pix[off+1] = g
				rgba.Pix[off+2] = b
				rgba.Pix[off+3] = 255
			}
		}
	}

	if s.targetW > 0 && s.targetH > 0 && (w != s.targetW || h != s.targetH) {
		rgba = scaleRGBA(rgba, s.targetW, s.targetH)
	}

	idx := s.index
	s.index++
	return decodedVideoFrame{
		Image:     rgba,
		Index:     idx,
		PTSSec:    float64(idx) / s.hdr.fps,
		Backend:   s.Backend(),
		StreamFPS: s.hdr.fps,
	}, nil
}

type gifVideoStream struct {
	frames []*image.RGBA
	pts    []float64
	avgFPS float64
	index  int
}

func newGIFVideoStream(r io.Reader, targetW, targetH int) (*gifVideoStream, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxVideoFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gif: read: %w", err)
	}
	if len(raw) > MaxVideoFileBytes {
		return nil, fmt.Errorf("gif: file exceeds %d byte safety limit", MaxVideoFileBytes)
	}
	g, err := gif.DecodeAll(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gif: decode: %w", err)
	}
	if len(g.Image) == 0 {
		return nil, errors.New("gif: empty animation")
	}
	if len(g.Image) > MaxGIFDecodeFrames {
		return nil, fmt.Errorf("gif: %d frames exceeds max %d", len(g.Image), MaxGIFDecodeFrames)
	}

	cw, ch := g.Config.Width, g.Config.Height
	if cw <= 0 || ch <= 0 {
		b := g.Image[0].Bounds()
		cw, ch = b.Max.X, b.Max.Y
	}
	if cw <= 0 || ch <= 0 || int64(cw)*int64(ch) > MaxGIFCanvasPixels {
		return nil, fmt.Errorf("gif: invalid canvas dimensions %dx%d", cw, ch)
	}

	canvas := image.NewRGBA(image.Rect(0, 0, cw, ch))
	prevSnap := image.NewRGBA(image.Rect(0, 0, cw, ch))
	frames := make([]*image.RGBA, 0, len(g.Image))
	pts := make([]float64, 0, len(g.Image))
	var elapsed float64

	for i, palImg := range g.Image {
		var disposal byte
		if i < len(g.Disposal) {
			disposal = g.Disposal[i]
		}
		if disposal == gif.DisposalPrevious {
			copy(prevSnap.Pix, canvas.Pix)
		}

		draw.Draw(canvas, palImg.Bounds(), palImg, palImg.Bounds().Min, draw.Over)
		snap := image.NewRGBA(image.Rect(0, 0, cw, ch))
		// Composite onto opaque black where transparent so GPU video textures stay opaque RGBA8.
		for y := 0; y < ch; y++ {
			row := y * canvas.Stride
			for x := 0; x < cw; x++ {
				off := row + x*4
				snap.Pix[off] = canvas.Pix[off]
				snap.Pix[off+1] = canvas.Pix[off+1]
				snap.Pix[off+2] = canvas.Pix[off+2]
				snap.Pix[off+3] = 255
			}
		}
		if targetW > 0 && targetH > 0 && (cw != targetW || ch != targetH) {
			snap = scaleRGBA(snap, targetW, targetH)
		}
		frames = append(frames, snap)
		pts = append(pts, elapsed)

		delaySec := 0.1
		if i < len(g.Delay) && g.Delay[i] > 0 {
			delaySec = float64(g.Delay[i]) * 0.01
		}
		elapsed += delaySec

		switch disposal {
		case gif.DisposalBackground:
			draw.Draw(canvas, palImg.Bounds(), image.Transparent, image.Point{}, draw.Src)
		case gif.DisposalPrevious:
			copy(canvas.Pix, prevSnap.Pix)
		}
	}

	avgFPS := 10.0
	if elapsed > 0 {
		avgFPS = float64(len(frames)) / elapsed
	}
	return &gifVideoStream{
		frames: frames,
		pts:    pts,
		avgFPS: avgFPS,
	}, nil
}

func (s *gifVideoStream) Backend() string { return "go:gif" }
func (s *gifVideoStream) Close() error    { return nil }

func (s *gifVideoStream) Rewind(_ context.Context) error {
	s.index = 0
	return nil
}

func (s *gifVideoStream) Seek(_ context.Context, seconds float64) error {
	if seconds <= 0 || len(s.pts) == 0 {
		s.index = 0
		return nil
	}
	idx := 0
	for i, t := range s.pts {
		if t <= seconds {
			idx = i
		} else {
			break
		}
	}
	s.index = idx
	return nil
}

func (s *gifVideoStream) Next(ctx context.Context) (decodedVideoFrame, error) {
	if err := ctx.Err(); err != nil {
		return decodedVideoFrame{}, err
	}
	if s.index >= len(s.frames) {
		return decodedVideoFrame{}, errVideoStreamEOF
	}
	idx := s.index
	s.index++
	return decodedVideoFrame{
		Image:     s.frames[idx],
		Index:     idx,
		PTSSec:    s.pts[idx],
		Backend:   s.Backend(),
		StreamFPS: s.avgFPS,
	}, nil
}

func scaleRGBA(src *image.RGBA, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == dstW && sh == dstH && src.Rect.Min == (image.Point{}) {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if sw <= 0 || sh <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	xScale := float64(sw) / float64(dstW)
	yScale := float64(sh) / float64(dstH)
	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*yScale - 0.5
		y0 := max(0, min(sh-1, int(math.Floor(sy))))
		y1 := max(0, min(sh-1, y0+1))
		fy := clampUnit(sy - math.Floor(sy))
		dstRow := y * dst.Stride
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*xScale - 0.5
			x0 := max(0, min(sw-1, int(math.Floor(sx))))
			x1 := max(0, min(sw-1, x0+1))
			fx := clampUnit(sx - math.Floor(sx))

			c00 := src.RGBAAt(sb.Min.X+x0, sb.Min.Y+y0)
			c10 := src.RGBAAt(sb.Min.X+x1, sb.Min.Y+y0)
			c01 := src.RGBAAt(sb.Min.X+x0, sb.Min.Y+y1)
			c11 := src.RGBAAt(sb.Min.X+x1, sb.Min.Y+y1)

			w00 := (1.0 - fx) * (1.0 - fy)
			w10 := fx * (1.0 - fy)
			w01 := (1.0 - fx) * fy
			w11 := fx * fy

			off := dstRow + x*4
			dst.Pix[off] = uint8(math.Round(float64(c00.R)*w00 + float64(c10.R)*w10 + float64(c01.R)*w01 + float64(c11.R)*w11))
			dst.Pix[off+1] = uint8(math.Round(float64(c00.G)*w00 + float64(c10.G)*w10 + float64(c01.G)*w01 + float64(c11.G)*w11))
			dst.Pix[off+2] = uint8(math.Round(float64(c00.B)*w00 + float64(c10.B)*w10 + float64(c01.B)*w01 + float64(c11.B)*w11))
			dst.Pix[off+3] = 255
		}
	}
	return dst
}

func clampUnit(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}
