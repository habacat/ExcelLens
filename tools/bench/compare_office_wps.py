#!/usr/bin/env python3
"""
Comprehensive performance benchmark comparing ExcelLens, Microsoft Office Excel,
and WPS Office Spreadsheets (WPS-Excel) on Windows.

Methodology:
- Every Open / Reopen / Edit / Stress scenario runs in a fresh isolated process
  so PeakWorkingSetSize (Win32 GetProcessMemoryInfo) has zero cross-scenario
  contamination.
- Office Excel (Excel.Application) and WPS Excel (Ket.Application) run inside
  isolated worker subprocesses with hard wall-clock timeouts and automatic
  spawned process-tree cleanup.
- ExcelLens runs the real production server (`uiprobe.exe`, built with identical
  CGO_ENABLED=0 Go flags) via `-launch-file` (local disk open, zero upload copy)
  and isolated storage directories. For Group E (Full-Stack E2E), ExcelLens
  also launches real headless Chromium via CDP alongside Visible=True Office/WPS.
- All input files have their SHA-256 verified before and after the run.
- Results are saved incrementally after every single scenario.
"""

import argparse
import ctypes
from ctypes import wintypes
from decimal import Decimal
import gc
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import urlencode, urlsplit, parse_qs
from urllib.request import build_opener, ProxyHandler, Request
import uuid
import xml.etree.ElementTree as ET
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

import psutil

ROOT = Path(__file__).resolve().parents[2]
VERSION = re.search(r'const Version = "([0-9.]+)"', (ROOT / "internal/buildinfo/version.go").read_text("utf-8")).group(1)
DEFAULT_WORK = ROOT / "validation" / VERSION / "private" / "office-wps-bench"
NS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
PKG = "http://schemas.openxmlformats.org/package/2006/relationships"
TYPES = "http://schemas.openxmlformats.org/package/2006/content-types"

# ---------------------------------------------------------------------------
# Win32 / Process Memory Helpers
# ---------------------------------------------------------------------------

if os.name == "nt":
    _user32 = ctypes.WinDLL("user32", use_last_error=True)
    _kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    _psapi = ctypes.WinDLL("psapi", use_last_error=True)
    _SIZE_T = ctypes.c_size_t

    class _PMC_EX(ctypes.Structure):
        _fields_ = [
            ("cb", wintypes.DWORD),
            ("PageFaultCount", wintypes.DWORD),
            ("PeakWorkingSetSize", _SIZE_T),
            ("WorkingSetSize", _SIZE_T),
            ("QuotaPeakPagedPoolUsage", _SIZE_T),
            ("QuotaPagedPoolUsage", _SIZE_T),
            ("QuotaPeakNonPagedPoolUsage", _SIZE_T),
            ("QuotaNonPagedPoolUsage", _SIZE_T),
            ("PagefileUsage", _SIZE_T),
            ("PeakPagefileUsage", _SIZE_T),
            ("PrivateUsage", _SIZE_T),
        ]

    _kernel32.OpenProcess.restype = wintypes.HANDLE

    def hwnd_to_pid(hwnd):
        pid = wintypes.DWORD(0)
        _user32.GetWindowThreadProcessId(wintypes.HWND(hwnd), ctypes.byref(pid))
        return pid.value

    def get_proc_mem(pid):
        """Return dict(wset, peak_wset, private, peak_pagefile, handles) for pid."""
        h = _kernel32.OpenProcess(0x0410, False, int(pid))
        if not h:
            return None
        try:
            info = _PMC_EX()
            info.cb = ctypes.sizeof(info)
            handles = wintypes.DWORD(0)
            ok_m = _psapi.GetProcessMemoryInfo(wintypes.HANDLE(h), ctypes.byref(info), info.cb)
            ok_h = _kernel32.GetProcessHandleCount(wintypes.HANDLE(h), ctypes.byref(handles))
            if not ok_m:
                return None
            return {
                "wset": int(info.WorkingSetSize),
                "peak_wset": int(info.PeakWorkingSetSize),
                "private": int(info.PrivateUsage),
                "peak_pagefile": int(info.PeakPagefileUsage),
                "handles": int(handles.value) if ok_h else 0,
            }
        finally:
            _kernel32.CloseHandle(wintypes.HANDLE(h))
else:
    def hwnd_to_pid(hwnd):
        return None

    def get_proc_mem(pid):
        return None


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def median_or_none(vals):
    clean = [v for v in vals if v is not None]
    return round(statistics.median(clean), 2) if clean else None


def mb(num_bytes):
    if num_bytes is None:
        return None
    return round(num_bytes / (1024 * 1024), 2)


def snapshot_target_pids():
    targets = {"excel.exe", "et.exe", "wps.exe"}
    out = set()
    for p in psutil.process_iter(["name"]):
        try:
            if (p.info["name"] or "").lower() in targets:
                out.add(p.pid)
        except Exception:
            pass
    return out


def owned_com_process(app, baseline):
    hwnd = getattr(app, "Hwnd", 0)
    pid = hwnd_to_pid(hwnd) if hwnd else None
    if not pid or pid in baseline:
        raise RuntimeError("COM did not provide an isolated application process")
    return psutil.Process(pid)


def stop_owned_process(proc):
    if proc is None:
        return
    try:
        if proc.is_running():
            children = proc.children(recursive=True)
            for child in reversed(children):
                try:
                    child.kill()
                except psutil.NoSuchProcess:
                    pass
            proc.kill()
            _, alive = psutil.wait_procs([proc, *children], timeout=10)
            if alive:
                raise RuntimeError("isolated Office process did not exit")
    except psutil.NoSuchProcess:
        pass


class ProcessTreeSampler:
    """Sample the identified COM instance and its descendants every 100 ms."""

    def __init__(self):
        self.process = None
        self.stop_event = threading.Event()
        self.peak_tree_wset = 0
        self.peak_tree_private = 0
        self.peak_main_wset = 0
        self.peak_main_private = 0
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self):
        self._thread.start()

    def sample_once(self):
        if self.process is None or not self.process.is_running():
            return
        main_pid = self.process.pid
        cur_pids = {main_pid}
        cur_pids.update(child.pid for child in self.process.children(recursive=True))
        tree_wset = 0
        tree_priv = 0
        for pid in cur_pids:
            m = get_proc_mem(pid)
            if not m:
                continue
            tree_wset += m["wset"]
            tree_priv += m["private"]
            if pid == main_pid:
                self.peak_main_wset = max(self.peak_main_wset, m["peak_wset"])
                self.peak_main_private = max(self.peak_main_private, m["private"])
        self.peak_tree_wset = max(self.peak_tree_wset, tree_wset, self.peak_main_wset)
        self.peak_tree_private = max(self.peak_tree_private, tree_priv, self.peak_main_private)

    def _run(self):
        while not self.stop_event.wait(0.1):
            try:
                self.sample_once()
            except Exception:
                pass

    def stop(self):
        self.stop_event.set()
        if self._thread.is_alive():
            self._thread.join(timeout=2)
        try:
            self.sample_once()
        except Exception:
            pass


# ---------------------------------------------------------------------------
# Deterministic Fixture Generators
# ---------------------------------------------------------------------------

def _zip_info(name):
    zi = ZipInfo(name, (2020, 1, 1, 0, 0, 0))
    zi.compress_type = ZIP_DEFLATED
    return zi


def gen_csv_ledger(path: Path, data_rows: int, tail_marker: bool = True):
    """Generate deterministic CSV with header + data_rows rows (total = data_rows + 1)."""
    if path.exists():
        return
    tmp = path.with_suffix(path.suffix + ".tmp")
    with tmp.open("wb") as f:
        f.write(b"id,amount,office\n")
        for first in range(1, data_rows + 1, 8192):
            last = min(first + 8192, data_rows + 1)
            lines = []
            for i in range(first, last):
                if tail_marker and i == data_rows:
                    off = "AUDIT-TAIL-END"
                else:
                    off = f"office-{i % 100:02d}"
                lines.append(f"{i:016d},{i % 997}.25,{off}\n".encode())
            f.writelines(lines)
    tmp.replace(path)


def gen_csv_bigdec(path: Path, data_rows: int):
    """Generate deterministic CSV with >15-digit exact decimal & leading-zero IDs."""
    if path.exists():
        return
    tmp = path.with_suffix(path.suffix + ".tmp")
    with tmp.open("wb") as f:
        f.write(b"id,group,batch,amount,memo\n")
        for first in range(1, data_rows + 1, 8192):
            last = min(first + 8192, data_rows + 1)
            f.writelines(
                f"{i:016d},Group{(i - 1) % 4},Batch{((i - 1) // 4) % 2},9007199254740993.125,LedgerEntry\n".encode()
                for i in range(first, last)
            )
    tmp.replace(path)


def gen_xlsx_ledger(path: Path, data_rows: int):
    """Generate deterministic 2-sheet XLSX (header + data_rows rows, cross-sheet formula, merge, freeze)."""
    if path.exists():
        return
    total_rows = data_rows + 1
    tmp = path.with_suffix(path.suffix + ".tmp")
    header = lambda col, text: f'<c r="{col}1" t="inlineStr"><is><t>{text}</t></is></c>'
    with ZipFile(tmp, "w", ZIP_DEFLATED) as z:
        parts = {
            "[Content_Types].xml": (
                f'<Types xmlns="{TYPES}">'
                '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                '<Default Extension="xml" ContentType="application/xml"/>'
                '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
                '<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>'
                '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '<Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '</Types>'
            ),
            "_rels/.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="book" Type="{REL}/officeDocument" Target="xl/workbook.xml"/></Relationships>',
            "xl/workbook.xml": (
                f'<workbook xmlns="{NS}" xmlns:r="{REL}">'
                '<sheets><sheet name="Ledger" sheetId="1" r:id="s1"/><sheet name="Summary" sheetId="2" r:id="s2"/></sheets>'
                '<definedNames><definedName name="AuditAmounts">Ledger!$B$2:$B$100</definedName></definedNames>'
                '</workbook>'
            ),
            "xl/_rels/workbook.xml.rels": (
                f'<Relationships xmlns="{PKG}">'
                f'<Relationship Id="s1" Type="{REL}/worksheet" Target="worksheets/sheet1.xml"/>'
                f'<Relationship Id="s2" Type="{REL}/worksheet" Target="worksheets/sheet2.xml"/>'
                f'<Relationship Id="styles" Type="{REL}/styles" Target="styles.xml"/>'
                '</Relationships>'
            ),
            "xl/styles.xml": (
                f'<styleSheet xmlns="{NS}">'
                '<fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>'
                '<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>'
                '<borders count="1"><border/></borders>'
                '<cellStyleXfs count="1"><xf/></cellStyleXfs>'
                '<cellXfs count="2"><xf xfId="0"/><xf xfId="0" numFmtId="4" applyNumberFormat="1"/></cellXfs>'
                '</styleSheet>'
            ),
            "xl/worksheets/sheet2.xml": f'<worksheet xmlns="{NS}"><sheetData><row r="1"><c r="A1"><f>Ledger!B3+1</f><v>3.25</v></c></row></sheetData></worksheet>',
        }
        for name, text in parts.items():
            z.writestr(_zip_info(name), text.encode())
        with z.open(_zip_info("xl/worksheets/sheet1.xml"), "w") as sheet:
            sheet.write((
                f'<worksheet xmlns="{NS}"><dimension ref="A1:E{total_rows}"/>'
                '<sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" state="frozen"/></sheetView></sheetViews>'
                '<cols><col min="1" max="1" width="24" customWidth="1"/></cols>'
                '<sheetData><row r="1">'
                + header("A", "id") + header("B", "amount") + header("C", "office") + header("D", "notes")
                + "</row>"
            ).encode())
            for first in range(2, total_rows + 1, 4096):
                last = min(first + 4096, total_rows + 1)
                chunks = []
                for r in range(first, last):
                    idx = r - 1
                    off = "AUDIT-TAIL-END" if idx == data_rows else f"office-{idx % 100:02d}"
                    chunks.append(
                        f'<row r="{r}">'
                        f'<c r="A{r}" t="inlineStr"><is><t>{idx:016d}</t></is></c>'
                        f'<c r="B{r}" s="1"><v>{idx % 997}.25</v></c>'
                        f'<c r="C{r}" t="inlineStr"><is><t>{off}</t></is></c>'
                        f'</row>'
                    )
                sheet.write("".join(chunks).encode())
            sheet.write(b'</sheetData><mergeCells count="1"><mergeCell ref="D1:E1"/></mergeCells></worksheet>')
    tmp.replace(path)


