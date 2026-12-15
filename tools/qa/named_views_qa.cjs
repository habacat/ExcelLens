const fs=require('node:fs'),path=require('node:path'),assert=require('node:assert/strict'),{createHash}=require('node:crypto');
const {launch}=require('./browser_harness.cjs'),config=require('./project_config.cjs');
const root=path.resolve(__dirname,'../..'),out=path.join(root,'validation',config.validationVersion(),'private','named-views');fs.mkdirSync(out,{recursive:true});
const file=path.join(out,'只读视图.csv'),rows=['项目,金额,编号'];for(let i=120;i>=1;i--)rows.push(`item${i},9007199254740993.${i%2?'31':'30'},000${String(i).padStart(8,'0')}`);fs.writeFileSync(file,rows.join('\n')+'\n');
const hash=()=>createHash('sha256').update(fs.readFileSync(file)).digest('hex'),before=hash(),report={version:config.version(),result:'FAIL',desktopManualAcceptance:false,checks:[],errors:[]};
let h;
async function monitor(p){await p.run(()=>{window.qaFilterStarts=[];window.qaFilterCancels=[];window.qaViewSaves=[];window.qaHoldFilter=false;window.qaFailResolve=false;window.qaOriginal=fetch.bind(window);window.fetch=async(url,options)=>{const name=String(url);if(name==='/api/named-views/resolve'&&window.qaFailResolve)return new Response(JSON.stringify({error:'模拟来源校验失败'}),{status:409,headers:{'Content-Type':'application/json'}});const response=await window.qaOriginal(url,options);if(name==='/api/filter/start'){window.qaFilterStarts.push({...(await response.clone().json()),request:JSON.parse(options.body)});if(window.qaHoldFilter)return new Promise(resolve=>window.qaReleaseFilter=()=>resolve(response));}if(name==='/api/filter/cancel')window.qaFilterCancels.push(JSON.parse(options.body).id);if(name==='/api/named-views'&&options?.method==='POST')window.qaViewSaves.push({request:JSON.parse(options.body),...(await response.clone().json())});return response;};});}
async function selectView(p,id){await p.run(id=>{const select=document.querySelector('#namedViewList');select.value=id;select.dispatchEvent(new Event('change'));},id);}
async function openViews(p){await p.wait('window.ExcelLensPerformance().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');await p.click('#namedViewOpenBtn');await p.wait('document.querySelector("#namedViewDialog").open&&!document.querySelector("#namedViewSave").disabled');}
async function saveView(p,name){await p.run(name=>document.querySelector('#namedViewName').value=name,name);await p.click('#namedViewSave');await p.wait('document.querySelector("#namedViewStatus").textContent==="已保存到本机"&&!document.querySelector("#namedViewSave").disabled');return(await p.evaluate('window.qaViewSaves.at(-1)')).id;}
async function uncachedOrigin(p,cross,report) {
  // Save a real temporary row override. The named layout deliberately differs
  // from both the persisted worksheet preferences and the target view.
  await p.click('#rowsBtn');
  await p.run(()=>{
    document.querySelector('#rowsRemember').checked=false;
    document.querySelector('#rowsFirst').value=document.querySelector('#rowsLast').value='14';
  });
  await p.click('#rowsHideRange');
  await p.wait('!document.querySelector("#rowsHideRange").disabled&&!document.querySelector("#rowsLayer [data-ref=B14]")&&!!document.querySelector("#rowsLayer [data-ref=B15]")');
  await p.click('#rowsDialog .dialog-close');
  await openViews(p);
  await saveView(p,'乙表原始布局');
  const seed=await p.evaluate('window.qaViewSaves.at(-1)');
  await p.click('#namedViewDialog .dialog-close');
  const prefs=async()=>Promise.all(['/api/layout','/api/view'].map(url=>p.api(url+'?sheet='+encodeURIComponent('来源乙'))));
  const persisted=await prefs();
  const config={...seed.request.config,freeze:{rows:1,cols:1},zoom:115,showStyles:true,showFormulas:true,
    layout:{rows:{12:41},cols:{2:215},columnMode:'show-all',columnVisibility:{3:true},font:'Consolas'}};
  const origin=await p.api('/api/named-views',{...seed.request,name:'乙表临时布局',expectedRevision:seed.store.revision,config});
  await p.run(()=>{
    const old=fetch;
    window.qaRestoreFetch=old;
    window.qaPendingTiles=0;
    window.qaStatsCount=0;
    window.fetch=async(url,opt)=>{
      const u=new URL(url,location.href);
      if(u.pathname==='/api/conditional-stats/start'&&JSON.parse(opt.body).sheet==='来源乙'&&window.qaPendingTiles&&!window.qaFinishStats){
        const response=await old(url,opt);
        window.qaStatsCount++;
        await new Promise(resolve=>{window.qaStatsReady=resolve;});
        return response;
      }
      if(u.pathname==='/api/sheet'&&u.searchParams.get('sheet')==='来源乙'&&!window.qaFinishStats){
        const response=await old(url,opt);
        if(!response.ok)return response;
        window.qaPendingTiles++;
        return Response.json({...await response.json(),conditionalStatsPending:true});
      }
      if(u.pathname==='/api/sheet'&&u.searchParams.get('sheet')==='来源甲'&&u.searchParams.get('filterId')===window.qaFilterStarts.at(-1).jobId){
        window.qaUncached=window.ExcelLensPerformance().cachedSheetViews;
        window.qaStatsReady();
        return Response.json({error:'跨表候选首屏失败'},{status:409});
      }
      if(u.pathname==='/api/cell'&&u.searchParams.get('sheet')==='来源乙'&&window.qaFinishStats){
        const response=await old(url,opt);
        window.qaCellRefreshed=true;
        return response;
      }
      return old(url,opt);
    };
  });
  await openViews(p);await selectView(p,origin.id);await p.click('#namedViewApply');
  await p.wait('!document.querySelector("#namedViewDialog").open&&window.qaPendingTiles>0&&window.ExcelLensPerformance().hasVisibleCoverage');
  await p.run(()=>{const grid=document.querySelector('#grid');grid.scrollTop=155;grid.scrollLeft=55;});
  await p.wait('document.querySelector("#grid").scrollTop>0&&document.querySelector("#grid").scrollLeft>0&&window.ExcelLensPerformance().hasVisibleCoverage');
  await p.wait('window.qaStatsCount===1');
  await p.click('#rowsLayer .grid-cell[data-ref="D13"]');
  await p.run(()=>document.querySelector('#rowsLayer .grid-cell[data-ref="B12"]').dispatchEvent(
    new MouseEvent('click',{shiftKey:true,bubbles:true})));
  await openViews(p);await selectView(p,cross);
  const read=()=>p.run(()=>{
    const el=id=>document.getElementById(id),cell=ref=>document.querySelector(`#rowsLayer .grid-cell[data-ref="${ref}"]`);
    const {width,height}=cell('B12')?.getBoundingClientRect()??{};
    return {sheet:document.querySelector('.sheet-tab.active').textContent,selection:el('nameBox').value,
      top:el('grid').scrollTop,left:el('grid').scrollLeft,width,height,zoom:el('zoomValue').textContent,
      font:el('fontSelect').value,freeze:el('freezeBtnLabel').textContent,
      style:el('formatBtn').getAttribute('aria-pressed'),formula:el('formulaViewBtn').getAttribute('aria-pressed'),
      range:[...document.querySelectorAll('#rowsLayer .range-cell')].map(n=>n.dataset.ref),rangeLabel:el('selectionStatus').textContent,
      hiddenColumn:!cell('C12')&&!!cell('D12'),hiddenRow:!cell('B14')&&!!cell('B15')};
  });
  const before=await read();
  assert.equal(before.selection,'B12');assert.equal(before.zoom,'115%');assert.equal(before.font,'Consolas');
  assert.deepEqual(before.range,['B12','D12','B13','D13']);
  assert(before.hiddenRow&&before.hiddenColumn&&before.width>200&&before.height>35);
  await p.click('#namedViewApply');
  await p.wait('window.qaUncached!==undefined&&document.querySelector("#namedViewStatus").classList.contains("is-error")&&!window.ExcelLensPerformance().sheetLoading&&window.ExcelLensPerformance().hasVisibleCoverage');
  const restoredScreen=await read();
  await p.wait('window.qaStatsCount===2');
  await p.run(()=>{window.qaFinishStats=true;window.qaStatsReady();});
  await p.wait('window.qaCellRefreshed&&!window.ExcelLensPerformance().conditionalStatsRunning&&window.ExcelLensPerformance().hasVisibleCoverage&&!window.ExcelLensPerformance().hasPendingRequest');
  await p.run(()=>new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve))));
  const after=await read();
  report.uncachedRollback={before,restoredScreen,after,cachedViewsAtFailure:await p.evaluate('window.qaUncached'),
    error:await p.evaluate('document.querySelector("#namedViewStatus").textContent')};
  assert.equal(report.uncachedRollback.cachedViewsAtFailure,0);
  assert.deepEqual(restoredScreen,before);
  assert.deepEqual(after,before);
  assert.match(report.uncachedRollback.error,/跨表候选首屏失败/);
  await p.run(()=>{window.fetch=window.qaRestoreFetch;});
  assert.deepEqual(await prefs(),persisted);
  const captured=await saveView(p,'乙表回滚核对');
  const restored=(await p.api('/api/named-views')).store.items.find(v=>v.id===captured);
  assert.deepEqual(restored.config,origin.store.items.find(v=>v.id===origin.id).config);
  await selectView(p,cross);
  report.checks.push('R41 uncached cross-sheet rollback preserves the temporary layout, visibility, scroll and selection without writing preferences');
}
(async()=>{
  try{
    h=await launch({out,errors:report.errors,exe:process.argv[2] ? path.resolve(process.argv[2]) : undefined});const p=h.page;
    await p.file('#fileInput',file);await p.wait('window.ExcelLensPerformance().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');const wb=await p.api('/api/status');assert.equal(wb.version,report.version);
    // Existing layout endpoints prepare real persisted overrides; reload makes
    // the production UI read them before the new view-capture path is tested.
    await p.api('/api/layout',{sheet:wb.sheets[0].name,kind:'col',index:2,size:220});await p.api('/api/layout',{sheet:wb.sheets[0].name,kind:'row',index:2,size:35});
    const origin=await p.evaluate('performance.timeOrigin');await p.call('Page.reload');await p.wait('performance.timeOrigin!=='+origin+'&&window.ExcelLensPerformance?.().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');await monitor(p);
    await openViews(p);const plain=await saveView(p,'全部数据');await p.click('#namedViewDialog .dialog-close');
    await p.click('#freezeBtn');await p.run(()=>{document.querySelector('#freezeRowsInput').value='1';document.querySelector('#freezeColsInput').value='1';});await p.click('#freezeApplyBtn');await p.wait('!document.querySelector("#freezeDialog").open');
    await p.click('#columnsBtn');await p.run(()=>{const target=document.querySelector('#columnTarget');target.value='C';target.dispatchEvent(new Event('input'));});await p.click('#hideSelectedColumnBtn');
    await p.run(()=>{const select=document.querySelector('#fontSelect');select.value='Consolas';select.dispatchEvent(new Event('change'));});await p.click('#zoomInBtn');await p.click('#zoomInBtn');await p.click('#formatBtn');await p.click('#formulaViewBtn');
    await p.click('#advancedFilterBtn');await p.run(()=>{document.querySelector('.filter-column').value='A';document.querySelector('.filter-operator').value='startsWith';document.querySelector('.filter-value').value='item1';});await p.click('#applyFilterBtn');await p.wait('!document.querySelector("#clearFilterBtn").disabled&&document.querySelector("#applyFilterBtn").disabled===false');await p.click('#filterDialog .dialog-close');
    await p.click('#multiSortBtn');assert.equal(await p.evaluate('document.querySelector("#sortHeaderRow").disabled'),true);await p.run(()=>{document.querySelector('#sortHeaderRow').value='3';document.querySelector('.sort-column').value='A';document.querySelector('.sort-mode').value='natural';});await p.click('#sortApply');await p.wait('window.qaFilterStarts.length===2&&document.querySelector("#filterProgressText").textContent.startsWith("筛选完成")&&document.querySelector("#cancelFilterJobBtn").hidden');
    await openViews(p);const monthly=await saveView(p,'月度核对'),saved=(await p.api('/api/named-views')).store.items.find(v=>v.id===monthly);
    assert.equal(saved.query.rules[0].operator,'startsWith');assert.equal(saved.query.rules[0].value,'item1');assert.equal(saved.query.sortKeys[0].mode,'natural');assert.equal(saved.config.layout.cols['2'],220);assert.equal(saved.config.layout.rows['2'],35);assert.equal(saved.config.layout.columnVisibility['3'],true);assert.equal(saved.config.layout.font,'Consolas');assert.equal(saved.config.zoom,110);assert.equal(saved.config.showStyles,false);assert.equal(saved.config.showFormulas,true);assert.deepEqual(saved.config.freeze,{rows:1,cols:1});
    assert.equal(saved.query.headerRow,0);report.checks.push('R36 forced header 3 ignored for headerless filter');const firstFilter=(await p.evaluate('window.qaFilterStarts.at(-1)')).jobId;report.checks.push('the actual UI saves committed predicates and natural sorting together with row heights, column widths, hidden columns, font, zoom, formula view and frozen panes');
    await p.shot(path.join(out,'saved-view.png'));
    const snapshot=()=>p.run(()=>({zoom:document.querySelector('#zoomValue').textContent,font:document.querySelector('#fontSelect').value,freeze:document.querySelector('#freezeBtnLabel')?.textContent,hidden:!document.querySelector('.column-head[data-col="3"]'),formula:document.querySelector('#formulaViewBtn').getAttribute('aria-pressed'),style:document.querySelector('#formatBtn').getAttribute('aria-pressed'),first:document.querySelector('#rowsLayer .grid-cell')?.dataset.ref,filtered:!document.querySelector('#clearFilterBtn').disabled}));
    const beforeFailure=await snapshot();await selectView(p,plain);
    await p.run(()=>{const old=fetch;window.qaSaveFetch=old;window.fetch=async(url,opt)=>{if(String(url).startsWith('/api/sheet?')&&!String(url).includes('filterId=')){window.qaFailedTile=true;return new Response(JSON.stringify({error:'故障注入首屏失败'}),{status:409})}return old(url,opt)}});
    await p.click('#namedViewApply');await p.wait('window.qaFailedTile&&document.querySelector("#namedViewStatus").classList.contains("is-error")');assert.deepEqual(await snapshot(),beforeFailure);await p.run(()=>{window.fetch=window.qaSaveFetch});report.checks.push('R37 failed first screen retained previous layout and data');
    await selectView(p,plain);await p.click('#namedViewApply');await p.wait('!document.querySelector("#namedViewDialog").open&&window.ExcelLensPerformance().hasVisibleCoverage');
    assert.equal(await p.evaluate('document.querySelector("#clearFilterBtn").disabled'),true);assert.equal(await p.evaluate('document.querySelector("#zoomValue").textContent'),'100%');assert.equal(await p.evaluate('document.querySelector("#freezeBtnLabel").textContent'),'冻结');assert.equal(await p.evaluate('document.querySelector("#fontSelect").value'),'');assert.equal(await p.evaluate('document.querySelector("#formulaViewBtn").getAttribute("aria-pressed")'),'false');assert.equal(await p.evaluate('document.querySelector("#formatBtn").getAttribute("aria-pressed")'),'true');assert.equal(await p.evaluate('!!document.querySelector(".column-head[data-col=\\"3\\"]")'),true);
    await openViews(p);await selectView(p,monthly);await p.click('#namedViewApply');await p.wait('!document.querySelector("#namedViewDialog").open&&window.ExcelLensPerformance().hasVisibleCoverage');
    const replay=(await p.evaluate('window.qaFilterStarts.at(-1)')).jobId;assert.notEqual(replay,firstFilter);assert.equal(await p.evaluate('document.querySelector("#zoomValue").textContent'),'110%');assert.equal(await p.evaluate('document.querySelector("#fontSelect").value'),'Consolas');assert.equal(await p.evaluate('document.querySelector("#formulaViewBtn").getAttribute("aria-pressed")'),'true');assert.equal(await p.evaluate('!!document.querySelector(".column-head[data-col=\\"3\\"]")'),false);
    const page=await p.api('/api/sheet?'+new URLSearchParams({sheet:wb.sheets[0].name,filterId:replay,excludeThroughRow:'1',offset:'0',limit:'100',startCol:'1',colCount:'3'})),expected=Array.from({length:120},(_,i)=>i+1).filter(i=>String(i).startsWith('1'));
    assert.equal(page.totalRows,expected.length);assert.deepEqual(page.rows.map(row=>row.cells.find(c=>c.col===1).raw),expected.map(i=>'item'+i));assert.deepEqual(page.rows.map(row=>row.number),expected.map(i=>122-i));
    report.checks.push('applying an unfiltered view restores all data and display controls; reapplying the saved view runs a fresh query whose complete natural row order and source coordinates match the saved rules');
    await openViews(p);await selectView(p,monthly);await p.run(()=>{window.qaHoldFilter=true;window.qaReleaseFilter=null;});await p.click('#namedViewApply');await p.wait('typeof window.qaReleaseFilter==="function"');const late=(await p.evaluate('window.qaFilterStarts.at(-1)')).jobId;await p.click('#namedViewCancel');await p.evaluate('window.qaReleaseFilter();window.qaHoldFilter=false');await p.wait('window.qaFilterCancels.includes('+JSON.stringify(late)+')');
    assert.equal((await p.api('/api/filter/status?id='+replay)).status,'done');assert.equal((await p.api('/api/filter/status?id='+late)).status,'error');assert.equal(await p.evaluate('document.querySelector("#zoomValue").textContent'),'110%');
    await p.evaluate('window.qaFailResolve=true');await p.click('#namedViewApply');await p.wait('document.querySelector("#namedViewStatus").textContent.includes("模拟来源校验失败")');assert.equal((await p.api('/api/filter/status?id='+replay)).status,'done');await p.evaluate('window.qaFailResolve=false');
    report.checks.push('cancelling a late start reclaims its completed server result without replacing the active view; source validation failure also keeps the active filter and layout');
    await p.call('Emulation.setDeviceMetricsOverride',{width:420,height:850,deviceScaleFactor:1,mobile:false});assert.equal(await p.evaluate('document.querySelector("#namedViewDialog").scrollWidth<=document.querySelector("#namedViewDialog").clientWidth+2'),true);await p.shot(path.join(out,'narrow.png'));await p.call('Emulation.setDeviceMetricsOverride',{width:1600,height:1050,deviceScaleFactor:1,mobile:false});
    await selectView(p,monthly);await p.click('#namedViewUpdate');await p.wait('document.querySelector("#namedViewStatus").textContent==="已保存到本机"&&!document.querySelector("#namedViewUpdate").disabled');
    const updated=(await p.api('/api/named-views')).store.items.find(v=>v.id===monthly);assert.deepEqual(updated.config,saved.config);assert.deepEqual(updated.query,saved.query);
    const unsafe='<img src=x onerror="window.qaInjected=1">';await saveView(p,unsafe);assert.equal(await p.evaluate('window.qaInjected'),undefined);assert.equal(await p.evaluate('document.querySelectorAll("#namedViewDialog img").length'),0);
    const again=await p.evaluate('performance.timeOrigin');await p.call('Page.reload');await p.wait('performance.timeOrigin!=='+again+'&&window.ExcelLensPerformance?.().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');await monitor(p);await openViews(p);const catalog=(await p.api('/api/named-views')).store;assert.equal(catalog.items.length,3);assert.equal(await p.evaluate('window.qaFilterStarts.length'),0);
    await selectView(p,catalog.items.find(v=>v.name===unsafe).id);await p.click('#namedViewDelete');await p.wait('document.querySelector("#namedViewStatus").textContent.includes("已删除")');assert.equal((await p.api('/api/named-views')).store.items.length,2);
    report.checks.push('updating keeps the applied query and complete layout; source-like view names render as text; reload retains the catalog without automatically running a saved query; deletion removes only its selected configuration');
    await p.click('#namedViewDialog .dialog-close');
    const text=path.join(out,'字段栏.txt');fs.writeFileSync(text,'编号\t项目\t金额\n0001\t甲\t1\n0002\t乙\t2\n');const textBefore=hashFile(text);
    await p.file('#fileInput',text);await p.wait('document.querySelector("#fileBadge").textContent==="字段栏.txt"&&window.ExcelLensPerformance().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');await p.click('#textHeaderBtn');await p.run(()=>document.querySelector('#textHeaderRow').value='1');await p.click('#textHeaderApply');await p.wait('!document.querySelector("#textHeaderDialog").open&&!!document.querySelector(".table-column-head")');
    await openViews(p);const sticky=await saveView(p,'文本字段栏');await p.click('#namedViewDialog .dialog-close');await p.click('#textHeaderBtn');await p.click('#textHeaderPlain');await p.wait('!document.querySelector("#textHeaderDialog").open&&!document.querySelector(".table-column-head")');
    await openViews(p);await selectView(p,sticky);await p.click('#namedViewApply');await p.wait('!document.querySelector("#namedViewDialog").open&&!!document.querySelector(".table-column-head")');assert((await p.evaluate('document.querySelector(".table-column-head").textContent')).includes('编号'));assert.equal(hashFile(text),textBefore);
    const native=path.join(out,'跨表视图.xlsx');fs.writeFileSync(native,require('./generated_workbook.cjs').workbook([{name:'来源甲',rows:[['编号','金额'],['001',{raw:'9007199254740993.31'}],['002',{raw:'9007199254740993.30'}]]},{name:'来源乙',rows:Array.from({length:90},(_,r)=>Array.from({length:20},(_,c)=>`乙${r+1}-${c+1}`))}]));const nativeBefore=hashFile(native);
    await p.file('#fileInput',native);await p.wait('document.querySelector("#fileBadge").textContent==="跨表视图.xlsx"&&window.ExcelLensPerformance().hasVisibleCoverage&&!window.ExcelLensPerformance().sheetLoading');await p.click('#filterOpenBtn');await p.click('#advancedFilterBtn');await p.run(()=>{document.querySelector('.filter-column').value='B';document.querySelector('.filter-operator').value='gt';document.querySelector('.filter-value').value='9007199254740993.30';});await p.click('#applyFilterBtn');await p.wait('!document.querySelector("#clearFilterBtn").disabled&&document.querySelector("#applyFilterBtn").disabled===false');await p.click('#filterDialog .dialog-close');
    await openViews(p);const cross=await saveView(p,'甲表精确筛选');await p.click('#namedViewDialog .dialog-close');await p.wait('!document.querySelector("#namedViewDialog").open');await p.run(()=>[...document.querySelectorAll('.sheet-tab')].find(tab=>tab.textContent==='来源乙').click());await p.wait('document.querySelector(".sheet-tab.active").textContent==="来源乙"&&!window.ExcelLensPerformance().sheetLoading&&window.ExcelLensPerformance().hasVisibleCoverage');
    await p.click('#rowsLayer .grid-cell[data-ref="B2"]');
    await openViews(p);await selectView(p,cross);
    const beforeCross=await snapshot();
    await p.run(()=>{
      const old=fetch;window.qaSaveFetch=old;
      window.fetch=async(url,opt)=>{
        const u=new URL(url,location.href);
        if(u.pathname==='/api/sheet'&&u.searchParams.get('sheet')==='来源甲'&&u.searchParams.get('filterId')===window.qaFilterStarts.at(-1).jobId){
          window.qaCrossFailed=true;
          return new Response(JSON.stringify({error:'跨表首屏读取失败'}),{status:409});
        }
        return old(url,opt);
      };
    });
    await p.click('#namedViewApply');
    await p.wait('window.qaCrossFailed&&document.querySelector("#namedViewStatus").classList.contains("is-error")&&!window.ExcelLensPerformance().sheetLoading');
    assert.equal(await p.evaluate('document.querySelector(".sheet-tab.active").textContent'),'来源乙');
    assert.equal(await p.evaluate('document.querySelector("#nameBox").value'),'B2');
    assert.deepEqual(await snapshot(),beforeCross);
    await p.run(()=>{window.fetch=window.qaSaveFetch});
    report.checks.push('A failed cross-sheet first screen restores the prior sheet, selected address, layout and rows before retry');
    await p.click('#namedViewDialog .dialog-close');
    await uncachedOrigin(p,cross,report);
    await p.click('#namedViewApply');await p.wait('!document.querySelector("#namedViewDialog").open&&document.querySelector(".sheet-tab.active").textContent==="来源甲"&&window.ExcelLensPerformance().hasVisibleCoverage');
    const nativeReplay=await p.evaluate('window.qaFilterStarts.at(-1).jobId'),nativePage=await p.api('/api/sheet?'+new URLSearchParams({sheet:'来源甲',filterId:nativeReplay,offset:'0',limit:'10',startCol:'1',colCount:'2'}));assert.deepEqual(nativePage.rows.map(row=>row.number),[1,2]);assert.equal(nativePage.rows[1].cells.find(c=>c.col===2).raw,'9007199254740993.31');assert.equal(hashFile(native),nativeBefore);
    report.checks.push('TXT sticky field headers are reconstructed from the actual saved source row; a view applied from another XLSX sheet returns to its bound sheet and preserves exact native numeric comparisons');
    assert.equal(hash(),before);assert.equal(report.errors.length,0);report.sourceSHA256=before;report.sourceUnchanged=true;report.result='PASS';
  }catch(error){report.error=error.stack;process.exitCode=1;if(h){try{report.ui=await h.page.run(()=>({status:document.querySelector('#namedViewStatus')?.textContent,filter:document.querySelector('#filterProgressText')?.textContent,body:document.body.innerText.slice(-2000)}));await h.page.shot(path.join(out,'failure.png'));}catch{}}}
  finally{if(h)await h.close();fs.writeFileSync(path.join(root,'validation',config.validationVersion(),'named-views-browser.json'),JSON.stringify(report,null,2)+'\n');console.log(JSON.stringify(report,null,2));}
})().catch(error=>{console.error(error);process.exitCode=1;});

function hashFile(file){return createHash('sha256').update(fs.readFileSync(file)).digest('hex');}
