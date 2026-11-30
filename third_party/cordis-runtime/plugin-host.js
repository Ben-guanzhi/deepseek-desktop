#!/usr/bin/env node
/**
 * plugin-host.js — deepseek-desktop 的 DSH 插件宿主（P1 / PLUGIN_HOSTING_EVAL.md 路径 B'）。
 *
 * 职责：构造 Cordis Context，桥接本项目（Go 侧）的生命周期/瀑布事件，
 * 加载用户插件目录下的真实 Cordis 插件包（零改动运行）。
 *
 * 协议（stdin/stdout 每行一个 JSON 对象，复用本项目 externalplugin 行协议风格）：
 *   → {"op":"hello","pluginsDir":"..."}          握手：宿主加载插件并回报清单
 *   → {"op":"waterfall","event":"tools/pre-execute","id":"w1","payload":{...}}
 *       把 Go 侧事件交给插件瀑布；等待全部 listener 完成（next() 链），回传最终改写结果
 *   → {"op":"emit","event":"...","payload":{...}}   无返回事件（fire-and-forget）
 *   ← {"op":"ready","plugins":[{name,version}...]}
 *   ← {"op":"waterfall-result","id":"w1","payload":{...},"modified":bool}
 *   ← {"op":"log","level":"warn","text":"..."}      插件日志 → Go 侧展示
 *   ← {"op":"error","text":"..."}                   宿主错误（插件加载失败等）
 *
 * 接缝语义（与 DSH 一致的部分如实标注）：
 *   ctx.events / ctx.on / ctx.emit  —— Cordis 原生（cordis@4.1.0 官方包提供）
 *   ctx.waterfall(name, ...args)    —— Cordis 原生瀑布（listener 收到 next()，链式改写）
 *   ctx.effect / ctx.inject         —— Cordis 原生
 *   ctx.logger                      —— 本宿主实现：转发到 Go 侧
 *   ctx.invocation                  —— 本宿主实现：thin wrapper（P1 仅暴露 call 计数）
 *
 * 内核耦合型插件（import dsh-agent/dsh-session/...）在本宿主 import 即失败，
 * 逐个捕获并回报（Go 侧把该插件标记为 unsupported，不拖垮其它插件）。
 */

'use strict';

const path = require('node:path');
const readline = require('node:readline');

const RUNTIME = path.join(__dirname, 'node_modules');
const Module = require('node:module');
// hostRequire：以宿主脚本为解析锚点加载插件主入口——
// 插件自己的相对 require 照常工作（模块内 require 相对其自身路径），
// 裸包名（@deepseek-ai/* 等）解析链从 cordis-runtime/ 命中自带运行时。
const hostRequire = Module.createRequire(path.join(__dirname, 'plugin-host.js'));

// 先加载 cordis（ESM 经 require(esm)），**再**装解析回退——
// 审计实测：Node 22 的 require(esm) 之后 Module._resolveFilename 会被
// 内部加载器重建，先装会被覆盖失效（探测脚本两次复现）。
const { Context, Service } = require(path.join(RUNTIME, '@deepseek-ai/cordis'));

const origResolve = Module._resolveFilename;
// 插件里 require('@deepseek-ai/...') / zod 解析失败时，回退到宿主自带运行时。
// parent 用宿主脚本自身（位于 cordis-runtime/ → node_modules 解析命中自带包）。
Module._resolveFilename = function (request, parent, isMain, options) {
  try {
    return origResolve.call(this, request, parent, isMain, options);
  } catch (e) {
    if (request.startsWith('@deepseek-ai/') || request === 'zod' || request === '@standard-schema/spec') {
      return origResolve.call(this, request, path.join(__dirname, 'plugin-host.js'), isMain, options);
    }
    throw e;
  }
};

function send(obj) {
  process.stdout.write(JSON.stringify(obj) + '\n');
}

function sendLog(level, text) {
  send({ op: 'log', level, text: String(text).slice(0, 2000) });
}

