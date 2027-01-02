// Exercise the compiled nebula-studio.wasm binary end-to-end through booba's
// JavaScript bridge in Node: verifies startup, OSC 7501 action publication,
// GPU/CPU 3D rendering OR nested WASI hn-typesetter execution inside js/wasm,
// live layout/mode toggles, resize handling, YAML export, and clean exit.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { setTimeout as delay } from 'node:timers/promises';

const preset = process.argv[2] || 'gpu-3d';
assert.ok(['gpu-3d', 'shader-lab', 'camera-fx', 'audio-fx', 'max-msp', 'video-fx', 'lyric-fx', 'subgraphs', 'layout-apps', 'wasm-hn', 'charts'].includes(preset), `unsupported smoke preset: ${preset}`);

const storage = new Map();
Object.defineProperty(globalThis, 'localStorage', {
  configurable: true,
  value: {
    getItem: key => (storage.has(key) ? storage.get(key) : null),
    setItem: (key, val) => storage.set(String(key), String(val)),
    removeItem: key => storage.delete(key),
    clear: () => storage.clear(),
  },
});

vm.runInThisContext(await readFile('web/wasm_exec.js', 'utf8'));
const go = new Go();
go.argv = ['nebula-studio', '--preset', preset, '--gpu-backend', 'software', '--mode', 'grid'];

let exitCode;
go.exit = code => {
  exitCode = code;
};

const wasmBytes = await readFile('web/demos/nebula-studio.wasm');
const { instance } = await WebAssembly.instantiate(wasmBytes, go.importObject);
let phase = 'boot';
const timeout = setTimeout(() => {
  console.error(`${preset}: smoke-wasm timed out at phase=${phase}`);
  process.exit(1);
}, 60000);

const running = go.run(instance);
try {
  phase = 'booba-bridge';
  while (typeof globalThis.bubbletea_read !== 'function') {
    await delay(10);
  }
  assert.equal(typeof globalThis.bubbletea_read, 'function', 'booba bridge installed');

  bubbletea_resize(128, 34);

  phase = 'initial-frame';
  let output = '';
  while (!output.includes('NEBULA STUDIO')) {
    await delay(10);
    output += bubbletea_read();
  }
  assert.ok(output.includes('NEBULA STUDIO'), `${preset}: initial Nebula Studio frame rendered`);

  // The query is a command of its own, so it can arrive after the first frame.
  phase = 'osc-7501-query';
  while (!output.includes('\x1b]7501;?')) {
    await delay(10);
    output += bubbletea_read();
  }
  assert.ok(output.includes('\x1b]7501;?'), `${preset}: queries OSC 7501 action support`);

  // Answer OSC 7501 capability probe and verify published Terminal Actions.
  phase = 'osc-7501';
  bubbletea_write('\x1b]7501;?\x1b\\');
  let report = output.match(/\x1b\]7501;state=idle:[^\x1b]*:msg=([A-Za-z0-9+/=]+)\x1b\\/);
  while (!report) {
    await delay(10);
    output += bubbletea_read();
    report = output.match(/\x1b\]7501;state=idle:[^\x1b]*:msg=([A-Za-z0-9+/=]+)\x1b\\/);
  }
  assert.ok(report, `${preset}: publishes OSC 7501 action snapshot`);
  const payload = Buffer.from(report[1], 'base64').toString('utf8');
  const snapshot = JSON.parse(payload.split(' | booba-actions/v1 ')[1]);
  for (const label of ['Layout', 'Vector/Grid', 'Trigger', 'Add node', 'Inspector', 'Quit']) {
    assert.ok(
      snapshot.actions.some(a => a.label === label && a.enabled),
      `${preset}: expected action "${label}" enabled`
    );
  }

  // Poll until initial dataflow wave (nested WASI hn-typesetter, charts, video, layout, or 3D scene) renders.
  const hasRasterFrame = text => text.includes('▄') || text.includes('\u{10EEEE}');
  const isPresetRendered = text => {
    switch (preset) {
      case 'wasm-hn':
        return text.includes('Nested WASI') || text.includes('Nebula M9');
      case 'charts':
        return text.includes('NEB/USD') || text.includes('Top Story Scores');
      case 'video-fx':
        return hasRasterFrame(text) && (text.includes('Chroma') || text.includes('keyer'));
      case 'layout-apps':
        return text.includes('NEBULA OPS DECK') || text.includes('OPS DECK') || text.includes('3D Projected Ops Wall') || text.includes('Nebula Composed Ops Deck');
      case 'shader-lab':
        return hasRasterFrame(text) && (text.includes('Shader Lab') || text.includes('Aurora') || text.includes('Chromatic Echo'));
      case 'camera-fx':
        return hasRasterFrame(text) && (text.includes('camera-fx') || text.includes('Camera'));
      case 'audio-fx':
        return hasRasterFrame(text) && (text.includes('audio-fx') || text.includes('Audio') || text.includes('VU MONITOR'));
      case 'max-msp':
        return hasRasterFrame(text) && (text.includes('max-msp') || text.includes('Max/MSP') || text.includes('DUB MONITOR'));
      default:
        return hasRasterFrame(text);
    }
  };
  phase = 'live-dataflow';
  while (!isPresetRendered(output)) {
    await delay(10);
    output += bubbletea_read();
  }
  assert.ok(isPresetRendered(output), `${preset}: live dataflow rendered inside js/wasm`);

  // Exercise layout toggle ('F'), YAML export ('\x13' = Ctrl+S), and window resize.
  phase = 'layout-toggle';
  bubbletea_write('F');
  let toggled = '';
  while (toggled.length === 0) {
    await delay(10);
    toggled += bubbletea_read();
  }
  assert.ok(toggled.length > 0, `${preset}: layout toggle produced frame update`);

  phase = 'yaml-export';
  bubbletea_write('\x13'); // Ctrl+S -> exportCanonicalYAML
  while (storage.size === 0) {
    await delay(10);
    toggled += bubbletea_read();
  }
  assert.ok(storage.size > 0, `${preset}: Ctrl+S exported canonical YAML to localStorage`);
  const savedYAML = [...storage.values()][0];
  assert.ok(savedYAML.includes('nodes:'), `${preset}: exported YAML contains nodes topology`);

  phase = 'resize';
  bubbletea_resize(96, 28);
  let resized = '';
  while (resized.length === 0) {
    await delay(10);
    resized += bubbletea_read();
  }
  assert.ok(resized.length > 0, `${preset}: resize produced frame update`);

  // Cleanly quit via 'q'.
  phase = 'quit';
  bubbletea_write('q');
  await running;
  assert.equal(exitCode, 0, `${preset}: clean zero exit code`);
  assert.equal(globalThis.bubbletea_exited, true, `${preset}: exit published to booba adapter`);
  console.log(`${preset}: WASM startup, OSC 7501 actions, live dataflow, layout/resize, and clean exit passed.`);
} finally {
  clearTimeout(timeout);
}
process.exit(0);