def gen_xlsx_wide(path: Path, data_rows: int = 100000):
    """Generate 100,000 rows x 20 cols (= 2,000,000 cells) enterprise ledger XLSX."""
    if path.exists():
        return
    total_rows = data_rows + 1
    tmp = path.with_suffix(path.suffix + ".tmp")
    cols = [
        "id", "txn_date", "region", "branch", "dept",
        "category", "product", "currency", "qty", "unit_price",
        "amount", "tax", "net_amount", "status", "risk_flag",
        "auditor", "quarter", "cost_center", "account_code", "remarks",
    ]
    col_letters = [chr(ord("A") + i) for i in range(20)]
    regions = ["North", "South", "East", "West", "Central"]
    depts = ["Finance", "Audit", "Sales", "Ops", "Risk", "IT", "Legal", "HR"]
    cats = ["Hardware", "Software", "Services", "Travel", "Marketing", "Cloud"]
    statuses = ["Posted", "Approved", "Settled", "Reviewed"]
    with ZipFile(tmp, "w", ZIP_DEFLATED) as z:
        parts = {
            "[Content_Types].xml": (
                f'<Types xmlns="{TYPES}">'
                '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                '<Default Extension="xml" ContentType="application/xml"/>'
                '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
                '<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>'
                '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '</Types>'
            ),
            "_rels/.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="book" Type="{REL}/officeDocument" Target="xl/workbook.xml"/></Relationships>',
            "xl/workbook.xml": f'<workbook xmlns="{NS}" xmlns:r="{REL}"><sheets><sheet name="WideLedger" sheetId="1" r:id="s1"/></sheets></workbook>',
            "xl/_rels/workbook.xml.rels": (
                f'<Relationships xmlns="{PKG}">'
                f'<Relationship Id="s1" Type="{REL}/worksheet" Target="worksheets/sheet1.xml"/>'
                f'<Relationship Id="styles" Type="{REL}/styles" Target="styles.xml"/>'
                '</Relationships>'
            ),
            "xl/styles.xml": (
                f'<styleSheet xmlns="{NS}">'
                '<fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>'
                '<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>'
                '<borders count="1"><border/></borders>'
                '<cellStyleXfs count="1"><xf/></cellStyleXfs>'
                '<cellXfs count="2"><xf xfId="0"/><xf xfId="0" numFmtId="4" applyNumberFormat="1"/></cellXfs>'
                '</styleSheet>'
            ),
        }
        for name, text in parts.items():
            z.writestr(_zip_info(name), text.encode())
        with z.open(_zip_info("xl/worksheets/sheet1.xml"), "w") as sheet:
            hdr = "".join(
                f'<c r="{col_letters[j]}1" t="inlineStr"><is><t>{c}</t></is></c>'
                for j, c in enumerate(cols)
            )
            sheet.write((
                f'<worksheet xmlns="{NS}"><dimension ref="A1:T{total_rows}"/>'
                f'<sheetData><row r="1">{hdr}</row>'
            ).encode())
            for first in range(2, total_rows + 1, 2048):
                last = min(first + 2048, total_rows + 1)
                chunks = []
                for r in range(first, last):
                    i = r - 1
                    qty = (i % 25) + 1
                    up = (i % 400) + 10.5
                    amt = round(qty * up, 2)
                    tax = round(amt * 0.13, 2)
                    net = round(amt + tax, 2)
                    month = (i % 12) + 1
                    day = (i % 28) + 1
                    qtr = f"2026Q{((month - 1) // 3) + 1}"
                    chunks.append(
                        f'<row r="{r}">'
                        f'<c r="A{r}" t="inlineStr"><is><t>TXN-{i:010d}</t></is></c>'
                        f'<c r="B{r}" t="inlineStr"><is><t>2026-{month:02d}-{day:02d}</t></is></c>'
                        f'<c r="C{r}" t="inlineStr"><is><t>{regions[i % 5]}</t></is></c>'
                        f'<c r="D{r}" t="inlineStr"><is><t>BR-{i % 50:03d}</t></is></c>'
                        f'<c r="E{r}" t="inlineStr"><is><t>{depts[i % 8]}</t></is></c>'
                        f'<c r="F{r}" t="inlineStr"><is><t>{cats[i % 6]}</t></is></c>'
                        f'<c r="G{r}" t="inlineStr"><is><t>SKU-{i % 200:04d}</t></is></c>'
                        f'<c r="H{r}" t="inlineStr"><is><t>CNY</t></is></c>'
                        f'<c r="I{r}"><v>{qty}</v></c>'
                        f'<c r="J{r}" s="1"><v>{up}</v></c>'
                        f'<c r="K{r}" s="1"><v>{amt}</v></c>'
                        f'<c r="L{r}" s="1"><v>{tax}</v></c>'
                        f'<c r="M{r}" s="1"><v>{net}</v></c>'
                        f'<c r="N{r}" t="inlineStr"><is><t>{statuses[i % 4]}</t></is></c>'
                        f'<c r="O{r}" t="inlineStr"><is><t>{"HIGH" if amt > 5000 else "OK"}</t></is></c>'
                        f'<c r="P{r}" t="inlineStr"><is><t>AUD-{i % 20:02d}</t></is></c>'
                        f'<c r="Q{r}" t="inlineStr"><is><t>{qtr}</t></is></c>'
                        f'<c r="R{r}" t="inlineStr"><is><t>CC-{i % 100:03d}</t></is></c>'
                        f'<c r="S{r}" t="inlineStr"><is><t>6601{(i % 90) + 10:02d}</t></is></c>'
                        f'<c r="T{r}" t="inlineStr"><is><t>Monthly ledger record batch {i % 1000}</t></is></c>'
                        f'</row>'
                    )
                sheet.write("".join(chunks).encode())
            sheet.write(b"</sheetData></worksheet>")
    tmp.replace(path)


def gen_xlsx_formulas(path: Path, data_rows: int = 100000):
    """Generate 100,000-row XLSX with 200,000 row formulas + 300 Summary SUMIF/COUNTIF/AVERAGEIF formulas."""
    if path.exists():
        return
    total_rows = data_rows + 1
    tmp = path.with_suffix(path.suffix + ".tmp")
    with ZipFile(tmp, "w", ZIP_DEFLATED) as z:
        parts = {
            "[Content_Types].xml": (
                f'<Types xmlns="{TYPES}">'
                '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                '<Default Extension="xml" ContentType="application/xml"/>'
                '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
                '<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>'
                '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '<Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '</Types>'
            ),
            "_rels/.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="book" Type="{REL}/officeDocument" Target="xl/workbook.xml"/></Relationships>',
            "xl/workbook.xml": (
                f'<workbook xmlns="{NS}" xmlns:r="{REL}">'
                '<sheets><sheet name="Data" sheetId="1" r:id="s1"/><sheet name="Summary" sheetId="2" r:id="s2"/></sheets>'
                '</workbook>'
            ),
            "xl/_rels/workbook.xml.rels": (
                f'<Relationships xmlns="{PKG}">'
                f'<Relationship Id="s1" Type="{REL}/worksheet" Target="worksheets/sheet1.xml"/>'
                f'<Relationship Id="s2" Type="{REL}/worksheet" Target="worksheets/sheet2.xml"/>'
                f'<Relationship Id="styles" Type="{REL}/styles" Target="styles.xml"/>'
                '</Relationships>'
            ),
            "xl/styles.xml": (
                f'<styleSheet xmlns="{NS}">'
                '<fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>'
                '<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>'
                '<borders count="1"><border/></borders>'
                '<cellStyleXfs count="1"><xf/></cellStyleXfs>'
                '<cellXfs count="2"><xf xfId="0"/><xf xfId="0" numFmtId="4" applyNumberFormat="1"/></cellXfs>'
                '</styleSheet>'
            ),
        }
        for name, text in parts.items():
            z.writestr(_zip_info(name), text.encode())

        # Sheet 1: Data with 200,000 live formulas + cached values
        office_sums = [0.0] * 100
        office_cnts = [0] * 100
        with z.open(_zip_info("xl/worksheets/sheet1.xml"), "w") as sheet:
            sheet.write((
                f'<worksheet xmlns="{NS}"><dimension ref="A1:E{total_rows}"/>'
                '<sheetData><row r="1">'
                '<c r="A1" t="inlineStr"><is><t>id</t></is></c>'
                '<c r="B1" t="inlineStr"><is><t>amount</t></is></c>'
                '<c r="C1" t="inlineStr"><is><t>office</t></is></c>'
                '<c r="D1" t="inlineStr"><is><t>with_tax</t></is></c>'
                '<c r="E1" t="inlineStr"><is><t>tier</t></is></c>'
                '</row>'
            ).encode())
            for first in range(2, total_rows + 1, 4096):
                last = min(first + 4096, total_rows + 1)
                chunks = []
                for r in range(first, last):
                    i = r - 1
                    amt = (i % 997) + 0.25
                    taxed = round(amt * 1.13, 2)
                    tier = "High" if amt >= 500 else "Low"
                    oi = i % 100
                    office_sums[oi] += amt
                    office_cnts[oi] += 1
                    chunks.append(
                        f'<row r="{r}">'
                        f'<c r="A{r}" t="inlineStr"><is><t>{i:016d}</t></is></c>'
                        f'<c r="B{r}" s="1"><v>{amt}</v></c>'
                        f'<c r="C{r}" t="inlineStr"><is><t>office-{oi:02d}</t></is></c>'
                        f'<c r="D{r}" s="1"><f>ROUND(B{r}*1.13,2)</f><v>{taxed}</v></c>'
                        f'<c r="E{r}" t="str"><f>IF(B{r}&gt;=500,"High","Low")</f><v>{tier}</v></c>'
                        f'</row>'
                    )
                sheet.write("".join(chunks).encode())
            sheet.write(b"</sheetData></worksheet>")

        # Sheet 2: Summary with 100 * 3 = 300 full-range SUMIF/COUNTIF/AVERAGEIF formulas
        with z.open(_zip_info("xl/worksheets/sheet2.xml"), "w") as s2:
            s2.write((
                f'<worksheet xmlns="{NS}"><dimension ref="A1:D101"/>'
                '<sheetData><row r="1">'
                '<c r="A1" t="inlineStr"><is><t>office</t></is></c>'
                '<c r="B1" t="inlineStr"><is><t>sum_amt</t></is></c>'
                '<c r="C1" t="inlineStr"><is><t>cnt_amt</t></is></c>'
                '<c r="D1" t="inlineStr"><is><t>avg_amt</t></is></c>'
                '</row>'
            ).encode())
            rows2 = []
            for oi in range(100):
                r = oi + 2
                sv = round(office_sums[oi], 2)
                cv = office_cnts[oi]
                av = round(sv / cv, 6) if cv else 0
                rows2.append(
                    f'<row r="{r}">'
                    f'<c r="A{r}" t="inlineStr"><is><t>office-{oi:02d}</t></is></c>'
                    f'<c r="B{r}" s="1"><f>SUMIF(Data!$C$2:$C${total_rows},A{r},Data!$B$2:$B${total_rows})</f><v>{sv}</v></c>'
                    f'<c r="C{r}"><f>COUNTIF(Data!$C$2:$C${total_rows},A{r})</f><v>{cv}</v></c>'
                    f'<c r="D{r}" s="1"><f>AVERAGEIF(Data!$C$2:$C${total_rows},A{r},Data!$B$2:$B${total_rows})</f><v>{av}</v></c>'
                    f'</row>'
                )
            s2.write("".join(rows2).encode())
            s2.write(b"</sheetData></worksheet>")
    tmp.replace(path)


def gen_xlsx_condfmt(path: Path, data_rows: int = 200000, distinct_keys: int = 10000):
    """Generate 200,000-row XLSX with COUNTIF, SUMIF, and cellIs conditional formatting rules."""
    if path.exists():
        return
    total_rows = data_rows + 1
    per_key = data_rows // distinct_keys
    tmp = path.with_suffix(path.suffix + ".tmp")
    with ZipFile(tmp, "w", ZIP_DEFLATED) as z:
        parts = {
            "[Content_Types].xml": (
                f'<Types xmlns="{TYPES}">'
                '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                '<Default Extension="xml" ContentType="application/xml"/>'
                '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
                '<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>'
                '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
                '</Types>'
            ),
            "_rels/.rels": f'<Relationships xmlns="{PKG}"><Relationship Id="book" Type="{REL}/officeDocument" Target="xl/workbook.xml"/></Relationships>',
            "xl/workbook.xml": f'<workbook xmlns="{NS}" xmlns:r="{REL}"><sheets><sheet name="CondLedger" sheetId="1" r:id="s1"/></sheets></workbook>',
            "xl/_rels/workbook.xml.rels": (
                f'<Relationships xmlns="{PKG}">'
                f'<Relationship Id="s1" Type="{REL}/worksheet" Target="worksheets/sheet1.xml"/>'
                f'<Relationship Id="styles" Type="{REL}/styles" Target="styles.xml"/>'
                '</Relationships>'
            ),
            "xl/styles.xml": (
                f'<styleSheet xmlns="{NS}">'
                '<fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>'
                '<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>'
                '<borders count="1"><border/></borders>'
                '<cellStyleXfs count="1"><xf/></cellStyleXfs>'
                '<cellXfs count="1"><xf xfId="0"/></cellXfs>'
                '<dxfs count="3">'
                '<dxf><fill><patternFill patternType="solid"><bgColor rgb="FFFFE0B2"/></patternFill></fill></dxf>'
                '<dxf><fill><patternFill patternType="solid"><bgColor rgb="FFC8E6C9"/></patternFill></fill></dxf>'
                '<dxf><fill><patternFill patternType="solid"><bgColor rgb="FFBBDEFB"/></patternFill></fill></dxf>'
                '</dxfs>'
                '</styleSheet>'
            ),
        }
        for name, text in parts.items():
            z.writestr(_zip_info(name), text.encode())
        with z.open(_zip_info("xl/worksheets/sheet1.xml"), "w") as sheet:
            sheet.write((
                f'<worksheet xmlns="{NS}"><dimension ref="A1:C{total_rows}"/>'
                '<sheetData><row r="1">'
                '<c r="A1" t="inlineStr"><is><t>key</t></is></c>'
                '<c r="B1" t="inlineStr"><is><t>group</t></is></c>'
                '<c r="C1" t="inlineStr"><is><t>amount</t></is></c>'
                '</row>'
            ).encode())
            for first in range(2, total_rows + 1, 4096):
                last = min(first + 4096, total_rows + 1)
                chunks = []
                for r in range(first, last):
                    i = r - 2
                    k = i % distinct_keys
                    chunks.append(
                        f'<row r="{r}">'
                        f'<c r="A{r}" t="inlineStr"><is><t>K{k:06d}</t></is></c>'
                        f'<c r="B{r}" t="inlineStr"><is><t>G{i % 2}</t></is></c>'
                        f'<c r="C{r}"><v>2</v></c>'
                        f'</row>'
                    )
                sheet.write("".join(chunks).encode())
            sheet.write((
                '</sheetData>'
                f'<conditionalFormatting sqref="A2:A{total_rows}">'
                f'<cfRule type="expression" dxfId="0" priority="1"><formula>COUNTIF($A:$A,$A2)={per_key}</formula></cfRule>'
                '</conditionalFormatting>'
                f'<conditionalFormatting sqref="B2:B{total_rows}">'
                f'<cfRule type="expression" dxfId="1" priority="2"><formula>SUMIF($A:$A,$A2,$C:$C)={per_key * 2}</formula></cfRule>'
                '</conditionalFormatting>'
                f'<conditionalFormatting sqref="C2:C{total_rows}">'
                '<cfRule type="cellIs" dxfId="2" priority="3" operator="greaterThan"><formula>1</formula></cfRule>'
                '</conditionalFormatting>'
                '</worksheet>'
            ).encode())
    tmp.replace(path)


