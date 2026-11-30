#!/usr/bin/env python3
"""Capture gateway（A3 验证用）：记录收到的 chat 请求体到文件，返回固定响应。

用途：验证注入到 system prompt 的项目指引（AGENTS.md / instruction globs）
是否真的出现在发给模型的请求里——比观察模型回复更直接。

用法：python scripts/capture-gateway.py <port> <capture-file> [delay-seconds]
"""
import http.server
import json
import sys
import time

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 18329
CAPTURE = sys.argv[2] if len(sys.argv) > 2 else "capture.jsonl"
DELAY = float(sys.argv[3]) if len(sys.argv) > 3 else 0


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write("[capture] " + fmt % args + "\n")

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        body = self.rfile.read(n)
        if DELAY:
            time.sleep(DELAY)
        # 记录请求（截断超长内容，避免磁盘爆炸）
        try:
            parsed = json.loads(body)
        except Exception:
            parsed = {"_raw": body[:2000].decode("utf-8", "replace")}
        rec = {
            "path": self.path,
            "model": parsed.get("model"),
            "stream": parsed.get("stream"),
            "system": [
                (m.get("content") or "")[:20000]
                for m in parsed.get("messages", [])
                if m.get("role") == "system"
            ],
            # A8 验证用：消息正文（截断，足以判断修剪标记是否存在）
            "messages": [
                {
                    "role": m.get("role"),
                    "content": (m.get("content") or "")[:20000],
                }
                for m in parsed.get("messages", [])
            ],
            "n_messages": len(parsed.get("messages", [])),
            "tools": len(parsed.get("tools", []) or []),
        }
        with open(CAPTURE, "a", encoding="utf-8") as f:
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")
        if parsed.get("stream"):
            # SSE 流式：逐块下发 + 末尾 [DONE]。
            # 不流式的话，请求了 stream:true 的客户端收不到 [DONE] 会报错
            # （实测「响应流被截断」），整轮对话无法完成——捕获网关就失去了意义。
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()
            chunks = [
                {"id": "capture", "object": "chat.completion.chunk", "created": int(time.time()),
                 "model": parsed.get("model", "capture"),
                 "choices": [{"index": 0, "delta": {"role": "assistant",
                                                     "content": "capture gateway reply"},
                              "finish_reason": None}]},
                {"id": "capture", "object": "chat.completion.chunk", "created": int(time.time()),
                 "model": parsed.get("model", "capture"),
                 "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                 "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}},
            ]
            for ch in chunks:
                self.wfile.write(("data: " + json.dumps(ch) + "\n\n").encode())
            self.wfile.write(b"data: [DONE]\n\n")
            return
        resp = {
            "id": "capture",
            "object": "chat.completion",
            "created": int(time.time()),
            "model": parsed.get("model", "capture"),
            "choices": [
                {
                    "index": 0,
                    "message": {"role": "assistant", "content": "capture gateway reply"},
                    "finish_reason": "stop",
                }
            ],
            "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
        }
        data = json.dumps(resp).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


http.server.ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
