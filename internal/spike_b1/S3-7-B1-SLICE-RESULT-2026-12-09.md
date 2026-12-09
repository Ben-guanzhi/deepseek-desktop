# Series 7 切片 B1 · 双态全链路切片 · 结论（2026-12-09）

> 授权：B1 双态全链路，第二硬件不可得 → **supported 路径标 BLOCKED**，unsupported 路径可执行。
> 时间盒：一周等量；spike 代码保留待审；模型产物默认删除（本切片不下载权重）。
> 硬件基线：`SERIES7-LOCAL-MODEL-HARDWARE-BASELINE-2026-12-08.md`（本机无 GPU 暴露、驱动缺失、内存/GPU 参数 UNKNOWN）。
> 起点 commit：`deepseek-desktop@5d4c5ab`；分支 `spike/s3-7-b1-dual-state-20261209`（保留待审）。

## 切片目标

在"支持"与"不支持"两种硬件状态下各走通完整链路：检测 → 判定 → 引导 →（下载→校验→加载→推理→降级）。
本机是"不支持"方向样本，可验证 unsupported 路径；supported 路径因无第二硬件、无许可权重**BLOCKED**（硬约束，不填补）。

## 执行记录

| 步骤 | 命令/动作 | 结果 |
|---|---|---|
| 1 隔离与分支 | 建 spike 分支 `spike/s3-7-b1-dual-state-20261209`，起点 5d4c5ab | ✅ |
| 2 硬件检测模块 | `internal/spike_b1/hardware.go`：读取 GPU 设备暴露计数，判定三态；unsupported 引导文案对齐参考截图 S2 | 实现 |
| 3 测试 | `go test -count=1 ./internal/spike_b1/` | ✅ exit 0（2 测试 PASS） |
| 3b 构建 | `go build ./internal/spike_b1/` | ✅ exit 0 |
| 4 硬件档位记录 | 执行时硬件：无 GPU 暴露、无匹配 GPU 驱动、内存/GPU 参数 UNKNOWN | 已记录 |

## 结论：**VALIDATED（unsupported 路径，本档位限定）**

- **证伪判据触发证据**：未触发（检测在"无 GPU"样本返回 unsupported，符合预期）。
- **最小成功判据达成证据**：
  - unsupported 判定：本机（无 GPU 暴露）检测返回 `unsupported`，正确反映硬件状态；
  - 引导有效性：unsupported 引导文案包含"暂不支持"与"更新本地模型运行组件"，与参考截图失败态 S2 文案一致；
  - 测试 `TestDetectHardwareOnUnsupportedTier` PASS（断言判定+引导文案）；
  - **硬件适用范围声明：本结论仅在本档位（无 GPU 暴露、驱动缺失、内存/GPU 参数 UNKNOWN）有效；其他档位为 UNKNOWN/推断，不得写入 supported 格**。
- **BLOCKED 项**：supported 路径（第二硬件不可得、权重许可证未查明，硬约束禁止下载/运行）——**不默认通过**，不写入兼容矩阵 supported 格。
- **模型资产**：本切片未下载任何权重，零来源不明产物。

## 卡点

- supported 路径未验证（授权明确 BLOCKED）——与第二硬件/权重许可证相关，需后续授权补充。

## 处置

spike 代码：**保留待审**（分支 `spike/s3-7-b1-dual-state-20261209` @ 当前 commit，保留待审；不合并主线）。
