#!/usr/bin/env python3
"""RPC 冒烟客户端（蓝图 Phase 3 跨语言验证）。

驱动 deepseek-desktop 的 --mode rpc（stdio JSONL）协议：
  1. 发送 get_commands，打印支持的命令清单；
  2. 若提供 --prompt，则 create_session 后发送 prompt，打印流式事件与最终响应。

用法：
  python scripts/rpc_smoke.py [--bin deepseek-desktop.exe] [--prompt "hello"]

不依赖任何第三方库，仅用标准库。
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import threading
import time


def send(proc, obj):
    proc.stdin.write(json.dumps(obj, ensure_ascii=False) + "\n")
    proc.stdin.flush()


def read_lines(proc, queue, stop):
    try:
        for line in proc.stdout:
            if stop.is_set():
                break
            queue.append(line.rstrip("\n"))
    except Exception:
        pass


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", default=os.environ.get("DSD_BIN", "deepseek-desktop.exe"))
    ap.add_argument("--prompt", default="")
    args = ap.parse_args()

    proc = subprocess.Popen(
        [args.bin, "--mode", "rpc"],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        bufsize=1,
    )

    lines: list[str] = []
    stop = threading.Event()
    reader = threading.Thread(target=read_lines, args=(proc, lines, stop), daemon=True)
    reader.start()

    try:
        # 1) 命令发现
        send(proc, {"id": 1, "method": "get_commands"})
        wait_for_response(lines, 1, timeout=10)
        print("== get_commands ==")
        print(json.dumps(lines[-1], ensure_ascii=False))

        # 2) 可选：一次 prompt
        if args.prompt:
            send(proc, {"id": 2, "method": "create_session"})
            wait_for_response(lines, 2, timeout=10)
            sid = json.loads(lines[-1]).get("result")
            print(f"== create_session -> {sid} ==")

            send(proc, {"id": 3, "method": "prompt", "params": {"session_id": sid, "message": args.prompt}})
            # 读取直到收到 id=3 的响应（事件会先到）
            wait_for_response(lines, 3, timeout=120)
            print("== prompt events/response ==")
            for line in lines:
                print(line)
    finally:
        stop.set()
        try:
            proc.terminate()
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except Exception:
            proc.kill()


def wait_for_response(lines, rid, timeout=10):
    deadline = time.time() + timeout
    while time.time() < deadline:
        for line in lines:
            try:
                msg = json.loads(line)
            except Exception:
                continue
            if msg.get("id") == rid and msg.get("type") != "event":
                return
        time.sleep(0.05)
    raise TimeoutError(f"等待响应 id={rid} 超时；已收到: {lines}")


if __name__ == "__main__":
    sys.exit(main())
