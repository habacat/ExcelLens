"""Check the tag preflight against a temporary repository with real Git blobs."""
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import verify_release as verify


class ReleaseInputTests(unittest.TestCase):
    def test_manifest_file_and_embedded_asset_must_equal_the_tag_bytes(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)

            def git(*args):
                return subprocess.check_output(["git", *args], cwd=root)

            git("init", "--quiet")
            (root / "tools").mkdir()
            (root / "internal" / "ui").mkdir(parents=True)
            (root / ".gitattributes").write_bytes(b"* text=auto eol=lf\n")
            manifest = ["README.md"]
            (root / "tools/release-files.json").write_bytes(json.dumps(manifest).encode())
            for name in ("go.mod", "go.sum", "build.ps1", "package.json", "package-lock.json",
                         "tsconfig.json", "tsconfig.app.json", "eslint.config.mjs", "README.md", "internal/ui/app.css"):
                (root / name).write_bytes(b"first\nsecond\n")
            git("add", ".")
            git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--quiet", "-m", "fixture")
            with patch.object(verify, "ROOT", root):
                tree = verify.source_tree("HEAD")
                self.assertEqual(verify.verify_build_inputs("1.0.0", tree)["result"], "PASS")
                for name in ("README.md", "internal/ui/app.css"):
                    changed = root / name
                    changed.write_bytes(b"first\r\nsecond\r\n")
                    with self.assertRaisesRegex(ValueError, "Working file bytes differ"):
                        verify.verify_build_inputs("1.0.0", tree)
                    changed.write_bytes(b"first\nsecond\n")


if __name__ == "__main__":
    unittest.main()
