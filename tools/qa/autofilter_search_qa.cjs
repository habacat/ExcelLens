// Isolated real-service regression: use QA_UIPROBE to point at a fresh tools/uiprobe build.
const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const { launch, pause, isProfileCleanupError } = require('./browser_harness.cjs');
const { validationVersion } = require('./project_config.cjs');

async function main() {
  const out = path.resolve(__dirname, '../../validation', validationVersion(), 'private', 'autofilter-search');
  fs.mkdirSync(out, { recursive: true });
  const file = path.join(out, 'options.csv');
  const rows = ['编号,地区,金额', ...Array.from({ length: 2501 }, (_, i) => `ID-${i},北京,${i}`),
    'ABC,上海,10', 'abc,北京作废,20', 'ABC,杭州,30'];
  fs.writeFileSync(file, rows.join('\r\n') + '\r\n');
  const hash = () => createHash('sha256').update(fs.readFileSync(file)).digest('hex');
  const before = hash(), errors = [];
  const harness = await launch({ errors });
  const p = harness.page;
  const shot = name => p.shot(path.join(out, name + '.png'));
  const open = async col => {
    const selector = `.grid-cell[data-ref="${col}1"] .auto-filter-button`;
    await p.wait(`!!document.querySelector('${selector}')`);
    await p.click(selector);
    await p.wait('!document.querySelector("#autoFilterPopover").hidden && !document.querySelector("#autoFilterFind").disabled');
  };
  const search = text => p.run(value => {
    const field = document.querySelector('#autoFilterFind');
    field.value = value;
    field.dispatchEvent(new InputEvent('input', { bubbles: true }));
  }, text);
  const waitForCount = n => p.wait(`document.querySelectorAll('#autoFilterOptions .auto-filter-value').length === ${n} && !document.querySelector('#autoFilterApply').disabled`);
  const values = () => p.evaluate('Array.from(document.querySelectorAll("#autoFilterOptions .auto-filter-value"), e => e.textContent)');
  try {
    await p.file('#fileInput', file);
    await p.wait('window.ExcelLensPerformance().hasVisibleCoverage && !document.querySelector("#indexOverlay:not([hidden])")');
    await p.click('#filterOpenBtn');
    await open('A');
    await search('abc');
    await waitForCount(2);
    assert.deepEqual((await values()).sort(), ['ABC', 'abc']);
    await p.click('#autoFilterAdvanced');
    await search('(');
    await p.wait('document.querySelector("#autoFilterFind").getAttribute("aria-invalid")==="true"');
    assert(await p.evaluate('document.querySelector("#autoFilterApply").disabled'));
    await search('~"^ABC$"');
    await waitForCount(1);
    assert.deepEqual(await values(), ['ABC']);
    assert.equal(await p.evaluate('document.querySelector(".auto-filter-count").textContent'), '2');
    await p.click('#autoFilterSyntax summary');
    await shot('regex');
    await p.click('#autoFilterApply');
    await p.wait('!document.querySelector("#clearFilterBtn").disabled && !!document.querySelector(".grid-cell[data-ref=\\"A2505\\"]")');
    const visible = await p.evaluate('Array.from(document.querySelectorAll(".grid-row[data-row] .grid-cell[data-col=\\"1\\"]"), e => e.dataset.ref)');
    assert(visible.includes('A2503') && visible.includes('A2505') && !visible.includes('A2504'), visible);
    await p.click('#clearFilterBtn');
    await p.wait('document.querySelector("#clearFilterBtn").disabled && !!document.querySelector(".grid-cell[data-ref=\\"A2\\"]")');
    await p.call('Emulation.setDeviceMetricsOverride', { width: 390, height: 580, deviceScaleFactor: 1, mobile: false });
    await pause(300);
    await open('B');
    await p.click('#autoFilterAdvanced');
    await p.click('#autoFilterSyntax summary');
    await p.click('#autoFilterSyntax button');
    await waitForCount(2);
    assert.deepEqual((await values()).sort(), ['上海', '北京'].sort());
    await p.click('#autoFilterSyntax summary');
    await shot('narrow');
    assert(await p.run(() => {
      const panel = document.querySelector('#autoFilterPopover'), r = panel.getBoundingClientRect();
      return r.left >= 0 && r.right <= innerWidth && r.bottom <= innerHeight && panel.scrollWidth <= panel.clientWidth;
    }));
    assert.deepEqual(errors, []);
    assert.equal(hash(), before);
    const result = { result: 'PASS', sourceSHA256: before, visible, sourceUnchanged: true, narrow: '390x580' };
    fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify(result, null, 2) + '\n');
    console.log(result);
  } catch (error) {
    await shot('failed');
    throw error;
  } finally {
    try {
      await harness.close();
    } catch (error) {
      if (!isProfileCleanupError(error, harness.storage)) throw error;
      console.warn('Temporary Chrome profile cleanup deferred:', error.code);
    }
  }
}
main().catch(error => { console.error(error); process.exitCode = 1; });
