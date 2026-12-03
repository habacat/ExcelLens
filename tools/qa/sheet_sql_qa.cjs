// Run against an isolated app and browser. Source fixtures live in the temporary directory.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { launch } = require('./browser_harness.cjs');

async function main() {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'excellens-sql-'));
  const source = path.join(directory, 'ledger.csv');
  const original = [
    'org,id,amount',
    ...Array.from({ length: 205 }, (_, i) =>
      [i % 2 ? 'B' : 'A', '00' + (i + 1), i === 0 ? '9007199254740993.125' : '1'].join(','),
    ),
  ].join('\r\n');
  fs.writeFileSync(source, original);
  const errors = [];
  let app;
  let failure;
  try {
    app = await launch({ errors, launchFile: source });
    const page = app.page;
    const rows = () =>
      page.evaluate(
        "Array.from(document.querySelectorAll('#sqlResults tbody tr'), tr => Array.from(tr.cells, td => td.textContent))",
      );
    const run = async (sql, write = false) => {
      await page.run((value) => {
        const editor = document.getElementById('sqlInput');
        editor.value = value;
        editor.dispatchEvent(new Event('input', { bubbles: true }));
      }, sql);
      await page.click('#sqlRun');
      await page.wait(
        write
          ? "!sqlApply.hidden && sqlResults.getAttribute('aria-busy') === 'false'"
          : "sqlResults.getAttribute('aria-busy') === 'false' && !!sqlResults.querySelector('tbody tr')",
      );
      if (write)
        assert.equal(
          await page.evaluate('sqlApply.hidden'),
          false,
          await page.evaluate('sqlStatus.textContent'),
        );
      return rows();
    };
    const openSql = async () => {
      await page.click('#commandOpenBtn');
      await page.wait('commandDialog.open');
      await page.run(() => {
        const action = [...document.querySelectorAll('#commandList .command-entry')].find(
          (n) => n.dataset.commandButton === 'sheetSqlBtn',
        );
        if (!action || action.disabled) throw Error('Unavailable command sheetSqlBtn');
        action.click();
      });
      await page.wait('!sqlWorkbench.hidden');
    };
    await page.wait('window.ExcelLensPerformance?.().hasVisibleCoverage && !sheetSqlBtn.disabled');
    // In classic layout SQL is folded into the Command Palette rather than occupying the top bar.
    assert.equal(await page.evaluate('sheetSqlBtn.getBoundingClientRect().width'), 0);
    await openSql();
    await page.wait('!sqlRun.disabled && sqlResults.querySelectorAll("tbody tr").length === 100');
    assert.deepEqual((await rows())[0], ['2', 'A', '001', '9007199254740993.125']);
    await page.click('#sqlNext');
    await page.wait(
      '!sqlRun.disabled && sqlResults.querySelector("tbody td")?.textContent==="102"',
    );
    assert.deepEqual((await rows())[0], ['102', 'A', '00101', '1']);
    assert.deepEqual(
      await run('SELECT org, SUM(amount) AS total FROM sheet GROUP BY org ORDER BY total DESC'),
      [
        ['A', '9007199254741095.125'],
        ['B', '102'],
      ],
    );
    await page.click('[data-sql-side-tab="views"]');
    await page.evaluate("sqlName.value='Totals'");
    await page.click('#sqlSave');
    await page.wait(
      'Array.from(document.querySelectorAll("#sqlViewsList .sql-view-name")).some(x=>x.textContent.trim()==="Totals")',
    );
    // Close and immediately reopen to ensure stale close state cannot wipe the new session.
    await page.run(() => {
      document.getElementById('sqlClose').click();
      document.getElementById('sheetSqlBtn').click();
    });
    await page.wait('!sqlWorkbench.hidden && !sqlRun.disabled');
    assert.equal(await page.evaluate('sqlInput.value'), 'SELECT * FROM sheet LIMIT 500');
    assert.equal(await page.evaluate('sqlName.value'), '');
    await page.click('[data-sql-side-tab="views"]');
    await page.wait(
      'Array.from(document.querySelectorAll("#sqlViewsList .sql-view-name")).some(x=>x.textContent.trim()==="Totals")',
    );
    await page.run(() => {
      const btn = [...document.querySelectorAll('#sqlViewsList .sql-view-load')].find(
        (x) => x.querySelector('.sql-view-name')?.textContent.trim() === 'Totals',
      );
      if (!btn) throw Error('Saved view Totals missing');
      btn.click();
    });
    assert.match(await page.evaluate('sqlInput.value'), /SUM\(amount\)/);
    await page.click('#sqlClose');
    await page.wait('sqlWorkbench.hidden');
    await page.click('#editCopyOpen');
    await page.wait('document.body.classList.contains("editing-copy") && !editGridSave.disabled');
    await openSql();
    await run("UPDATE sheet SET amount=42 WHERE id='002'", true);
    await page.click('#sqlApply');
    await page.wait("!sqlRun.disabled && sqlApply.hidden && sqlResults.getAttribute('aria-busy') === 'false'");
    assert.deepEqual(await run("SELECT amount FROM sheet WHERE id='002'"), [['3', '42']]);
    await page.click('#sqlClose');
    assert.equal(fs.readFileSync(source, 'utf8'), original);
    assert.deepEqual(errors, []);
    console.log(
      'PASS: page boundaries, exact grouped SUM, saved view reload, SQL edit preview, commit, revision readback and original file.',
    );
  } catch (error) {
    failure = error;
    if (app)
      console.error(
        'Query state:',
        await app.page
          .evaluate(
            `({
      status:sqlStatus.textContent, runDisabled:sqlRun.disabled, applyHidden:sqlApply.hidden,
      dialogs:[...document.querySelectorAll('dialog[open]')].map(e=>e.id),
      editing:document.body.classList.contains('editing-copy'),
      editStatus:document.getElementById('editCopyStatus')?.textContent,
      activity:document.getElementById('tabActivity')?.textContent
    })`,
          )
          .catch(() => null),
        'Browser errors:',
        errors,
      );
    throw error;
  } finally {
    try {
      if (app) await app.close();
    } catch (cleanup) {
      if (failure)
        throw new AggregateError([failure, cleanup], 'SQL assertions and cleanup failed');
      throw cleanup;
    } finally {
      fs.unlinkSync(source);
      fs.rmdirSync(directory);
    }
  }
}
main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