def gen_xlsb_from_xlsx(xlsx_path: Path, xlsb_path: Path):
    """Use installed Office Excel once to convert our deterministic XLSX to genuine BIFF12 XLSB."""
    if xlsb_path.exists():
        return
    from win32com.client import DispatchEx
    before = snapshot_target_pids()
    app = DispatchEx("Excel.Application")
    owner = owned_com_process(app, before)
    try:
        app.Visible = False
        app.DisplayAlerts = False
        app.ScreenUpdating = False
        app.EnableEvents = False
        app.AutomationSecurity = 3
        wb = app.Workbooks.Open(str(xlsx_path.resolve()), UpdateLinks=0, ReadOnly=True)
        tmp_out = xlsb_path.with_suffix(".tmp.xlsb")
        if tmp_out.exists():
            tmp_out.unlink()
        wb.SaveAs(str(tmp_out.resolve()), FileFormat=50)  # xlExcel12 (.xlsb)
        wb.Close(False)
        tmp_out.replace(xlsb_path)
    finally:
        try:
            app.Quit()
        except Exception:
            pass
        del app
        gc.collect()
        time.sleep(1.0)
        stop_owned_process(owner)


# ---------------------------------------------------------------------------
# COM Worker (runs in isolated subprocess for Office Excel or WPS Excel)
# ---------------------------------------------------------------------------

def _com_last_row(ws, col=1):
    """Accurate last non-empty row even when the sheet is full up to 1,048,576."""
    max_r = ws.Rows.Count
    if ws.Cells(max_r, col).Value is not None:
        return int(max_r)
    r = int(ws.Cells(max_r, col).End(-4162).Row)  # xlUp
    if r == 1 and ws.Cells(1, col).Value is None:
        return 0
    return r


def _com_worker(payload: dict) -> dict:
    from win32com.client import DispatchEx

    progid = payload["progid"]
    task = payload["task"]
    visible = bool(payload.get("visible", False))
    before = snapshot_target_pids()
    sampler = ProcessTreeSampler()
    app = None
    out = {"status": "PASS", "task": task, "progid": progid}

    try:
        t_start = time.perf_counter()
        app = DispatchEx(progid)
        launch_ms = (time.perf_counter() - t_start) * 1000
        sampler.process = owned_com_process(app, before)
        print("WORKER_OWNER:" + json.dumps([sampler.process.pid, sampler.process.create_time()]), flush=True)
        sampler.start()

        for attr, val in [
            ("Visible", visible),
            ("DisplayAlerts", False),
            ("ScreenUpdating", visible),
            ("EnableEvents", False),
            ("AskToUpdateLinks", False),
        ]:
            try:
                setattr(app, attr, val)
            except Exception:
                pass
        try:
            app.AutomationSecurity = 3  # msoAutomationSecurityForceDisable
        except Exception:
            pass
        if visible:
            time.sleep(0.25)

        out["appName"] = str(getattr(app, "Name", ""))
        out["appVersion"] = str(getattr(app, "Version", ""))
        out["appBuild"] = str(getattr(app, "Build", ""))
        out["launchMs"] = round(launch_ms, 2)
        try:
            out["exePath"] = sampler.process.exe()
        except psutil.Error:
            pass

        if task == "cold_start_idle":
            _ = app.Workbooks.Count
            time.sleep(0.3)
            sampler.sample_once()

        elif task == "open_only":
            fpath = str(Path(payload["file"]).resolve())
            t0 = time.perf_counter()
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=True, IgnoreReadOnlyRecommended=True)
            if wb is None or not hasattr(wb, "Worksheets"):
                time.sleep(0.1)
                wb = app.ActiveWorkbook
            ws = wb.Worksheets(1)
            a1 = ws.Range("A1").Text
            a2_val = ws.Range("A2").Value
            a2_text = ws.Range("A2").Text
            open_ms = (time.perf_counter() - t0) * 1000
            last_row = _com_last_row(ws, 1)
            used_rows = int(ws.UsedRange.Rows.Count)
            used_cols = int(ws.UsedRange.Columns.Count)
            sheet_count = int(wb.Worksheets.Count)
            sampler.sample_once()
            out.update({
                "openMs": round(open_ms, 2),
                "loadedRows": last_row,
                "usedRows": used_rows,
                "usedCols": used_cols,
                "sheetCount": sheet_count,
                "sheetMaxRows": int(ws.Rows.Count),
                "a1Text": str(a1),
                "a2ValueRepr": repr(a2_val),
                "a2Text": str(a2_text),
            })
            wb.Close(False)

        elif task == "query_suite":
            fpath = str(Path(payload["file"]).resolve())
            ops = payload["ops"]
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=True, IgnoreReadOnlyRecommended=True)
            if wb is None or not hasattr(wb, "Worksheets"):
                time.sleep(0.1)
                wb = app.ActiveWorkbook
            ws = wb.Worksheets(1)
            last_row = _com_last_row(ws, 1)
            out["loadedRows"] = last_row

            def _read_top_visible(limit=5):
                top_rows = []
                start_r = 2
                step = 10000
                while len(top_rows) < limit and start_r <= last_row:
                    end_r = min(last_row, start_r + step - 1)
                    try:
                        vis = ws.Range(ws.Cells(start_r, 1), ws.Cells(end_r, 3)).SpecialCells(12)
                        area_count = int(vis.Areas.Count)
                        for idx in range(1, area_count + 1):
                            area = vis.Areas(idx)
                            rc = int(area.Rows.Count)
                            vals = area.Value
                            if rc == 1 and not isinstance(vals[0], tuple):
                                vals = (vals,)
                            for row_t in vals:
                                top_rows.append([str(x) for x in row_t])
                                if len(top_rows) >= limit:
                                    return top_rows
                    except Exception:
                        pass
                    start_r = end_r + 1
                return top_rows

            if "search_tail" in ops:
                target = ops["search_tail"]
                t0 = time.perf_counter()
                found = ws.Columns(3).Find(What=target, LookIn=-4163, LookAt=1)
                dt = (time.perf_counter() - t0) * 1000
                out["searchTailMs"] = round(dt, 2)
                out["searchTailAddress"] = str(found.Address) if found else None

            if "search_all" in ops:
                # Native C++ engine match isolation (CountIf + AutoFilter + top-5 visible hits)
                # avoids Python-to-COM per-hit FindNext RPC marshaling distortion.
                target = ops["search_all"]
                col_rng = ws.Range(ws.Cells(2, 3), ws.Cells(last_row, 3))
                tbl_rng = ws.Range(ws.Cells(1, 1), ws.Cells(last_row, 3))
                t0 = time.perf_counter()
                hits = int(app.WorksheetFunction.CountIf(col_rng, target))
                tbl_rng.AutoFilter(Field=3, Criteria1=target)
                sample_hits = _read_top_visible(5)
                dt = (time.perf_counter() - t0) * 1000
                try:
                    ws.AutoFilterMode = False
                except Exception:
                    pass
                out["searchAllMs"] = round(dt, 2)
                out["searchAllHits"] = hits
                out["searchAllTop5"] = sample_hits

            if "random_jump" in ops:
                # 16 scattered 25-row x 3-col reads
                samples = []
                checksum = 0
                for idx in range(16):
                    r0 = ((idx * 31337) % max(1, last_row - 30)) + 2
                    t0 = time.perf_counter()
                    vals = ws.Range(ws.Cells(r0, 1), ws.Cells(r0 + 24, 3)).Value
                    samples.append((time.perf_counter() - t0) * 1000)
                    if vals:
                        checksum += len(vals)
                samples_sorted = sorted(samples)
                out["randomJumpMedianMs"] = round(statistics.median(samples_sorted), 3)
                out["randomJumpP95Ms"] = round(samples_sorted[min(len(samples_sorted) - 1, 15)], 3)
                out["randomJumpRowsRead"] = checksum

            if "pivot" in ops:
                rng = ws.Range(ws.Cells(1, 1), ws.Cells(last_row, 3))
                t0 = time.perf_counter()
                ws_piv = wb.Worksheets.Add()
                pc = wb.PivotCaches().Create(SourceType=1, SourceData=rng)
                pt = pc.CreatePivotTable(TableDestination=ws_piv.Range("A3"), TableName="BenchPivot")
                pt.PivotFields("office").Orientation = 1
                for fname, func in [
                    ("SumAmt", -4157),
                    ("AvgAmt", -4106),
                    ("CntAmt", -4112),
                    ("MinAmt", -4139),
                    ("MaxAmt", -4136),
                ]:
                    pt.AddDataField(pt.PivotFields("amount"), fname, func)
                # Read back grand total row to verify calculation completed
                piv_tbl = pt.TableRange2
                piv_rows = int(piv_tbl.Rows.Count)
                grand_vals = piv_tbl.Rows(piv_rows).Value
                dt = (time.perf_counter() - t0) * 1000
                out["pivotMs"] = round(dt, 2)
                out["pivotRows"] = piv_rows
                out["pivotGrand"] = repr(grand_vals)
                ws_piv.Delete()

            if "filter_sort" in ops:
                rng = ws.Range(ws.Cells(1, 1), ws.Cells(last_row, 3))
                t0 = time.perf_counter()
                rng.AutoFilter(Field=3, Criteria1="office-42")
                ws.Sort.SortFields.Clear()
                ws.Sort.SortFields.Add(
                    Key=ws.Range(ws.Cells(2, 2), ws.Cells(last_row, 2)),
                    SortOn=0, Order=2, DataOption=0,
                )
                ws.Sort.SortFields.Add(
                    Key=ws.Range(ws.Cells(2, 1), ws.Cells(last_row, 1)),
                    SortOn=0, Order=1, DataOption=0,
                )
                ws.Sort.SetRange(rng)
                ws.Sort.Header = 1
                ws.Sort.Apply()
                matched = int(app.WorksheetFunction.Subtotal(103, ws.Range(ws.Cells(2, 1), ws.Cells(last_row, 1))))
                top_rows = _read_top_visible(5)
                dt = (time.perf_counter() - t0) * 1000
                out["filterSortMs"] = round(dt, 2)
                out["filterSortMatched"] = matched
                out["filterSortTop5"] = top_rows

            sampler.sample_once()
            wb.Close(False)

        elif task == "precision_bigdec":
            fpath = str(Path(payload["file"]).resolve())
            t0 = time.perf_counter()
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=True, IgnoreReadOnlyRecommended=True)
            ws = wb.Worksheets(1)
            last_row = _com_last_row(ws, 1)
            a2_text = str(ws.Range("A2").Text)
            d2_text = str(ws.Range("D2").Text)
            d2_val = ws.Range("D2").Value
            ws.Range("G1").Formula = f"=SUM(D2:D{last_row})"
            ws.Range("G1").NumberFormat = "0.000"
            ws.Range("G1").Calculate()
            sum_val = ws.Range("G1").Value
            sum_text = str(ws.Range("G1").Text)
            dt = (time.perf_counter() - t0) * 1000
            sampler.sample_once()
            out.update({
                "elapsedMs": round(dt, 2),
                "loadedRows": last_row,
                "idA2Text": a2_text,
                "leadingZeroPreserved": a2_text == "0000000000000001",
                "amountD2Text": d2_text,
                "amountD2Val": repr(d2_val),
                "sumValRepr": repr(sum_val),
                "sumText": sum_text,
                "exactExpectedSum": "900719925474099312500.000",
                "exactMatch": sum_text == "900719925474099312500.000",
            })
            wb.Close(False)

        elif task == "formula_recalc":
            fpath = str(Path(payload["file"]).resolve())
            t0 = time.perf_counter()
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=True, IgnoreReadOnlyRecommended=True)
            open_ms = (time.perf_counter() - t0) * 1000
            t1 = time.perf_counter()
            app.CalculateFullRebuild()
            recalc_ms = (time.perf_counter() - t1) * 1000
            ws_sum = wb.Worksheets("Summary")
            b2 = ws_sum.Range("B2").Value
            c2 = ws_sum.Range("C2").Value
            d2 = ws_sum.Range("D2").Value
            sampler.sample_once()
            out.update({
                "openMs": round(open_ms, 2),
                "recalcMs": round(recalc_ms, 2),
                "totalMs": round(open_ms + recalc_ms, 2),
                "summaryRow2": [b2, c2, d2],
            })
            wb.Close(False)

        elif task == "condfmt_open":
            fpath = str(Path(payload["file"]).resolve())
            t0 = time.perf_counter()
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=True, IgnoreReadOnlyRecommended=True)
            ws = wb.Worksheets(1)
            # Trigger reading DisplayFormat on top & bottom viewport rows (forces conditional format eval!)
            open_ms = (time.perf_counter() - t0) * 1000
            t1 = time.perf_counter()
            colors = []
            for r in (2, 10, 50000, 100000, 199999):
                try:
                    c_a = int(ws.Cells(r, 1).DisplayFormat.Interior.Color)
                    c_b = int(ws.Cells(r, 2).DisplayFormat.Interior.Color)
                    colors.append((r, c_a, c_b))
                except Exception as e:
                    colors.append((r, f"err:{e}"))
            eval_ms = (time.perf_counter() - t1) * 1000
            sampler.sample_once()
            out.update({
                "openMs": round(open_ms, 2),
                "displayFormatEvalMs": round(eval_ms, 2),
                "totalMs": round(open_ms + eval_ms, 2),
                "sampleColors": colors,
            })
            wb.Close(False)

        elif task == "edit_save":
            fpath = str(Path(payload["file"]).resolve())
            out_path = Path(payload["outFile"]).resolve()
            if out_path.exists():
                out_path.unlink()
            t0 = time.perf_counter()
            wb = app.Workbooks.Open(fpath, UpdateLinks=0, ReadOnly=False, IgnoreReadOnlyRecommended=True)
            open_ms = (time.perf_counter() - t0) * 1000
            ws = wb.Worksheets(1)
            t1 = time.perf_counter()
            ws.Range("B3").Value = 4242.5
            wb.SaveAs(str(out_path), FileFormat=51)  # xlOpenXMLWorkbook
            save_ms = (time.perf_counter() - t1) * 1000
            summary_a1 = wb.Worksheets(2).Range("A1").Value
            wb.Close(False)
            sampler.sample_once()
            out.update({
                "openMs": round(open_ms, 2),
                "editAndSaveMs": round(save_ms, 2),
                "totalMs": round(open_ms + save_ms, 2),
                "outBytes": out_path.stat().st_size if out_path.exists() else 0,
                "summaryA1AfterEdit": summary_a1,
            })

        else:
            raise ValueError(f"Unknown task: {task}")

    except Exception as e:
        out["status"] = "ERROR"
        out["error"] = f"{type(e).__name__}: {e}"
    finally:
        sampler.stop()
        out["peakMainWSetBytes"] = sampler.peak_main_wset
        out["peakTreeWSetBytes"] = sampler.peak_tree_wset
        out["peakMainPrivateBytes"] = sampler.peak_main_private
        out["peakTreePrivateBytes"] = sampler.peak_tree_private
        out["peakMainWSetMB"] = mb(sampler.peak_main_wset)
        out["peakTreeWSetMB"] = mb(sampler.peak_tree_wset)
        if app is not None and sampler.process is not None:
            try:
                app.Quit()
            except Exception:
                pass
            del app
        gc.collect()
        time.sleep(1.0)
        stop_owned_process(sampler.process)
    return out


