const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const { performance } = require('node:perf_hooks');
const vm = require('node:vm');

const { installIndexTimingHook, resetIndexTimingSample } = require('./index_timing.cjs');
const { compareBaseline } = require('./compare.cjs');

async function startLoopbackServer(handler) {
  const server = http.createServer(handler);
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  const { port } = server.address();
  const origin = `http://127.0.0.1:${port}`;
  const close = () => new Promise((resolve, reject) => {
    server.closeAllConnections?.();
    server.close(err => (err ? reject(err) : resolve()));
  });
  return { server, origin, close };
}

function sendJSON(res, status, payload) {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' });
  res.end(JSON.stringify(payload));
}

function createWindow(origin, customPerformance) {
  return {
    location: { origin },
    performance: customPerformance || performance,
    fetch(input, init) {
      if (typeof input === 'string' && input.startsWith('/')) {
        return globalThis.fetch(new URL(input, origin), init);
      }
      return globalThis.fetch(input, init);
    },
  };
}

test('Branch A (start, ready: true): stamps indexDone immediately and ignores later start calls', async t => {
  let startCalls = 0;
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      startCalls++;
      return sendJSON(res, 200, {
        ready: true,
        jobId: '',
        sheet: 'Sheet1',
        dimension: startCalls === 1 ? 'A1:C1001' : 'A1:C9999',
        totalRows: startCalls === 1 ? 1001 : 9999,
        maxRow: startCalls === 1 ? 1001 : 9999,
        maxCol: 3,
      });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);
  const wrappedFetch = win.fetch;
  installIndexTimingHook(win);
  assert.equal(win.fetch, wrappedFetch, 'hook installation must be idempotent');

  const sample = resetIndexTimingSample(win);
  const res = await win.fetch('/api/index/start', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ sheet: 'Sheet1' }),
  });
  assert.equal(res.status, 200);
  const body = await res.json();
  assert.equal(body.ready, true);
  assert.equal(body.totalRows, 1001);

  assert.equal(sample.indexReadyResponse, 'start');
  assert.equal(sample.rows, 1001);
  assert.equal(sample.indexStatusPolls, 0);
  assert.deepEqual(sample.indexStatuses, []);
  assert.equal(sample.indexJobId, undefined);
  assert.equal(typeof sample.indexStart, 'number');
  assert.equal(typeof sample.indexDone, 'number');
  assert.ok(sample.indexDone >= sample.indexStart);

  const firstStart = sample.indexStart;
  const firstDone = sample.indexDone;
  const res2 = await win.fetch('/api/index/start', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ sheet: 'Sheet2' }),
  });
  assert.equal((await res2.json()).totalRows, 9999);
  assert.equal(sample.indexStart, firstStart);
  assert.equal(sample.indexDone, firstDone);
  assert.equal(sample.rows, 1001);
  assert.equal(sample.indexReadyResponse, 'start');
});

