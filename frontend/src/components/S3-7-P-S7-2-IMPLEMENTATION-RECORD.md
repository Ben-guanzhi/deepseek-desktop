# Series 7 实施记录 P-S7-2 · unsupported 首启 UX 落地（2026-12-09）

> 授权：P-S7-2 批准合并（选项 1：合并 spike，spike 已达可合并标准）。
> 纪律：独立落地、独立回滚、能力可运营；未扩大范围（B3 未入主线）。

## 执行

| 步骤 | 动作 | 结果 |
|---|---|---|
| 1 范围确认 | 仅 B2 组件与测试 2 文件 | ✅ 无新依赖（package.json 未变），B3 未入主线 |
| 2 合并 | `git checkout spike -- LocalModelPanel.tsx LocalModelPanel.test.tsx` → commit | ✅ `94c91c2` |
| 3 验证 | `npx vitest run src/components/LocalModelPanel.test.tsx` | ✅ 6/6 PASS |
| 4 产品构建 | `go build ./...` | ✅ exit 0 |
| 5 回滚 | revert 单 commit `94c91c2` 即可移除组件与测试 | 记录在提案 |

## 落地能力

- `LocalModelPanel`：四态 unsupported 首启体验（supported/degraded/unsupported/detect-failed），
  失败态 S2 文案逐字一致（"暂不支持"+"更新本地模型运行组件"）；
- 6 个无头验收用例进入主线测试面（语义/DOM 断言：状态文案、引导按钮、supported 不渲染引导、
  degraded/detect-failed 分支、语义树快照）；
- 与 B1 硬件检测模块（main `d75fc49`）配合，构成 unsupported 路径的完整体验（检测→判定→引导）。

## 五条运营化验收对照

| 定义 | 状态 |
|---|---|
| 1 功能可用（B2 最小成功判据复验） | ✅ 6/6 测试绿在主线通过 |
| 2 可回滚 | ✅ 独立 revert 单 commit |
| 3 有文档 | ✅ 切片结论 + 提案 P-S7-2 + 本记录 |
| 4 进门禁 | ✅ 测试纳入 main 前端测试面，`npm run test` 覆盖 |
| 5 进审计 | ✅ 雷达登记 B2 VALIDATED 与落地状态 |

## 诚实边界（不掩盖）

- **硬件范围**：UI 逻辑与档位无关；supported 分支实际引导路径仍需 supported 硬件证据（B1 supported BLOCKED 维持，不因 B2 合并而补齐）；
- **截图/像素差分 BLOCKED**：无 playwright，DOM/语义断言覆盖语义结构不覆盖像素级——如实记录，不冒充视觉回归；
- B3 spike 保留待审分支，未入主线。

## 零越界证明

- main 仅新增 2 文件（`94c91c2`），无 package.json/go.mod 变更，无依赖升级；
- go.sum / vitest results.json dirty 为另一进程/测试缓存副作用，未触碰；
- 模型权重全程零下载，零来源不明产物。
