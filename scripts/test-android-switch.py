"""Check the arm64 APK on a disposable API 31 emulator. No physical device access."""
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import subprocess
import tempfile
import threading
import time

SDK = Path(os.environ.get("ANDROID_HOME") or os.environ.get("ANDROID_SDK_ROOT")
           or Path.home() / "Library/Android/sdk")
APK = Path(__file__).resolve().parents[1] / "dist/PortRelay-android-arm64.apk"
IMAGE = "system-images/android-31/google_apis/arm64-v8a"


class TCP(socketserver.BaseRequestHandler):
    def handle(self):
        while data := self.request.recv(16384):
            self.request.sendall(data)


class UDP(socketserver.BaseRequestHandler):
    def handle(self):
        data, sock = self.request
        if len(data) == 800:
            self.server.last_packet = data
        sock.sendto(data, self.client_address)


def check(adb, tcp, udp):
    web = int(adb("forward", "tcp:0", "tcp:16380"))
    local = int(adb("forward", "tcp:0", "tcp:63821"))

    def api(config=None):
        conn = http.client.HTTPConnection("127.0.0.1", web, timeout=4)
        try:
            headers = {"Host": "127.0.0.1:16380", "Origin": "http://127.0.0.1:16380",
                       "Content-Type": "application/json", "X-PortRelay": "save"}
            if config is None:
                conn.request("GET", "/api/state", headers=headers)
            else:
                conn.request("POST", "/api/config", json.dumps(config), headers)
            response = conn.getresponse()
            body = response.read()
            if not 200 <= response.status < 300:
                raise RuntimeError(response.status, body[:150])
            return json.loads(body) if body else None
        finally:
            conn.close()

    for _ in range(50):
        try:
            state = api()
            if state.get("interfaceOptions"):
                break
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(0.5)
    else:
        raise RuntimeError("No emulator network or management endpoint")
    pid, cfg = state["pid"], state["config"]
    if cfg["interface"] != "auto" or any(not r.get("disabled") for r in cfg["routes"]):
        raise RuntimeError("Expected the unused default profile")
    target = f"10.0.2.2:{tcp.server_address[1]}"
    cfg["routes"] = [dict(name="switch", protocol="both", listen="127.0.0.1:63821", direct=target)]
    api(cfg)
    # Reuse the client endpoint throughout. A new random source port on
    # each handover would sidestep a stale UDP association.
    # The Android shell can split "printf | nc" into hundreds of writes.
    # Give nc a complete regular file so each read sends one datagram.
    def send_udp(token, endpoint, options):
        path = "/data/local/tmp/portrelay-echo"
        return adb("shell", f"printf {token} > {path} && toybox nc -4 -u {options} {endpoint} < {path}")

    def ready(want):
        # A cold boot can briefly announce wlan0, withdraw it, and add
        # it again. Require a stable choice on both sides of the direct
        # readiness checks. Never retry a failed PortRelay echo.
        stable = 0
        previous = ""
        start = time.monotonic()
        while time.monotonic() - start < 50:
            state = api()
            if state["pid"] != pid:
                raise RuntimeError("Core restarted during handover")
            current = state.get("interfaces", {}).get(target)
            if current != previous:
                print("Selected interface", current, flush=True)
                previous = current
            if current != want:
                stable = 0
                time.sleep(0.3)
                continue
            # During DHCP Android may advertise the interface before the
            # route is usable. This is a direct readiness probe only.
            probe = secrets.token_hex(400)
            try:
                echoed = send_udp(probe, f"10.0.2.2 {tcp.server_address[1]}", "-w 3 -q 1")
            except subprocess.CalledProcessError:
                stable = 0
                time.sleep(0.3)
                continue
            if echoed == probe and api()["interfaces"].get(target) == want:
                stable += 1
                if stable == 2:
                    break
            else:
                stable = 0
        else:
            raise RuntimeError("Emulator route or direct UDP unavailable", want, previous)

    udp_port = 28173
    for index, want in enumerate(["eth0", "wlan0", "eth0", "wlan0"]):
        preferred, other = ("wifi", "data") if want == "wlan0" else ("data", "wifi")
        adb("shell", "svc", preferred, "enable")
        adb("shell", "svc", other, "disable")
        ready(want)
        if index == 1:
            # Only the verified disposable AVD receives these key events.
            for key, power in [("KEYCODE_SLEEP", "Asleep"), ("KEYCODE_WAKEUP", "Awake")]:
                adb("shell", "input", "keyevent", key)
                for _ in range(30):
                    if "mWakefulness=" + power in adb("shell", "dumpsys", "power"):
                        break
                    time.sleep(0.2)
                else:
                    raise RuntimeError("Emulator power transition failed", power)
                time.sleep(2)
            ready(want)
            resumed = api()
            if resumed["pid"] != pid or resumed["interfaces"].get(target) != want:
                raise RuntimeError("Core or network changed across screen wake")
            print("Screen off/on via", want, "PID", pid, flush=True)
        source = adb("shell", "ip", "-o", "-4", "addr", "show", "dev", want).split(" inet ")[1].split("/")[0]
        token = secrets.token_hex(400)
        reply = send_udp(token, "127.0.0.1 63821", f"-p {udp_port} -w 4 -q 2")
        arrived = getattr(udp, "last_packet", None) == token.encode()
        if reply != token or not arrived:
            raise RuntimeError("UDP echo failed", want, "arrived at host", arrived,
                               "current interface", api()["interfaces"].get(target))
        with socket.create_connection(("127.0.0.1", local), timeout=6) as sock:
            payload = os.urandom(16384)
            sock.sendall(payload)
            with sock.makefile("rb") as stream:
                if stream.read(len(payload)) != payload:
                    raise RuntimeError("TCP echo failed", want)
            for _ in range(10):
                connections = adb("shell", "ss -tn 2>/dev/null").splitlines()
                matches = [line for line in connections if target in line and "ESTAB" in line]
                if matches:
                    break
                time.sleep(0.15)
            if not any(source + ":" in line for line in matches):
                raise RuntimeError("TCP source mismatch", want, source, matches, api()["interfaces"])
        if api()["pid"] != pid:
            raise RuntimeError("Core restarted during transfer")
        print(f"PID {pid} via {want} ({source}) TCP 16384 UDP 800 OK", flush=True)