test('Branch B (status, async queued -> running -> done): correlates jobId and resolves on done', async t => {
  const statusSequence = [
    { id: 'j-async', sheet: 'Sheet1', status: 'queued', stage: 'waiting', progress: 0, doneBytes: 0, totalBytes: 1000, error: '' },
    { id: 'j-async', sheet: 'Sheet1', status: 'running', stage: 'indexing', progress: 50, doneBytes: 500, totalBytes: 1000, error: '' },
    {
      id: 'j-async',
      sheet: 'Sheet1',
      status: 'done',
      stage: 'complete',
      progress: 100,
      doneBytes: 1000,
      totalBytes: 1000,
      error: '',
      dimension: 'A1:C5000000',
      totalRows: 5000000,
      maxRow: 5000000,
      maxCol: 3,
    },
  ];
  let pollIndex = 0;

  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      return sendJSON(res, 200, { ready: false, jobId: 'j-async' });
    }
    if (url.pathname === '/api/index/status' && url.searchParams.get('id') === 'j-async') {
      const payload = statusSequence[Math.min(pollIndex, statusSequence.length - 1)];
      pollIndex++;
      return sendJSON(res, 200, payload);
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);
  const sample = resetIndexTimingSample(win);

  const startRes = await win.fetch('/api/index/start', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ sheet: 'Sheet1' }),
  });
  assert.deepEqual(await startRes.json(), { ready: false, jobId: 'j-async' });
  assert.equal(sample.indexJobId, 'j-async');
  assert.equal(typeof sample.indexStart, 'number');
  assert.equal(sample.indexDone, undefined);
  assert.equal(sample.indexStatusPolls, 0);

  const p1 = await win.fetch('/api/index/status?id=j-async&wait=1');
  assert.equal((await p1.json()).status, 'queued');
  assert.equal(sample.indexDone, undefined);
  assert.equal(sample.indexStatusPolls, 1);
  assert.deepEqual(sample.indexStatuses, ['queued']);

  const p2 = await win.fetch('/api/index/status?id=j-async&wait=1');
  assert.equal((await p2.json()).status, 'running');
  assert.equal(sample.indexDone, undefined);
  assert.equal(sample.indexStatusPolls, 2);
  assert.deepEqual(sample.indexStatuses, ['queued', 'running']);

  const p3 = await win.fetch('/api/index/status?id=j-async&wait=1');
  assert.equal((await p3.json()).status, 'done');
  assert.equal(sample.indexReadyResponse, 'status');
  assert.equal(sample.rows, 5000000);
  assert.equal(sample.indexStatusPolls, 3);
  assert.deepEqual(sample.indexStatuses, ['queued', 'running', 'done']);
  assert.equal(typeof sample.indexDone, 'number');
  assert.ok(sample.indexDone >= sample.indexStart);
});

test('URL, Request, Request-like object, and query-string inputs normalize cleanly', async t => {
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      const session = url.searchParams.get('session');
      if (session === 's-async') {
        return sendJSON(res, 200, { ready: false, jobId: 'j-req' });
      }
      return sendJSON(res, 200, {
        ready: true,
        jobId: '',
        sheet: 'Sheet1',
        dimension: 'A1:C10',
        totalRows: 10,
        maxRow: 10,
        maxCol: 3,
      });
    }
    if (url.pathname === '/api/index/status' && url.searchParams.get('id') === 'j-req') {
      return sendJSON(res, 200, {
        id: 'j-req',
        sheet: 'Sheet1',
        status: 'done',
        totalRows: 77,
        maxRow: 77,
        maxCol: 2,
      });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);

  // Relative string with query string
  const s1 = resetIndexTimingSample(win);
  await win.fetch('/api/index/start?session=s1', { method: 'POST' });
  assert.equal(s1.indexReadyResponse, 'start');
  assert.equal(s1.rows, 10);
  assert.ok(s1.indexDone >= s1.indexStart);

  // URL object
  const s2 = resetIndexTimingSample(win);
  await win.fetch(new URL('/api/index/start?session=s2', srv.origin), { method: 'POST' });
  assert.equal(s2.indexReadyResponse, 'start');
  assert.equal(s2.rows, 10);
  assert.ok(s2.indexDone >= s2.indexStart);

  // Request object for start + Request object for status
  const s3 = resetIndexTimingSample(win);
  await win.fetch(new Request(`${srv.origin}/api/index/start?session=s-async`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ sheet: 'Sheet1' }),
  }));
  assert.equal(s3.indexJobId, 'j-req');
  assert.equal(s3.indexDone, undefined);
  await win.fetch(new Request(`${srv.origin}/api/index/status?id=j-req&wait=1`));
  assert.equal(s3.indexReadyResponse, 'status');
  assert.equal(s3.rows, 77);
  assert.equal(s3.indexStatusPolls, 1);
  assert.deepEqual(s3.indexStatuses, ['done']);
  assert.ok(s3.indexDone >= s3.indexStart);

  // Plain Request-like { url } object
  const requestLikeWin = {
    location: { origin: srv.origin },
    performance,
    fetch(input, init) {
      const target = typeof input === 'object' && input && typeof input.url === 'string'
        ? new URL(input.url, srv.origin)
        : input;
      return globalThis.fetch(target, init);
    },
  };
  installIndexTimingHook(requestLikeWin);
  const s4 = resetIndexTimingSample(requestLikeWin);
  await requestLikeWin.fetch({ url: '/api/index/start?session=s4' }, { method: 'POST' });
  assert.equal(s4.indexReadyResponse, 'start');
  assert.equal(s4.rows, 10);
  assert.ok(s4.indexDone >= s4.indexStart);
});

