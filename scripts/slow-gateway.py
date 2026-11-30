#!/usr/bin/env python3
import http.server, json, sys, time, urllib.request
DELAY = int(sys.argv[2]) if len(sys.argv) > 2 else 60
UPSTREAM = 'http://127.0.0.1:8326'
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    def log_message(self, fmt, *a): sys.stderr.write('[slowgw] ' + fmt % a + '\n')
    def do_POST(self):
        n = int(self.headers.get('Content-Length', 0))
        body = self.rfile.read(n)
        time.sleep(DELAY)
        # 检查请求合法性并直接回一个固定响应（不转发，避免上游差异）
        resp = {
            'id': 'mock', 'object': 'chat.completion', 'created': int(time.time()),
            'model': 'mock', 'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': 'slow gateway response after delay'}, 'finish_reason': 'stop'}],
            'usage': {'prompt_tokens': 10, 'completion_tokens': 5, 'total_tokens': 15},
        }
        d = json.dumps(resp).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(d))); self.end_headers(); self.wfile.write(d)

http.server.ThreadingHTTPServer(('127.0.0.1', int(sys.argv[1])), H).serve_forever()
