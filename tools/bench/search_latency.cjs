const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { launch } = require('../qa/browser_harness.cjs');

async function measure(exe, file, terms) {
  const errors = [];
  const h = await launch({ exe, launchFile: file, errors });
  try {
    const p = h.page;
    await p.wait('document.querySelectorAll("#grid .cell").length > 0 || window.ExcelLensPerformance?.().visibleNodes > 0');
    const times = [];
    for (const [term, ref] of terms) {
      const ms = await p.run(async (term, ref) => {
        const input = document.getElementById('searchInput');
        const button = document.getElementById('searchBtn');
        const list = document.getElementById('searchResults');
        document.getElementById('searchMode').value = 'value';
        document.getElementById('searchScope').value = 'current';
        input.value = term;
        const start = performance.now();
        button.click();
        await new Promise((resolve, reject) => {
          const limit = start + 15000;
          const check = () => {
            if (!button.disabled && list.textContent.includes(ref)) resolve();
            else if (performance.now() >= limit) reject(Error('Search did not present ' + ref));
            else setTimeout(check, 4);
          };
          check();
        });
        return performance.now() - start;
      }, term, ref);
      times.push(ms);
    }
    assert.deepEqual(errors, []);
    return times;
  } finally {
    await h.close();
  }
}

function median(values) {
  const sorted = [...values].sort((a, b) => a - b);
  const middle = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2;
}

async function digest(file) {
  const hash = createHash('sha256');
  for await (const chunk of fs.createReadStream(file)) hash.update(chunk);
  return hash.digest('hex');
}

async function main() {
  const [oldExe, newExe, out, n = '5'] = process.argv.slice(2);
  const pairs = Number(n);
  assert.ok(oldExe && newExe && out && Number.isInteger(pairs) && pairs >= 2);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'excellens-search-pairs-'));
  const file = path.join(dir, 'ledger.csv');
  const markers = new Map([[20000, 'MARK-A'], [60000, 'MARK-B'], [100000, 'MARK-C']]);
  const terms = [...markers].map(([row, term]) => [term, 'B' + (row + 1)]);
  try {
    const lines = ['id,memo'];
    for (let i = 1; i <= 100000; i++) {
      lines.push(String(i).padStart(8, '0') + ',' + (markers.get(i) ?? 'other'));
    }
    fs.writeFileSync(file, lines.join('\r\n'));
    const samples = [];
    const probes = { before: oldExe, after: newExe };
    for (let i = 0; i < pairs; i++) {
      const order = i % 2 ? ['after', 'before'] : ['before', 'after'];
      const trial = { order };
      for (const side of order) trial[side] = await measure(probes[side], file, terms);
      samples.push(trial);
    }
    const before = samples.map(s => median(s.before));
    const after = samples.map(s => median(s.after));
    const report = {
      rows: 100000,
      metric: 'search click to verified result in DOM (ms)',
      sourceSHA256: await digest(file),
      probeSHA256: { before: await digest(oldExe), after: await digest(newExe) },
      samples,
      medianBefore: median(before),
      medianAfter: median(after),
      medianPairedChangePct: 100 * (median(after.map((v, i) => v / before[i])) - 1),
    };
    fs.writeFileSync(out, JSON.stringify(report, null, 2) + '\n');
    console.log(JSON.stringify({ before: report.medianBefore, after: report.medianAfter, change: report.medianPairedChangePct }));
  } finally {
    fs.rmSync(file, { force: true });
    fs.rmdirSync(dir);
  }
}
main().catch(err => {
  console.error(err);
  process.exitCode = 1;
});
