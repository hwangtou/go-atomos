import json
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import time
import unittest

import endurance
from endurance import verify


class TestEvidence(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        samples = [f"elapsed={i//60}h{i%60}m0s calls={i*600} heap=100 goroutines=10 queued=0 pending=0"
                   for i in range(1441)]
        cls.full = "\n".join(["start=2026-01-01T00:00:00Z duration=24h0m0s short=false"] +
                             samples + ["--- PASS: TestRC2Endurance (86401.03s)", "PASS"])

    def test_full(self):
        self.assertEqual(verify(self.full, 0)["calls"], 864000)

    def test_incomplete(self):
        for bad in (self.full.replace("short=false", "short=true"), self.full[:-5],
                    self.full.replace("calls=864000", "calls=0"), self.full+self.full,
                    self.full.replace("elapsed=1h2m", "missing=1h2m"),
                    self.full.replace("queued=0", "queued=1"),
                    self.full.replace("pending=0\n---", "pending=1\n---")):
            with self.assertRaises(ValueError):
                verify(bad, 0)
        with self.assertRaises(ValueError):
            verify(self.full, 1)

    def test_exit_and_checksum(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp)
            log = path / "endurance.log"
            log.write_text(self.full)
            with self.assertRaisesRegex(ValueError, "no recorded exit"):
                endurance.verify_file(log)
            log.with_suffix(".exit").write_text("0\n")
            meta = dict(state="passed", commit="example", log_sha256=endurance.digest(log))
            endurance.save(path / "run.json", meta)
            self.assertEqual(endurance.status(path)["state"], "passed")
            self.assertEqual(endurance.verify_file(log)["commit"], "example")
            log.write_text(self.full.replace("heap=100", "heap=101"))
            with self.assertRaisesRegex(ValueError, "checksum"):
                endurance.status(path)

    def test_interrupted_recorder(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp)
            log = path / "endurance.log"
            log.write_text("start\n")
            meta = dict(state="started", recorder_pid=os.getpid(), test_pid=os.getpid(),
                        heartbeat=time.time())
            for changed, expected in (({}, "started"), (dict(heartbeat=0), "interrupted"),
                                      (dict(test_pid=2147483647), "interrupted"),
                                      (dict(recorder_pid=2147483647), "interrupted")):
                endurance.save(path / "run.json", {**meta, **changed})
                self.assertEqual(endurance.status(path)["state"], expected)
            endurance.save(path / "run.json", meta)
            os.utime(log, (0, 0))
            self.assertEqual(endurance.status(path)["state"], "interrupted")
            self.assertFalse(log.with_suffix(".exit").exists())

    @unittest.skipUnless(sys.platform.startswith("linux"), "Linux process state")
    def test_zombie_is_not_live(self):
        with subprocess.Popen([sys.executable, "-c", "pass"]) as child:
            os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOWAIT)
            self.assertFalse(endurance.alive(child.pid))

    def test_failed_child_exit_is_recorded(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp)
            meta = dict(heartbeat=time.time())
            rc = endurance.supervise([sys.executable, "-c", "raise SystemExit(7)"],
                                     path, path, meta, True)
            self.assertEqual(rc, 7)
            self.assertEqual((path / "endurance.exit").read_text(), "7\n")
            with self.assertRaises(ValueError):
                endurance.verify_file(path / "endurance.log")

    def test_time_gap_terminates_child(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp)
            meta = dict(heartbeat=time.time() - 100)
            with self.assertRaisesRegex(ValueError, "Recorder gap"):
                endurance.supervise([sys.executable, "-c", "import time; time.sleep(120)"],
                                    path, path, meta, True)
            self.assertNotEqual(meta["test_exit"], 0)

    def test_detach_refuses_existing_directory(self):
        with TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ValueError, "fresh directory"):
                endurance.detach(endurance.ROOT, Path(tmp))


if __name__ == "__main__":
    unittest.main()