def run(home):
    name = "prswitch" + secrets.token_hex(5)
    avd = home / (name + ".avd")
    avd.mkdir()
    (home / (name + ".ini")).write_text(f"avd.ini.encoding=UTF-8\npath={avd}\ntarget=android-31\n")
    (avd / "config.ini").write_text(
        f"AvdId={name}\nimage.sysdir.1={IMAGE}/\nabi.type=arm64-v8a\nhw.cpu.arch=arm64\n"
        "hw.cpu.ncore=4\nhw.ramSize=2048\nhw.lcd.width=1080\nhw.lcd.height=1920\n"
        "hw.lcd.density=420\ntag.id=google_apis\ndisk.dataPartition.size=2G\n")
    port = "5584"
    serial = "emulator-" + port
    tool = str(SDK / "platform-tools/adb")
    if serial in subprocess.check_output([tool, "devices"], text=True):
        raise RuntimeError("Test emulator port already in use")

    def adb(*args):
        return subprocess.check_output([tool, "-s", serial, *args], timeout=30, text=True).strip()

    with (home / "emulator.log").open("w") as log:
        proc = subprocess.Popen([SDK / "emulator/emulator", "-avd", name, "-port", port,
                                 "-no-window", "-no-audio", "-no-boot-anim", "-no-snapshot",
                                 "-gpu", "swiftshader_indirect"], stdout=log, stderr=log,
                                env=dict(os.environ, ANDROID_AVD_HOME=str(home)))
        try:
            for _ in range(150):
                if proc.poll() is not None:
                    raise RuntimeError((home / "emulator.log").read_text()[-1200:])
                if serial + "\tdevice" in subprocess.check_output([tool, "devices"], text=True):
                    if adb("shell", "getprop", "sys.boot_completed") == "1":
                        break
                time.sleep(1)
            else:
                raise TimeoutError("Emulator boot")
            if adb("emu", "avd", "name").splitlines()[0] != name:
                raise RuntimeError("Unexpected emulator")
            adb("install", "--no-incremental", str(APK))
            adb("shell", "am", "start", "-n", "local.portrelay/.Main")
            with socketserver.ThreadingTCPServer(("127.0.0.1", 0), TCP) as tcp, \
                    socketserver.ThreadingUDPServer(tcp.server_address, UDP) as udp:
                for service in (tcp, udp):
                    service.daemon_threads = True
                    threading.Thread(target=service.serve_forever, daemon=True).start()
                try:
                    check(adb, tcp, udp)
                finally:
                    tcp.shutdown()
                    udp.shutdown()
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


if __name__ == "__main__":
    if not APK.is_file() or not (SDK / IMAGE / "system.img").is_file():
        raise SystemExit("Build the APK and install the Android 31 Google APIs ARM64 image first")
    with tempfile.TemporaryDirectory() as temp:
        run(Path(temp))