function format(fmt, args) {
  if (typeof fmt !== 'string') return String(fmt);
  return fmt.replace(/%[sdifoO]/g, (m) => {
    const v = args.shift();
    if (v === undefined) return m;
    if (m === '%d' || m === '%i') return String(parseInt(v, 10));
    if (m === '%f') return String(parseFloat(v));
    return typeof v === 'object' ? JSON.stringify(v) : String(v);
  }) + (args.length ? ' ' + args.map(a => typeof a === 'object' ? JSON.stringify(a) : String(a)).join(' ') : '');
}

// ── 宿主 Context 构造 ──────────────────────────────────────────────
const ctx = new Context('deepseek-desktop-plugin-host');

// Service 基类派生（ctx.provide 只接受 Service 类——Cordis 契约）。
class HostLoggerService extends Service {
  static inject = ['logger'] // 占位：无注入
  info(fmt, ...args) { sendLog('info', format(fmt, args)); }
  warn(fmt, ...args) { sendLog('warn', format(fmt, args)); }
  error(fmt, ...args) { sendLog('error', format(fmt, args)); }
  success(fmt, ...args) { sendLog('info', format(fmt, args)); }
}
class HostInvocationService extends Service {
  state = { calls: 0 };
}

// logger 接缝：DSH 的 ctx.logger.* → Go 侧
ctx.provide(HostLoggerService);
ctx.provide(HostInvocationService);
const logger = ctx.logger;

// ── 插件加载 ──────────────────────────────────────────────────────
const loadedPlugins = [];
const failedPlugins = [];
const pluginConfigs = new Map(); // name → schemastery schema（P2-2）

function loadPluginsFrom(dir) {
  let entries;
  try { entries = require('node:fs').readdirSync(dir, { withFileTypes: true }); }
  catch (e) { send({ op: 'error', text: `插件目录不可读: ${e.message}` }); return; }
  for (const ent of entries) {
    if (!ent.isDirectory()) continue;
    const pkgPath = path.join(dir, ent.name, 'package.json');
    let pkg;
    try {
      // 容忍 BOM（Windows 工具链写的 JSON 常带 BOM）
      const raw = require('node:fs').readFileSync(pkgPath, 'utf8').replace(/^\uFEFF/, '');
      pkg = JSON.parse(raw);
    } catch (e) {
      sendLog('warn', `跳过 ${ent.name}: package.json 不可解析（${e.message.slice(0, 80)}）`);
      continue; // 无 package.json 的目录不是插件包
    }
    const main = path.join(dir, ent.name, pkg.main || 'index.js');
    let mod;
    try {
      // hostRequire：以宿主脚本为解析锚点加载插件主入口——
      // 插件自己的相对 require 照常工作（模块内 require 相对其自身路径），
      // 裸包名（@deepseek-ai/* 等）解析链从 cordis-runtime/ 命中自带运行时。
      mod = hostRequire(main);
    } catch (e) {
      failedPlugins.push({ name: pkg.name || ent.name, reason: `import 失败: ${e.message.slice(0, 200)}` });
      sendLog('warn', `插件 ${pkg.name || ent.name} 加载失败（缺内核依赖或包损坏）: ${e.message.slice(0, 160)}`);
      continue;
    }
    // Cordis 插件形态：导出函数（default 或 named apply/插件名）；Config = 函数上的静态属性
    const pluginFn = typeof mod === 'function' ? mod
      : typeof mod?.default === 'function' ? mod.default
      : typeof mod?.apply === 'function' ? mod.apply
      : null;
    if (!pluginFn) {
      failedPlugins.push({ name: pkg.name || ent.name, reason: '未找到插件导出函数（非 Cordis 插件）' });
      continue;
    }
    try {
      // Cordis Config 形态：plugin.Config 为 schemastery schema（schemastery 声明式 Config）
      let cfg = {};
      if (pluginFn.Config && typeof pluginFn.Config === 'object') {
        cfg = pluginFn.Config;
        pluginConfigs.set(pkg.name || ent.name, pluginFn.Config);
      }
      // 真实 Cordis 插件应用：函数收 (ctx, config)
      ctx.plugin(pluginFn, cfg);
      loadedPlugins.push({ name: pkg.name || ent.name, version: pkg.version || '' });
      sendLog('info', `插件 ${pkg.name || ent.name} 已应用`);
    } catch (e) {
      failedPlugins.push({ name: pkg.name || ent.name, reason: `应用失败: ${e.message.slice(0, 200)}` });
      sendLog('error', `插件 ${pkg.name || ent.name} 应用失败: ${e.message.slice(0, 160)}`);
    }
  }
}

