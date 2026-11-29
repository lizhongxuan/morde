import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { test } from 'node:test';

const require = createRequire(import.meta.url);
const { shouldLogMordeHTTPTrace } = require('../out/morde-http-trace.js');

test('successful polling is quiet by default but failures keep their diagnostic reference', () => {
  for (const status of [200, 202, 204, 304]) assert.equal(shouldLogMordeHTTPTrace(status, undefined), false);
  for (const status of [0, 401, 403, 429, 500]) assert.equal(shouldLogMordeHTTPTrace(status, undefined), true);
  assert.equal(shouldLogMordeHTTPTrace(200, '0'), false);
});

test('explicit HTTP tracing logs successful requests during troubleshooting', () => {
  assert.equal(shouldLogMordeHTTPTrace(200, '1'), true);
});
