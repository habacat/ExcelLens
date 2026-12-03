// Compare builds with the same generated table, viewport and dashboard.
const fs = require('node:fs'),
  os = require('node:os'),
  path = require('node:path'),
  assert = require('node:assert/strict');
const { launch, pause, isProfileCleanupError } = require('../qa/browser_harness.cjs');

async function main() {
  const [exe, output, mode] = process.argv.slice(2);
  if (!exe || !output)
    throw Error('Usage: node tools/bench/workspace_resources.cjs probe.exe results.json');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'excellens-workspace-bench-')),
    file = path.join(dir, 'ledger.csv');
  const fd = fs.openSync(file, 'w');
  try {
    fs.writeSync(fd, 'category,amount,detail\n');
    let chunk = '';
    for (let i = 1; i <= 150000; i++) {
      chunk += 'group-' + (i % 20) + ',' + i + '.25,row-' + i + '\n';
      if (i % 4096 === 0) {
        fs.writeSync(fd, chunk);
        chunk = '';
      }
    }
    fs.writeSync(fd, chunk);
  } finally {
    fs.closeSync(fd);
  }
  const errors = [],
    report = { rows: 150000, cards: 18, errors };
  let h;
  try {
    h = await launch({ exe: path.resolve(exe), launchFile: file, errors });
    const p = h.page;
    await p.wait('window.ExcelLensPerformance?.().hasVisibleCoverage');
    const sample = () =>
      p.evaluate(
        `(()=>{const x=window.ExcelLensPerformance(),host=document.querySelector('#analysisDashboardCards'),root=document.querySelector('#analysisRoot'),chart=document.querySelector('#analysisChart');return {tiles:x.bufferedTiles,tileBytes:x.bufferedApproxBytes,grid:x.visibleNodes,canvasPixels:[...host.querySelectorAll('canvas')].reduce((s,c)=>s+c.width*c.height,0),dashboardNodes:host.querySelectorAll('*').length,pivotChartPixels:chart?chart.width*chart.height:0,analysisCanvasPixels:root?[...root.querySelectorAll('canvas')].reduce((s,c)=>s+c.width*c.height,0):0,analysisNodes:root?root.querySelectorAll('#analysisPivotTable *, #analysisDrillTable *, #analysisEditableGrid *, #analysisTemplateGrid *, #analysisFields *, #analysisMetrics *, #analysisDashboardCards *').length:0,queries:window.resourceQueries||0}})()`,
      );
    await p.run(() => {
      window.resourceQueries = 0;
      const original = window.fetch.bind(window);
      window.fetch = (...args) => {
        if (String(args[0]).includes('/api/analysis/query/start')) window.resourceQueries++;
        return original(...args);
      };
    });
    await p.evaluate(
      `new Promise(resolve=>{let i=0;const g=document.getElementById('grid');function scroll(){g.scrollTop+=95;if(++i===160)resolve();else requestAnimationFrame(scroll)}requestAnimationFrame(scroll)})`,
    );
    await p.wait(
      'window.ExcelLensPerformance().hasVisibleCoverage && !window.ExcelLensPerformance().hasPendingRequest',
    );
    report.scrolled = await sample();
    const target = await p.call('Target.createTarget', { url: new URL('/', h.address).href });
    const peer = await h.connect((await h.tabs()).find((t) => t.id === target.targetId));
    await peer.call('Page.bringToFront');
    await peer.wait('!!window.ExcelLensSession');
    await peer.evaluate('window.ExcelLensSession.ready');
    assert.notEqual(
      await peer.evaluate('window.ExcelLensSession.id'),
      await p.evaluate('window.ExcelLensSession.id'),
    );
    report.nativeHidden = await p.evaluate('document.hidden');
    if (!report.nativeHidden) {
      await p.evaluate(
        "Object.defineProperty(document,'hidden',{configurable:true,value:true});document.dispatchEvent(new Event('visibilitychange'))",
      );
    }
    await pause(11000);
    report.background = await sample();
    if (!report.nativeHidden)
      await p.evaluate(
        "delete document.hidden;document.dispatchEvent(new Event('visibilitychange'))",
      );
    await p.call('Page.bringToFront');
    await p.wait('window.ExcelLensPerformance().hasVisibleCoverage');
    const status = await p.api('/api/status'),
      source = 'wb:' + status.sheets[0].name;
    for (let i = 0; i < report.cards; i++)
      await p.api('/api/analysis/report', {
        name: 'Report ' + (i + 1),
        query: {
          source,
          headerRow: 1,
          rows: ['C1'],
          aggregate: 'sum',
          value: 'C2',
          metrics: [{ field: 'C2', aggregate: 'sum' }],
          chart: 'bar',
          top: 1 + i,
          precision: 2,
        },
      });
    await p.click('#analysisOpenBtn');
    await p.wait('window.ExcelLensAnalytics?.diagnostics().fieldsReady');
    await p.click('[data-analysis-tab="dashboard"]');
    await p.wait('document.querySelectorAll(".analysis-dashboard-card").length===18');
    const selected = '.analysis-dashboard-card';
    for (let i = 0; i < report.cards; i += 2) {
      await p.run(
        (i) =>
          document
            .querySelectorAll('.analysis-dashboard-card')
            [i].scrollIntoView({ block: 'center' }),
        i,
      );
      await pause(220);
    }
    await p.run(
      (s) => document.querySelectorAll(s)[17].scrollIntoView({ block: 'center' }),
      selected,
    );
    await p.wait(
      '!!document.querySelectorAll(".analysis-dashboard-card")[17]?.querySelector("canvas")?.onclick',
    );
    await pause(700);
    report.dashboard = await sample();
    await p.call('Emulation.setDeviceMetricsOverride', {
      width: 1480,
      height: 970,
      deviceScaleFactor: 1,
      mobile: false,
    });
    await pause(500);
    report.resized = await sample();
    await peer.call('Page.bringToFront');
    const hiddenDashboard = await p.evaluate('document.hidden');
    if (!hiddenDashboard) {
      await p.evaluate(
        "Object.defineProperty(document,'hidden',{configurable:true,value:true});document.dispatchEvent(new Event('visibilitychange'))",
      );
    }
    await pause(11000);
    report.dashboardHidden = await sample();
    if (!hiddenDashboard) {
      await p.evaluate(
        "delete document.hidden;document.dispatchEvent(new Event('visibilitychange'))",
      );
    }
    await p.call('Page.bringToFront');
    await p.wait(
      '[...document.querySelectorAll("#analysisDashboardCards canvas")].reduce((s,c)=>s+c.width*c.height,0)>0',
    );
    await pause(250);
    report.dashboardRestored = await sample();
    await p.run(
      (s) =>
        document
          .querySelectorAll(s)[17]
          ?.querySelector('[data-report-open="1"]')
          ?.click(),
      selected,
    );
    await p.wait(
      'window.ExcelLensAnalytics?.diagnostics().tab==="pivot" && ((document.querySelector("#analysisChart")?.width||0)*(document.querySelector("#analysisChart")?.height||0))>0',
    );
    await pause(150);
    report.pivot = await sample();
    await p.click('[data-analysis-tab="templates"]');
    await pause(150);
    report.pivotTabLeft = await sample();
    await p.click('[data-analysis-tab="pivot"]');
    await p.wait(
      '((document.querySelector("#analysisChart")?.width||0)*(document.querySelector("#analysisChart")?.height||0))>0',
    );
    await pause(150);
    report.pivotTabReturned = await sample();
    await p.click('#analysisClose');
    await pause(150);
    report.closed = await sample();
    await p.evaluate('document.getElementById("grid").scrollTop+=4000');
    await p.wait(
      'window.ExcelLensPerformance().hasVisibleCoverage && !window.ExcelLensPerformance().hasPendingRequest',
    );
    report.beforeWelcome = await sample();
    await p.click('#homeBtn');
    await p.wait('!document.getElementById("welcome").hidden');
    await pause(200);
    report.welcome = await sample();
    assert.deepEqual(errors, []);
    if (mode === '--verify') {
      assert.equal(report.nativeHidden, true);
      assert.ok(report.scrolled.tileBytes > 0);
      assert.equal(report.background.tileBytes, 0);
      assert.ok(report.dashboard.canvasPixels > 0);
      assert.equal(report.resized.queries, report.dashboard.queries);
      assert.equal(report.dashboardHidden.canvasPixels, 0);
      assert.equal(report.dashboardHidden.analysisCanvasPixels, 0);
      assert.ok(report.dashboardRestored.canvasPixels > 0);
      assert.equal(report.dashboardRestored.queries, report.dashboardHidden.queries);
      assert.ok(report.pivot.pivotChartPixels > 0);
      assert.equal(report.pivotTabLeft.pivotChartPixels, 0);
      assert.ok(report.pivotTabReturned.pivotChartPixels > 0);
      assert.equal(report.pivotTabReturned.queries, report.pivotTabLeft.queries);
      assert.equal(report.closed.canvasPixels, 0);
      assert.equal(report.closed.dashboardNodes, 0);
      assert.equal(report.closed.pivotChartPixels, 0);
      assert.equal(report.closed.analysisCanvasPixels, 0);
      assert.equal(report.closed.analysisNodes, 0);
      assert.ok(report.beforeWelcome.grid > 0);
      assert.ok(report.beforeWelcome.tileBytes > 0);
      assert.equal(report.welcome.tileBytes, 0);
      assert.equal(report.welcome.grid, 0);
    }
    report.result = 'PASS';
  } finally {
    try {
      if (h) await h.close();
    } catch (e) {
      if (!isProfileCleanupError(e, h.storage)) throw e;
      report.cleanup = e.code;
    }
    fs.writeFileSync(output, JSON.stringify(report, null, 2) + '\n');
    fs.unlinkSync(file);
    fs.rmdirSync(dir);
  }
  console.log(JSON.stringify(report));
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
