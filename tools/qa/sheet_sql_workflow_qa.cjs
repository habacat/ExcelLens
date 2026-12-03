// Exercise actual worksheet queries and their analysis workspace through the browser.
const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { launch } = require('./browser_harness.cjs');
const { workbook } = require('./generated_workbook.cjs');

async function main() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'excellens-sql-join-'));
  const file = path.join(dir, 'ledger.xlsx');
  const data = workbook([
    {
      name: 'Ledger',
      rows: [
        ['id', 'amount'],
        ...Array.from({ length: 205 }, (_, i) => [
          '00' + (i % 3),
          { raw: i === 0 ? '9007199254740993.125' : '1' },
        ]),
      ],
    },
    {
      name: 'Labels',
      rows: [
        ['id', 'branch'],
        ['000', 'A'],
        ['001', 'B'],
        ['002', 'C'],
      ],
    },
  ]);
  fs.writeFileSync(file, data);
  let h;
  const errors = [];
  try {
    h = await launch({ launchFile: file, errors });
    const p = h.page;
    const openSql = async () => {
      await p.click('#commandOpenBtn');
      await p.wait('commandDialog.open');
      await p.run(() => {
        const action = [...document.querySelectorAll('#commandList .command-entry')].find(
          (n) => n.dataset.commandButton === 'sheetSqlBtn',
        );
        if (!action || action.disabled) throw Error('Unavailable command sheetSqlBtn');
        action.click();
      });
      await p.wait('!sqlWorkbench.hidden');
    };
    await p.wait('window.ExcelLensPerformance?.().hasVisibleCoverage && !sheetSqlBtn.disabled');
    await openSql();
    await p.wait('!sqlRun.disabled && sqlResults.querySelectorAll("tbody tr").length === 100');
    const sql =
      'SELECT l.id, l.amount, r.branch FROM Ledger AS l JOIN Labels AS r ON l.id=r.id ORDER BY l._row';
    const run = async (query) => {
      await p.run((q) => {
        sqlInput.value = q;
        sqlInput.dispatchEvent(new Event('input', { bubbles: true }));
      }, query);
      await p.click('#sqlRun');
      await p.wait('!sqlRun.disabled && !sqlReuse.hidden && sqlResults.querySelector("tbody tr")');
    };
    await run(sql);
    assert.deepEqual(
      await p.evaluate('Array.from(sqlResults.querySelector("tbody tr").cells,x=>x.textContent)'),
      ['000', '9007199254740993.125', 'A'],
    );
    await p.click('[data-sql-out-tab="plan"]');
    assert.ok(await p.evaluate('!sqlPlanContent.hidden && sqlPlanSteps.children.length>=4'));
    await p.click('[data-sql-out-tab="results"]');
    await p.click('#sqlNext');
    await p.wait(
      '!sqlRun.disabled && sqlResults.querySelector("tbody tr td:last-child")?.textContent==="B"',
    );
    await p.evaluate("sqlResultName.value='Joined ledger'");
    await p.click('#sqlChart');
    await p.wait(
      'sqlWorkbench.hidden && document.body.classList.contains("analysis-mode") && analysisSourceSelect.value.startsWith("scratch:")',
    );
    await p.wait(
      'window.ExcelLensAnalytics?.diagnostics().fieldsReady && window.ExcelLensAnalytics.diagnostics().hasResult',
    );
    const source = await p.evaluate('analysisSourceSelect.value.slice(8)');
    const ws = await p.api('/api/analysis/workspace');
    assert.equal(ws.sheets.find((s) => s.id === source)?.rows, 205);
    const sheet = await p.api('/api/analysis/sheet?id=' + encodeURIComponent(source) + '&limit=2');
    assert.equal(sheet.sqlResult, true);
    assert.deepEqual(sheet.rows[0], ['000', '9007199254740993.125', 'A']);
    const chart = await p.evaluate(
      'Array.from(document.querySelectorAll("#analysisRoot canvas")).some(c=>c.getClientRects().length && c.width>0 && c.height>0)',
    );
    assert.equal(chart, true);
    await p.click('[data-analysis-tab="sheets"]');
    await p.wait('analysisEditableGrid.querySelector("td[data-row]")');
    assert.equal(await p.evaluate('analysisEditableGrid.querySelector("td[data-row]")?.textContent'), '000');
    assert.equal(await p.evaluate('analysisEditableGrid.querySelectorAll("textarea, input").length'), 0);
    await p.click('#analysisClose');
    await openSql();
    await run(
      'SELECT id FROM Ledger WHERE _row >= 203 UNION ALL SELECT branch FROM Labels ORDER BY id',
    );
    assert.equal(await p.evaluate('sqlResults.querySelectorAll("tbody tr").length'), 7);
    const downloads = path.join(dir, 'downloads');
    fs.mkdirSync(downloads);
    await p.call('Browser.setDownloadBehavior', { behavior: 'allow', downloadPath: downloads });
    await p.run(() => {
      Response.prototype.blob = () => { throw new Error('Unexpected Blob download'); };
    });
    await p.click('#sqlExport');
    const target = path.join(downloads, 'ExcelLens-SQL.xlsx');
    const deadline = Date.now() + 30000;
    while (!fs.existsSync(target) && Date.now() < deadline) {
      await new Promise(resolve => setTimeout(resolve, 50));
    }
    const bytes = fs.readFileSync(target);
    const inspect = [
      'import io,json,sys,zipfile,xml.etree.ElementTree as ET',
      'with zipfile.ZipFile(io.BytesIO(sys.stdin.buffer.read())) as z:',
      ' assert z.testzip() is None',
      ' sheet=ET.fromstring(z.read("xl/worksheets/sheet1.xml"))',
      ' print(json.dumps([r.findtext(".//{*}t") for r in sheet.findall(".//{*}row")]))',
    ].join('\n');
    const values = execFileSync(process.env.QA_PYTHON || 'python', ['-c', inspect], {
      input: Buffer.from(bytes), encoding: 'utf8', windowsHide: true,
    });
    assert.deepEqual(JSON.parse(values), ['id', '000', '000', '001', '002', 'A', 'B', 'C']);
    assert.deepEqual(fs.readFileSync(file), data);
    assert.deepEqual(errors, []);
    console.log(
      'PASS: JOIN paging and plan, full 205-row chart source from page two, UNION ALL, XLSX download and unchanged source',
    );
  } finally {
    try {
      if (h) await h.close();
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  }
}
main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
