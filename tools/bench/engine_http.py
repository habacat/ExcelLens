"""Measure the real loopback upload, query jobs and filtered read in fresh uiprobe processes."""

import argparse
from decimal import Decimal
import hashlib
import http.client
from io import BytesIO
import json
import math
import os
from pathlib import Path
import re
import socket
import statistics
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode, urlsplit
from zipfile import ZipFile

from fixtures import NS, PKG, REL, TYPES, member


def ledger(rows):
    data = bytearray(b"id,group,batch,amount,memo\r\n")
    for i in range(rows):
        memo = "审计" if i == rows - 1 else '费用报销,Ledger ""entry""'
        record = f'{i:08},Group{i % 4},Batch{i // 4 % 2},9007199254740993.125,"{memo}"\r\n'
        data.extend(record.encode())
    return bytes(data)


def xlsx_ledger(rows):
    """The same ledger, with native number cells and leading-zero text IDs."""
    def text_cell(col, row, value):
        return f'<c r="{col}{row}" t="inlineStr"><is><t>{value}</t></is></c>'

    output = BytesIO()
    with ZipFile(output, "w") as archive:
        parts = {
            "[Content_Types].xml": f'<Types xmlns="{TYPES}"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>',
            "_rels/.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="book" Type="{REL}/officeDocument" Target="xl/workbook.xml"/></Relationships>',
            "xl/workbook.xml": f'<workbook xmlns="{NS}" xmlns:r="{REL}"><sheets><sheet name="Ledger" sheetId="1" r:id="s1"/></sheets></workbook>',
            "xl/_rels/workbook.xml.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="s1" Type="{REL}/worksheet" Target="worksheets/sheet1.xml"/></Relationships>',
        }
        for name, xml in parts.items():
            archive.writestr(member(name), xml.encode())
        with archive.open(member("xl/worksheets/sheet1.xml"), "w") as sheet:
            headers = "".join(text_cell(col, 1, title) for col, title in zip("ABCDE", ("id", "group", "batch", "amount", "memo")))
            sheet.write(f'<worksheet xmlns="{NS}"><dimension ref="A1:E{rows+1}"/><sheetData><row r="1">{headers}</row>'.encode())
            for i in range(rows):
                r = i + 2
                memo = "审计" if i == rows - 1 else '费用报销,Ledger "entry"'
                cells = (text_cell("A", r, f"{i:08}") + text_cell("B", r, f"Group{i % 4}") +
                         text_cell("C", r, f"Batch{i // 4 % 2}") + f'<c r="D{r}"><v>9007199254740993.125</v></c>' +
                         text_cell("E", r, memo))
                sheet.write(f'<row r="{r}">{cells}</row>'.encode())
            sheet.write(b'</sheetData></worksheet>')
    return output.getvalue()


