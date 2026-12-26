# 数据库层框架实现追溯（database-systems-architecture）

本文档将 DeepSeek Desktop 的 SQLite 持久化层对「Database Systems Architecture」
（Tahboub 2018 / Hellerstein-Stonebraker-Hamilton 2007 / Red Book 5th 2015）的核心概念
**显式映射到代码实现**，便于维护与验证。

> 核心实现：`sessionstore.go`（`SessionStore`）；测试：`sessionstore_test.go`（事务/索引/FTS5/
> 备份/迁移/并发/基准）；架构说明见 `README.md`。

## 概念 → 实现映射

| 论文概念（章节） | 实现 | 说明 |
|---|---|---|
| **Buffer pool 缓冲池**（ch02/ch05） | DSN `_pragma=cache_size(-16000)` | 16MB 页缓存/连接，减少磁盘 I/O。**经 DSN 逐连接生效**（审计 A2：`db.Exec("PRAGMA ...")` 只打在池中的一条连接上，其余连接带默认值——曾导致 foreign_keys 静默失效；值取 16MB 而非单连接时代的 64MB，因为逐连接生效后 N 库 × M 连接会放大到 GB 级提交内存） |
| **WAL + 崩溃恢复**（ch06/ARIES） | `journal_mode=WAL`（文件持久属性，启动时单次执行保快速失败）+ DSN `_pragma=synchronous(1)` | 崩溃恢复、断电持久性 |
| **日志尾/检查点**（ch02/ch06） | DSN `_pragma=wal_autocheckpoint(1000)` | 每 1000 页自动检查点，控制 WAL 大小 |
| **临时存储**（ch05） | DSN `_pragma=temp_store(2)` | 临时表/索引存内存 |
| **外键约束**（ch04/ch06） | DSN `_pragma=foreign_keys(1)` | messages/snapshots/redos/todos 的清理依赖 `ON DELETE CASCADE`（测试 `TestForeignKeyCascadeOnSessionDelete` 端到端验证） |
| **并发控制**（ch02/ch06） | `_busy_timeout=5000`、`_txlock=immediate` | 写锁等待上限；BEGIN IMMEDIATE 避免读后写升级的 BUSY_SNAPSHOT |
| **连接池/进程池**（ch02） | `configurePool`：`SetMaxOpenConns(4)`/`SetMaxIdleConns(4)` | 单写者 WAL，限制并发连接避免无界创建与锁竞争 |
| **事务原子性**（ch06） | `AppendMessage`/`BatchAppendMessage` 单事务 | 写消息+更新会话+FTS 同步同一事务 |
| **B+ 树索引**（ch04） | `idx_messages_session(session_id, id)`、主键 | `GetMessages` O(log N) 定位 + 顺序扫 |
| **全文搜索**（ch04/ch12） | FTS5 `trigram` 分词器 | 中英文**子串**匹配；≥3 字符走索引，<3 字符 LIKE 回退 |
| **架构演进**（ch07 目录管理） | `schema_version` + `migrateSchema` | v1→v2：unicode61 → trigram，重建并重灌 FTS；v17 增加乐观并发版本（见下） |
| **乐观并发控制 / MVCC 版本令牌**（ch02/ch08 事务并发） | `sessions.revision` + `sessions.nonce`（schema **v17**）+ `sessionRevisionTriggersSQL`（`trg_sessions_insert_nonce`、`trg_sessions_meta_revision`、`trg_messages_insert_session_revision`、`trg_messages_delete_session_revision`） | 任何元数据更新或消息增删（含绕过应用层直连 SQL）自动 `revision+1` 并刷新 `nonce`；`RenameSessionIfRevision` / `SetActiveLeafIfRevision` / `UndoToIfRevision` 在事务内比对 `expected_revision`/`expected_nonce`，不符返回 `*SessionConflictError`（RPC `code="revision_conflict"`）。v16→v17 迁移在加列后建触发器，`RestoreFromBackup`/`reopen` 同样补建触发器 |
| **备份/恢复**（ch07 实用工具） | `CreateBackup`（VACUUM INTO + WAL checkpoint）、`ListBackups`、`RestoreFromBackup` | 数据库级一致性快照。恢复前先对备份做只读 `quick_check` 校验、当前库**复制**保留为 `sessions.db.pre-restore-<ms>` 退路副本（审计 A8：先验证、先留退路、再破坏；用 copy 而非 rename——批量改名会触发安全软件的勒索行为启发式）；恢复后 reopen 再跑一次 quick_check |
| **完整性检查**（ch06 恢复） | `PRAGMA quick_check` 启动校验 | 检测页头/索引损坏 |
| **测量**（ch10「measure」） | `BenchmarkAppendMessage`/`SearchMessages`/`GetMessages`/`ListSessions` | 各热路径量化（AppendMessage ~0.9ms/op） |

## 优化决策记录

1. **不建 `sessions(pinned, updated_at)` 索引**（ch10 后估算）：`updated_at` 每次追加消息都更新
   （写放大），而 `sessions` 表极小（几十行），全扫 + 内存排序已足够快——索引收益不抵写成本。
2. **FTS5 分词器选型**：`unicode61` 把连续中文当**单 token**，中文子串搜索失效；`trigram`
   （SQLite 3.34+，无 CGO）支持中英文子串匹配，代价是**写放大**（每字符一个 trigram）——对
   桌面聊天应用，写吞吐（>1000 写/s）仍充裕，功能收益（中文搜索）更大。
3. **短查询回退 LIKE**：trigram 索引需 ≥3 字符；中文 2 字词（如"模型"）无法形成 trigram，
   回退 `LIKE '%q%'` 全扫——桌面数据量小，全扫仍快，且支持任意长度。
4. **连接池上限 4**：SQLite WAL 为单写者 + 多读者；并发写测试实测 10 连接全部争抢锁 → 4 连接
   串行化，耗时由 ~2s 降至 ~1s（减少锁竞争）。

## 相关测试

| 测试 | 验证 |
|---|---|
| `TestSessionStore` | 会话/消息 CRUD、标题自动命名 |
| `TestSearchMessages` / `TestSearchMessagesChinese` | FTS5 英文（trigram 兼容）/ 中文子串搜索 |
| `TestSchemaMigrationV1ToV2` | v1（unicode61）→ v2（trigram）渐进式迁移，数据保留 |
| `TestConcurrentAppendMessage` | 10 goroutine 并发写（连接池上限下稳定） |
| `TestCreateBackup`/`TestRestoreFromBackup`/`TestListBackups` | VACUUM INTO 备份、恢复、列举 |
| `TestExportSessionsJSON`/`TestImportExportRoundTrip`/`TestImportInvalidJSON` | JSON 导出/导入往返 |
| `TestAutoVacuumAndDatabaseSize`/`TestWalStatus`/`TestAutoBackupConfigPersistence` | 自动碎片回收、WAL 监控、自动备份配置 |
