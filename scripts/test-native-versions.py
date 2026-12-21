"""Isolate native compatibility checks from the user's tags and signing keys."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class NativeVersions(unittest.TestCase):
    def test_history(self):
        tool = Path(__file__).resolve().with_name("native-versions.py")
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)

            def git(*args):
                subprocess.run(["git", "-c", "user.email=test@example.org", "-c", "user.name=Test",
                                "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", *args],
                               cwd=root, check=True, stdout=subprocess.DEVNULL)

            def write(name, text):
                p = root / name
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_text(text)

            def check(mac, windows):
                data = subprocess.check_output([sys.executable, str(tool)], cwd=root)
                self.assertEqual(json.loads(data), {"darwin-arm64":mac, "windows-amd64":windows,
                                                   "android-arm64":"1.2.10"})

            git("init","-q")
            for v in ("1.2.9", "1.2.10"):
                write("internal/release/release.go", f'const Version = "{v}"\nconst CoreAPI = 1\n')
                write("mac/build.sh", f'<key>CFBundleShortVersionString</key><string>{v}</string>')
                if v=="1.2.9":
                    git("add",".")
                    git("commit","-qm","initial")
                    git("tag","v"+v)
            check("1.2.9","1.2.9")
            write("mac/main.swift", "changed")
            check("1.2.10","1.2.9")
            (root/"mac/main.swift").unlink()
            write("windows/desktop_windows.go", "changed")
            check("1.2.9","1.2.10")
            write("internal/core/supervisor.go", "changed")
            check("1.2.10","1.2.10")


if __name__ == "__main__":
    unittest.main()
