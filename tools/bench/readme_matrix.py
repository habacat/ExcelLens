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
    parts = ["## 性能基准与对比矩阵",
             "下表展示同机实测结果，**粗体**标出 ExcelLens 同时优于 Microsoft Excel 与 WPS 表格的可比项目，斜线两侧数值分别比较。",
             table(["典型场景（耗时，ms）", *headers[1:]], common),
             f"打开 100 万行 XLSX 文件时，ExcelLens 从进程启动至完成首张工作表索引并读回前 50 行共用时 {fmt(current['C3']['excellens_cold']['processToFullReadyMs'])} ms。空载启动时，后台服务与浏览器内存占用（工作集）合计 {fmt(app['combinedWSetMB'])} MiB，其中浏览器占 {fmt(app['browserSumWSetMB'])} MiB（含多进程共享内存页）。",
             f"基准测试于 {day} 在同一台测试机上完成（{'，'.join(hardware)}），对照版本为 64 位 Microsoft Excel 与 32 位 WPS 表格。展开下方折叠表可查阅全部 25 项场景明细。常规场景测试 3 轮，重负载场景测试 1–2 轮，百万行 CSV 场景每轮依次交替运行三款软件共 3 轮，多轮结果取中位数。耗时单位为 ms，内存单位为 MiB。全部 {fixture_count} 份输入文件的 SHA-256 摘要在测试前后保持一致。[逐项验证数据](validation/{version}/workflow-verification.json) · [测试方法说明](docs/development/office-wps-performance-matrix.md)"]
    rows = [performance("A1","后台服务冷启动","excellens_service",["launchMs"]),
            performance("A1","含浏览器的完整应用启动","excellens_fullstack_browser",["launchAndSessionReadyMs"],"",["launchMs"])]
    memory = []
    for key,label,group,native in (("A1","空载启动","excellens_fullstack_browser",""),
                                   ("E1","100 万行 CSV","excellens_browser","_visible"),
                                   ("E2","50 万行 XLSX","excellens_browser","_visible")):
        if key != "A1":
            rows.append(performance(key,label+"（首次渲染 / 整屏绘制）",group,["firstCellPaintMs","visibleCoverageMs"],native,["openMs"]))
        g = current[key][group]
        memory.append([label, values(g,"servicePeakWSetMB"),values(g,"browserSumWSetMB"),values(g,"combinedWSetMB"),
                       values(current[key]["office"+native],"peakMainWSetMB"),values(current[key]["wps"+native],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("启动耗时、首屏渲染与浏览器内存占用",table(headers,rows),
                        "ExcelLens 的首屏耗时包含本地服务与浏览器冷启动；Microsoft Excel 与 WPS 表格从已打开的主窗口载入文件，计时至打开调用返回。",
                        table(["测试场景","ExcelLens 服务","浏览器","服务与浏览器合计","Excel 主进程","WPS 主进程 / 进程树"],memory),
                        "每轮将服务峰值与浏览器工作集采样相加后取中位数，各列分别统计中位数。"))
    rows,extra,memory=[],[],[]
    for key,label in OPEN_CASES.items():
        covered.add(key)
        name = label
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
    parts.append(detail("文件冷/热打开耗时、行数与内存占用",
                        "每格依次列出首次打开（冷启动）与再次打开（索引复用）的耗时。ExcelLens 计时至首张工作表索引就绪并读回数据窗口，Microsoft Excel 与 WPS 表格计时至整簿打开调用返回。打开耗时的粗体仅用于单表且三款软件读取行数一致的场景。",
                        table(["测试文件","大小（MiB）",*headers[1:]],rows),
                        "下表列出首次打开时各软件载入的行数。ExcelLens 按源坐标索引全部记录，传统桌面软件按已用区域统计；200 万行与 500 万行 CSV 已超过 Microsoft Excel 与 WPS 表格的单表行数上限。",
                        table(["测试文件","首次读取 / 建索引 / 启动至就绪（ms）","ExcelLens 行数","Excel 行数","WPS 行数"],extra),
                        table(["测试文件","ExcelLens 峰值内存","Excel 主进程内存","WPS 主进程 / 进程树内存"],memory)))
    query_rows=[]
    for key,label in (("F1","10 万行 XLSX"),("F2","50 万行 XLSX"),("F3","100 万行 CSV")):
        for idx,(operation,metrics) in enumerate([
            ("末行精准搜索",["searchTailMs"]),("全表扫描搜索",["searchAllMs"]),("随机视口跳转（中位数 / P95）",["randomJumpMedianMs","randomJumpP95Ms"]),
            ("五指标精确透视",["pivotMs"]),("筛选与双列排序",["filterSortMs"])]):
            if operation=="全表扫描搜索" and key!="F1":continue
            query_rows.append(performance(key,(label+" · " if idx==0 else "")+operation,"excellens",metrics,"",compare=True))
        query_rows.append([label+" · 峰值内存（MiB）",values(current[key]["excellens"],"peakWSetMB"),
                           values(current[key]["office"],"peakMainWSetMB"),values(current[key]["wps"],"peakMainWSetMB","peakTreeWSetMB")])
    parts.append(detail("搜索、随机跳转、透视汇总与排序",
                        "三组交互查询均在已打开的工作簿上执行。随机跳转连续读取 16 个视口窗口（每次 25 行 × 3 列）；透视汇总计算金额的和、均值、计数、最小值与最大值；排序按金额降序、编号升序。P95 表示第 95 百分位耗时。",table(headers,query_rows)))
    rows=[]
    quality=(
        ("G1","10 万行高精度求和","excellens","",[("打开并精确求和","elapsedMs","elapsedMs")]),
        ("G2","20 万条公式汇总","excellens_cached_plus_analysis","_full_recalc",[("打开工作簿","fullReadyMs","openMs"),("汇总 / 整簿重算","analysisSummaryMs","recalcMs"),("合计耗时","totalMs","totalMs")]),
        ("G3","20 万行条件格式","excellens","",[("打开并索引","openAndIndexMs","openMs"),("条件统计与着色","condStatsAndEvalMs","displayFormatEvalMs"),("合计耗时","totalMs","totalMs")]),
        ("H1","10 万行双表 XLSX 编辑保存","excellens","",[("打开工作簿","openMs","openMs"),("编辑并保存副本","editAndSaveMs","editAndSaveMs"),("打开至保存合计","totalMs","totalMs"),
         ("HTTP 下载并写盘","httpDownloadMs",None),("其中 HTTP 接收","httpReceiveMs",None),("其中客户端写盘","clientWriteMs",None)]))
    for key,label,group,ng,metrics in quality:
        for i,(operation,metric,nm) in enumerate(metrics):
            comparable = key == "H1" and metric in ("editAndSaveMs", "totalMs")
            rows.append(performance(key,(label+" · " if i==0 else "")+operation,group,[metric],
                                    ng if nm else None,[nm] if nm else None, compare=comparable))
        rows.append([label+" · 峰值内存（MiB）",values(current[key][group],"peakWSetMB"),
                     values(current[key]["office"+ng],"peakMainWSetMB"),values(current[key]["wps"+ng],"peakMainWSetMB","peakTreeWSetMB")])
    g=current["G1"]
    engines = ("excellens", "office", "wps")
    sums = [f"`{g[engine]['sumText']}`" for engine in engines]
    if g["excellens"].get("exactMatch") is True and all(g[e].get("exactMatch") is False for e in engines[1:]):
        sums[0] = f"**{sums[0]}**"
    parts.append(detail("金融精度、公式汇总、条件格式与副本保存",table(headers,rows),
                        "高精度测试 CSV 包含 10 万笔金额，每笔为 `9007199254740993.125`，理论精确合计应为 `900719925474099312500`。",
                        table(["核对项目", *headers[1:]], [
                            ["首个前导零编号", *(f"`{g[e]['idA2Text']}`" for e in engines)],
                            ["精确金额合计", *sums]]),
                        "20 万条公式场景中，ExcelLens 按已保存的公式缓存值重新汇总，Microsoft Excel 与 WPS 表格执行整簿重算；副本保存场景同时验证了另存工作簿与依赖公式完整性。各时间项分别取中位数。"))
    if "indexedQueries" in receipt.get("sql", {}):
        queries = receipt["sql"]["indexedQueries"]
        rows = [[label, fmt(queries[key]["rows"]), queries[key]["rounds"], fmt(queries[key]["medianMs"])]
                for key, label in (("count", "统计全表行数"), ("deepPage", "读取末尾五行"))]
        parts.append(detail("工作表 SQL 索引查询", "在已建好索引的工作簿上执行，计时包含本机 HTTP 往返。",
                            table(["查询操作", "CSV 数据行数", "测量轮数", f"ExcelLens {version} 中位数（ms）"], rows)))
    assert covered==set(current)
    resources = receipt.get("browserResources")
    if resources:
        readings = [("大表滚动后", "scrolled"), ("切至后台 11 秒", "background"),
                    ("浏览 18 张仪表板卡片后", "dashboard"), ("调整窗口后", "resized"),
                    ("关闭工作区后", "closed")]
        rows = [[label, fmt(resources[key]["tileBytes"] / 1024), fmt(resources[key]["canvasPixels"]),
                 fmt(resources[key]["queries"])] for label, key in readings]
        parts.append(detail("后台标签页与仪表板资源回收", "在 15 万行 CSV 中滚动后打开 18 张卡片仪表板。画布像素按实际分配宽高统计，分析查询次数为累计值。",
                            table(["操作阶段", "视口瓦片缓存（KiB）", "仪表板画布像素", "累计分析查询次数"], rows)))
    if official:
        rows=[[x["format"].upper(),fmt(x["rows"]),fmt(round(x["firstVisibleMs"],1)),fmt(round(x["indexRequestToReadyMs"],1)),
               fmt(round(x["visibleCoverageMs"],1)),fmt(round(x["peakServiceRSSBytes"]/2**20,1))] for x in official["readings"]]
        scroll,search,life=official["scroll"],official["fullSearch"],official["lifecycle"]
        tabs = [[sample["pages"], fmt(sample["serviceRSSBytes"] / 2**20),
                 fmt(sample["browser"]["sumWorkingSetBytes"] / 2**20)] for sample in official["tabs"]]
        first, last = life["baseline"], life["samples"][-1]
        parts.append(detail("浏览器文件上传、持续滚动与多标签稳定性",
                            "本组通过浏览器文件选择上传测试，计时起点与本地路径直开不同。",
                            table(["文件格式","行数","首屏可见（ms）","索引就绪（ms）","整屏绘制（ms）","服务峰值内存（MiB）"],rows),
                            f"连续滚动 60 秒平均帧率 {scroll['fps']:.1f} FPS，P95 帧间隔 {scroll['p95FrameMs']:.1f} ms，空帧 {scroll['emptyFrames']} 个；500 万行全文搜索命中 {search['hits']:,} 条；两份百万行台账完成双表对账耗时 {official['reconcile']['elapsedMs']/1000:.2f} 秒。",
                            table(["同时打开标签页数","本地服务内存（MiB）","浏览器进程合计内存（MiB）"], tabs),
                            f"连续开关工作簿 {life['rounds']} 轮（每次关闭标签页并回收会话），服务工作集由 {fmt(first['rssBytes'] / 2**20)} MiB 变化至 {fmt(last['rssBytes'] / 2**20)} MiB，系统句柄数由 {first['handles']} 变化至 {last['handles']}。[完整性能附件](https://github.com/habacat/ExcelLens/releases/download/v{version}/ExcelLens_{version}_Performance.json)"))
    return "\n\n".join(parts)+"\n"


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("current", type=Path)
    parser.add_argument("--official", type=Path)
    args=parser.parse_args()
    print(render(read(args.current),read(args.official) if args.official else None))
