// Validate the generated browser site artifact without requiring an HTTP server.
import assert from 'node:assert/strict';
import { readFile, access } from 'node:fs/promises';

for (const file of [
  'index.html',
  'site.css',
  'site.js',
  'wasm_exec.js',
  'booba/booba.js',
  'ntwebterm/ntwebterm.js',
  'ntwebterm/ghostty-vt.wasm',
  'LICENSE',
  'LICENSE-COMMERCIAL.md',
  'THIRD_PARTY_NOTICES.md',
]) {
  await access(`web/${file}`);
}

const wasmBytes = await readFile('web/demos/nebula-studio.wasm');
assert.deepEqual([...wasmBytes.subarray(0, 4)], [0, 97, 115, 109], 'nebula-studio.wasm: valid WASM magic');
assert.ok(WebAssembly.validate(wasmBytes), 'nebula-studio.wasm: passes WebAssembly.validate');

const html = await readFile('web/index.html', 'utf8');
assert.ok(html.includes('id="source"'), 'source link present');
for (const preset of ['gpu-3d', 'shader-lab', 'camera-fx', 'audio-fx', 'max-msp', 'video-fx', 'lyric-fx', 'subgraphs', 'layout-apps', 'wasm-hn', 'live-hn', 'charts']) {
  assert.ok(html.includes(`data-preset="${preset}"`), `preset card ${preset} present`);
}

for (const [, path] of html.matchAll(/(?:src|href)="([^"?#]+)"/g)) {
  if (/^(https?:|\.\/)/.test(path)) continue;
  await access(`web/${path}`);
}

console.log('Site links, booba/ntwebterm runtime assets, notices, and nebula-studio.wasm verified.');
