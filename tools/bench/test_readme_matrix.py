"""Regression tests for comparisons displayed in the README."""
import unittest

from readme_matrix import compared_value, open_time


class ReadmeMatrixTests(unittest.TestCase):
    def test_only_strict_visible_advantages_are_bold(self):
        app = {"status": "PASS", "ms": 2, "rows": 100}
        peers = [{"status": "PASS", "ms": 3, "rows": 90},
                 {"status": "PASS", "ms": 4, "rows": 80}]
        self.assertEqual(compared_value(app, "ms", peers), "**2**")
        self.assertEqual(compared_value(app, "rows", peers, higher=True), "**100**")
        for other in (1, 2, 2.001):
            with self.subTest(other=other):
                self.assertEqual(compared_value(app, "ms", [peers[0], dict(peers[1], ms=other)]), "2")

    def test_missing_or_incomplete_runs_have_no_winner(self):
        app = {"status": "PASS", "ms": 2}
        for other in ({"status": "TIMEOUT"}, {"status": "SKIPPED"}, {"status": "PASS"}):
            with self.subTest(other=other):
                self.assertEqual(compared_value(app, "ms", [{"status": "PASS", "ms": 3}, other]), "2")
        self.assertEqual(compared_value({"status": "SKIPPED"}, "ms", []), "未测")

    def test_openings_need_the_same_rows_and_one_sheet(self):
        app = {"status": "PASS", "loadedRows": 100, "fullReadyMs": 10}
        native = {"status": "PASS", "loadedRows": 100, "sheetCount": 1, "openMs": 20}
        case = {"excellens_cold": app, "office_cold": native, "wps_cold": native}
        self.assertEqual(open_time(case, "cold"), "**10**")
        for other in (dict(native, sheetCount=2), dict(native, loadedRows=90), {"status": "TIMEOUT"}):
            with self.subTest(other=other):
                self.assertEqual(open_time(dict(case, wps_cold=other), "cold"), "10")


if __name__ == "__main__":
    unittest.main()