def check_aggregates(job, sheet, rows):
    measures = ["sum", "average", "min", "max", "count", "distinct"]
    query = {"source": "wb:" + sheet, "headerRow": 1, "rows": ["C2"], "columns": ["C3"],
             "metrics": [{"field": "C4", "aggregate": op} for op in measures], "precision": 3}
    result = job("analysis/query", query)["result"]
    if result["included"] != rows or result["columnKeys"] != ["Batch0", "Batch1"]:
        raise ValueError("incorrect cross-tab dimensions")
    amount = Decimal("9007199254740993.125")

    def check(cells, count):
        expected = [amount * count, amount, amount, amount, Decimal(count), Decimal(1)]
        if [Decimal(cell["exact"]) for cell in cells] != expected or any(cell["count"] != count for cell in cells):
            raise ValueError("incorrect exact aggregate or count")

    check(result["metricGrand"], rows)
    for total in result["metricColumnTotals"]:
        check(total, rows // 2)
    if {tuple(row["keys"]) for row in result["rows"]} != {(f"Group{i}",) for i in range(4)}:
        raise ValueError("incorrect cross-tab groups")
    for row in result["rows"]:
        check(row["metricTotals"], rows // 4)
        if len(row["metricValues"]) != 2:
            raise ValueError("missing cross-tab bucket")
        for bucket in row["metricValues"]:
            check(bucket, rows // 8)


class _NoDelayHTTPConnection(http.client.HTTPConnection):
    def connect(self):
        super().connect()
        if self.sock is not None:
            self.sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)


def parse_poll_ms(value):
    num = float(value)
    if not math.isfinite(num) or num < 0:
        raise argparse.ArgumentTypeError("must be a non-negative finite number")
    return int(num) if num.is_integer() else num


def measure(probe, source, rows, root, aggregate=False, source_format="csv", wait=True, poll_ms=1):
    hidden = getattr(subprocess, "CREATE_NO_WINDOW", 0)
    with subprocess.Popen([str(probe), "-duration", "4m", "-storage", root], stdout=subprocess.PIPE,
                          creationflags=hidden, env=dict(os.environ, GOMAXPROCS="4")) as child:
        conn = None
        try:
            base = json.loads(child.stdout.readline())["url"].rstrip("/")
            parsed = urlsplit(base)
            if parsed.hostname != "127.0.0.1" or parsed.port is None:
                raise RuntimeError("expected a loopback probe")
            host, port = parsed.hostname, parsed.port
            base_path = parsed.path.rstrip("/")
            conn = _NoDelayHTTPConnection(host, port, timeout=120)

            def request_bytes(method, route, body=None, headers=None):
                nonlocal conn
                path = base_path + route
                req_headers = {"Connection": "keep-alive"}
                if headers:
                    req_headers.update(headers)
                max_attempts = 2 if method.upper() == "GET" else 1
                for attempt in range(max_attempts):
                    try:
                        conn.request(method, path, body=body, headers=req_headers)
                        response = conn.getresponse()
                        payload = response.read()
                    except (http.client.RemoteDisconnected, http.client.BadStatusLine,
                            http.client.CannotSendRequest, http.client.ResponseNotReady,
                            BrokenPipeError, ConnectionResetError):
                        conn.close()
                        conn = _NoDelayHTTPConnection(host, port, timeout=120)
                        if attempt + 1 < max_attempts:
                            continue
                        raise
                    if response.will_close:
                        conn.close()
                        conn = _NoDelayHTTPConnection(host, port, timeout=120)
                    if response.status < 200 or response.status >= 300:
                        detail = payload.decode("utf-8", errors="replace")
                        raise RuntimeError(f"HTTP {response.status} on {method} {path}: {detail}")
                    return payload

            index_html = request_bytes("GET", "/").decode("utf-8")
            token = re.search(r'<meta name="app-token" content="([a-z0-9]+)"', index_html)[1]

            def api(route, data=None, content_type="application/json"):
                if isinstance(data, dict):
                    data = json.dumps(data).encode("utf-8")
                headers = {"X-ExcelLens-Token": token, "Content-Type": content_type}
                if route == "/api/open":
                    headers["X-ExcelLens-Prewarm"] = "1"
                method = "GET" if data is None else "POST"
                return json.loads(request_bytes(method, route, body=data, headers=headers))

            def job(kind, payload):
                started = api(f"/api/{kind}/start", payload)
                if started.get("ready"):
                    return started
                params = {"id": started["jobId"]}
                if wait:
                    params["wait"] = "1"
                route = f"/api/{kind}/status?" + urlencode(params)
                deadline = time.monotonic() + 120
                while time.monotonic() < deadline:
                    poll_start = time.monotonic()
                    status = api(route)
                    if status["status"] == "done":
                        return status
                    if status["status"] in ("cancelled", "error"):
                        raise RuntimeError(status.get("error", status["status"]))
                    if poll_ms > 0 and (not wait or (time.monotonic() - poll_start) < 0.02):
                        time.sleep(poll_ms / 1000.0)
                raise TimeoutError(kind)

            boundary = "excellens-ledger-benchmark"
            upload = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="ledger.{source_format}"\r\n\r\n'.encode()
                      + source + f'\r\n--{boundary}--\r\n'.encode())
            start = time.perf_counter()
            book = api("/api/open", upload, "multipart/form-data; boundary=" + boundary)
            sheet = book["sheets"][0]["name"]
            request = {"sheet": sheet, "workbookKey": book["workbookKey"]}
            job("index", {"sheet": sheet})
            indexed = time.perf_counter()
            found = job("search", dict(request, query="审计", scope="current", mode="value"))
            if [hit["ref"] for hit in found["matches"]] != [f"E{rows + 1}"]:
                raise ValueError("incorrect search hits")
            searched = time.perf_counter()
            ends = []
            for group in (1, 2):
                rules = [{"column": 2, "operator": "equals", "value": f"group{group}"},
                         {"column": 3, "operator": "in", "values": ["BATCH1"]}]
                result = job("filter", dict(request, rules=rules, headerRow=1))
                if result["matchedRows"] != rows // 8 + 1:
                    raise ValueError("incorrect filter count")
                for offset, index in ((1, 4 + group), (rows // 8, rows - 4 + group)):
                    page = api("/api/sheet?" + urlencode(dict(request, filterId=result["filterId"],
                                                              offset=offset, limit=1, col=1, cols=5)))
                    row, = page["rows"]
                    if (row["number"], row["cells"][0]["raw"], row["cells"][3]["raw"]) != (
                            index + 2, f"{index:08}", "9007199254740993.125"):
                        raise ValueError("incorrect filtered source values")
                ends.append(time.perf_counter())
            extra = {}
            if aggregate:
                check_aggregates(job, sheet, rows)
                finished = time.perf_counter()
                extra = {"aggregateMs": (finished - ends[1]) * 1000, "includingAggregateMs": (finished - start) * 1000}
            command = [sys.executable, str(Path(__file__).with_name("metrics.py")), str(child.pid), root]
            meter = subprocess.run(command, input='{"action":"sample"}\n', capture_output=True, text=True,
                                   check=True, timeout=15, creationflags=hidden)
            peak = json.loads(meter.stdout.splitlines()[-1])["current"]["processPeakRSSBytes"]
            return dict(totalMs=(ends[1]-start)*1000, openIndexMs=(indexed-start)*1000,
                        searchMs=(searched-indexed)*1000, coldFilterReadMs=(ends[0]-searched)*1000,
                        warmFilterReadMs=(ends[1]-ends[0])*1000, processPeakRSSBytes=peak, **extra)
        finally:
            if conn is not None:
                conn.close()
            child.terminate()
            child.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("before", type=Path)
    parser.add_argument("after", type=Path)
    parser.add_argument("--rows", type=int, default=100000)
    parser.add_argument("--pairs", type=int, default=8)
    parser.add_argument("--format", choices=("csv", "xlsx"), default="csv")
    parser.add_argument("--aggregate", action="store_true", help="also check six exact measures across all ledger groups and totals")
    wait_group = parser.add_mutually_exclusive_group()
    wait_group.add_argument("--wait", dest="wait", action="store_true",
                            help="use long-poll status waiting (&wait=1) matching browser UI (default)")
    wait_group.add_argument("--no-wait", dest="wait", action="store_false",
                            help="poll job status without &wait=1")
    parser.set_defaults(wait=True)
    parser.add_argument("--poll-ms", type=parse_poll_ms, default=1,
                        help="fallback sleep in milliseconds between non-blocking status polls (default: 1)")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    if args.rows < 8 or args.rows % 8 or args.pairs < 1:
        parser.error("use a positive multiple of eight rows and at least one pair")
    if args.format == "xlsx" and args.rows >= 1048576:
        parser.error("XLSX data and header must fit on one sheet")
    source = xlsx_ledger(args.rows) if args.format == "xlsx" else ledger(args.rows)
    probes = {"before": args.before.resolve(), "after": args.after.resolve()}
    report = {"format": args.format, "rows": args.rows, "sourceBytes": len(source), "sourceSHA256": hashlib.sha256(source).hexdigest(),
              "probeSHA256": {k: hashlib.sha256(v.read_bytes()).hexdigest() for k, v in probes.items()},
              "GOMAXPROCS": 4, "wait": args.wait, "pollMs": args.poll_ms, "keepAlive": True, "pairs": []}
    if args.aggregate:
        report["aggregate"] = {"groups": 4, "columns": 2, "metrics": ["sum", "average", "min", "max", "count", "distinct"]}
    for i in range(args.pairs):
        order = ["before", "after"] if i % 2 == 0 else ["after", "before"]
        pair = {"order": order}
        for key in order:
            with tempfile.TemporaryDirectory(prefix="excellens-ui-qa-") as root:
                pair[key] = measure(probes[key], source, args.rows, root, args.aggregate, args.format,
                                    wait=args.wait, poll_ms=args.poll_ms)
        report["pairs"].append(pair)
    summary = {}
    for metric in report["pairs"][0]["before"]:
        values = [(p["before"][metric], p["after"][metric]) for p in report["pairs"]]
        ratios = [a/b for b, a in values]
        summary[metric] = dict(medianBefore=statistics.median(v[0] for v in values),
                               medianAfter=statistics.median(v[1] for v in values),
                               medianPairedChangePct=round((statistics.median(ratios)-1)*100, 2),
                               lowerPairs=sum(r < 1 for r in ratios))
    report["summary"] = summary
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(summary), flush=True)


if __name__ == "__main__":
    main()
