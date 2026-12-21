"""After publication, install native changes from the exact signed release."""
import argparse
import ctypes
import filecmp
import fcntl
import os
from pathlib import Path
import platform
import plistlib
import re
import shutil
import subprocess
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
ARCHIVE = "PortRelay-macOS-arm64.zip"
BINARY = "Contents/MacOS/PortRelay"


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def metadata(app):
    if app.is_symlink() or not app.is_dir():
        raise ValueError(f"无效应用目录 {app}")
    run("codesign", "--verify", "--deep", "--strict", app)
    with (app / "Contents/Info.plist").open("rb") as f:
        info = plistlib.load(f)
    if info.get("CFBundleIdentifier") != "local.portrelay.menu":
        raise ValueError("应用标识不匹配")
    return info


def native_change(app, new, temp):
    old_info, info = metadata(app), metadata(new)
    old, version = (d.pop("CFBundleShortVersionString") for d in (old_info, info))
    current, build = (int(d.pop("CFBundleVersion")) for d in (old_info, info))
    if build < current:
        return None
    if old_info != info:
        return "应用元数据"
    # Code signatures include the Info.plist hash. Only strip temporary copies.
    for src, name in ((app, "old"), (new, "new")):
        shutil.copyfile(src / BINARY, temp / name)
        run("codesign", "--remove-signature", temp / name)
    if not filecmp.cmp(temp / "old", temp / "new", shallow=False):
        return "原生程序"

    def resources(bundle):
        return {p.relative_to(bundle) for p in bundle.rglob("*") if p.is_file()
                and "_CodeSignature" not in p.parts and str(p.relative_to(bundle)) not in
                (BINARY, "Contents/Info.plist", "Contents/Resources/portrelay-mac")}

    files = resources(app)
    if files != resources(new) or any(not filecmp.cmp(app / f, new / f, shallow=False) for f in files):
        return "打包资源"
    if current == build:
        return None
    # The parent supervisor is not replaced by a worker hot swap.
    for v in (old, version):
        if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", v):
            return "旧版本信息不可比"
    diff = subprocess.run(["git", "diff", "--quiet", f"refs/tags/v{old}", f"refs/tags/v{version}",
                           "--", "internal/core/supervisor.go"], cwd=ROOT, stderr=subprocess.DEVNULL)
    if diff.returncode:
        return "管理进程变更或缺少版本标签"
    def core_api(tag):
        source = subprocess.check_output(["git", "show", f"refs/tags/v{tag}:internal/release/release.go"],
                                         cwd=ROOT, text=True)
        match = re.search(r"^const CoreAPI = (\d+)$", source, re.M)
        return match.group(1) if match else None

    api = core_api(old)
    if not api or api != core_api(version):
        return "核心通信接口"
    return None


def swap(a, b):
    # RENAME_SWAP on the same volume keeps the old bundle available for rollback.
    rename = ctypes.CDLL(None, use_errno=True).renamex_np
    if rename(os.fsencode(a), os.fsencode(b), 2):
        raise OSError(ctypes.get_errno(), "无法原子替换应用")


def pids(app):
    processes = subprocess.check_output(["ps", "-axo", "pid=,comm="], text=True)
    return {int(pid) for pid, exe in (line.split(None, 1) for line in processes.splitlines() if line.strip())
            if exe == str(app / BINARY)}


def wait_running(app, wanted):
    for _ in range(100):
        if bool(pids(app)) == wanted:
            return
        time.sleep(.15)
    raise TimeoutError("等待 PortRelay 启动或退出超时")


def install(app, new):
    running = pids(app)
    if len(running) > 1:
        raise RuntimeError("发现多个运行实例，未替换")
    if running:
        pid = next(iter(running))
        run("osascript", "-l", "JavaScript", "-e",
            f"ObjC.import('AppKit'); $.NSRunningApplication.runningApplicationWithProcessIdentifier({pid}).terminate")
        wait_running(app, False)
    swapped = False
    try:
        swap(app, new)
        swapped = True
        metadata(app)
        if running:
            run("open", app)
            wait_running(app, True)
    except Exception:
        if swapped:
            try:
                swap(app, new)
            except OSError as error:
                backup = app.parent / (new.parent.name + "-backup.app")
                new.rename(backup)
                raise RuntimeError(f"自动回滚失败，旧应用已保留在 {backup}") from error
        if running and not pids(app):
            run("open", app)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="仅比较，不替换或重启")
    parser.add_argument("--dist", type=Path, default=ROOT / "dist")
    args = parser.parse_args()
    app = Path.home() / "Applications/PortRelay.app"
    if (platform.system(), platform.machine()) != ("Darwin", "arm64") or not app.exists():
        print("未找到当前用户的 Apple Silicon 版 PortRelay，跳过本机更新")
        return
    dist = args.dist.resolve()
    if dist.name != "dist":
        parser.error("请指定已签名的 dist 目录")
    with tempfile.TemporaryDirectory(dir=app.parent, prefix=".portrelay-") as folder:
        temp = Path(folder)
        run("go", "build", "-o", temp / "verify", "./cmd/release", cwd=ROOT)
        # Only unpack the copy whose digest was checked against the signed manifest.
        snapshot = temp / "dist"
        snapshot.mkdir()
        for name in ("release.json", ARCHIVE, "core-darwin-arm64", "core-windows-amd64.exe",
                     "PortRelay-android-arm64.apk", "PortRelay-windows-amd64.zip",
                     "portrelay-linux-arm64", "portrelay-linux-amd64"):
            shutil.copyfile(dist / name, snapshot / name)
        run(temp / "verify", "verify", cwd=temp)
        run("ditto", "-xk", snapshot / ARCHIVE, temp)
        new = temp / app.name
        # GitHub and in-app publication can finish at the same time.
        fd = os.open(app.parent, os.O_RDONLY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            reason = native_change(app, new, temp)
            if not reason:
                print("Mac 原生组件无需更新，保留当前进程")
                return
            print(f"Mac 需要更新 · {reason}")
            if not args.check:
                install(app, new)
                print(f"已替换 {app}")
        finally:
            os.close(fd)


if __name__ == "__main__":
    main()
