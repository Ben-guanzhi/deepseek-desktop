package main

// appVersion 应用版本号（写入 MCP initialize 的 clientInfo，便于服务端日志辨识）。
// 独立成文件以免与业务代码耦合；发布时随构建脚本同步递增。
const appVersion = "0.1.0"
