# 性能与内存画像（2026-11-11）

对**读路径 / 上下文构建 / 工具执行**做的量化画像。目的不是「跑个分」，而是回答三个问题：
热路径在哪、长会话下会怎样、有没有必要优化。

采集命令：

```bash
go test . -count=1 -run '^$' -bench '.' -benchmem -benchtime=1s          # 常规
go test . -count=1 -run '^$' -bench 'BenchmarkActiveBranchTraversal' -benchtime=200x -benchmem
go test . -count=1 -run '^$' -bench '...' -benchtime=100x \
  -cpuprofile=cpu.out -memprofile=mem.out                                  # 采样
go tool pprof -top cpu.out && go tool pprof -top mem.out
```

> **benchmark 规模说明**：`BenchmarkActiveBranchTraversal` 固定 2000 条 + `-benchtime=200x`。
> 5000 条时每次调用分配 ~5.4 MB，配合默认 benchtime 会让 benchmark **自身**产生数 GB 分配
> （实测触发过一次 OOM），反而测不准。

---

## 1. 热路径 benchmark

| 函数 | 路径 | ns/op | B/op | allocs/op |
|---|---|---|---|---|
| `estimateTokens` | 每轮上下文构建 | 1,968 | 0 | 0 |
| `entriesTokenEstimate` | 每轮上下文构建 | 1,902 | 0 | 0 |
| `findCutPoint` | 压缩 | 13,210 | 0 | 0 |
| `serializeConversation` | 压缩 | 136,369 | 285,932 | 18 |
| `buildCompactionPrompt` | 压缩 | 21,447 | 47,824 | 4 |
| `computeDiff` | 每次写/编辑工具 | 567,218 | 327,681 | 4 |
| `ftsQuery` | 搜索查询构造 | 51 | 0 | 0 |
| `globMatchPattern` | 权限判定 | 111 | 0 | 0 |
| `PricingTable.matchRule` | 费用估算 | 32 | 0 | 0 |
| `activeBranch` (2000 条) | **每轮读会话** | **1,408,458** | **1,438,357** | 31 |
| `AppendMessage` | 落盘 | 1,016,397 | 5,404 | 132 |
| `SearchMessages` | 搜索 | 3,061,895 | 240,385 | 1,810 |
| `GetMessages` | 读会话 | 2,046,812 | 473,735 | 3,270 |
| `ListSessions` | 侧栏 | 389,426 | 26,041 | 584 |

**读出来什么**：

- **纯计算类**（token 估算、切点、权限 glob、定价匹配）都在**亚微秒**级别、零分配——不是瓶颈。
- **`computeDiff` 567 μs**：每次写/编辑工具调用都要做一次行级 LCS。对 5000 行文件这是可感知的
  （用户点确认前后会卡半毫秒到几毫秒），但**只在工具调用时发生**，不在对话轮次的关键路径上。
- **DB 路径**（`GetMessages` 2 ms / `SearchMessages` 3 ms）是**磁盘 + 行扫描**主导，
  `modernc.org/sqlite` 是纯 Go 实现，比 cgo 版本慢是预期内的取舍。

## 2. pprof 采样

CPU profile（`BenchmarkGetMessages|BenchmarkSearchMessages|BenchmarkActiveBranchTraversal`，
各 100 次迭代）：

| 函数 | cum% | 说明 |
|---|---|---|
| `activeBranch` | **46.97%** | 其余是 GC 扫描开销（`scanObject`/`wbBufFlush`/`bulkBarrier`） |
| `loadEntriesFrom` | — | DB 行→结构体投影 |

内存 profile（alloc_space，同一次采样）：

| 函数 | flat | flat% |
|---|---|---|
| **`activeBranch`** | **156.25 MB** | **71.45%** |
| `loadEntriesFrom` | 23.65 MB | 10.82% |
| `visibleMessages` | 8.84 MB | 4.04% |
| `sqlite.(*conn).columnText` | 6 MB | 2.74% |
| `effectiveEdits` | 4.03 MB | 1.84% |
| `projectContext` | 11.36 MB | cum 5.20% |

**`activeBranch` 一个函数占了 71% 的分配量。**

### 2.1 为什么

