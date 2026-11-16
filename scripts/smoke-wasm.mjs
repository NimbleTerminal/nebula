// Exercise the compiled nebula-studio.wasm binary end-to-end through booba's
// JavaScript bridge in Node: verifies startup, OSC 7501 action publication,
// GPU/CPU 3D rendering OR nested WASI hn-typesetter execution inside js/wasm,
// live layout/mode toggles, resize handling, YAML export, and clean exit.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { setTimeout as delay } from 'node:timers/promises';

const preset = process.argv[2] || 'gpu-3d';
assert.ok(['gpu-3d', 'shader-lab', 'video-fx', 'lyric-fx', 'subgraphs', 'layout-apps', 'wasm-hn', 'charts'].includes(preset), `unsupported smoke preset: ${preset}`);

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
const timeout = setTimeout(() => {
  console.error(`${preset}: smoke-wasm timed out`);
  process.exit(1);
}, 20000);

const running = go.run(instance);
try {
  for (let n = 0; typeof globalThis.bubbletea_read !== 'function' && n < 150; n++) {
    await delay(20);
  }
  assert.equal(typeof globalThis.bubbletea_read, 'function', 'booba bridge installed');

  bubbletea_resize(128, 34);

  let output = '';
  for (let n = 0; n < 120 && !output.includes('NEBULA STUDIO'); n++) {
    await delay(25);
    output += bubbletea_read();
  }
  assert.ok(output.includes('NEBULA STUDIO'), `${preset}: initial Nebula Studio frame rendered`);
  assert.ok(output.includes('\x1b]7501;?'), `${preset}: queries OSC 7501 action support`);

  // Answer OSC 7501 capability probe and verify published Terminal Actions.
  bubbletea_write('\x1b]7501;?\x1b\\');
  let report;
  for (let n = 0; n < 120 && !report; n++) {
    await delay(25);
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

  // Wait briefly for initial dataflow wave (nested WASI hn-typesetter or 3D scene) to render.
  for (let n = 0; n < 40; n++) {
    await delay(30);
    output += bubbletea_read();
  }
  if (preset === 'wasm-hn') {
    assert.ok(
      output.includes('Nested WASI') || output.includes('Nebula M9'),
      'wasm-hn: nested WASI hn-typesetter rendered stories inside js/wasm'
    );
  }
  if (preset === 'charts') {
    assert.ok(
      output.includes('NEB/USD') || output.includes('Top Story Scores'),
      'charts: surface/ntcharts@1 rendered live charts inside js/wasm'
    );
  }
  if (preset === 'video-fx') {
    assert.ok(
      output.includes('▄') && (output.includes('Chroma') || output.includes('keyer')),
      'video-fx: surface/video@1 rendered live composited raster frames inside js/wasm'
    );
  }
  if (preset === 'layout-apps') {
    assert.ok(
      output.includes('NEBULA OPS DECK') || output.includes('OPS DECK') || output.includes('3D Projected Ops Wall') || output.includes('Nebula Composed Ops Deck'),
      'layout-apps: surface/layout@1 + 3D Ops Wall rendered inside js/wasm'
    );
  }
  if (preset === 'shader-lab') {
    assert.ok(
      output.includes('Shader Lab') || output.includes('Aurora') || output.includes('Chromatic Echo'),
      'shader-lab: gpu/shader@1 + 3D stage rendered inside js/wasm'
    );
  }

  // Exercise layout toggle ('F'), YAML export ('\x13' = Ctrl+S), and window resize.
  bubbletea_write('F');
  let toggled = '';
  for (let n = 0; n < 80 && toggled.length === 0; n++) {
    await delay(25);
    toggled += bubbletea_read();
  }
  assert.ok(toggled.length > 0, `${preset}: layout toggle produced frame update`);

  bubbletea_write('\x13'); // Ctrl+S -> exportCanonicalYAML
  for (let n = 0; n < 40 && storage.size === 0; n++) {
    await delay(20);
    toggled += bubbletea_read();
  }
  assert.ok(storage.size > 0, `${preset}: Ctrl+S exported canonical YAML to localStorage`);
  const savedYAML = [...storage.values()][0];
  assert.ok(savedYAML.includes('nodes:'), `${preset}: exported YAML contains nodes topology`);

  bubbletea_resize(96, 28);
  let resized = '';
  for (let n = 0; n < 80 && resized.length === 0; n++) {
    await delay(25);
    resized += bubbletea_read();
  }
  assert.ok(resized.length > 0, `${preset}: resize produced frame update`);

  // Cleanly quit via 'q'.
  bubbletea_write('q');
  await running;
  assert.equal(exitCode, 0, `${preset}: clean zero exit code`);
  assert.equal(globalThis.bubbletea_exited, true, `${preset}: exit published to booba adapter`);
  console.log(`${preset}: WASM startup, OSC 7501 actions, live dataflow, layout/resize, and clean exit passed.`);
} finally {
  clearTimeout(timeout);
}
process.exit(0);
