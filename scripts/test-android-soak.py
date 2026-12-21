"""Regression checks using synthetic records, never evidence of device battery life."""
import csv
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class IdleEvidence(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)

    def sample(self, mode, state=("off", "IDLE", "false"), *, old=False):
        path = self.root / (mode + ".csv")
        with path.open("w", newline="", encoding="utf-8") as stream:
            out = csv.writer(stream)
            out.writerow(["elapsed", "mode", "device", "core_pid", "build", "level"]
                         + ([] if old else ["screen", "deep_state", "forced_idle"]))
            for t in range(0, 28801, 600):
                row = [t, mode, "physical", "" if mode == "baseline" else "100", "34", 90]
                if not old:
                    row.extend(state if t == 600 else ("off", "ACTIVE", "false"))
                out.writerow(row)
        return str(path)

    def analyze(self, *args):
        script = Path(__file__).with_name("analyze-android-soak.py")
        return subprocess.run([sys.executable, str(script), *args], capture_output=True, text=True)

    def test_both_groups(self):
        result = self.analyze("--require-doze", "--battery", self.sample("battery"),
                              "--baseline", self.sample("baseline"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count("深度空闲 1 次"), 2)

    def test_no_false_positive_in_baseline(self):
        for state in [("off", "ACTIVE", "false"), ("off", "IDLE_MAINTENANCE", "false"),
                      ("on", "IDLE", "false"), ("off", "IDLE", "unknown"),
                      ("off", "IDLE", "true")]:
            with self.subTest(state=state):
                result = self.analyze("--require-doze", "--battery", self.sample("battery"),
                                      "--baseline", self.sample("baseline", state))
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("相对基线变化", result.stdout)

    def test_legacy(self):
        path = self.sample("battery", old=True)
        self.assertEqual(self.analyze("--battery", path).returncode, 0)
        self.assertNotEqual(self.analyze("--require-doze", "--battery", path).returncode, 0)


if __name__ == "__main__":
    unittest.main()