test('Stale jobId isolation ignores status responses for unrelated jobs', async t => {
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      return sendJSON(res, 200, { ready: false, jobId: 'new-job' });
    }
    if (url.pathname === '/api/index/status') {
      const id = url.searchParams.get('id');
      if (id === 'old-job') {
        return sendJSON(res, 200, { id: 'old-job', sheet: 'Sheet1', status: 'done', totalRows: 999 });
      }
      if (id === 'new-job') {
        return sendJSON(res, 200, { id: 'new-job', sheet: 'Sheet1', status: 'done', totalRows: 4321 });
      }
      return sendJSON(res, 200, { id: '', sheet: 'Sheet1', status: 'done', totalRows: 888 });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);
  const sample = resetIndexTimingSample(win);

  await win.fetch('/api/index/start', { method: 'POST' });
  assert.equal(sample.indexJobId, 'new-job');

  await win.fetch('/api/index/status?id=old-job&wait=1');
  assert.equal(sample.indexDone, undefined);
  assert.equal(sample.indexReadyResponse, undefined);
  assert.equal(sample.rows, undefined);
  assert.equal(sample.indexStatusPolls, 0);
  assert.deepEqual(sample.indexStatuses, []);

  await win.fetch('/api/index/status?wait=1');
  assert.equal(sample.indexDone, undefined);
  assert.equal(sample.indexStatusPolls, 0);

  await win.fetch('/api/index/status?id=new-job&wait=1');
  assert.equal(sample.indexReadyResponse, 'status');
  assert.equal(sample.rows, 4321);
  assert.equal(sample.indexStatusPolls, 1);
  assert.deepEqual(sample.indexStatuses, ['done']);
  assert.ok(sample.indexDone >= sample.indexStart);
});

