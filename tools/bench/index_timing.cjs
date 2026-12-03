// Browser-injectable fetch instrumentation for measuring /api/index/start and
// /api/index/status completion timing across both synchronous ('start') and
// asynchronous ('status') server responses.
//
// Keep installIndexTimingHook and resetIndexTimingSample completely
// self-contained (no closures over module-scoped helpers) so release.cjs can
// serialize and execute them directly in Chromium via page.run(...).

function installIndexTimingHook(targetWindow) {
  const win = targetWindow || (typeof window !== 'undefined' ? window : globalThis);
  if (win.benchFetch) return;
  const actual = win.fetch;
  win.benchFetch = true;
  win.fetch = async (...args) => {
    const perf = win.performance || globalThis.performance;
    const sample = win.benchOpen;
    const input = args[0];
    let raw = '';
    if (typeof input === 'string') {
      raw = input;
    } else if (input && typeof input === 'object') {
      if (typeof input.url === 'string') raw = input.url;
      else if (typeof input.href === 'string') raw = input.href;
      else raw = String(input);
    } else if (input != null) {
      raw = String(input);
    }
    let url = null;
    if (raw) {
      try {
        const origin = win.location && win.location.origin && win.location.origin !== 'null'
          ? win.location.origin
          : 'http://127.0.0.1';
        url = new URL(raw, origin);
      } catch {
        url = null;
      }
    }
    const isIndexStart = url !== null && url.pathname === '/api/index/start';
    const isIndexStatus = url !== null && url.pathname === '/api/index/status';
    if (sample && isIndexStart && sample.indexDone === undefined && sample.indexStart === undefined) {
      sample.indexStart = perf.now();
    }
    const res = await actual.apply(win, args);
    if (sample && sample === win.benchOpen && res && res.ok && (isIndexStart || isIndexStatus)) {
      let response = null;
      try {
        response = await res.clone().json();
      } catch {
        response = null;
      }
      if (response && typeof response === 'object') {
        if (isIndexStart) {
          if (response.ready === true && sample.indexDone === undefined) {
            sample.indexDone = perf.now();
            sample.indexReadyResponse = 'start';
            sample.rows = response.totalRows;
            sample.indexStatusPolls = sample.indexStatusPolls ?? 0;
            if (!Array.isArray(sample.indexStatuses)) sample.indexStatuses = [];
          } else if (
            response.ready === false &&
            sample.indexDone === undefined &&
            typeof response.jobId === 'string' &&
            response.jobId
          ) {
            sample.indexJobId = response.jobId;
          }
        } else if (
          isIndexStatus &&
          sample.indexJobId &&
          url.searchParams.get('id') === sample.indexJobId
        ) {
          sample.indexStatusPolls = (sample.indexStatusPolls ?? 0) + 1;
          if (!Array.isArray(sample.indexStatuses)) sample.indexStatuses = [];
          if (typeof response.status === 'string') sample.indexStatuses.push(response.status);
          if (response.status === 'done' && sample.indexDone === undefined) {
            sample.indexDone = perf.now();
            sample.indexReadyResponse = 'status';
            sample.rows = response.totalRows;
          }
        }
      }
    }
    return res;
  };
}

function resetIndexTimingSample(targetWindow) {
  const win = targetWindow || (typeof window !== 'undefined' ? window : globalThis);
  win.benchOpen = { indexStatusPolls: 0, indexStatuses: [] };
  return win.benchOpen;
}

module.exports = { installIndexTimingHook, resetIndexTimingSample };
