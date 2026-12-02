"""Render the public benchmark receipts as GitHub Markdown. Times are milliseconds."""
import argparse
import json
from pathlib import Path


def read(path):
    return json.loads(Path(path).read_bytes())


def fmt(value):
    if isinstance(value, (int, float)):
        return f"{value:,.2f}".rstrip("0").rstrip(".")
    return str(value)


def values(group, *metrics):
    status = group.get("status")
    if status == "TIMEOUT":
        return "超过 300 秒"
    if status == "SKIPPED":
        return "未测"
    if status != "PASS":
        raise ValueError(f"unexpected measurement status {status}")
    if any(metric not in group for metric in metrics):
        return "—"
    return " / ".join(fmt(group[metric]) for metric in metrics)


def table(headers, rows):
    def line(cells):
        return "| " + " | ".join(str(cell) for cell in cells) + " |"
    return "\n".join([line(headers), line(["---"] * len(headers)), *(line(row) for row in rows)])


def detail(title, *parts):
    return f"<details>\n<summary>{title}</summary>\n\n" + "\n\n".join(parts) + "\n\n</details>"


OPEN_CASES = {
    "B1": "CSV 10 万行", "B2": "CSV 50 万行", "B3": "CSV 100 万行",
    "B4": "CSV 200 万行", "B5": "CSV 500 万行", "C1": "XLSX 10 万行",
    "C2": "XLSX 50 万行", "C3": "XLSX 100 万行", "C4": "XLSX 10 万行 × 20 列",
    "D1": "XLSB 10 万行", "D2": "XLSB 50 万行", "I1_real_xlsx_7mb": "企业报表 XLSX，4 表",
    "I2_real_biff8_xls_8mb": "ERP 二进制 XLS", "I3_real_html_xls_45mb": "ERP HTML-XLS",
    "I4_real_xlsm_140mb": "含宏 XLSM，80 表",
}