test('Terminal non-done states (error/cancelled) and non-JSON/HTTP errors never stamp indexDone', async t => {
  let errPolls = 0;
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    const mode = url.searchParams.get('mode');
    if (url.pathname === '/api/index/start') {
      if (mode === 'error') return sendJSON(res, 200, { ready: false, jobId: 'j-err' });
      if (mode === 'cancelled') return sendJSON(res, 200, { ready: false, jobId: 'j-cancel' });
      if (mode === 'plain') {
        res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' });
        res.end('plain text response');
        return;
      }
      if (mode === 'http500') {
        return sendJSON(res, 500, { ready: true, totalRows: 500 });
      }
    }
    if (url.pathname === '/api/index/status') {
      const id = url.searchParams.get('id');
      if (id === 'j-err') {
        errPolls++;
        if (errPolls === 1) {
          return sendJSON(res, 200, { id: 'j-err', status: 'running', error: '' });
        }
        return sendJSON(res, 200, { id: 'j-err', status: 'error', error: 'corrupt worksheet' });
      }
      if (id === 'j-cancel') {
        return sendJSON(res, 200, { id: 'j-cancel', status: 'cancelled', error: '' });
      }
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);

  const errSample = resetIndexTimingSample(win);
  await win.fetch('/api/index/start?mode=error', { method: 'POST' });
  await win.fetch('/api/index/status?id=j-err&wait=1');
  await win.fetch('/api/index/status?id=j-err&wait=1');
  assert.equal(errSample.indexDone, undefined);
  assert.equal(errSample.indexReadyResponse, undefined);
  assert.equal(errSample.rows, undefined);
  assert.equal(errSample.indexStatusPolls, 2);
  assert.deepEqual(errSample.indexStatuses, ['running', 'error']);

  const cancelSample = resetIndexTimingSample(win);
  await win.fetch('/api/index/start?mode=cancelled', { method: 'POST' });
  await win.fetch('/api/index/status?id=j-cancel&wait=1');
  assert.equal(cancelSample.indexDone, undefined);
  assert.equal(cancelSample.indexReadyResponse, undefined);
  assert.equal(cancelSample.rows, undefined);
  assert.equal(cancelSample.indexStatusPolls, 1);
  assert.deepEqual(cancelSample.indexStatuses, ['cancelled']);

  const plainSample = resetIndexTimingSample(win);
  const plainRes = await win.fetch('/api/index/start?mode=plain', { method: 'POST' });
  assert.equal(plainRes.status, 200);
  assert.equal(await plainRes.text(), 'plain text response');
  assert.equal(plainSample.indexDone, undefined);
  assert.equal(plainSample.indexReadyResponse, undefined);

  const http500Sample = resetIndexTimingSample(win);
  const errRes = await win.fetch('/api/index/start?mode=http500', { method: 'POST' });
  assert.equal(errRes.status, 500);
  assert.equal(http500Sample.indexDone, undefined);
  assert.equal(http500Sample.indexReadyResponse, undefined);
});

test('Sequential dual-branch opens on the same window stay isolated (start -> status -> start)', async t => {
  let step = 0;
  let asyncPolls = 0;
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      step++;
      if (step === 1) {
        return sendJSON(res, 200, { ready: true, jobId: '', sheet: 'Sheet1', totalRows: 1001 });
      }
      if (step === 2) {
        return sendJSON(res, 200, { ready: false, jobId: 'j-seq' });
      }
      return sendJSON(res, 200, { ready: true, jobId: '', sheet: 'Sheet1', totalRows: 2048 });
    }
    if (url.pathname === '/api/index/status' && url.searchParams.get('id') === 'j-seq') {
      asyncPolls++;
      if (asyncPolls === 1) {
        return sendJSON(res, 200, { id: 'j-seq', status: 'running' });
      }
      return sendJSON(res, 200, { id: 'j-seq', status: 'done', totalRows: 5000000 });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const win = createWindow(srv.origin);
  installIndexTimingHook(win);

  const first = resetIndexTimingSample(win);
  await win.fetch('/api/index/start', { method: 'POST' });
  assert.equal(first.indexReadyResponse, 'start');
  assert.equal(first.rows, 1001);
  assert.equal(first.indexStatusPolls, 0);
  const firstSnapshot = { ...first };

  const second = resetIndexTimingSample(win);
  await win.fetch('/api/index/start', { method: 'POST' });
  await win.fetch('/api/index/status?id=j-seq&wait=1');
  await win.fetch('/api/index/status?id=j-seq&wait=1');
  assert.equal(second.indexReadyResponse, 'status');
  assert.equal(second.rows, 5000000);
  assert.equal(second.indexStatusPolls, 2);
  assert.deepEqual(second.indexStatuses, ['running', 'done']);
  assert.ok(second.indexDone >= second.indexStart);
  assert.deepEqual(first, firstSnapshot, 'first sample must remain immutable after second open');
  const secondSnapshot = { ...second, indexStatuses: [...second.indexStatuses] };

  const third = resetIndexTimingSample(win);
  await win.fetch('/api/index/start', { method: 'POST' });
  assert.equal(third.indexReadyResponse, 'start');
  assert.equal(third.rows, 2048);
  assert.equal(third.indexStatusPolls, 0);
  assert.deepEqual(third.indexStatuses, []);
  assert.equal(third.indexJobId, undefined);
  assert.ok(third.indexDone >= third.indexStart);
  assert.deepEqual(second, secondSnapshot, 'second sample must remain immutable after third open');
});

