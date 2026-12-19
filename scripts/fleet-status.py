"""Read the authenticated SSH stream in memory. Do not log the config."""
import json
import sys


def unique(items):
    obj = {}
    for key, value in items:
        name = key.lower()
        if name in obj:
            raise ValueError("duplicate key")
        obj[name] = value
    return obj


def check(source):
    running = json.loads(source.readline())
    pid, build = running["PID"], running.get("Build", 0)
    if type(pid) is not int or pid <= 0 or type(build) is not int:
        raise ValueError()
    listeners = set()
    for line in source:
        if line.strip() == f"config {pid}".encode():
            break
        proto, number = line.split()
        listeners.add((proto.decode(), int(number, 16)))
    else:
        raise ValueError()
    config = json.loads(source.read(), object_pairs_hook=unique)
    if config["mode"] != "server" or not config["host"]:
        raise ValueError()
    first, last = config["ports"]
    main = config.get("control", 0)
    backup = config.get("controlbackup", 0)
    quic = config.get("quic", False)
    if type(quic) is not bool or any(type(x) is not int for x in (main, backup, first, last)):
        raise ValueError()
    if not 1 <= first <= last <= 65535 or last-first >= (1000 if main else 64):
        raise ValueError()
    if backup and (not main or main == backup):
        raise ValueError()
    for port in (main, backup):
        if not 0 <= port <= 65535 or first <= port <= last:
            raise ValueError()
    print(f"active · PID {pid} · 核心构建 {build or '未知'}")
    expected = [("control", main), ("controlBackup", backup)] if main else [
        ("固定端口", port) for port in range(first, last+1)
    ]
    ok = True
    for name, port in expected:
        if not port:
            print(name, "未配置")
            continue
        for proto in (("tcp", "udp") if quic else ("tcp",)):
            bound = (proto, port) in listeners
            print(name, port, proto, "已监听" if bound else "未监听或不可读取")
            ok &= bound
    return ok


if __name__ == "__main__":
    try:
        sys.exit(0 if check(sys.stdin.buffer) else 1)
    except (ValueError, KeyError, TypeError, AttributeError):
        sys.exit("无法验证核心状态或服务端端口配置")
