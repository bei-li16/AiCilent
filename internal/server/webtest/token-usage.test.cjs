/* Unit tests for the pure cache-hit overlay path builder in token-usage.js.
   The module itself is DOM-bound, so the function body is extracted from the
   shipped source to keep the test honest about what actually runs. */
'use strict';
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const path = require('node:path');

function loadCacheHitPath() {
  const source = fs.readFileSync(path.join(__dirname, '..', 'web', 'token-usage.js'), 'utf8');
  const match = source.match(/function cacheHitPath\(hits, x, y\) \{[\s\S]*?\n  \}/);
  assert.ok(match, 'cacheHitPath helper not found in token-usage.js');
  return new Function('return ' + match[0])();
}

function loadRollingHours() {
  const source = fs.readFileSync(path.join(__dirname, '..', 'web', 'token-usage.js'), 'utf8');
  const match = source.match(/function rollingHours\(today, hour\) \{[\s\S]*?\n  \}/);
  assert.ok(match, 'rollingHours helper not found in token-usage.js');
  return new Function('return ' + match[0])();
}

const x = i => i * 10;
const y = v => 100 - v;

const segments = d => ({ moves: (d.match(/M/g) || []).length, curves: (d.match(/C/g) || []).length, lines: (d.match(/L/g) || []).length });

test('cacheHitPath skips null buckets and smooths the line like model curves', () => {
  const cacheHitPath = loadCacheHitPath();
  const { d, dot } = cacheHitPath([null, 20, null, 40, null], x, y);
  assert.ok(d.startsWith('M10,80C'), d);
  assert.ok(d.endsWith('30,60'), d);
  assert.deepEqual(segments(d), { moves: 1, curves: 1, lines: 0 });
  assert.equal(dot, null);
});

test('cacheHitPath connects known buckets across gaps in both directions', () => {
  const cacheHitPath = loadCacheHitPath();
  const { d, dot } = cacheHitPath([50, null, null, 80, 10], x, y);
  assert.ok(d.startsWith('M0,50C'), d);
  assert.ok(d.endsWith('40,90'), d);
  assert.deepEqual(segments(d), { moves: 1, curves: 2, lines: 0 });
  assert.equal(dot, null);
});

test('cacheHitPath control-point span follows the actual x distance', () => {
  const cacheHitPath = loadCacheHitPath();
  // Adjacent buckets: same one-step interpolation offsets as model curves.
  const adjacent = cacheHitPath([10, 20], x, y).d;
  assert.equal(adjacent, 'M0,90C' + (10 - 10 * 2 / 3) + ',90 ' + (10 - 10 / 3) + ',80 10,80');
  // A skipped bucket widens the control-point span instead of kinking the curve.
  const gapped = cacheHitPath([10, null, 20], x, y).d;
  assert.equal(gapped, 'M0,90C' + (20 - 20 * 2 / 3) + ',90 ' + (20 - 20 / 3) + ',80 20,80');
});

test('cacheHitPath returns a dot for a single known bucket', () => {
  const cacheHitPath = loadCacheHitPath();
  const { d, dot } = cacheHitPath([null, 50, null], x, y);
  assert.equal(d, 'M10,50');
  assert.deepEqual(dot, { cx: 10, cy: 50 });
});

test('cacheHitPath returns an empty path when every bucket is null', () => {
  const cacheHitPath = loadCacheHitPath();
  const { d, dot } = cacheHitPath([null, null, null], x, y);
  assert.equal(d, '');
  assert.equal(dot, null);
});

test('cacheHitPath ignores undefined and non-finite buckets like null', () => {
  const cacheHitPath = loadCacheHitPath();
  const { d, dot } = cacheHitPath([undefined, NaN, 30, Infinity], x, y);
  assert.equal(d, 'M20,70');
  assert.deepEqual(dot, { cx: 20, cy: 70 });
});

test('rollingHours ends at the current hour within one day', () => {
  const rollingHours = loadRollingHours();
  const keys = rollingHours('2026-12-12', 9);
  assert.equal(keys.length, 24);
  assert.equal(keys[0], '2026-12-11T10');
  assert.equal(keys[23], '2026-12-12T09');
});

test('rollingHours crosses midnight into yesterday', () => {
  const rollingHours = loadRollingHours();
  const keys = rollingHours('2026-12-12', 2);
  assert.equal(keys[0], '2026-12-11T03');
  assert.equal(keys[20], '2026-12-11T23');
  assert.equal(keys[21], '2026-12-12T00');
  assert.equal(keys[23], '2026-12-12T02');
});