test('Falsy-zero performance.now() === 0 edge case works for both start and status branches', async t => {
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      if (url.searchParams.get('async') === '1') {
        return sendJSON(res, 200, { ready: false, jobId: 'j-zero' });
      }
      return sendJSON(res, 200, { ready: true, jobId: '', sheet: 'Sheet1', totalRows: 42 });
    }
    if (url.pathname === '/api/index/status' && url.searchParams.get('id') === 'j-zero') {
      return sendJSON(res, 200, { id: 'j-zero', status: 'done', totalRows: 84 });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  let now = 0;
  const win = createWindow(srv.origin, { now: () => now });
  installIndexTimingHook(win);

  const startSample = resetIndexTimingSample(win);
  await win.fetch('/api/index/start', { method: 'POST' });
  assert.equal(startSample.indexStart, 0);
  assert.equal(startSample.indexDone, 0);
  assert.equal(startSample.indexDone != null, true);
  assert.ok(startSample.indexDone >= startSample.indexStart);
  assert.equal(startSample.indexReadyResponse, 'start');
  assert.equal(startSample.rows, 42);

  now = 50;
  await win.fetch('/api/index/start', { method: 'POST' });
  assert.equal(startSample.indexStart, 0, 'indexStart === 0 must not be overwritten');
  assert.equal(startSample.indexDone, 0, 'indexDone === 0 must not be overwritten');

  now = 0;
  const statusSample = resetIndexTimingSample(win);
  await win.fetch('/api/index/start?async=1', { method: 'POST' });
  await win.fetch('/api/index/status?id=j-zero&wait=1');
  assert.equal(statusSample.indexStart, 0);
  assert.equal(statusSample.indexDone, 0);
  assert.equal(statusSample.indexDone != null, true);
  assert.ok(statusSample.indexDone >= statusSample.indexStart);
  assert.equal(statusSample.indexReadyResponse, 'status');
  assert.equal(statusSample.rows, 84);

  now = 99;
  await win.fetch('/api/index/status?id=j-zero&wait=1');
  assert.equal(statusSample.indexDone, 0, 'status indexDone === 0 must not be overwritten');
});

test('Serialized Function.prototype.toString executes cleanly in an isolated browser-like VM context', async t => {
  const srv = await startLoopbackServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (url.pathname === '/api/index/start') {
      if (url.searchParams.get('branch') === 'status') {
        return sendJSON(res, 200, { ready: false, jobId: 'j-vm' });
      }
      return sendJSON(res, 200, { ready: true, jobId: '', sheet: 'Sheet1', totalRows: 321 });
    }
    if (url.pathname === '/api/index/status' && url.searchParams.get('id') === 'j-vm') {
      return sendJSON(res, 200, { id: 'j-vm', status: 'done', totalRows: 654 });
    }
    return sendJSON(res, 404, { error: 'not found' });
  });
  t.after(() => srv.close());

  const contextObj = {
    URL,
    performance,
    location: { origin: srv.origin },
    fetch(input, init) {
      if (typeof input === 'string' && input.startsWith('/')) {
        return globalThis.fetch(new URL(input, srv.origin), init);
      }
      return globalThis.fetch(input, init);
    },
  };
  contextObj.window = contextObj;
  const ctx = vm.createContext(contextObj);

  vm.runInContext(`(${installIndexTimingHook.toString()})()`, ctx);
  vm.runInContext(`(${resetIndexTimingSample.toString()})()`, ctx);
  await contextObj.window.fetch('/api/index/start', { method: 'POST' });
  assert.equal(contextObj.window.benchOpen.indexReadyResponse, 'start');
  assert.equal(contextObj.window.benchOpen.rows, 321);
  assert.ok(contextObj.window.benchOpen.indexDone >= contextObj.window.benchOpen.indexStart);

  vm.runInContext(`(${resetIndexTimingSample.toString()})()`, ctx);
  await contextObj.window.fetch('/api/index/start?branch=status', { method: 'POST' });
  await contextObj.window.fetch('/api/index/status?id=j-vm&wait=1');
  assert.equal(contextObj.window.benchOpen.indexReadyResponse, 'status');
  assert.equal(contextObj.window.benchOpen.rows, 654);
  assert.equal(contextObj.window.benchOpen.indexStatusPolls, 1);
  assert.deepEqual(Array.from(contextObj.window.benchOpen.indexStatuses), ['done']);
  assert.ok(contextObj.window.benchOpen.indexDone >= contextObj.window.benchOpen.indexStart);
});