// P2-2：schemastery schema → 简化 JSON Schema（供前端渲染设置面）。
// schemastery 的对象即链式 schema；宿主用保守映射（type/attrs/children），
// 完整 JSON Schema 转换待 typert 接入（P3），先满足「展示有哪些配置项」。
function describeSchema(schema) {
  if (!schema || typeof schema !== 'object') return { type: 'any' };
  const out = { type: schema.type || 'any' };
  if (schema.attrs) {
    out.attrs = {};
    for (const [k, v] of Object.entries(schema.attrs)) {
      out.attrs[k] = { type: v.type || 'any', hint: v.hint, required: !!v.required };
    }
  }
  if (schema.meta) out.meta = { description: schema.meta.description };
  return out;
}

// ── 瀑布桥接 ──────────────────────────────────────────────────────
// Go 侧来的 waterfall 事件 → ctx.waterfall（插件 listener 链式改写）→ 回传最终 payload。
// Cordis waterfall 无 listener 时原样返回 args[0]（第一个参数）——宿主约定事件载荷为
// 单对象参数（与 DSH 的 tools/pre-execute 等事件形态一致）。
const SUPPORTED_WATERFALLS = new Set([
  'tools/pre-execute', 'tools/post-execute', 'tools/result',
  'agent/pre-step', 'llm/stream', 'system-prompt/assemble',
]);

async function runWaterfall(id, event, payload) {
  if (!SUPPORTED_WATERFALLS.has(event)) {
    send({ op: 'waterfall-result', id, payload, modified: false, error: `不支持的事件 ${event}` });
    return;
  }
  try {
    // Cordis waterfall 约定：最后一个参数是最内层 next（内建行为）。
    // 无插件 listener 时 dispatch 直接调 inner → 返回原 payload。
    const result = await ctx.waterfall(event, payload, () => payload);
    send({ op: 'waterfall-result', id, payload: result ?? payload, modified: result !== undefined && result !== payload });
  } catch (e) {
    // 瀑布 listener 抛错 = bail（与 Cordis 语义一致）：如实回传错误
    send({ op: 'waterfall-result', id, payload, modified: false, error: e.message.slice(0, 300) });
  }
}

// ── stdin 协议循环 ────────────────────────────────────────────────
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on('line', (line) => {
  const trimmed = line.trim();
  if (!trimmed) return;
  let msg;
  try { msg = JSON.parse(trimmed); } catch (e) { send({ op: 'error', text: `坏消息: ${e.message.slice(0, 120)}` }); return; }
  try {
    switch (msg.op) {
      case 'hello': {
        loadPluginsFrom(msg.pluginsDir || '');
        // P2-2：随 ready 回报每插件 Config schema（schemastery → 简化描述）
        const configs = {};
        for (const [name, schema] of pluginConfigs) configs[name] = describeSchema(schema);
        send({ op: 'ready', plugins: loadedPlugins, failed: failedPlugins, cordis: true, configs });
        break;
      }
      case 'waterfall': {
        runWaterfall(msg.id, msg.event, msg.payload ?? {}).catch(e =>
          send({ op: 'waterfall-result', id: msg.id, payload: msg.payload ?? {}, modified: false, error: e.message.slice(0, 300) }));
        break;
      }
      case 'emit': {
        ctx.emit(msg.event, msg.payload ?? {});
        break;
      }
      case 'shutdown': {
        ctx.dispose?.();
        process.exit(0);
        break;
      }
      default:
        send({ op: 'error', text: `未知 op: ${String(msg.op).slice(0, 40)}` });
    }
  } catch (e) {
    send({ op: 'error', text: `处理 ${String(msg.op)} 失败: ${e.message.slice(0, 200)}` });
  }
});
rl.on('close', () => {
  // stdin EOF：给进行中的异步瀑布 200ms 回传窗口，再退出
  setTimeout(() => { try { ctx.dispose?.(); } catch {} process.exit(0); }, 200);
});
