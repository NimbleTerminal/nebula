import { BoobaTerminal, installActionBar, installRendererHud, parseRendererFromURL } from './booba/booba.js';

const presets = {
  'gpu-3d': 'WebGPU Compute & 3D Diorama',
  'shader-lab': 'Composable WGSL Shadertoy & 3D Orbit Lab',
  'camera-fx': 'Live Camera & WGSL Lens Lab',
  'audio-fx': 'SoundFont 2 Synth & FFT Shader Lab',
  'max-msp': 'Max/MSP/Jitter Generative Dub Lab',
  'video-fx': 'GPU Video Compositor & Cinema FX',
  'lyric-fx': 'PTS Subtitles, tuiffects & Stage Curtain',
  'subgraphs': 'Composable Subgraphs & Component Library',
  'layout-apps': 'Multi-Surface Layout & 3D App Studio',
  'wasm-hn': 'Nested WASI Hacker News Studio',
  'live-hn': 'Live Browser Fetch + WASI',
  'charts': 'Tabular Dataflow & NTCharts',
};

const help = {
  'gpu-3d': 'Drag nodes or divider · F: layout (Split/Graph/Output) · v: vector/grid · i: inspector (tune shader/3D params live) · a: add node · Ctrl+S: export YAML · q: quit.',
  'shader-lab': 'Multi-pass gpu/shader@1 + temporal feedback · Drag/scroll on right 3D Viewer to orbit & zoom · i: edit WGSL code/feedback_mix live · t: tap pass · q: quit.',
  'camera-fx': 'source/camera@1 -> WGSL lens -> 3D stage · Select cam & set device="default" in Inspector for live webcam · Drag 3D Viewer to orbit · q: quit.',
  'audio-fx': 'SoundFont2 + MIDI synth -> Hann FFT -> WGSL cover & 3D stage + EQ & live WebAudio · Click terminal or press any key to start browser audio · Select synth to switch synth:chords/arp/bass/ambient · q: quit.',
  'max-msp': '[metro] -> 3 Euclidean [step-seq] LED strips + [lfo] -> 4-ch SF2 rack -> [svf~] dub delay -> Lissajous scope · Click terminal to start WebAudio · Drag inline sliders (hits, bpm, resonance, feedback) live · q: quit.',
  'video-fx': 'Live WGSL chroma-key video compositor + cinema grade + post-FX · i: select fx & switch effect (crt/glitch/kaleidoscope/chromatic/pixelate) · F: layout · q: quit.',
  'lyric-fx': 'PTS-locked SRT subtitles + tuiffects entrance animations + WGSL radial swirl & 800ms stage curtain · w: inline params · t: tap stage · F: layout · q: quit.',
  'subgraphs': 'Composed from stdlib graph/cinema-stage@1 + graph/lyric-overlay@1 · Enter/double-click graph/* card to drill in · Backspace/Esc to return · G: promote group · q: quit.',
  'layout-apps': 'Declarative ntlayout + ntlayout/spatial curved 3D control-room wall + TUI · i: switch surface (cylinder/plane/billboard) · F: layout · q: quit.',
  'wasm-hn': 'Nested WASI hn-typesetter running inside js/wasm · i: select filter & set keyword · b: re-trigger wave · F: layout · u/U: undo/redo · Ctrl+S: export YAML · q: quit.',
  'live-hn': 'Fetches live front-page stories from hn.algolia.com via browser fetch() under net:hn.algolia.com · b: refresh · i: filter stories · F: layout · q: quit.',
  'charts': 'Live tabular CSV/JSON -> table -> aggregate -> ntcharts OHLCV candlesticks & horizontal bars · i: tune chart/palette/orientation · b: refresh · F: layout · q: quit.',
};

const params = new URLSearchParams(location.search);
const requested = params.get('preset');
const preset = Object.hasOwn(presets, requested) ? requested : 'gpu-3d';
const gpuBackend = params.get('gpu') || 'auto';

const status = document.querySelector('#status');
document.querySelector('#title').textContent = presets[preset];
document.title = `${presets[preset]} · Nebula Studio`;

const restart = new URL(location.href);
restart.searchParams.set('preset', preset);
document.querySelector('#restart').href = restart.href;

for (const link of document.querySelectorAll('[data-preset]')) {
  if (link.dataset.preset === preset) {
    link.setAttribute('aria-current', 'page');
  }
}
document.querySelector('#help').textContent = help[preset];

function failed(error) {
  status.dataset.error = '';
  status.textContent = `Could not run Nebula Studio: ${error.message}. Try Restart.`;
  console.error(error);
}

async function main() {
  const go = new Go();
  go.argv = ['nebula-studio', '--preset', preset, '--gpu-backend', gpuBackend];

  const response = await fetch('demos/nebula-studio.wasm');
  if (!response.ok) {
    throw new Error(`Download failed (${response.status})`);
  }

  let instance;
  if (typeof WebAssembly.instantiateStreaming === 'function') {
    try {
      ({ instance } = await WebAssembly.instantiateStreaming(response.clone(), go.importObject));
    } catch {
      const bytes = await response.arrayBuffer();
      ({ instance } = await WebAssembly.instantiate(bytes, go.importObject));
    }
  } else {
    const bytes = await response.arrayBuffer();
    ({ instance } = await WebAssembly.instantiate(bytes, go.importObject));
  }

  const running = go.run(instance);
  running.then(() => {
    status.textContent = 'Session ended. Choose Restart or another preset above to run again.';
  }, failed);

  const terminal = new BoobaTerminal('terminal', {
    renderer: parseRendererFromURL(),
    allowOSC7501Actions: true,
    theme: { background: '#0b0f19', foreground: '#e2e8f0' },
  });
  await terminal.init();

  terminal.setActionKeyEncoder({
    canEncode: gesture => terminal.encodeKey(gesture) !== null,
    encode: gesture => terminal.encodeKey(gesture),
  });
  installActionBar(terminal.actions, {
    parent: document.querySelector('#controls'),
    openKeyboard: () => terminal.focus(),
    onLayout: () => terminal.fitAddon?.fit(),
  });
  terminal.onActionError = failed;
  window.addEventListener('pagehide', () => terminal.dispose(), { once: true });

  terminal.connectWasm();
  terminal.focus();

  installRendererHud(terminal.term, {
    parent: document.querySelector('.terminal-frame'),
    position: 'absolute',
    bindToggleHotkey: false,
  });

  status.textContent = 'Running 100% locally in your browser (Go js/wasm + nested WASI + WebGPU/CPU). No backend server required.';
}

main().catch(failed);