test('compareBaseline handles readings containing both start and status entries', async t => {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'excellens-compare-'));
  t.after(() => fs.rmSync(tmpRoot, { recursive: true, force: true }));

  const host = {
    platform: 'win32',
    os: '10.0.22631',
    cpu: 'Test CPU',
    logicalCPUs: 8,
    ramBytes: 16 * 1024 ** 3,
    browser: 'HeadlessChrome/130',
    go: 'go version go1.24.0 windows/amd64',
    node: 'v22.18.0',
  };
  const samples = [
    { name: 'csv-1000000.csv', rows: 1000000, sha256: 'aaa' },
    { name: 'xlsx-100000.xlsx', rows: 100000, sha256: 'bbb' },
  ];
  const makeReport = (finished, readings) => ({
    schema: 2,
    profile: 'release',
    result: 'PASS',
    suiteSHA256: 'suite-sha',
    finished,
    host,
    samples,
    readings,
    tabs: [],
  });

  const baseline = makeReport('2026-01-01T00:00:00.000Z', [
    {
      format: 'csv',
      rows: 1000000,
      firstVisibleMs: 120,
      visibleCoverageMs: 140,
      indexRequestToReadyMs: 80,
      indexReadyResponse: 'status',
      peakServiceRSSBytes: 100_000_000,
    },
    {
      format: 'xlsx',
      rows: 100000,
      firstVisibleMs: 250,
      visibleCoverageMs: 280,
      indexRequestToReadyMs: 200,
      indexReadyResponse: 'status',
      peakServiceRSSBytes: 120_000_000,
    },
  ]);

  const current = makeReport('2026-01-02T00:00:00.000Z', [
    {
      format: 'csv',
      rows: 1000000,
      firstVisibleMs: 100,
      visibleCoverageMs: 112,
      indexRequestToReadyMs: 20,
      indexReadyResponse: 'start',
      peakServiceRSSBytes: 95_000_000,
    },
    {
      format: 'xlsx',
      rows: 100000,
      firstVisibleMs: 240,
      visibleCoverageMs: 260,
      indexRequestToReadyMs: 150,
      indexReadyResponse: 'status',
      peakServiceRSSBytes: 114_000_000,
    },
  ]);

  const baseFile = path.join(tmpRoot, 'validation', '1.25.3', 'performance-baseline.json');
  fs.mkdirSync(path.dirname(baseFile), { recursive: true });
  fs.writeFileSync(baseFile, JSON.stringify(baseline, null, 2) + '\n');

  const outFile = path.join(tmpRoot, 'validation', '1.25.4', 'private', 'performance.json');
  const comparison = compareBaseline(current, tmpRoot, outFile);

  assert.equal(comparison.comparable, true);
  assert.equal(comparison.baseline, 'validation/1.25.3/performance-baseline.json');
  assert.deepEqual(comparison.deltas['csv.1000000.indexRequestToReadyMs'], {
    previous: 80,
    current: 20,
    change: -60,
    changePercent: -75,
  });
  assert.deepEqual(comparison.deltas['xlsx.100000.indexRequestToReadyMs'], {
    previous: 200,
    current: 150,
    change: -50,
    changePercent: -25,
  });
});
