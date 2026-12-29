import io
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from release_notices import add_notices, linked_modules


class Notices(unittest.TestCase):
    def test_module_inventory(self):
        entry = "\tdep\texample.org/one\tv1.0.0\th1:example\n"
        self.assertEqual(linked_modules(entry + entry), ["example.org/one@v1.0.0"])
        for bad in ("", entry + " => ../local", "dep missing v1", "dep ../outside v1 h1:x"):
            with self.assertRaises(ValueError):
                linked_modules(bad)

    def test_require_license_and_include_nested_notices(self):
        with TemporaryDirectory() as work:
            root = Path(work)
            out = io.BytesIO()
            (root / "NOTICE").write_text("Credit")
            with self.assertRaises(ValueError):
                add_notices(out, "module", root, root.rglob("*"))
            (root / "LICENSE").write_text("Terms")
            (root / "LICENSE.libyaml").write_text("Other terms")
            (root / "part").mkdir()
            (root / "part" / "NOTICE.txt").write_text("Nested")
            (root / "copyright.go").write_text("Source code")
            add_notices(out, "module", root, root.rglob("*"))
            self.assertIn(b"Nested", out.getvalue())
            self.assertIn(b"Other terms", out.getvalue())
            self.assertNotIn(b"Source code", out.getvalue())


if __name__ == "__main__":
    unittest.main()