```go
func activeBranch(entries []StoredEntry) []StoredEntry {
    byUID := make(map[string]int, len(entries))   // map 1
    ...
    var path []StoredEntry                        // 结果切片（每项 ~216B）
    seen := make(map[string]bool, len(entries))   // map 2
    ...
}
```

三块分配：两个 map + 一个结果切片。线性会话（绝大多数会话）下结果就是**整条 entries**，
所以分配量 ≈ `len(entries) × (sizeof(StoredEntry) + map 开销)`。

### 2.2 实际影响边界（重要）

- 2000 条消息的**最坏情况**：1.44 MB/次调用。
- **典型会话（< 500 条）**：< 360 KB/次，相对每轮的网络往返（几十到几百毫秒）完全可忽略。
- 只有**超长会话**（数千条）且**高频轮次**时，GC 压力才会显现。

### 2.3 如果要优化，怎么做（本次**未实施**，仅记录）

按风险从低到高：

1. **去掉 `seen` map**：环路兜底改用深度上界（`depth <= len(entries)`）。语义等价、省一个 map。
   但 corrupt-data 场景下路径可能比现在长（现在遇到重复即停），需要接受这个差异。
2. **返回索引视图而非切片**：`activeBranch` 改成 `[]int`，调用方按需取 `entries[i]`。
   零结果分配，但**所有调用方都要改**，且切片生命周期与 `entries` 绑死。
3. **缓存活动分支**：会话树不变时复用上次结果。需要失效机制（任何写操作后失效），
   复杂度最高。

**结论**：性价比最高的是 (1)，但收益仅限超长会话。**当前不改**——
在典型负载下它不是瓶颈，而改动核心树遍历逻辑的风险大于收益。

## 3. 运行时内存（真实应用，含 WebView2）

| 阶段 | RSS | 私有内存 |
|---|---|---|
| 冷启动（空库） | 43.1 MB | 59 MB |
| 启动后（3000 条会话在库里，未打开） | 52.2 MB | — |
| 打开 3000 条会话（**峰值**） | **76.4 MB** | 68.7 MB |
| 打开后稳定 | 54.2 MB | 68.7 MB |

**读出来什么**：

- WebView2 进程是 RSS 的大头（40 MB 量级），Go 侧增量在**十几 MB**量级。
- 打开 3000 条会话：峰值 +24 MB，稳定后回落到 +2 MB——**虚拟滚动生效**
  （UIA 只数到 **33 个可见 Text 元素**，DOM 没有随消息数线性膨胀）。
- 私有内存比 RSS 高（68.7 vs 54.2），差额是**已提交但未驻留**的 Go 堆页——
  这是 Go GC 的正常行为，不代表泄漏。

## 4. SQLite 体积增长

| 规模 | DB 大小 |
|---|---|
| 空库 | 104 KB |
| 3000 条消息（每条 ~200 字符） | 1,636 KB |

**≈ 508 B/条**。其中：
- WAL 模式下 `sessions.db-wal` 会额外占用（测试里为 0 是因为 checkpoint 已合并）。
- 含 `diffs_json` / `usage_json` 的消息会更大。
- FTS5 索引（trigram）会随文本量增长，是**大于原始文本**的部分。

**读出来什么**：10 万条消息 ≈ 50 MB 量级。对本地单用户桌面应用完全可接受；
`StorageTab` 已有 `Vacuum` 与自动 `maybeAutoVacuum` 兜底。

---

## 5. 总体判断

| 维度 | 结论 |
|---|---|
| 对话轮次延迟 | **网络主导**（模型推理几十 ms～几秒），本地计算亚毫秒级、零分配 |
| 长会话 | 虚拟滚动把 DOM 压到常数级；Go 侧增量十几 MB，可接受 |
| 分配热点 | `activeBranch`（71%），但只在数千条消息的极端会话下才有感 |
| DB | ~508 B/条，10 万条约 50 MB，无需优化 |
| 工具输出 | `computeDiff` 567 μs（5000 行），仅工具调用时发生 |

**没有发现需要立即优化的性能缺陷。** 若要继续，优先级建议：
① 前端大列表的首次渲染（不在本次范围）；② 超长会话的 `activeBranch` 优化（方案 1）；
③ `computeDiff` 对大文件加快速路径（例如超过阈值时退化为「整文件替换」摘要）。
