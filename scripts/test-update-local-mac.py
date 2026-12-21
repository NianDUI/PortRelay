"""Exercise native update decisions on copies only. No application is launched."""
import importlib.util
from pathlib import Path
import plistlib
import platform
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("mac_update", Path(__file__).with_name("update-local-mac.py"))
mac = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mac)


@unittest.skipUnless(platform.system() == "Darwin", "macOS only")
class LocalUpdate(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.app = self.dir / "PortRelay.app"
        self.new = self.dir / "stage/PortRelay.app"
        mac.run("ditto", "-xk", mac.ROOT / "dist" / mac.ARCHIVE, self.new.parent)
        shutil.copytree(self.new, self.app)
        self.marker = Path("Contents/Resources/test-resource")

    def sign(self):
        mac.run("codesign", "--force", "--sign", "-", self.app, stderr=subprocess.PIPE)

    def reason(self):
        return mac.native_change(self.app, self.new, self.dir)

    def test_core_only_and_resource(self):
        (self.app / "Contents/Resources/portrelay-mac").write_bytes(b"older embedded worker")
        self.sign()
        self.assertIsNone(self.reason())
        (self.app / self.marker).write_text("old")
        self.sign()
        self.assertEqual(self.reason(), "打包资源")
        mac.install(self.app, self.new)
        self.assertFalse((self.app / self.marker).exists())
        self.assertTrue((self.new / self.marker).exists())

    def test_downgrade_and_metadata(self):
        file = self.app / "Contents/Info.plist"
        info = plistlib.loads(file.read_bytes())
        info["LSUIElement"] = not info["LSUIElement"]
        file.write_bytes(plistlib.dumps(info))
        self.sign()
        self.assertEqual(self.reason(), "应用元数据")
        info["CFBundleVersion"] = str(int(info["CFBundleVersion"]) + 1)
        file.write_bytes(plistlib.dumps(info))
        self.sign()
        self.assertIsNone(self.reason())

    def test_invalid_bundle(self):
        (self.new / "Contents/Resources/LICENSE").write_text("changed")
        with self.assertRaises(subprocess.CalledProcessError):
            self.reason()

    def test_rollback(self):
        (self.app / self.marker).write_text("old")
        self.sign()
        with patch.object(mac, "metadata", side_effect=ValueError("invalid")):
            with self.assertRaises(ValueError):
                mac.install(self.app, self.new)
        self.assertTrue((self.app / self.marker).exists())
        mac.metadata(self.app)

    def test_running_app_reopens(self):
        with patch.object(mac, "pids", side_effect=[{123}, set(), {456}]), \
                patch.object(mac, "run") as commands:
            mac.install(self.app, self.new)
        self.assertEqual(commands.call_args_list[0][0][0], "osascript")
        commands.assert_called_with("open", self.app)


if __name__ == "__main__":
    unittest.main()
