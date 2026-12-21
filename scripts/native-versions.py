"""Find the oldest compatible native package in the consecutive release history."""
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile

COMMON = ("internal/core/supervisor.go", "internal/core/signal_other.go",
          "internal/release/release.go", "android/assets/client.json", "LICENSE")
PATHS = {
    "darwin-arm64": COMMON + ("mac/*.swift", "mac/build.sh"),
    "windows-amd64": COMMON + ("windows/*.go", "internal/desktop/*.go", "icons/*",
                                "cmd/portrelay/*.syso", "internal/core/desktop_windows.go",
                                "scripts/install-windows.ps1", "scripts/build-windows.sh"),
}


def normalize(path, data):
    if path == "internal/release/release.go":
        return re.search(rb"(?m)^const CoreAPI = [0-9]+$", data).group()
    if path == "mac/build.sh":
        return re.sub(rb"(<key>CFBundle(?:ShortVersionString|Version)</key>\s*<string>)[0-9.]+</string>",
                      rb"\g<1></string>", data)
    return data


def snapshot(files):
    return {name: normalize(name, data) for name, data in files
            if not name.endswith("_test.go")}


def git(*args):
    return subprocess.check_output(["git", "-C", os.getenv("PORTRELAY_SOURCE_REPO") or ".", *args])


def main():
    version = re.search(r'(?m)^const Version = "([0-9.]+)"', Path("internal/release/release.go").read_text()).group(1)
    versions = {"android-arm64": version}
    tags = git("tag", "--merged", "HEAD", "--sort=-version:refname", "--list", "v*").decode().splitlines()
    for platform, patterns in PATHS.items():
        versions[platform] = version
        current = snapshot((p.as_posix(), p.read_bytes()) for pattern in patterns
                           for p in Path(".").glob(pattern) if p.is_file())
        for tag in tags:
            if not re.fullmatch(r"v\d+\.\d+\.\d+", tag):
                continue
            if tuple(map(int, tag[1:].split("."))) >= tuple(map(int, version.split("."))):
                continue
            paths = git("ls-tree", "-r", "--name-only", "refs/tags/"+tag).decode().splitlines()
            names = [name for name in paths if any(Path(name).match(p) for p in patterns)]
            if set(current) != {n for n in names if not n.endswith("_test.go")}:
                break
            data = git("archive", "refs/tags/"+tag, "--", *names)
            with tarfile.open(fileobj=io.BytesIO(data)) as archive:
                old = snapshot((f.name, archive.extractfile(f).read()) for f in archive if f.isfile())
            if current != old:
                break
            versions[platform] = tag[1:]
    print(json.dumps(versions))


if __name__ == "__main__":
    main()
