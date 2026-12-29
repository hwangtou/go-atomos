import unittest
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


if __name__ == "__main__":
    unittest.main()