def run_com_isolated(progid: str, task: str, timeout_s: int = 180, isolated_copy=False, **kwargs) -> dict:
    if kwargs.get("file") and not isolated_copy:
        with tempfile.TemporaryDirectory(prefix="el_com_copy_") as temp:
            source = Path(kwargs["file"])
            target = Path(temp) / source.name
            shutil.copy2(source, target)
            return run_com_worker(progid, task, timeout_s, dict(kwargs, file=str(target)))
    return run_com_worker(progid, task, timeout_s, kwargs)


def run_com_worker(progid, task, timeout_s, kwargs):
    """Spawn a clean isolated Python worker for one Office/WPS COM measurement."""
    payload = {"progid": progid, "task": task, **kwargs}
    cmd = [sys.executable, str(Path(__file__).resolve()), "--worker-json", json.dumps(payload)]
    t0 = time.perf_counter()
    # A timed-out subprocess on Windows may return no partial pipe output.
    # Keep the flushed ownership marker independently of the worker's lifetime.
    with tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as output:
        try:
            proc = subprocess.run(
                cmd, stdout=output, stderr=subprocess.PIPE, text=True, encoding="utf-8",
                errors="replace", timeout=timeout_s,
                env=dict(os.environ, PYTHONIOENCODING="utf-8"),
                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
            )
        except subprocess.TimeoutExpired:
            output.seek(0)
            for line in output:
                if line.startswith("WORKER_OWNER:"):
                    pid, created = json.loads(line[len("WORKER_OWNER:"):])
                    try:
                        process = psutil.Process(pid)
                        if process.create_time() == created:
                            stop_owned_process(process)
                    except psutil.NoSuchProcess:
                        pass
            return {"status":"TIMEOUT", "timeoutSeconds":timeout_s, "error":f"Timed out after {timeout_s}s",
                    "wallMs":round((time.perf_counter()-t0)*1000,2)}
        output.seek(0)
        for line in output:
            if line.startswith("WORKER_JSON:"):
                return json.loads(line[len("WORKER_JSON:"):])
        return {"status":"ERROR", "error":f"Worker exited {proc.returncode}: {proc.stderr[-500:]}",
                "wallMs":round((time.perf_counter()-t0)*1000,2)}


# ---------------------------------------------------------------------------
# ExcelLens HTTP Client & Isolated Process Runner
# ---------------------------------------------------------------------------

class ExcelLensSession:
    def __init__(self, uiprobe_exe: Path, storage_dir: Path, launch_file: Path = None, duration: str = "15m"):
        self.uiprobe_exe = uiprobe_exe
        self.storage_dir = storage_dir
        self.launch_file = launch_file
        self.duration = duration
        self.proc = None
        self.base = None
        self.host = None
        self.port = None
        self.session_id = None
        self.token = None
        self.conn = None
        self.launch_ms = 0.0
        self.ready_at = 0.0

    def _connect(self, timeout: int = 300):
        if self.conn is None:
            self.conn = http.client.HTTPConnection(self.host, self.port, timeout=timeout)
            self.conn.connect()
            if self.conn.sock is not None:
                try:
                    self.conn.sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
                except OSError:
                    pass
        else:
            self.conn.timeout = timeout
            if self.conn.sock is not None:
                self.conn.sock.settimeout(timeout)
        return self.conn

    def _request_raw(self, method: str, target: str, body: bytes = None, headers: dict = None, timeout: int = 300) -> bytes:
        hdrs = dict(headers or {})
        hdrs.setdefault("Connection", "keep-alive")
        for attempt in range(2):
            conn = self._connect(timeout=timeout)
            try:
                conn.request(method, target, body=body, headers=hdrs)
                resp = conn.getresponse()
                data = resp.read()
                if resp.status >= 400:
                    raise RuntimeError(f"HTTP {resp.status} {target}: {data[:400].decode('utf-8', 'replace')}")
                return data
            except (http.client.HTTPException, ConnectionError, OSError):
                try:
                    conn.close()
                except Exception:
                    pass
                self.conn = None
                if attempt == 1 or method != "GET":
                    raise

    def __enter__(self):
        args = [str(self.uiprobe_exe), "-duration", self.duration, "-storage", str(self.storage_dir)]
        if self.launch_file is not None:
            args += ["-launch-file", str(self.launch_file.resolve())]
        hidden = getattr(subprocess, "CREATE_NO_WINDOW", 0)
        t0 = time.perf_counter()
        self.proc = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, creationflags=hidden)
        try:
            return self._start_session(t0)
        except BaseException:
            self.__exit__(None, None, None)
            raise

    def _start_session(self, t0):
        line = self.proc.stdout.readline().decode("utf-8", errors="replace").strip()
        self.ready_at = time.perf_counter()
        self.launch_ms = (self.ready_at - t0) * 1000
        if not line:
            err = self.proc.stderr.read().decode("utf-8", errors="replace")
            raise RuntimeError(f"uiprobe failed to start: {err}")
        url = json.loads(line)["url"]
        parts = urlsplit(url)
        self.base = f"{parts.scheme}://{parts.netloc}"
        self.host = parts.hostname or "127.0.0.1"
        self.port = parts.port or 80
        qs = parse_qs(parts.query)
        self.session_id = qs["session"][0] if "session" in qs else ""
        target = parts.path + (f"?{parts.query}" if parts.query else "")
        html = self._request_raw("GET", target, timeout=30).decode("utf-8", errors="replace")
        m = re.search(r'<meta name="app-token" content="([a-z0-9]+)"', html)
        if not m:
            raise RuntimeError("Could not find app-token in ExcelLens index page")
        self.token = m.group(1)
        return self

    def api(self, route: str, payload=None, timeout: int = 300):
        data = None
        method = "GET"
        headers = {"X-ExcelLens-Token": self.token}
        if self.session_id:
            headers["X-ExcelLens-Session"] = self.session_id
        if payload is not None:
            method = "POST"
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"
        raw = self._request_raw(method, route, body=data, headers=headers, timeout=timeout)
        return json.loads(raw.decode("utf-8"))

    def download_bytes(self, route: str, timeout: int = 120) -> bytes:
        headers = {"X-ExcelLens-Token": self.token}
        if self.session_id:
            headers["X-ExcelLens-Session"] = self.session_id
        return self._request_raw("GET", route, headers=headers, timeout=timeout)

    def poll_job(self, kind: str, payload: dict, timeout: int = 300):
        started = self.api(f"/api/{kind}/start", payload, timeout=timeout)
        if started.get("ready") or started.get("status") == "done":
            return started
        job_id = started["jobId"]
        params = {"id": job_id}
        if kind == "index":
            params["wait"] = "1"
        route = f"/api/{kind}/status?" + urlencode(params)
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            t_req = time.perf_counter()
            st = self.api(route, timeout=timeout)
            if st.get("status") == "done":
                return st
            if st.get("status") in ("error", "cancelled"):
                raise RuntimeError(f"{kind} failed: {st.get('error', st)}")
            if (time.perf_counter() - t_req) < 0.02:
                time.sleep(0.005)
        raise TimeoutError(f"{kind} job timed out after {timeout}s")

    def memory(self):
        return get_proc_mem(self.proc.pid)

    def __exit__(self, exc_type, exc, tb):
        if self.conn is not None:
            try:
                self.conn.close()
            except Exception:
                pass
            self.conn = None
        if self.proc is not None:
            try:
                self.proc.terminate()
                self.proc.wait(timeout=10)
            except Exception:
                try:
                    self.proc.kill()
                    self.proc.wait(timeout=10)
                except Exception:
                    pass
            self.proc.stdout.close()
            self.proc.stderr.close()


def make_excellens_storage():
    """uiprobe requires storage dir directly under OS temp dir prefixed with excellens-ui-qa-."""
    return Path(tempfile.mkdtemp(prefix="excellens-ui-qa-"))


def run_excellens_open(uiprobe_exe: Path, file_path: Path, storage_dir: Path, timeout: int = 300) -> dict:
    try:
        with ExcelLensSession(uiprobe_exe, storage_dir, launch_file=file_path) as s:
            # Keep the historical URL-announcement interval, and separately
            # include process launch and any prewarming preceding the announcement.
            t0 = s.ready_at
            status = s.api("/api/status", timeout=timeout)
            if not status.get("opened"):
                return {"status": "ERROR", "error": str(status)}
            sheet = status["sheets"][0]["name"]
            wb_key = status.get("workbookKey", "")
            # Instant first-screen preview (before full row index)
            preview = s.api(
                "/api/preview?" + urlencode({"sheet": sheet, "limit": 50}),
                timeout=timeout,
            )
            first_read_ms = (time.perf_counter() - t0) * 1000
            # Full row index completion + verified indexed first viewport read
            t_idx = time.perf_counter()
            idx_res = s.poll_job("index", {"sheet": sheet}, timeout=timeout)
            index_ms = (time.perf_counter() - t_idx) * 1000
            first_page = s.api(
                "/api/sheet?" + urlencode({"sheet": sheet, "offset": 0, "limit": 50, "col": 1, "cols": 5, "conditional": 0}),
                timeout=timeout,
            )
            full_ready_ms = (time.perf_counter() - t0) * 1000
            mem = s.memory()
            rows = first_page.get("rows", []) or preview.get("rows", [])
            a2_raw = rows[1]["cells"][0]["raw"] if len(rows) > 1 and rows[1].get("cells") else ""
            a2_val = rows[1]["cells"][0].get("value", "") if len(rows) > 1 and rows[1].get("cells") else ""
            return {
                "status": "PASS",
                "launchMs": round(s.launch_ms, 2),
                "firstReadMs": round(first_read_ms, 2),
                "processToFirstReadMs": round(s.launch_ms + first_read_ms, 2),
                "processToFullReadyMs": round(s.launch_ms + full_ready_ms, 2),
                "indexMs": round(index_ms, 2),
                "fullReadyMs": round(full_ready_ms, 2),
                "loadedRows": idx_res.get("totalRows", first_page.get("totalRows")),
                "sheetCount": len(status.get("sheets", [])),
                "a2Raw": a2_raw,
                "a2Value": a2_val,
                "peakWSetBytes": mem["peak_wset"] if mem else None,
                "peakWSetMB": mb(mem["peak_wset"]) if mem else None,
                "privateBytes": mem["private"] if mem else None,
            }
    except Exception as e:
        return {"status": "ERROR", "error": f"{type(e).__name__}: {e}"}


