"""Validate PortRelay's on-device CSV. Battery readings describe the whole device."""
import argparse
import csv
import re
from pathlib import Path

def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def load(path, mode):
    with path.open(encoding="utf-8") as stream:
        rows = list(csv.DictReader(stream))
    require(len(rows) >= 2, "没有足够的采样记录")
    for key in ("mode", "device", "build", "core_pid"):
        require(len({row[key] for row in rows}) == 1, f"{key} 发生变化")
    require(rows[0]["mode"] == mode, "采样模式不符")
    require(rows[0]["core_pid"].isdigit() if mode != "baseline" else not rows[0]["core_pid"],
            "核心状态与采样模式不符")
    ts = [int(r["elapsed"]) for r in rows]
    require(ts[0] <= 1 and all(a < b for a, b in zip(ts, ts[1:])), "时间序列不连续")
    gap = max(b - a for a, b in zip(ts, ts[1:]))
    print(f"{mode} · {rows[0]['device']} · 构建 {rows[0]['build']} · {ts[-1]} 秒 · 最大采样间隔 {gap} 秒")
    if mode == "switch":
        require(gap <= 6, "切网期间采样中断")
    else:
        require(rows[0]["device"] == "physical", "耗电验收必须使用真机")
        require(ts[-1] >= 28800 and gap <= 1200, "耗电验收需要至少 8 小时，且采样间隔不超过 20 分钟")
        require(all(0 <= int(r["level"]) <= 100 for r in rows), "电量数据无效")
    return rows


def check_switch(rows, seconds=180):
    require(seconds >= 30 and int(rows[-1]["elapsed"]) >= seconds, "切网采样未覆盖预定时长")
    require(rows[0]["transport"] == rows[-1]["transport"] == "wifi", "开始与结束时必须处于 Wi-Fi")
    require(all(re.fullmatch("[a-f0-9]{16}", r["network"] or "") for r in rows), "核心网络摘要缺失或无效")
    stages = []
    for r in rows:
        net = r["transport"]
        if net not in ("wifi", "mobile"):
            continue
        if not stages or stages[-1][0] != net:
            stages.append((net, []))
        stages[-1][1].append(r)
    require([name for name, _ in stages] == ["wifi", "mobile", "wifi"], "需要完整的 Wi-Fi → 移动网络 → Wi-Fi 记录")
    previous = None
    for name, batch in stages:
        valid = batch
        require(len(valid) >= 2 and valid[-1]["network"] == valid[-2]["network"], "核心未稳定响应")
        last = valid[-1]["network"]
        require(last != previous, "切网后核心网络标识未更新")
        first = next(r for r in valid if r["network"] != previous)
        transitions = sum(a["network"] != b["network"] for a, b in zip(valid, valid[1:]))
        print(f"{name} · 检测到网络后约 {int(first['elapsed']) - int(batch[0]['elapsed'])} 秒首次采到新标识，阶段内另有 {transitions} 次变化")
        previous = last
    if rows[0]["device"] != "physical":
        print("仅验证采样流程，模拟器结果不能用于真机验收。")


def report_idle(rows, strict):
    off = sum(r.get("screen") == "off" for r in rows)
    deep = sum(r.get("screen") == "off" and r.get("deep_state") == "IDLE"
               and r.get("forced_idle") == "false" for r in rows)
    forced = sum(r.get("forced_idle") == "true" for r in rows)
    unknown = sum(r.get("screen") not in ("on", "off")
                  or r.get("deep_state") in (None, "", "unknown")
                  or r.get("forced_idle") not in ("true", "false") for r in rows)
    print(f"共 {len(rows)} 次采样 · 熄屏 {off} 次 · 熄屏且未强制的深度空闲 {deep} 次"
          f" · 强制空闲 {forced} 次 · 状态不完整 {unknown} 次")
    if strict:
        require(not forced, "记录中存在强制空闲，不能用于自然待机验收")
        require(deep > 0, "未采到熄屏且未强制的深度空闲状态")


def rate(rows):
    hours = (int(rows[-1]["elapsed"]) - int(rows[0]["elapsed"])) / 3600
    return (int(rows[0]["level"]) - int(rows[-1]["level"])) / hours


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--switch", type=Path)
    parser.add_argument("--switch-seconds", type=int, default=180, help="应与设备端采样时长一致")
    parser.add_argument("--battery", type=Path)
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--require-doze", action="store_true", help="要求每组耗电记录均采到非强制的深度空闲状态")
    args = parser.parse_args()
    if args.require_doze and not args.battery:
        parser.error("--require-doze 需要 --battery")
    if not (args.switch or args.battery) or (args.baseline and not args.battery):
        parser.error("请提供 --switch，或 --battery 和可选的 --baseline")
    if args.switch:
        check_switch(load(args.switch, "switch"), args.switch_seconds)
    if args.battery:
        rows = load(args.battery, "battery")
        report_idle(rows, args.require_doze)
        print(f"整机耗电 {rate(rows):.2f} 个百分点/小时")
        if args.baseline:
            base = load(args.baseline, "baseline")
            report_idle(base, args.require_doze)
            require(base[0]["build"] == rows[0]["build"], "基线与运行组版本不同")
            require(abs(int(base[-1]["elapsed"]) - int(rows[-1]["elapsed"])) <= 600, "两组时长不匹配")
            print(f"整机相对基线变化 {rate(rows)-rate(base):+.2f} 个百分点/小时，需人工核对两组负载。")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError) as error:
        raise SystemExit(f"无法验收 · {error}")
