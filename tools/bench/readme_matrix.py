"""Render the public benchmark receipts as GitHub Markdown. Times are milliseconds."""
import argparse
import json
import math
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


def compared_value(group, metric, peers, peer_metric=None, *, higher=False):
    text = values(group, metric)
    if len(peers) != 2 or any(item.get("status") != "PASS" for item in (group, *peers)):
        return text
    numbers = [group.get(metric), *(item.get(peer_metric or metric) for item in peers)]
    if any(type(n) not in (int, float) or not math.isfinite(n) for n in numbers):
        return text
    current, excel, wps = (round(n, 2) for n in numbers)
    leads = current > max(excel, wps) if higher else current < min(excel, wps)
    return f"**{text}**" if leads else text


def open_time(case, mode):
    group = case["excellens_" + mode]
    peers = [case[name + "_" + mode] for name in ("office", "wps")]
    count = group.get("loadedRows")
    if count is not None and all(p.get("sheetCount") == 1 and p.get("loadedRows") == count for p in peers):
        return compared_value(group, "fullReadyMs", peers, "openMs")
    return values(group, "fullReadyMs")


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


def render(receipt, official=None):
    current = receipt["matrix"]["cases"]
    version = receipt["version"]
    if official is not None and (official.get("version") != version or official.get("result") != "PASS"):
        raise ValueError("Expected a passing release measurement for ExcelLens " + version)
    assert len(current) == 25
    covered = set()
    headers = ["场景与操作", f"ExcelLens {version}", "Microsoft Excel", "WPS 表格"]

    def performance(case, label, group, metrics, native_group=None, native_metrics=None, *, compare=False):
        covered.add(case)
        measured = current[case][group]
        result = values(measured, *metrics)
        if native_group is None:
            return [label, result, "—", "—"]
        peers = [current[case][name + native_group] for name in ("office", "wps")]
        peer_metrics = native_metrics or metrics
        if compare:
            if len(metrics) != len(peer_metrics):
                raise ValueError("Comparable measurements need corresponding metrics")
            result = " / ".join(compared_value(measured, field, peers, other)
                                for field, other in zip(metrics, peer_metrics))
        return [label, result, *(values(peer, *peer_metrics) for peer in peers)]

    app = current["A1"]["excellens_fullstack_browser"]
    day = receipt["matrix"]["measuredAt"][:10]
    host = receipt["host"]
    hardware = [host["os"], host["cpu"]]
    if host.get("ramBytes"):
        hardware.append(f"{host['ramBytes'] / 2**30:.0f} GiB 内存")
    fixture_count = receipt["sourceIntegrity"]["count"]
    common = [
        performance("F3", "100 万行 CSV，按机构汇总五项指标", "excellens", ["pivotMs"], "", compare=True),
        performance("F2", "50 万行 XLSX，查找末行标记", "excellens", ["searchTailMs"], "", compare=True),
        performance("H1", "10 万行 XLSX，修改并保存副本", "excellens", ["editAndSaveMs"], "", compare=True),
    ]
    parts = ["## 性能对比矩阵",
             "表中用**粗体**标出 ExcelLens 同时优于 Excel 和 WPS 的可比结果。斜线两侧的数值分别比较。",
             table(["常用操作（ms）", *headers[1:]], common),
             f"打开 100 万行 XLSX，从启动服务到首张表建好索引并读回前 50 行，ExcelLens 用了 {fmt(current['C3']['excellens_cold']['processToFullReadyMs'])} ms。空载启动时，服务与浏览器的工作集合计 {fmt(app['combinedWSetMB'])} MiB，其中浏览器占 {fmt(app['browserSumWSetMB'])} MiB。浏览器的共享页可能重复计入。",
             f"测试于 {day} 在同一台机器上完成（{'，'.join(hardware)}），对照软件为 64 位 Microsoft Excel 和 32 位 WPS 表格。展开下列各表可查看全部 25 个场景。常规场景测 3 轮，重负载通常测 1–2 轮。百万行 CSV 查询每轮依次运行三款程序，共测 3 轮。多轮取中位数。时间以 ms 计，内存以 MiB 计。{fixture_count} 份输入的 SHA-256 在测试前后均一致。[逐项数据](validation/{version}/workflow-verification.json) · [测量方法](docs/development/office-wps-performance-matrix.md)"]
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
                        table(["场景","ExcelLens 服务","浏览器","服务与浏览器合计","Excel 主进程","WPS 主进程 / 进程树"],memory),
                        "每轮把服务峰值与浏览器工作集采样值相加，再取中位数。各栏分别取中位数。"))
    rows,extra,memory=[],[],[]
    for key,label in OPEN_CASES.items():
        covered.add(key)
        name = key.split("_")[0]+" "+label
        item=current[key]
        def pair(data, engine, metric):
            return values(data[engine+"_cold"],metric)+" / "+values(data[engine+"_warm"],metric)
        times = " / ".join(open_time(item, mode) for mode in ("cold", "warm"))
        rows.append([name,fmt(item["fileMB"]),times,
                     pair(item,"office","openMs"),pair(item,"wps","openMs")])
        count = values(item["excellens_cold"], "loadedRows")
        expected_rows = {"B4": 2_000_001, "B5": 5_000_001}.get(key)
        if expected_rows is not None and item["excellens_cold"].get("loadedRows") == expected_rows:
            count = compared_value(item["excellens_cold"], "loadedRows",
                                   [item["office_cold"], item["wps_cold"]], higher=True)
        extra.append([name,values(item["excellens_cold"],"firstReadMs","indexMs","processToFullReadyMs"),
                      count,values(item["office_cold"],"loadedRows"),values(item["wps_cold"],"loadedRows")])
        memory.append([name,values(item["excellens_cold"],"peakWSetMB"),values(item["office_cold"],"peakMainWSetMB"),
                       values(item["wps_cold"],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("打开文件、重开和工作集（B1–B5、C1–C4、D1–D2、I1–I4）",
                        "每格依次列出首次打开和重开的耗时。ExcelLens 计时至首张表完成索引并读回数据窗口，Excel 和 WPS 计时至整簿打开调用返回。打开耗时的粗体比较仅限单表且三款软件读取行数相同的文件。",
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
            query_rows.append(performance(key,(key+" "+label+" · " if idx==0 else "")+operation,"excellens",metrics,"",compare=True))
        query_rows.append([key+" 工作集",values(current[key]["excellens"],"peakWSetMB"),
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
            comparable = key == "H1" and metric in ("editAndSaveMs", "totalMs")
            rows.append(performance(key,(key+" "+label+" · " if i==0 else "")+operation,group,[metric],
                                    ng if nm else None,[nm] if nm else None, compare=comparable))
        rows.append([key+" 工作集",values(current[key][group],"peakWSetMB"),
                     values(current[key]["office"+ng],"peakMainWSetMB"),values(current[key]["wps"+ng],"peakMainWSetMB","peakTreeWSetMB")])
    g=current["G1"]
    engines = ("excellens", "office", "wps")
    sums = [f"`{g[engine]['sumText']}`" for engine in engines]
    if g["excellens"].get("exactMatch") is True and all(g[e].get("exactMatch") is False for e in engines[1:]):
        sums[0] = f"**{sums[0]}**"
    parts.append(detail("金额精度、公式、条件格式和副本保存（G1–G3、H1）",table(headers,rows),
                        "G1 的 CSV 含 10 万笔金额，每笔为 `9007199254740993.125`。按源值相加，合计应为 `900719925474099312500`。",
                        table(["核对项", *headers[1:]], [
                            ["首个编号", *(f"`{g[e]['idA2Text']}`" for e in engines)],
                            ["金额合计", *sums]]),
                        "G2 中 ExcelLens 按已保存的公式值重新汇总，Excel 和 WPS 重算整簿。H1 核对了另存副本和依赖公式。各时间项分别取中位数。"))
    if "indexedQueries" in receipt.get("sql", {}):
        queries = receipt["sql"]["indexedQueries"]
        rows = [[label, fmt(queries[key]["rows"]), queries[key]["rounds"], fmt(queries[key]["medianMs"])]
                for key, label in (("count", "统计数据行数"), ("deepPage", "读取最后五行"))]
        parts.append(detail("工作表 SQL 查询", "文件已打开并建好索引，计时包括本机 HTTP 请求与响应。",
                            table(["操作", "CSV 数据行数", "测量轮数", f"ExcelLens {version} 中位数（ms）"], rows)))
    assert covered==set(current)
    if official:
        rows=[[x["format"].upper(),fmt(x["rows"]),fmt(round(x["firstVisibleMs"],1)),fmt(round(x["indexRequestToReadyMs"],1)),
               fmt(round(x["visibleCoverageMs"],1)),fmt(round(x["peakServiceRSSBytes"]/2**20,1))] for x in official["readings"]]
        scroll,search,life=official["scroll"],official["fullSearch"],official["lifecycle"]
        tabs = [[sample["pages"], fmt(sample["serviceRSSBytes"] / 2**20),
                 fmt(sample["browser"]["sumWorkingSetBytes"] / 2**20)] for sample in official["tabs"]]
        first, last = life["baseline"], life["samples"][-1]
        parts.append(detail("正式发行版的浏览器上传与持续滚动",
                            "这一组从浏览器选取并上传文件，计时起点与上面的路径打开不同。",
                            table(["格式","行数","首个可见格","索引请求至就绪","整屏覆盖","服务峰值 MiB"],rows),
                            f"连续滚动 60 秒，平均 {scroll['fps']:.1f} 帧/秒，P95 帧间隔 {scroll['p95FrameMs']:.1f} ms，空帧 {scroll['emptyFrames']} 个。500 万行搜索得到 {search['hits']:,} 条命中。两份百万行台账完成对账用时 {official['reconcile']['elapsedMs']/1000:.2f} 秒。",
                            table(["同时打开的标签页","服务工作集（MiB）","浏览器进程工作集合计（MiB）"], tabs),
                            f"另一组测试连续开关工作簿 {life['rounds']} 轮，每次关闭标签页后释放会话。服务工作集从 {fmt(first['rssBytes'] / 2**20)} MiB 变为 {fmt(last['rssBytes'] / 2**20)} MiB，句柄数从 {first['handles']} 变为 {last['handles']}。[正式性能附件](https://github.com/habacat/ExcelLens/releases/download/v{version}/ExcelLens_{version}_Performance.json)"))
    return "\n\n".join(parts)+"\n"


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("current", type=Path)
    parser.add_argument("--official", type=Path)
    args=parser.parse_args()
    print(render(read(args.current),read(args.official) if args.official else None))