def validate_ledger_queries(result, n, ops):
    cycles, tail = divmod(n, 997)
    total = Decimal(cycles * 996 * 997 // 2 + tail * (tail + 1) // 2) + Decimal(n) / 4
    ids = range(42, n, 100)
    first = sorted(ids, key=lambda i: (-(i % 997), i))[:5]
    expected = {"loadedRows": n + 1}
    if "pivot" in ops:
        expected.update(pivotGroups=101, pivotIncluded=n,
                        pivotGrand=[total, total / n, Decimal(n), Decimal(".25"), Decimal("996.25")])
    if "filter_sort" in ops:
        expected.update(filterSortMatched=len(ids),
                        filterSortTop5=[[f"{i:016d}", f"{i % 997}.25", "office-42"] for i in first])
    if "search_tail" in ops:
        expected.update(searchTailHits=1, searchTailAddress=f"C{n + 1}")
    if "search_all" in ops:
        expected["searchAllHits"] = len(ids)
    if "random_jump" in ops:
        expected["randomJumpRowsRead"] = 16 * 25
    for field, want in expected.items():
        got = result.get(field)
        if field == "pivotGrand" and got is not None:
            got = list(map(Decimal, got))
        if got != want:
            raise ValueError(f"{field}: expected {want!r}, got {got!r}")


def run_excellens_queries(uiprobe_exe: Path, file_path: Path, ops: dict, expected_rows: int, timeout: int = 300) -> dict:
    storage = make_excellens_storage()
    try:
        with ExcelLensSession(uiprobe_exe, storage, launch_file=file_path) as s:
            status = s.api("/api/status", timeout=timeout)
            sheet = status["sheets"][0]["name"]
            wb_key = status["workbookKey"]
            book_id = status.get("book", "")
            idx = s.poll_job("index", {"sheet": sheet}, timeout=timeout)
            total_rows = idx.get("totalRows", 0)
            out = {"status": "PASS", "loadedRows": total_rows}

            if "search_tail" in ops:
                t0 = time.perf_counter()
                res = s.poll_job("search", {
                    "sheet": sheet, "workbookKey": wb_key, "book": book_id,
                    "scope": "current", "query": ops["search_tail"], "mode": "value",
                }, timeout=timeout)
                dt = (time.perf_counter() - t0) * 1000
                out["searchTailMs"] = round(dt, 2)
                out["searchTailHits"] = res.get("hitCount", len(res.get("matches", [])))
                out["searchTailAddress"] = res["matches"][0]["ref"] if res.get("matches") else None

            if "search_all" in ops:
                t0 = time.perf_counter()
                res = s.poll_job("search", {
                    "sheet": sheet, "workbookKey": wb_key, "book": book_id,
                    "scope": "current", "query": ops["search_all"], "mode": "value", "full": True,
                }, timeout=timeout)
                dt = (time.perf_counter() - t0) * 1000
                out["searchAllMs"] = round(dt, 2)
                out["searchAllHits"] = res.get("hitCount", len(res.get("matches", [])))

            if "random_jump" in ops:
                samples = []
                rows_read = 0
                for idx_i in range(16):
                    offset = (idx_i * 31337) % max(1, total_rows - 30)
                    t0 = time.perf_counter()
                    pg = s.api(
                        "/api/sheet?" + urlencode({"sheet": sheet, "offset": offset, "limit": 25, "col": 1, "cols": 3, "conditional": 0}),
                        timeout=timeout,
                    )
                    samples.append((time.perf_counter() - t0) * 1000)
                    rows_read += len(pg.get("rows", []))
                samples_sorted = sorted(samples)
                out["randomJumpMedianMs"] = round(statistics.median(samples_sorted), 3)
                out["randomJumpP95Ms"] = round(samples_sorted[min(len(samples_sorted) - 1, 15)], 3)
                out["randomJumpRowsRead"] = rows_read

            if "pivot" in ops:
                measures = ["sum", "average", "count", "min", "max"]
                t0 = time.perf_counter()
                res = s.poll_job("analysis/query", {
                    "source": "wb:" + sheet,
                    "headerRow": 1,
                    "rows": ["C3"],
                    "metrics": [{"field": "C2", "aggregate": op} for op in measures],
                    "precision": 2,
                }, timeout=timeout)
                dt = (time.perf_counter() - t0) * 1000
                r_obj = res.get("result", {})
                out["pivotMs"] = round(dt, 2)
                out["pivotGroups"] = len(r_obj.get("rows", []))
                out["pivotIncluded"] = r_obj.get("included")
                out["pivotGrand"] = [c.get("exact") for c in r_obj.get("metricGrand", [])]

            if "filter_sort" in ops:
                t0 = time.perf_counter()
                res = s.poll_job("filter", {
                    "sheet": sheet, "headerRow": 1, "workbookKey": wb_key,
                    "rules": [{"column": 3, "operator": "equals", "value": "office-42"}],
                    "sortKeys": [
                        {"column": 2, "mode": "number", "descending": True},
                        {"column": 1, "mode": "text", "descending": False},
                    ],
                }, timeout=timeout)
                pg = s.api(
                    "/api/sheet?" + urlencode({
                        "sheet": sheet, "filterId": res["filterId"],
                        "offset": 1, "limit": 5, "col": 1, "cols": 3, "conditional": 0,
                    }),
                    timeout=timeout,
                )
                dt = (time.perf_counter() - t0) * 1000
                top5 = [[c["raw"] for c in row["cells"]] for row in pg.get("rows", [])]
                out["filterSortMs"] = round(dt, 2)
                out["filterSortMatched"] = res.get("matchedRows", 0) - 1  # exclude header row
                out["filterSortTop5"] = top5

            mem = s.memory()
            out["peakWSetBytes"] = mem["peak_wset"] if mem else None
            out["peakWSetMB"] = mb(mem["peak_wset"]) if mem else None
            validate_ledger_queries(out, expected_rows, ops)
            return out
    except Exception as e:
        return {"status": "ERROR", "error": f"{type(e).__name__}: {e}"}
    finally:
        shutil.rmtree(storage, ignore_errors=True)


def run_excellens_precision(uiprobe_exe: Path, file_path: Path) -> dict:
    storage = make_excellens_storage()
    try:
        with ExcelLensSession(uiprobe_exe, storage, launch_file=file_path) as s:
            t0 = s.ready_at
            status = s.api("/api/status")
            sheet = status["sheets"][0]["name"]
            s.poll_job("index", {"sheet": sheet})
            pg = s.api("/api/sheet?" + urlencode({"sheet": sheet, "offset": 0, "limit": 5, "col": 1, "cols": 5, "conditional": 0}))
            a2_raw = pg["rows"][1]["cells"][0]["raw"]
            d2_raw = pg["rows"][1]["cells"][3]["raw"]
            res = s.poll_job("analysis/query", {
                "source": "wb:" + sheet,
                "headerRow": 1,
                "rows": ["C2"],
                "metrics": [{"field": "C4", "aggregate": "sum"}],
                "precision": 3,
            })
            dt = (time.perf_counter() - t0) * 1000
            grand_exact = res["result"]["metricGrand"][0]["exact"]
            mem = s.memory()
            return {
                "status": "PASS" if a2_raw == "0000000000000001" and Decimal(grand_exact) == Decimal("900719925474099312500") and res["result"]["included"] == 100000 else "ERROR",
                "elapsedMs": round(dt, 2),
                "loadedRows": res["result"]["included"] + 1,
                "idA2Text": a2_raw,
                "leadingZeroPreserved": a2_raw == "0000000000000001",
                "amountD2Text": d2_raw,
                "sumText": grand_exact,
                "exactExpectedSum": "900719925474099312500.000",
                "exactMatch": Decimal(grand_exact) == Decimal("900719925474099312500.000"),
                "peakWSetMB": mb(mem["peak_wset"]) if mem else None,
            }
    except Exception as e:
        return {"status": "ERROR", "error": f"{type(e).__name__}: {e}"}
    finally:
        shutil.rmtree(storage, ignore_errors=True)


def run_excellens_condfmt(uiprobe_exe: Path, file_path: Path) -> dict:
    storage = make_excellens_storage()
    try:
        with ExcelLensSession(uiprobe_exe, storage, launch_file=file_path) as s:
            t0 = s.ready_at
            status = s.api("/api/status")
            sheet = status["sheets"][0]["name"]
            wb_key = status["workbookKey"]
            s.poll_job("index", {"sheet": sheet})
            open_idx_ms = (time.perf_counter() - t0) * 1000
            t1 = time.perf_counter()
            s.poll_job("conditional-stats", {"sheet": sheet, "workbookKey": wb_key})
            # Read 5 scattered viewports with conditional=1
            for offset in (0, 8, 49998, 99998, 199997):
                s.api("/api/sheet?" + urlencode({"sheet": sheet, "offset": offset, "limit": 20, "col": 1, "cols": 3, "conditional": 1}))
            cond_ms = (time.perf_counter() - t1) * 1000
            mem = s.memory()
            return {
                "status": "PASS",
                "openAndIndexMs": round(open_idx_ms, 2),
                "condStatsAndEvalMs": round(cond_ms, 2),
                "totalMs": round(open_idx_ms + cond_ms, 2),
                "peakWSetMB": mb(mem["peak_wset"]) if mem else None,
            }
    except Exception as e:
        return {"status": "ERROR", "error": f"{type(e).__name__}: {e}"}
    finally:
        shutil.rmtree(storage, ignore_errors=True)


def verify_saved_ledger(source, saved):
    def cell(archive, part, address):
        with archive.open(part) as stream:
            for _, node in ET.iterparse(stream):
                if node.tag == f"{{{NS}}}c" and node.get("r") == address:
                    return node
        raise ValueError(f"Missing {part} {address}")

    with ZipFile(source) as original, ZipFile(saved) as result:
        if result.testzip() or sorted(original.namelist()) != sorted(result.namelist()):
            raise ValueError("Saved workbook has different parts or failed ZIP integrity")
        changed = {"xl/workbook.xml", "xl/worksheets/sheet1.xml", "xl/worksheets/sheet2.xml"}
        for name in set(original.namelist()) - changed:
            if original.read(name) != result.read(name):
                raise ValueError(f"Unexpected change to {name}")
        edited = cell(result, "xl/worksheets/sheet1.xml", "B3")
        formula = cell(result, "xl/worksheets/sheet2.xml", "A1")
        if edited.findtext(f"{{{NS}}}v") != "4242.5" or formula.findtext(f"{{{NS}}}f") != "Ledger!B3+1":
            raise ValueError("Edited value or dependent formula differs")
        cached = formula.findtext(f"{{{NS}}}v")
        if cached is not None and Decimal(cached) != Decimal("4243.5"):
            raise ValueError("Saved dependent formula has a stale cached value")


def run_excellens_edit_save(uiprobe_exe: Path, file_path: Path, out_file: Path) -> dict:
    storage = make_excellens_storage()
    try:
        with ExcelLensSession(uiprobe_exe, storage, launch_file=file_path) as s:
            t0 = s.ready_at
            status = s.api("/api/status")
            sheet = status["sheets"][0]["name"]
            open_ms = (time.perf_counter() - t0) * 1000
            t1 = time.perf_counter()
            start = s.api("/api/edits/start", {"book": status["book"]})
            t_start = time.perf_counter()
            doc = start["document"]
            key = {"id": doc["id"], "binding": doc["binding"]}
            chg = s.api("/api/edits/commit", {
                "document": key,
                "operation": {
                    "revision": doc["revision"],
                    "request": uuid.uuid4().hex,
                    "action": "change",
                    "changes": [{"sheet": sheet, "row": 3, "col": 2, "value": {"kind": "number", "raw": "4242.5"}}],
                },
            })
            t_commit = time.perf_counter()
            artifact = s.api("/api/edits/save", {"document": key, "revision": chg["document"]["revision"]})
            t_save = time.perf_counter()
            # At this point the verified copy is written, SHA-256 receipted, and published on disk.
            save_ms = (t_save - t1) * 1000
            dl_route = artifact["downloadUrl"]
            if "session=" not in dl_route and s.session_id:
                sep = "&" if "?" in dl_route else "?"
                dl_route += f"{sep}session={s.session_id}"
            data = s.download_bytes(dl_route, timeout=120)
            received_at = time.perf_counter()
            out_file.write_bytes(data)
            written_at = time.perf_counter()
            # Keep the original receive-and-save metric comparable across releases.
            dl_ms = (written_at - t_save) * 1000
            mem = s.memory()
            verify_saved_ledger(file_path, out_file)
            return {
                "status": "PASS",
                "openMs": round(open_ms, 2),
                "editStartMs": round((t_start - t1) * 1000, 2),
                "editCommitMs": round((t_commit - t_start) * 1000, 2),
                "editSaveVerifyMs": round((t_save - t_commit) * 1000, 2),
                "editAndSaveMs": round(save_ms, 2),
                "httpDownloadMs": round(dl_ms, 2),
                "httpReceiveMs": round((received_at - t_save) * 1000, 2),
                "clientWriteMs": round((written_at - received_at) * 1000, 2),
                "totalMs": round(open_ms + save_ms, 2),
                "totalWithHttpDownloadMs": round(open_ms + save_ms + dl_ms, 2),
                "outBytes": len(data),
                "peakWSetMB": mb(mem["peak_wset"]) if mem else None,
            }
    except Exception as e:
        return {"status": "ERROR", "error": f"{type(e).__name__}: {e}"}
    finally:
        shutil.rmtree(storage, ignore_errors=True)


def run_excellens_browser_e2e(uiprobe_exe: Path, file_path: Path = None) -> dict:
    """Measure real ExcelLens Go server + Headless Chrome first paint, coverage & combined memory."""
    js = r"""
const path = require('node:path');
const { performance } = require('node:perf_hooks');
const { spawnSync } = require('node:child_process');
const { launch, pause } = require(process.env.BENCH_HARNESS);
const exe = process.env.BENCH_EXE;
const launchFile = process.env.BENCH_FILE || undefined;

async function browserMem(h) {
  const ver = await (await fetch(h.debugEndpoint + '/json/version')).json();
  const ws = new WebSocket(ver.webSocketDebuggerUrl);
  try {
    await new Promise((ok, no) => { ws.onopen = ok; ws.onerror = no; });
    const res = await new Promise((ok, no) => {
      const tm = setTimeout(() => no(Error('timeout')), 15000);
      ws.onmessage = ev => {
        const d = JSON.parse(ev.data);
        if (d.id !== 1) return;
        clearTimeout(tm);
        d.error ? no(Error(JSON.stringify(d.error))) : ok(d.result);
      };
      ws.send(JSON.stringify({ id: 1, method: 'SystemInfo.getProcessInfo' }));
    });
    const pids = res.processInfo.map(p => p.id);
    const py = spawnSync(process.env.QA_PYTHON || 'python', ['-c', `
import ctypes, json, sys
from ctypes import wintypes
k32 = ctypes.WinDLL('kernel32', use_last_error=True)
ps = ctypes.WinDLL('psapi', use_last_error=True)
S = ctypes.c_size_t
class PMC(ctypes.Structure):
    _fields_ = [('cb', wintypes.DWORD), ('f', wintypes.DWORD)] + [(n, S) for n in ('peak','rss','pp','p','pnp','np','pf','ppf','priv')]
k32.OpenProcess.restype = wintypes.HANDLE
def r(pid):
    h = k32.OpenProcess(0x0410, False, pid)
    if not h: return None
    try:
        i = PMC(); i.cb = ctypes.sizeof(i)
        if not ps.GetProcessMemoryInfo(wintypes.HANDLE(h), ctypes.byref(i), i.cb): return None
        return {'rss': i.rss, 'peak': i.peak, 'priv': i.priv}
    finally: k32.CloseHandle(wintypes.HANDLE(h))
pids = json.loads(sys.argv[1])
svc = r(int(sys.argv[2]))
b_rss = 0; b_priv = 0; cnt = 0
for p in set(pids):
    m = r(p)
    if m: b_rss += m['rss']; b_priv += m['priv']; cnt += 1
print(json.dumps({'service': svc, 'browserSumRSS': b_rss, 'browserSumPriv': b_priv, 'browserProcs': cnt}))
`, JSON.stringify(pids), String(h.servicePID)], { encoding: 'utf8', windowsHide: true });
    return JSON.parse(py.stdout.trim());
  } finally { ws.close(); }
}

(async () => {
  const t0 = performance.now();
  const errors = [];
  const h = await launch({ errors, exe, duration: '5m', launchFile });
  try {
    const readyMs = performance.now() - t0;
    let firstCellMs = null, visibleCoverageMs = null;
    if (launchFile) {
      const deadline = Date.now() + 180000;
      while (Date.now() < deadline) {
        const st = await h.page.evaluate(`(() => {
          const cells = document.querySelectorAll('#rowsLayer .grid-cell').length;
          const perf = typeof window.ExcelLensPerformance === 'function' ? window.ExcelLensPerformance() : null;
          return { cells, cov: !!(perf && perf.hasVisibleCoverage), loading: !!(perf && perf.sheetLoading) };
        })()`);
        if (st.cells > 0 && firstCellMs === null) firstCellMs = performance.now() - t0;
        if (st.cells > 0 && st.cov && !st.loading) { visibleCoverageMs = performance.now() - t0; break; }
        await pause(20);
      }
    }
    if (launchFile && (firstCellMs === null || visibleCoverageMs === null)) throw Error('Viewport coverage timed out');
    if (errors.length) throw Error(errors.join(' / '));
    const mem = await browserMem(h);
    console.log('E2E_JSON:' + JSON.stringify({
      status: 'PASS',
      launchAndSessionReadyMs: Math.round(readyMs * 100) / 100,
      firstCellPaintMs: firstCellMs !== null ? Math.round(firstCellMs * 100) / 100 : null,
      visibleCoverageMs: visibleCoverageMs !== null ? Math.round(visibleCoverageMs * 100) / 100 : null,
      servicePeakWSetBytes: mem.service ? mem.service.peak : null,
      serviceWSetBytes: mem.service ? mem.service.rss : null,
      browserSumWSetBytes: mem.browserSumRSS,
      browserSumPrivateBytes: mem.browserSumPriv,
      browserProcs: mem.browserProcs,
      errors
    }));
  } finally {
    try { await h.close(); } catch {}
  }
})().catch(e => { console.log('E2E_JSON:' + JSON.stringify({ status: 'ERROR', error: String(e.stack || e) })); process.exit(1); });
"""
    harness = str((ROOT / "tools/qa/browser_harness.cjs").resolve())
    env = dict(os.environ, BENCH_HARNESS=harness, BENCH_EXE=str(uiprobe_exe.resolve()), BENCH_FILE=str(file_path.resolve()) if file_path else "")
    proc = subprocess.run(
        ["node", "-e", js],
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=240,
        env=env,
        creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
    )
    lines = [ln for ln in proc.stdout.splitlines() if ln.startswith("E2E_JSON:")]
    if lines:
        d = json.loads(lines[-1][len("E2E_JSON:"):])
        d["servicePeakWSetMB"] = mb(d.get("servicePeakWSetBytes"))
        d["browserSumWSetMB"] = mb(d.get("browserSumWSetBytes"))
        d["combinedWSetMB"] = mb((d.get("servicePeakWSetBytes") or 0) + (d.get("browserSumWSetBytes") or 0))
        return d
    return {"status": "ERROR", "error": f"node exited {proc.returncode}: {proc.stderr[-500:]}"}


# ---------------------------------------------------------------------------
# Benchmark Orchestrator
# ---------------------------------------------------------------------------

def summarize_runs(runs, keys):
    ok = [r for r in runs if r.get("status") == "PASS"]
    out = {"passed": len(ok), "total": len(runs), "runs": runs}
    if not ok:
        out["status"] = runs[-1].get("status", "ERROR") if runs else "SKIPPED"
        out["error"] = runs[-1].get("error", "") if runs else ""
        return out
    out["status"] = "PASS" if len(ok) == len(runs) else "PARTIAL"
    for k in keys:
        vals = [r.get(k) for r in ok if isinstance(r.get(k), (int, float))]
        if vals:
            out[k] = round(statistics.median(vals), 2)
    return out


def main():
    parser = argparse.ArgumentParser(description="Comprehensive ExcelLens vs Office Excel vs WPS Excel Benchmark")
    parser.add_argument("--worker-json", help="Internal worker mode payload")
    parser.add_argument("--uiprobe", type=Path, required=False, help="Path to built uiprobe.exe")
    parser.add_argument("--work-dir", type=Path, default=DEFAULT_WORK)
    parser.add_argument("--out", type=Path, help="Raw results, defaults to raw-results.json under --work-dir")
    parser.add_argument("--rounds", type=int, default=3, help="Repetitions for fast/medium synthetic scenarios")
    parser.add_argument("--heavy-rounds", type=int, default=2, help="Repetitions for 1M+/heavy scenarios")
    parser.add_argument("--include-fortest", action="store_true", help="Include read-only anonymized enterprise samples from fortest/")
    parser.add_argument("--only", help="Comma-separated scenario IDs to run (e.g. A1,B1,C1)")
    parser.add_argument("--excellens-only", action="store_true", help="Re-run only ExcelLens and preserve existing Office/WPS results in --out")
    args = parser.parse_args()

    if args.worker_json:
        res = _com_worker(json.loads(args.worker_json))
        print("WORKER_JSON:" + json.dumps(res, ensure_ascii=False), flush=True)
        return

    only = set(x.strip() for x in args.only.split(",") if x.strip()) if args.only else None
    should_run = lambda sid: (only is None) or (sid in only)
    supported = {"A1", "E1", "E2", "H1"} | {f"{letter}{i}" for letter, n in [("B",5), ("C",4), ("D",2), ("F",3), ("G",3)] for i in range(1,n+1)}
    real_ids = {"I1_real_xlsx_7mb", "I2_real_biff8_xls_8mb", "I3_real_html_xls_45mb", "I4_real_xlsm_140mb"}
    if only and only - (supported | (real_ids if args.include_fortest else set())):
        parser.error("Unknown scenario or real sample requested without --include-fortest")
    if min(args.rounds, args.heavy_rounds) < 1:
        parser.error("Round counts must be positive")
    run_desktop = not args.excellens_only

    work_dir = args.work_dir.resolve()
    args.out = args.out or work_dir / "raw-results.json"
    fix_dir = work_dir / "fixtures"
    fix_dir.mkdir(parents=True, exist_ok=True)
    args.out.parent.mkdir(parents=True, exist_ok=True)

    uiprobe = args.uiprobe.resolve() if args.uiprobe else (work_dir / "uiprobe.exe")
    if not uiprobe.exists():
        raise FileNotFoundError(f"uiprobe not found at {uiprobe}")

    # Load existing partial report if resuming with --only or --excellens-only
    if args.out.exists() and (only or args.excellens_only):
        report = json.loads(args.out.read_text("utf-8"))
    else:
        report = {
            "started": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "host": {
                "platform": sys.platform,
                "python": sys.version.split()[0],
                "cpuCountLogical": os.cpu_count(),
                "ramBytes": psutil.virtual_memory().total,
            },
            "apps": {},
            "fixtures": {},
            "scenarios": {},
        }

    def save():
        tmp = args.out.with_suffix(".tmp")
        tmp.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        tmp.replace(args.out)

    # 1. Generate synthetic fixtures
    print("[Fixtures] Preparing deterministic fixtures...", flush=True)
    fmap = {
        "csv_100k": fix_dir / "csv_100k.csv",
        "csv_500k": fix_dir / "csv_500k.csv",
        "csv_1m": fix_dir / "csv_1m.csv",
        "csv_2m": fix_dir / "csv_2m.csv",
        "csv_5m": fix_dir / "csv_5m.csv",
        "xlsx_100k": fix_dir / "xlsx_100k.xlsx",
        "xlsx_500k": fix_dir / "xlsx_500k.xlsx",
        "xlsx_1m": fix_dir / "xlsx_1m.xlsx",
        "xlsx_wide_100k_20c": fix_dir / "xlsx_wide_100k_20c.xlsx",
        "xlsb_100k": fix_dir / "xlsb_100k.xlsb",
        "xlsb_500k": fix_dir / "xlsb_500k.xlsb",
        "precision_bigdec_100k": fix_dir / "precision_bigdec_100k.csv",
        "formula_recalc_100k": fix_dir / "formula_recalc_100k.xlsx",
        "condfmt_200k": fix_dir / "condfmt_200k.xlsx",
    }
    fixtures = [
        ("csv_100k", ["B1"], gen_csv_ledger, 100000),
        ("csv_500k", ["B2"], gen_csv_ledger, 500000),
        ("csv_1m", ["B3", "E1", "F3"], gen_csv_ledger, 1000000),
        ("csv_2m", ["B4"], gen_csv_ledger, 2000000),
        ("csv_5m", ["B5"], gen_csv_ledger, 5000000),
        ("xlsx_100k", ["C1", "D1", "F1", "H1"], gen_xlsx_ledger, 100000),
        ("xlsx_500k", ["C2", "D2", "E2", "F2"], gen_xlsx_ledger, 500000),
        ("xlsx_1m", ["C3"], gen_xlsx_ledger, 1000000),
        ("xlsx_wide_100k_20c", ["C4"], gen_xlsx_wide, 100000),
        ("precision_bigdec_100k", ["G1"], gen_csv_bigdec, 100000),
        ("formula_recalc_100k", ["G2"], gen_xlsx_formulas, 100000),
        ("condfmt_200k", ["G3"], gen_xlsx_condfmt, 200000),
    ]
    for key, scenarios, generate, rows in fixtures:
        if any(should_run(sid) for sid in scenarios):
            generate(fmap[key], rows)
    for sid, size in [("D1", "100k"), ("D2", "500k")]:
        if should_run(sid):
            binary = fmap["xlsb_" + size]
            if not binary.is_file() and not run_desktop:
                parser.error(f"{sid} requires a pre-generated XLSB in --excellens-only mode")
            gen_xlsb_from_xlsx(fmap["xlsx_" + size], binary)

    tracked_files = {}
    for name, p in fmap.items():
        if p.exists():
            h = sha256_file(p)
            tracked_files[name] = (p, h)
            report["fixtures"][name] = {"bytes": p.stat().st_size, "mb": mb(p.stat().st_size), "sha256": h}

    fortest_samples = {}
    if args.include_fortest:
        candidates = [
            ("I1_real_xlsx_7mb", "Real-World Enterprise XLSX (7.22 MB)", "EXCELLENS_BENCH_I1"),
            ("I2_real_biff8_xls_8mb", "Real-World Legacy BIFF8 XLS (8.32 MB)", "EXCELLENS_BENCH_I2"),
            ("I3_real_html_xls_45mb", "Real-World ERP HTML-XLS (42.92 MB)", "EXCELLENS_BENCH_I3"),
            ("I4_real_xlsm_140mb", "Real-World Audit XLSM (133.63 MB)", "EXCELLENS_BENCH_I4"),
        ]
        for sid, label, env_name in candidates:
            if should_run(sid):
                if not os.environ.get(env_name):
                    parser.error(f"{sid} requires a read-only sample via {env_name}")
                p = Path(os.environ[env_name]).resolve(strict=True)
                h = sha256_file(p)
                tracked_files[sid] = (p, h)
                fortest_samples[sid] = (label, p)
                report["fixtures"][sid] = {"label": label, "bytes": p.stat().st_size, "mb": mb(p.stat().st_size), "sha256": h}
    save()

    # Helper to run Cold + Warm Open across all 3 engines
    def bench_open(sid, label, fpath: Path, rounds: int, timeout_s: int = 180, run_office=True, run_wps=True):
        if not should_run(sid):
            return
        run_office = run_office and run_desktop
        run_wps = run_wps and run_desktop
        prev = report["scenarios"].get(sid, {})
        print(f"\n[{sid}] {label} ({mb(fpath.stat().st_size)} MB, {rounds} rounds)", flush=True)
        el_cold, el_warm = [], []
        of_cold, of_warm = [], []
        wp_cold, wp_warm = [], []

        for r in range(rounds):
            # ExcelLens Cold + Warm Reopen (sharing isolated storage across cold->warm pair)
            st = make_excellens_storage()
            try:
                c = run_excellens_open(uiprobe, fpath, st, timeout=timeout_s)
                el_cold.append(c)
                if c.get("status") == "PASS":
                    w = run_excellens_open(uiprobe, fpath, st, timeout=timeout_s)
                    el_warm.append(w)
            finally:
                shutil.rmtree(st, ignore_errors=True)
            print(f"  R{r+1} ExcelLens: cold first={c.get('firstReadMs')}ms full={c.get('fullReadyMs')}ms peak={c.get('peakWSetMB')}MB | warm full={el_warm[-1].get('fullReadyMs') if el_warm else None}ms", flush=True)

            if run_office:
                with tempfile.TemporaryDirectory(prefix="el_com_of_") as td:
                    of_copy = Path(td) / fpath.name
                    shutil.copy2(fpath, of_copy)
                    oc = run_com_isolated("Excel.Application", "open_only", timeout_s=timeout_s, file=str(of_copy), isolated_copy=True)
                    of_cold.append(oc)
                    if oc.get("status") == "PASS" and r == 0:
                        report["apps"]["office_excel"] = {
                            "name": oc.get("appName"), "version": oc.get("appVersion"),
                            "build": oc.get("appBuild"), "exe": oc.get("exePath"),
                        }
                    if oc.get("status") == "PASS":
                        ow = run_com_isolated("Excel.Application", "open_only", timeout_s=timeout_s, file=str(of_copy), isolated_copy=True)
                        of_warm.append(ow)
                print(f"  R{r+1} Office:    cold={oc.get('openMs')}ms rows={oc.get('loadedRows')} peak={oc.get('peakMainWSetMB')}MB (st={oc.get('status')}) | warm={of_warm[-1].get('openMs') if of_warm else None}ms", flush=True)

            if run_wps:
                with tempfile.TemporaryDirectory(prefix="el_com_wp_") as td:
                    wp_copy = Path(td) / fpath.name
                    shutil.copy2(fpath, wp_copy)
                    wc = run_com_isolated("Ket.Application", "open_only", timeout_s=timeout_s, file=str(wp_copy), isolated_copy=True)
                    wp_cold.append(wc)
                    if wc.get("status") == "PASS" and r == 0:
                        report["apps"]["wps_excel"] = {
                            "name": "WPS Office Spreadsheets", "version": wc.get("appVersion"),
                            "build": wc.get("appBuild"), "exe": wc.get("exePath"),
                        }
                    if wc.get("status") == "PASS":
                        ww = run_com_isolated("Ket.Application", "open_only", timeout_s=timeout_s, file=str(wp_copy), isolated_copy=True)
                        wp_warm.append(ww)
                print(f"  R{r+1} WPS:       cold={wc.get('openMs')}ms rows={wc.get('loadedRows')} peak={wc.get('peakMainWSetMB')}MB tree={wc.get('peakTreeWSetMB')}MB (st={wc.get('status')}) | warm={wp_warm[-1].get('openMs') if wp_warm else None}ms", flush=True)

        counts = {"B1": 100001, "B2": 500001, "B3": 1000001, "B4": 2000001, "B5": 5000001,
                  "C1": 100001, "C2": 500001, "C3": 1000001, "C4": 100001, "D1": 100001, "D2": 500001}
        for run in el_cold + el_warm:
            count = run.get("loadedRows")
            if run.get("status") == "PASS" and (not count or count != counts.get(sid, count)):
                run.update(status="ERROR", error=f"Unexpected indexed row count {count}")

        report["scenarios"][sid] = {
            "label": label,
            "fileBytes": fpath.stat().st_size,
            "fileMB": mb(fpath.stat().st_size),
            "excellens_cold": summarize_runs(el_cold, ["firstReadMs", "indexMs", "fullReadyMs", "processToFullReadyMs", "peakWSetMB", "loadedRows"]),
            "excellens_warm": summarize_runs(el_warm, ["firstReadMs", "indexMs", "fullReadyMs", "processToFullReadyMs", "peakWSetMB", "loadedRows"]),
            "office_cold": summarize_runs(of_cold, ["openMs", "peakMainWSetMB", "peakTreeWSetMB", "loadedRows", "usedRows", "usedCols", "sheetCount"]) if run_office else prev.get("office_cold", {"status": "SKIPPED"}),
            "office_warm": summarize_runs(of_warm, ["openMs", "peakMainWSetMB", "peakTreeWSetMB", "loadedRows"]) if run_office else prev.get("office_warm", {"status": "SKIPPED"}),
            "wps_cold": summarize_runs(wp_cold, ["openMs", "peakMainWSetMB", "peakTreeWSetMB", "loadedRows", "usedRows", "usedCols", "sheetCount"]) if run_wps else prev.get("wps_cold", {"status": "SKIPPED"}),
            "wps_warm": summarize_runs(wp_warm, ["openMs", "peakMainWSetMB", "peakTreeWSetMB", "loadedRows"]) if run_wps else prev.get("wps_warm", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group A: Cold Start & Idle ----------------
    if should_run("A1"):
        print("\n[A1] Cold Start & Idle Footprint", flush=True)
        prev = report["scenarios"].get("A1", {})
        el_svc, el_e2e, of_runs, wp_runs = [], [], [], []
        for r in range(args.rounds):
            st = make_excellens_storage()
            try:
                with ExcelLensSession(uiprobe, st) as s:
                    time.sleep(0.2)
                    m = s.memory()
                    el_svc.append({"status": "PASS", "launchMs": round(s.launch_ms, 2), "peakWSetMB": mb(m["peak_wset"]), "privateMB": mb(m["private"])})
            finally:
                shutil.rmtree(st, ignore_errors=True)
            el_e2e.append(run_excellens_browser_e2e(uiprobe, None))
            if run_desktop:
                of_runs.append(run_com_isolated("Excel.Application", "cold_start_idle", timeout_s=60))
                wp_runs.append(run_com_isolated("Ket.Application", "cold_start_idle", timeout_s=60))
                print(f"  R{r+1} EL-svc={el_svc[-1]['launchMs']}ms/{el_svc[-1]['peakWSetMB']}MB | EL-e2e={el_e2e[-1].get('launchAndSessionReadyMs')}ms/{el_e2e[-1].get('combinedWSetMB')}MB | Office={of_runs[-1].get('launchMs')}ms/{of_runs[-1].get('peakMainWSetMB')}MB | WPS={wp_runs[-1].get('launchMs')}ms/{wp_runs[-1].get('peakMainWSetMB')}MB(tree:{wp_runs[-1].get('peakTreeWSetMB')}MB)", flush=True)
            else:
                print(f"  R{r+1} EL-svc={el_svc[-1]['launchMs']}ms/{el_svc[-1]['peakWSetMB']}MB | EL-e2e={el_e2e[-1].get('launchAndSessionReadyMs')}ms/{el_e2e[-1].get('combinedWSetMB')}MB", flush=True)
        report["scenarios"]["A1"] = {
            "label": "Cold Start & Idle Memory",
            "excellens_service": summarize_runs(el_svc, ["launchMs", "peakWSetMB", "privateMB"]),
            "excellens_fullstack_browser": summarize_runs(el_e2e, ["launchAndSessionReadyMs", "servicePeakWSetMB", "browserSumWSetMB", "combinedWSetMB"]),
            "office": summarize_runs(of_runs, ["launchMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("office", {"status": "SKIPPED"}),
            "wps": summarize_runs(wp_runs, ["launchMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("wps", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group B: CSV Open Scaling ----------------
    bench_open("B1", "CSV 100K rows x 3 cols", fmap["csv_100k"], args.rounds, timeout_s=120)
    bench_open("B2", "CSV 500K rows x 3 cols", fmap["csv_500k"], args.rounds, timeout_s=180)
    bench_open("B3", "CSV 1M rows x 3 cols", fmap["csv_1m"], args.heavy_rounds, timeout_s=240)
    bench_open("B4", "CSV 2M rows x 3 cols (Over 1,048,576 Limit)", fmap["csv_2m"], args.heavy_rounds, timeout_s=240)
    bench_open("B5", "CSV 5M rows x 3 cols (Mega Over-Limit)", fmap["csv_5m"], 1, timeout_s=240)

    # ---------------- Group C: XLSX Open Scaling & Wide Table ----------------
    bench_open("C1", "XLSX 100K rows x 3 cols (2 sheets)", fmap["xlsx_100k"], args.rounds, timeout_s=120)
    bench_open("C2", "XLSX 500K rows x 3 cols (2 sheets)", fmap["xlsx_500k"], args.heavy_rounds, timeout_s=180)
    bench_open("C3", "XLSX 1M rows x 3 cols (2 sheets)", fmap["xlsx_1m"], args.heavy_rounds, timeout_s=240)
    bench_open("C4", "XLSX Wide 100K rows x 20 cols (2M cells)", fmap["xlsx_wide_100k_20c"], args.heavy_rounds, timeout_s=240)

    # ---------------- Group D: Binary XLSB ----------------
    bench_open("D1", "XLSB 100K rows x 3 cols (BIFF12)", fmap["xlsb_100k"], args.rounds, timeout_s=120)
    bench_open("D2", "XLSB 500K rows x 3 cols (BIFF12)", fmap["xlsb_500k"], args.heavy_rounds, timeout_s=180)

    # ---------------- Group E: Full-Stack UI E2E (Browser vs Visible Office/WPS) ----------------
    for sid, label, key in [
        ("E1", "E2E UI Open: CSV 1M rows", "csv_1m"),
        ("E2", "E2E UI Open: XLSX 500K rows", "xlsx_500k"),
    ]:
        if not should_run(sid):
            continue
        prev = report["scenarios"].get(sid, {})
        fpath = fmap[key]
        print(f"\n[{sid}] {label}", flush=True)
        el_r, of_r, wp_r = [], [], []
        for r in range(args.heavy_rounds):
            el_r.append(run_excellens_browser_e2e(uiprobe, fpath))
            if run_desktop:
                of_r.append(run_com_isolated("Excel.Application", "open_only", timeout_s=240, file=str(fpath), visible=True))
                wp_r.append(run_com_isolated("Ket.Application", "open_only", timeout_s=240, file=str(fpath), visible=True))
                print(f"  R{r+1} EL-e2e: paint={el_r[-1].get('firstCellPaintMs')}ms cov={el_r[-1].get('visibleCoverageMs')}ms svc={el_r[-1].get('servicePeakWSetMB')}MB + browser={el_r[-1].get('browserSumWSetMB')}MB | Office(vis)={of_r[-1].get('openMs')}ms/{of_r[-1].get('peakMainWSetMB')}MB | WPS(vis)={wp_r[-1].get('openMs')}ms/{wp_r[-1].get('peakTreeWSetMB')}MB", flush=True)
            else:
                print(f"  R{r+1} EL-e2e: paint={el_r[-1].get('firstCellPaintMs')}ms cov={el_r[-1].get('visibleCoverageMs')}ms svc={el_r[-1].get('servicePeakWSetMB')}MB + browser={el_r[-1].get('browserSumWSetMB')}MB", flush=True)
        report["scenarios"][sid] = {
            "label": label,
            "excellens_browser": summarize_runs(el_r, ["firstCellPaintMs", "visibleCoverageMs", "servicePeakWSetMB", "browserSumWSetMB", "combinedWSetMB"]),
            "office_visible": summarize_runs(of_r, ["openMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("office_visible", {"status": "SKIPPED"}),
            "wps_visible": summarize_runs(wp_r, ["openMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("wps_visible", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group F: Interactive Queries (Search, Jump, Pivot, Filter+Sort) ----------------
    query_specs = [
        ("F1", "Query Suite: XLSX 100K (SearchAll, Jump, Pivot 5-metric, Filter+Sort)", fmap["xlsx_100k"],
         {"search_tail": "AUDIT-TAIL-END", "search_all": "office-42", "search_all_timeout_s": 30, "random_jump": True, "pivot": True, "filter_sort": True},
         args.rounds, 180),
        ("F2", "Query Suite: XLSX 500K (SearchTail, Jump, Pivot 5-metric, Filter+Sort)", fmap["xlsx_500k"],
         {"search_tail": "AUDIT-TAIL-END", "random_jump": True, "pivot": True, "filter_sort": True},
         args.heavy_rounds, 240),
        ("F3", "Query Suite: CSV 1M (SearchTail, Jump, Pivot 5-metric, Filter+Sort)", fmap["csv_1m"],
         {"search_tail": "AUDIT-TAIL-END", "random_jump": True, "pivot": True, "filter_sort": True},
         args.heavy_rounds, 300),
    ]
    for sid, label, fpath, ops, rounds, timeout_s in query_specs:
        if not should_run(sid):
            continue
        prev = report["scenarios"].get(sid, {})
        print(f"\n[{sid}] {label}", flush=True)
        el_r, of_r, wp_r = [], [], []
        for r in range(rounds):
            el_r.append(run_excellens_queries(uiprobe, fpath, ops, {"F1": 100000, "F2": 500000, "F3": 1000000}[sid], timeout=timeout_s))
            print(f"  R{r+1} EL:     tail={el_r[-1].get('searchTailMs')}ms all={el_r[-1].get('searchAllMs')}ms jump={el_r[-1].get('randomJumpMedianMs')}ms(p95={el_r[-1].get('randomJumpP95Ms')}ms) piv={el_r[-1].get('pivotMs')}ms fs={el_r[-1].get('filterSortMs')}ms peak={el_r[-1].get('peakWSetMB')}MB", flush=True)
            if run_desktop:
                of_r.append(run_com_isolated("Excel.Application", "query_suite", timeout_s=timeout_s, file=str(fpath), ops=ops))
                wp_r.append(run_com_isolated("Ket.Application", "query_suite", timeout_s=timeout_s, file=str(fpath), ops=ops))
                print(f"  R{r+1} Office: tail={of_r[-1].get('searchTailMs')}ms all={of_r[-1].get('searchAllMs')}ms jump={of_r[-1].get('randomJumpMedianMs')}ms piv={of_r[-1].get('pivotMs')}ms fs={of_r[-1].get('filterSortMs')}ms peak={of_r[-1].get('peakMainWSetMB')}MB", flush=True)
                print(f"  R{r+1} WPS:    tail={wp_r[-1].get('searchTailMs')}ms all={wp_r[-1].get('searchAllMs')}ms jump={wp_r[-1].get('randomJumpMedianMs')}ms piv={wp_r[-1].get('pivotMs')}ms fs={wp_r[-1].get('filterSortMs')}ms peak={wp_r[-1].get('peakTreeWSetMB')}MB", flush=True)
        qkeys = ["searchTailMs", "searchAllMs", "searchAllHits", "randomJumpMedianMs", "randomJumpP95Ms", "pivotMs", "filterSortMs", "filterSortMatched", "peakWSetMB", "peakMainWSetMB", "peakTreeWSetMB"]
        report["scenarios"][sid] = {
            "label": label,
            "excellens": summarize_runs(el_r, qkeys),
            "office": summarize_runs(of_r, qkeys) if run_desktop else prev.get("office", {"status": "SKIPPED"}),
            "wps": summarize_runs(wp_r, qkeys) if run_desktop else prev.get("wps", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group G: Precision, Formula Recalc & Conditional Formatting ----------------
    if should_run("G1"):
        print("\n[G1] Precision & Leading-Zero Fidelity (100K Big Decimal >15 digits)", flush=True)
        prev = report["scenarios"].get("G1", {})
        el_g1 = run_excellens_precision(uiprobe, fmap["precision_bigdec_100k"])
        print(f"  EL:     sum={el_g1.get('sumText')} exact={el_g1.get('exactMatch')} lz={el_g1.get('leadingZeroPreserved')} ms={el_g1.get('elapsedMs')}", flush=True)
        if run_desktop:
            of_g1 = run_com_isolated("Excel.Application", "precision_bigdec", timeout_s=120, file=str(fmap["precision_bigdec_100k"]))
            wp_g1 = run_com_isolated("Ket.Application", "precision_bigdec", timeout_s=120, file=str(fmap["precision_bigdec_100k"]))
            print(f"  Office: sum={of_g1.get('sumText')} exact={of_g1.get('exactMatch')} lz={of_g1.get('leadingZeroPreserved')} ms={of_g1.get('elapsedMs')}", flush=True)
            print(f"  WPS:    sum={wp_g1.get('sumText')} exact={wp_g1.get('exactMatch')} lz={wp_g1.get('leadingZeroPreserved')} ms={wp_g1.get('elapsedMs')}", flush=True)
        else:
            of_g1 = prev.get("office", {"status": "SKIPPED"})
            wp_g1 = prev.get("wps", {"status": "SKIPPED"})
        report["scenarios"]["G1"] = {"label": "Big Decimal Precision & Leading-Zero Fidelity (100K rows)", "excellens": el_g1, "office": of_g1, "wps": wp_g1}
        save()

    if should_run("G2"):
        print("\n[G2] Formula Workbook Open + Full Rebuild Recalc (100K rows, 200,300 formulas)", flush=True)
        prev = report["scenarios"].get("G2", {})
        el_r, of_r, wp_r = [], [], []
        for r in range(args.heavy_rounds):
            st = make_excellens_storage()
            try:
                # ExcelLens opens cached values + runs equivalent 100-office SUM/COUNT/AVG via analysis engine
                o = run_excellens_open(uiprobe, fmap["formula_recalc_100k"], st, timeout=180)
                with ExcelLensSession(uiprobe, st, launch_file=fmap["formula_recalc_100k"]) as s:
                    s.api("/api/status")
                    t1 = time.perf_counter()
                    s.poll_job("analysis/query", {
                        "source": "wb:Data", "headerRow": 1, "rows": ["C3"],
                        "metrics": [
                            {"field": "C2", "aggregate": "sum"},
                            {"field": "C2", "aggregate": "count"},
                            {"field": "C2", "aggregate": "average"},
                        ], "precision": 4,
                    })
                    agg_ms = (time.perf_counter() - t1) * 1000
                    m = s.memory()
                o["analysisSummaryMs"] = round(agg_ms, 2)
                o["totalMs"] = round((o.get("fullReadyMs") or 0) + agg_ms, 2)
                o["peakWSetMB"] = max(o.get("peakWSetMB") or 0, mb(m["peak_wset"]) or 0)
                el_r.append(o)
            finally:
                shutil.rmtree(st, ignore_errors=True)
            if run_desktop:
                of_r.append(run_com_isolated("Excel.Application", "formula_recalc", timeout_s=240, file=str(fmap["formula_recalc_100k"])))
                wp_r.append(run_com_isolated("Ket.Application", "formula_recalc", timeout_s=240, file=str(fmap["formula_recalc_100k"])))
                print(f"  R{r+1} EL: open+idx={el_r[-1].get('fullReadyMs')}ms agg={el_r[-1].get('analysisSummaryMs')}ms | Office: open={of_r[-1].get('openMs')}ms recalc={of_r[-1].get('recalcMs')}ms | WPS: open={wp_r[-1].get('openMs')}ms recalc={wp_r[-1].get('recalcMs')}ms", flush=True)
            else:
                print(f"  R{r+1} EL: open+idx={el_r[-1].get('fullReadyMs')}ms agg={el_r[-1].get('analysisSummaryMs')}ms total={el_r[-1].get('totalMs')}ms peak={el_r[-1].get('peakWSetMB')}MB", flush=True)
        report["scenarios"]["G2"] = {
            "label": "Formula Workbook Open & Recalc (100K rows, 200,300 formulas)",
            "excellens_cached_plus_analysis": summarize_runs(el_r, ["firstReadMs", "fullReadyMs", "analysisSummaryMs", "totalMs", "peakWSetMB"]),
            "office_full_recalc": summarize_runs(of_r, ["openMs", "recalcMs", "totalMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("office_full_recalc", {"status": "SKIPPED"}),
            "wps_full_recalc": summarize_runs(wp_r, ["openMs", "recalcMs", "totalMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("wps_full_recalc", {"status": "SKIPPED"}),
        }
        save()

    if should_run("G3"):
        print("\n[G3] Conditional Formatting 200K rows (COUNTIF/SUMIF/cellIs)", flush=True)
        prev = report["scenarios"].get("G3", {})
        el_r, of_r, wp_r = [], [], []
        for r in range(args.heavy_rounds):
            el_r.append(run_excellens_condfmt(uiprobe, fmap["condfmt_200k"]))
            print(f"  R{r+1} EL: openIdx={el_r[-1].get('openAndIndexMs')}ms condEval={el_r[-1].get('condStatsAndEvalMs')}ms total={el_r[-1].get('totalMs')}ms peak={el_r[-1].get('peakWSetMB')}MB", flush=True)
            if run_desktop:
                of_r.append(run_com_isolated("Excel.Application", "condfmt_open", timeout_s=240, file=str(fmap["condfmt_200k"])))
                wp_r.append(run_com_isolated("Ket.Application", "condfmt_open", timeout_s=240, file=str(fmap["condfmt_200k"])))
                print(f"  R{r+1} Office: open={of_r[-1].get('openMs')}ms eval={of_r[-1].get('displayFormatEvalMs')}ms total={of_r[-1].get('totalMs')}ms peak={of_r[-1].get('peakMainWSetMB')}MB", flush=True)
                print(f"  R{r+1} WPS: open={wp_r[-1].get('openMs')}ms eval={wp_r[-1].get('displayFormatEvalMs')}ms total={wp_r[-1].get('totalMs')}ms peak={wp_r[-1].get('peakTreeWSetMB')}MB", flush=True)
        report["scenarios"]["G3"] = {
            "label": "Conditional Formatting 200K rows (COUNTIF + SUMIF + cellIs)",
            "excellens": summarize_runs(el_r, ["openAndIndexMs", "condStatsAndEvalMs", "totalMs", "peakWSetMB"]),
            "office": summarize_runs(of_r, ["openMs", "displayFormatEvalMs", "totalMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("office", {"status": "SKIPPED"}),
            "wps": summarize_runs(wp_r, ["openMs", "displayFormatEvalMs", "totalMs", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("wps", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group H: Edit & SaveAs Fidelity ----------------
    if should_run("H1"):
        print("\n[H1] Edit Cell B3 & SaveAs Copy on 100K 2-Sheet XLSX", flush=True)
        prev = report["scenarios"].get("H1", {})
        el_r, of_r, wp_r = [], [], []
        out_dir = work_dir / "edit_outputs"
        out_dir.mkdir(exist_ok=True)
        for r in range(args.rounds):
            el_out = out_dir / f"el_edit_{r}.xlsx"
            of_out = out_dir / f"of_edit_{r}.xlsx"
            wp_out = out_dir / f"wp_edit_{r}.xlsx"
            el_r.append(run_excellens_edit_save(uiprobe, fmap["xlsx_100k"], el_out))
            if run_desktop:
                # Work on a disposable copy for Office/WPS so original fixture is never touched even by accident
                src_copy = out_dir / f"src_copy_{r}.xlsx"
                shutil.copy2(fmap["xlsx_100k"], src_copy)
                of_r.append(run_com_isolated("Excel.Application", "edit_save", timeout_s=180, file=str(src_copy), outFile=str(of_out)))
                shutil.copy2(fmap["xlsx_100k"], src_copy)
                wp_r.append(run_com_isolated("Ket.Application", "edit_save", timeout_s=180, file=str(src_copy), outFile=str(wp_out)))
                print(f"  R{r+1} EL: save={el_r[-1].get('editAndSaveMs')}ms peak={el_r[-1].get('peakWSetMB')}MB | Office: save={of_r[-1].get('editAndSaveMs')}ms peak={of_r[-1].get('peakMainWSetMB')}MB | WPS: save={wp_r[-1].get('editAndSaveMs')}ms peak={wp_r[-1].get('peakTreeWSetMB')}MB", flush=True)
                try:
                    src_copy.unlink()
                except Exception:
                    pass
            else:
                print(f"  R{r+1} EL: open={el_r[-1].get('openMs')}ms start={el_r[-1].get('editStartMs')}ms commit={el_r[-1].get('editCommitMs')}ms saveVerify={el_r[-1].get('editSaveVerifyMs')}ms editAndSave={el_r[-1].get('editAndSaveMs')}ms dl={el_r[-1].get('httpDownloadMs')}ms total={el_r[-1].get('totalMs')}ms peak={el_r[-1].get('peakWSetMB')}MB", flush=True)
        report["scenarios"]["H1"] = {
            "label": "Edit B3 & SaveAs Copy (100K rows, 2-sheet XLSX)",
            "excellens": summarize_runs(el_r, ["openMs", "editStartMs", "editCommitMs", "editSaveVerifyMs", "editAndSaveMs", "httpDownloadMs", "httpReceiveMs", "clientWriteMs", "totalMs", "totalWithHttpDownloadMs", "outBytes", "peakWSetMB"]),
            "office": summarize_runs(of_r, ["openMs", "editAndSaveMs", "totalMs", "outBytes", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("office", {"status": "SKIPPED"}),
            "wps": summarize_runs(wp_r, ["openMs", "editAndSaveMs", "totalMs", "outBytes", "peakMainWSetMB", "peakTreeWSetMB"]) if run_desktop else prev.get("wps", {"status": "SKIPPED"}),
        }
        save()

    # ---------------- Group I: Real-World Anonymized Enterprise Stress Files ----------------
    for sid, (label, fpath) in fortest_samples.items():
        timeout_s = 300 if "140mb" in sid or "45mb" in sid else 180
        rounds = 1 if ("140mb" in sid or "45mb" in sid) else args.heavy_rounds
        bench_open(sid, label, fpath, rounds=rounds, timeout_s=timeout_s)

    # ---------------- Verify All Input SHA-256 Unchanged ----------------
    print("\n[Integrity] Verifying all source file SHA-256 digests...", flush=True)
    mismatches = []
    for name, (p, before_hash) in tracked_files.items():
        after_hash = sha256_file(p)
        if after_hash != before_hash:
            mismatches.append({"name": name, "before": before_hash, "after": after_hash})
    report["sourceIntegrity"] = {
        "verifiedFiles": len(tracked_files),
        "allUnchanged": len(mismatches) == 0,
        "mismatches": mismatches,
    }
    requested = only or (supported | (real_ids if args.include_fortest else set()))
    failures = [sid + "/" + engine for sid in sorted(requested)
                for engine, measure in report["scenarios"][sid].items()
                if engine.startswith("excellens") and measure.get("status") != "PASS"]
    report["excellensFailures"] = failures
    report["finished"] = time.strftime("%Y-%m-%dT%H:%M:%S%z")
    save()
    print(f"[Done] Saved to {args.out} | Source SHA-256 allUnchanged={not mismatches}", flush=True)
    if failures or mismatches:
        raise SystemExit("Failed scenarios or source integrity: " + ", ".join(failures + [m["name"] for m in mismatches]))


if __name__ == "__main__":
    main()