def render(initial, previous, receipt, official=None):
    baseline = initial["excellensBaseline1230"]
    prior = previous["matrix"]["cases"]
    current = receipt["matrix"]["cases"]
    version, old_version = receipt["version"], previous["version"]
    assert set(current) == set(baseline) == set(prior) and len(current) == 25
    covered = set()
    headers = ["场景与操作", "优化前", old_version, version, "Microsoft Excel", "WPS 表格"]

    def performance(case, label, group, metrics, native_group=None, native_metrics=None):
        covered.add(case)
        row = [label] + [values(data[case][group], *metrics) for data in (baseline, prior, current)]
        if native_group is None:
            return row + ["—", "—"]
        return row + [values(current[case][native + native_group], *(native_metrics or metrics))
                      for native in ("office", "wps")]

    app = current["A1"]["excellens_fullstack_browser"]
    csv = current["F3"]
    day=receipt["matrix"]["measuredAt"][:10]
    parts = ["## 性能对比矩阵",
             f"在这台机器上，100 万行 XLSX 从启动程序到首张表可读用了 **{fmt(current['C3']['excellens_cold']['processToFullReadyMs'])} ms**。已打开的 100 万行 CSV 按机构计算五项指标，ExcelLens 用了 **{fmt(csv['excellens']['pivotMs'])} ms**，Excel 用了 {fmt(csv['office']['pivotMs']/1000)} 秒，WPS 用了 {fmt(csv['wps']['pivotMs']/1000)} 秒。",
             f"完整应用启动时，服务和浏览器的工作集合计 **{fmt(app['combinedWSetMB'])} MiB**，其中浏览器为 **{fmt(app['browserSumWSetMB'])} MiB**。合计按每轮服务峰值加浏览器采样值计算，再取中位数。各栏单独取中位数，浏览器的共享页可能重复计数。",
             f"{day} 同机测量，Windows 10 x64、Core i7-9750H、64 GB 内存。当前版、64 位 Microsoft Excel 和 32 位 WPS 重新运行全部 25 个场景。优化前一列取 1.23.0 原始基线。常规负载 3 轮，重负载通常 1–2 轮。F3 在工程检查结束后将三款应用交替测量 3 轮。多轮取中位数。下表时间单位为 ms，内存单位为 MiB。18 份输入的 SHA-256 均已核对。[逐项数据](validation/{version}/workflow-verification.json) · [上一版](validation/{old_version}/workflow-verification.json) · [测量方法](docs/development/office-wps-performance-matrix.md)"]
    rows = [performance("A1","A1 后台服务启动","excellens_service",["launchMs"]),
            performance("A1","A1 含浏览器的整套应用启动","excellens_fullstack_browser",["launchAndSessionReadyMs"],"",["launchMs"])]
    memory = []
    for key,label,group,native in (("A1","空载","excellens_fullstack_browser",""),
                                   ("E1","100 万行 CSV","excellens_browser","_visible"),
                                   ("E2","50 万行 XLSX","excellens_browser","_visible")):
        if key != "A1":
            rows.append(performance(key,key+" "+label+"，首格 / 整屏",group,["firstCellPaintMs","visibleCoverageMs"],native,["openMs"]))
        g = current[key][group]
        memory.append([key+" "+label, values(g,"servicePeakWSetMB"),values(g,"browserSumWSetMB"),values(g,"combinedWSetMB"),
                       values(current[key]["office"+native],"peakMainWSetMB"),values(current[key]["wps"+native],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("启动、首屏和浏览器内存（A1、E1、E2）",table(headers,rows),
                        "ExcelLens 的首屏计时包含服务和浏览器冷启动。Excel 与 WPS 从已启动的可见窗口打开文件，计时至打开调用返回。",
                        table(["场景","服务","浏览器","合计","Excel 主进程","WPS 主进程 / 进程树"],memory)))
    rows,extra,memory=[],[],[]
    for key,label in OPEN_CASES.items():
        covered.add(key)
        name = key.split("_")[0]+" "+label
        item=current[key]
        def pair(data, engine, metric):
            return values(data[engine+"_cold"],metric)+" / "+values(data[engine+"_warm"],metric)
        rows.append([name,fmt(item["fileMB"]),*(pair(data[key],"excellens","fullReadyMs") for data in (baseline,prior,current)),
                     pair(item,"office","openMs"),pair(item,"wps","openMs")])
        extra.append([name,values(item["excellens_cold"],"firstReadMs","indexMs","processToFullReadyMs"),
                      values(item["excellens_cold"],"loadedRows"),values(item["office_cold"],"loadedRows"),values(item["wps_cold"],"loadedRows")])
        memory.append([name,values(item["excellens_cold"],"peakWSetMB"),values(item["office_cold"],"peakMainWSetMB"),
                       values(item["wps_cold"],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("打开文件、重开和工作集（B1–B5、C1–C4、D1–D2、I1–I4）",
                        "每格为首次打开 / 使用原缓存重开。ExcelLens 计时从服务报告地址到首张表完成索引并读回数据窗口。Excel、WPS 计时至整簿打开调用返回。",
                        table(["文件","MiB",*headers[1:]],rows),
                        "下表列出首次打开时各自记录的行数。ExcelLens 按源坐标建立索引，原生应用报告所用区域，两者在实表上可能不同。B4、B5 的 Excel 和 WPS 都到达单表行数上限。",
                        table(["文件","首读 / 建索引 / 从启动至可读","ExcelLens 行数","Excel 行数","WPS 行数"],extra),
                        table(["文件","ExcelLens 服务","Excel 主进程","WPS 主进程 / 进程树"],memory)))
    query_rows=[]
    for key,label in (("F1","10 万行 XLSX"),("F2","50 万行 XLSX"),("F3","100 万行 CSV")):
        for idx,(operation,metrics) in enumerate([
            ("末行搜索",["searchTailMs"]),("全表搜索",["searchAllMs"]),("随机跳转，中位数 / P95",["randomJumpMedianMs","randomJumpP95Ms"]),
            ("五指标透视",["pivotMs"]),("筛选和双列排序",["filterSortMs"])]):
            if operation=="全表搜索" and key!="F1":continue
            query_rows.append(performance(key,(key+" "+label+" · " if idx==0 else "")+operation,"excellens",metrics,""))
        query_rows.append([key+" 工作集",*[values(data[key]["excellens"],"peakWSetMB") for data in (baseline,prior,current)],
                           values(current[key]["office"],"peakMainWSetMB"),values(current[key]["wps"],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("搜索、跳转、透视和排序（F1–F3）",
                        "三组查询都在已打开的工作簿中执行。随机跳转读取 16 个窗口，每个 25 行 × 3 列。透视计算金额的和、均值、计数、最小值和最大值。排序按金额降序、编号升序。P95 为第 95 百分位。",table(headers,query_rows)))
    rows=[]
    quality=(
        ("G1","10 万行精确求和","excellens","",[("打开并求和","elapsedMs","elapsedMs")]),
        ("G2","20 万条公式","excellens_cached_plus_analysis","_full_recalc",[("打开","fullReadyMs","openMs"),("汇总 / 整簿重算","analysisSummaryMs","recalcMs"),("合计","totalMs","totalMs")]),
        ("G3","20 万行条件格式","excellens","",[("打开","openAndIndexMs","openMs"),("统计及着色","condStatsAndEvalMs","displayFormatEvalMs"),("合计","totalMs","totalMs")]),
        ("H1","10 万行双表 XLSX","excellens","",[("打开","openMs","openMs"),("编辑及磁盘保存","editAndSaveMs","editAndSaveMs"),("含打开至磁盘保存","totalMs","totalMs"),
         ("HTTP 下载并写盘","httpDownloadMs",None),("其中 HTTP 接收","httpReceiveMs",None),("其中客户端写盘","clientWriteMs",None)]))
    for key,label,group,ng,metrics in quality:
        for i,(operation,metric,nm) in enumerate(metrics):
            rows.append(performance(key,(key+" "+label+" · " if i==0 else "")+operation,group,[metric],ng if nm else None,[nm] if nm else None))
        rows.append([key+" 工作集",*[values(data[key][group],"peakWSetMB") for data in (baseline,prior,current)],
                     values(current[key]["office"+ng],"peakMainWSetMB"),values(current[key]["wps"+ng],"peakMainWSetMB","peakTreeWSetMB")])
    g=current["G1"]
    parts.append(detail("金额精度、公式、条件格式和副本保存（G1–G3、H1）",table(headers,rows),
                        f"G1 每行金额为 `9007199254740993.125`。ExcelLens 保留编号的前导零，求和为 `{g['excellens']['sumText']}`。本次 CSV 打开方式下，Excel 的首个编号为 `{g['office']['idA2Text']}`，合计 `{g['office']['sumText']}`。WPS 的首个编号为 `{g['wps']['idA2Text']}`，合计 `{g['wps']['sumText']}`。",
                        "G2 中 ExcelLens 按已保存的公式值重新汇总，Excel 和 WPS 重算整簿。H1 核对了另存副本和依赖公式。各时间项分别取中位数。"))
    assert covered==set(current)
    pairs=receipt.get("pairedRegressions",{})
    if pairs:
        rows=[]
        for item in pairs["metrics"]:
            rows.append([item["name"],fmt(item["before"]),fmt(item["after"]),f"{item['changePct']:+.1f}%"])
        parts.append(detail("上版回退项的交替复测",
                            f"同机交替运行两个版本 {pairs['pairs']} 对。表中取中位数，正值表示用时或工作集增加。",
                            table(["指标",old_version,version,"变化"],rows)))
    if official:
        rows=[[x["format"].upper(),fmt(x["rows"]),fmt(round(x["firstVisibleMs"],1)),fmt(round(x["indexRequestToReadyMs"],1)),
               fmt(round(x["visibleCoverageMs"],1)),fmt(round(x["peakServiceRSSBytes"]/2**20,1))] for x in official["readings"]]
        scroll,search,life=official["scroll"],official["fullSearch"],official["lifecycle"]
        parts.append(detail("正式发行版的浏览器上传与持续滚动",
                            "这一组从浏览器选取并上传文件，计时起点与上面的路径打开不同。",
                            table(["格式","行数","首个可见格","索引请求至就绪","整屏覆盖","服务峰值 MiB"],rows),
                            f"连续滚动 60 秒，平均 {scroll['fps']:.1f} 帧/秒，P95 帧间隔 {scroll['p95FrameMs']:.1f} ms，空帧 {scroll['emptyFrames']} 个。500 万行搜索得到 {search['hits']:,} 条命中。两份百万行台账完成对账用时 {official['reconcile']['elapsedMs']/1000:.2f} 秒。另测了 {max(item['pages'] for item in official['tabs'])} 个标签页和 {life['rounds']} 轮开关回收。[正式性能附件](https://github.com/habacat/ExcelLens/releases/download/v{version}/ExcelLens_{version}_Performance.json)"))
    return "\n\n".join(parts)+"\n"


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("previous", type=Path)
    parser.add_argument("current", type=Path)
    parser.add_argument("--official", type=Path)
    args=parser.parse_args()
    print(render(read(args.baseline),read(args.previous),read(args.current),read(args.official) if args.official else None))
