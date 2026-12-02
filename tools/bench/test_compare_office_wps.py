import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import compare_office_wps as bench


class BenchmarkIntegrityTests(unittest.TestCase):
    def test_timeout_reads_owned_pid_even_without_partial_stdout(self):
        def timeout(command, **options):
            options["stdout"].write('WORKER_OWNER:[99, 123.25]\n')
            options["stdout"].flush()
            raise bench.subprocess.TimeoutExpired(command, options["timeout"])
        for creation_time in (123.25, 124.5):
            process = Mock()
            process.create_time.return_value = creation_time
            with patch.object(bench.subprocess, "run", side_effect=timeout), \
                 patch.object(bench.psutil, "Process", return_value=process), \
                 patch.object(bench, "stop_owned_process") as stop:
                result = bench.run_com_worker("Excel.Application", "open_only", 2, {})
                self.assertEqual(result["status"], "TIMEOUT")
                if creation_time == 123.25:
                    stop.assert_called_once_with(process)
                else:
                    stop.assert_not_called()

    def test_partial_failure_is_visible(self):
        runs = [{"status": "PASS", "ms": 3}, {"status": "TIMEOUT", "error": "timeout"}]
        summary = bench.summarize_runs(runs, ["ms"])
        self.assertEqual((summary["status"], summary["passed"], summary["total"]), ("PARTIAL", 1, 2))
        self.assertEqual(summary["runs"], runs)
        self.assertEqual(bench.summarize_runs(runs[1:], ["ms"])["runs"], runs[1:])

    def test_com_worker_can_only_modify_a_copy(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "sample.xls"
            source.write_bytes(b"source")
            def worker(progid, task, timeout, payload):
                target = Path(payload["file"])
                self.assertNotEqual(target, source)
                self.assertEqual(target.read_bytes(), b"source")
                target.write_bytes(b"changed")
                return {"status": "PASS"}
            with patch.object(bench, "run_com_worker", side_effect=worker):
                self.assertEqual(bench.run_com_isolated("Excel.Application", "query_suite", file=str(source))["status"], "PASS")
            self.assertEqual(source.read_bytes(), b"source")

    def test_existing_com_instance_is_rejected(self):
        with patch.object(bench, "hwnd_to_pid", return_value=321), patch.object(bench.psutil, "Process") as process:
            with self.assertRaises(RuntimeError):
                bench.owned_com_process(Mock(Hwnd=42), {321})
            process.assert_not_called()

    def test_query_oracle_rejects_an_omitted_hit_and_wrong_total(self):
        n = 100000
        result = {"loadedRows": n + 1, "searchTailHits": 1, "searchTailAddress": "C100001",
                  "pivotGroups": 101, "pivotIncluded": n,
                  "pivotGrand": ["49720750", "497.2075", "100000", "0.25", "996.25"]}
        ops = {"search_tail": True, "pivot": True}
        bench.validate_ledger_queries(result, n, ops)
        for field, wrong in [("searchTailHits", 0), ("pivotGrand", ["49720749", "497.2075", "100000", "0.25", "996.25"])]:
            with self.subTest(field=field), self.assertRaises(ValueError):
                bench.validate_ledger_queries(dict(result, **{field: wrong}), n, ops)


if __name__ == "__main__":
    unittest.main()
