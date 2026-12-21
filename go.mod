module nimbleterminal.dev/nebula

go 1.27.0

toolchain go1.27.5

require (
	charm.land/bubbles/v2 v2.2.2
	charm.land/bubbletea/v2 v2.4.1
	charm.land/lipgloss/v2 v2.1.1
	github.com/Gaurav-Gosain/tuiffects v0.7.1
	github.com/NimbleMarkets/ntcharts/v2 v2.12.0
	github.com/charmbracelet/x/ansi v0.12.1
	github.com/charmbracelet/x/term v0.2.2
	github.com/extism/go-sdk v1.7.1
	github.com/go-webgpu/goffi v0.6.10
	github.com/gogpu/gputypes v0.9.3
	github.com/gogpu/naga v0.22.11
	github.com/gogpu/wgpu v0.35.7
	github.com/mattn/go-runewidth v0.0.33
	github.com/spf13/pflag v1.1.0
	github.com/tetratelabs/wazero v1.12.0
	gitlab.com/gomidi/midi/v2 v2.3.24
	golang.org/x/image v0.49.0
	nimbleterminal.dev/booba v0.15.0
	nimbleterminal.dev/nt3d v0.16.1
	nimbleterminal.dev/ntaudio v0.2.0
	nimbleterminal.dev/ntcamera v0.3.2
	nimbleterminal.dev/ntfonts v0.3.1
	nimbleterminal.dev/ntgpuimage v0.7.0
	nimbleterminal.dev/nthtml v0.10.1
	nimbleterminal.dev/ntimgui v0.4.0
	nimbleterminal.dev/ntlayout v0.2.0
	nimbleterminal.dev/ntmediabox v0.4.0
	nimbleterminal.dev/ntnodegraph v0.2.2
	nimbleterminal.dev/ntpicture v0.3.2
	nimbleterminal.dev/nttypeset v0.4.0
	nimbleterminal.dev/ntvideo v0.9.0
)

require (
	github.com/NimbleMarkets/oksvg v0.1.7 // indirect
	github.com/alecthomas/chroma/v2 v2.27.0 // indirect
	github.com/bits-and-blooms/bitset v1.30.0 // indirect
	github.com/charmbracelet/colorprofile v0.4.3 // indirect
	github.com/charmbracelet/ultraviolet v0.0.0-20261216112014-4a8c41abade1 // indirect
	github.com/charmbracelet/x/termios v0.1.1 // indirect
	github.com/charmbracelet/x/windows v0.2.2 // indirect
	github.com/clipperhouse/displaywidth v0.11.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/dlclark/regexp2/v2 v2.14.0 // indirect
	github.com/dylibso/observe-sdk/go v0.0.0-20240819160327-2d926c5d788a // indirect
	github.com/go-text/typesetting v0.3.5 // indirect
	github.com/go-webgpu/webgpu v0.5.5 // indirect
	github.com/gobwas/glob v0.2.3 // indirect
	github.com/gogpu/gpucontext v0.32.1 // indirect
	github.com/ianlancetaylor/demangle v0.0.0-20240805132620-81f5be970eca // indirect
	github.com/lrstanley/bubblezone/v2 v2.0.1 // indirect
	github.com/lucasb-eyer/go-colorful v1.4.1 // indirect
	github.com/muesli/cancelreader v0.2.2 // indirect
	github.com/rivo/uniseg v0.4.8-0.20261110175422-3a370411ca06 // indirect
	github.com/sinshu/go-meltysynth v0.0.0-20230205031334-05d311382fc4 // indirect
	github.com/srwiley/rasterx v0.0.0-20261128054241-78f2104be592 // indirect
	github.com/tetratelabs/wabin v0.0.0-20230304001439-f6f874872834 // indirect
	github.com/xo/terminfo v1.3.1 // indirect
	github.com/zkrebbekx/go-mermaid v0.1.6 // indirect
	go.opentelemetry.io/proto/otlp v1.3.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	nimbleterminal.dev/ntcanvas v0.3.1 // indirect
	nimbleterminal.dev/ntconfine v0.4.0 // indirect
	nimbleterminal.dev/ntconfine/pkg/confine v0.4.1-0.20261215032301-16898ad98e11 // indirect
	nimbleterminal.dev/ntmediabox/pkg/mediabox v0.4.0 // indirect
	nimbleterminal.dev/ntsvg v0.7.0 // indirect
)

// Vector rendering fork used by ntnodegraph, nttypeset, and ntsvg (same as nthtml).
replace github.com/srwiley/rasterx => github.com/neomantra/rasterx v0.1.1

// Temporary upstream fixes required by nt3d v0.15.0 (Metal/Vulkan/WebGPU & Kitty/Ultraviolet).
replace github.com/gogpu/wgpu => github.com/neomantra/wgpu v0.0.0-20261213223344-84bcc0aa131c

replace github.com/charmbracelet/ultraviolet => github.com/neomantra/ultraviolet v0.0.0-20261214174418-9b407e825b29

tool nimbleterminal.dev/booba/cmd/booba-assets
