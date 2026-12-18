"""Measure directed legs on the private SSH fleet and send counts to the local core."""
import argparse
import concurrent.futures
import http.client
import ipaddress
import json
import os
from pathlib import Path
import secrets
import select
import shlex
import statistics
import subprocess
import sys
import time

root = Path(__file__).resolve().parent
worker = root / "link-worker.py"
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--interface", default="", help="local adapter, default: system route")
parser.add_argument("--ssh-config")
parser.add_argument("--port", type=int, default=16380, help="local PortRelay web port")
parser.add_argument("--watch", action="store_true", help="repeat five minutes after each run")
parser.add_argument("--output", type=Path, help="also save JSON report")
args = parser.parse_args()


def api(report=None):
    host = "127.0.0.1:%d" % args.port
    c = http.client.HTTPConnection(host, timeout=6)
    try:
        headers = {"X-PortRelay": "save", "Origin": "http://" + host, "Content-Type": "application/json"}
        c.request("POST" if report else "GET", "/api/links",
                  json.dumps(report) if report else None, headers)
        response = c.getresponse()
        body = response.read()
        if response.status >= 300:
            raise RuntimeError("PortRelay HTTP %s %s" % (response.status, body.decode()[:120]))
        return json.loads(body) if body else None
    finally:
        c.close()


def inventory(name):
    rows = []
    for line in (root / name).read_text().splitlines():
        parts = line.partition("#")[0].split()
        if not parts:
            continue
        if len(parts) not in (2, 3) or not 0 < int(parts[1]) < 65536:
            raise ValueError("Invalid SSH inventory: " + name)
        ipaddress.IPv4Address(parts[0])
        rows.append(parts)
    return rows


def command(line):
    if not line:
        return [sys.executable, "-u", str(worker)]
    ssh = ["ssh", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oConnectTimeout=30"]
    if args.ssh_config:
        ssh.extend(["-F", args.ssh_config])
    if len(line) == 3:
        ssh.extend(["-J", line[2]])
    remote = ('py=$(command -v python3 || command -v python); '
              'exec runuser -u nobody -- timeout 150 "$py" -u -c ' + shlex.quote(worker.read_text()))
    return ssh + ["-p", line[1], "root@" + line[0], remote]


def line_before(process, deadline):
    if select.select([process.stdout], [], [], max(0, deadline-time.monotonic()))[0]:
        return process.stdout.readline().strip()
    return ""


def run():
    state = api()
    if state["paused"]:
        raise RuntimeError("转发已暂停")
    network = state["network"]
    nodes = [v for v in inventory("fleet.txt") if v[0] in state["nodes"]]
    targets = [v for v in inventory("exits.txt") if v[0] in state["targets"]]
    lines = [[]] + nodes + targets
    hosts = ["local"] + [v[0] for v in lines[1:]]
    if not nodes or len(hosts) > 32 or len(set(hosts)) != len(hosts):
        raise ValueError("Need 1–31 distinct remote IPv4 addresses including a relay")
    sources = list(range(len(nodes)+1))
    port, secret = 43000 + secrets.randbelow(5000), os.urandom(32).hex()
    processes = {}
    deadline = time.monotonic()+90

    def prepare(i):
        p = subprocess.Popen(command(lines[i]), stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        processes[i] = p
        try:
            p.stdin.write(json.dumps([i, hosts, port, secret, sources, args.interface])+"\n")
            p.stdin.flush()
            return line_before(p, deadline) == "ready"
        except BrokenPipeError:
            return False

    try:
        with concurrent.futures.ThreadPoolExecutor(len(lines)) as pool:
            ready = [i for i, ok in enumerate(pool.map(prepare, range(len(lines)))) if ok]
        for i in set(range(len(lines))) - set(ready):
            print("未就绪，跳过", hosts[i], file=sys.stderr)
        if 0 not in ready or len(ready) < 2:
            raise RuntimeError("没有可测链路")
        for i in ready:
            processes[i].stdin.write(json.dumps(ready)+"\n")
            processes[i].stdin.flush()
        results = {}
        deadline = time.monotonic()+25
        for i in ready:
            raw = line_before(processes[i], deadline)
            if raw:
                results[i] = json.loads(raw)
        links = []
        for a in sources:
            for b in ready:
                if not b or a == b or a not in results or b not in results:
                    continue
                arrived = results[b][0].get(str(a), 0)
                replies = results[a][1].get(str(b), [])
                links.append(dict(**{"from": hosts[a]}, to=hosts[b], sent=24,
                                  arrived=arrived, returned=len(replies),
                                  medianMS=statistics.median(replies) if replies else 0))
                print(hosts[a], "→", hosts[b], "24 /", arrived, "/", len(replies))
        if not links:
            raise RuntimeError("无有效样本")
        report = dict(at=int(time.time()), network=network, interface=args.interface, links=links)
        if args.output:
            args.output.write_text(json.dumps(report, indent=2))
        api(report)
    finally:
        for p in processes.values():
            try:
                p.stdin.close()
            except BrokenPipeError:
                pass
            if p.poll() is None:
                p.terminate()
        for p in processes.values():
            try:
                p.wait(timeout=2)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait()


if __name__ == "__main__":
    while True:
        try:
            run()
        except Exception as error:
            if not args.watch:
                raise
            print(error, file=sys.stderr)
        if not args.watch:
            break
        time.sleep(300)
