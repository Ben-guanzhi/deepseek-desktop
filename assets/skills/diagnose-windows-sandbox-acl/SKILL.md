---
name: diagnose-windows-sandbox-acl
description: Use on Windows when the ACL sandbox causes unexpected access denials (workspace writes or listings fail, or a command that used to work now reports "Access is denied"). Inspects the workspace ACL, proves whether the capability-SID grant is present, and repairs only what it proves to be broken.
---

# Windows ACL 沙箱诊断

当 `sandboxAclEnabled` 开启后，bash/powershell 的**写**被限制在工作区与私有临时目录内。
若出现「明明该能写却被拒」或「列目录失败」，先诊断再修复——**不要直接关掉沙箱**。

## 何时用

- shell 命令报 `Access is denied` / `拒绝访问`，且目标是**工作区内**的路径；
- `dir` / `Get-ChildItem` 对工作区目录失败；
- 模型怀疑「沙箱是不是把正常操作也挡了」。

## 何时**不用**

- 目标是**工作区外**的路径被拒——那是沙箱的**预期行为**，无需诊断；
- 网络、注册表、进程权限类错误（沙箱不约束这些）。

## 用法

1. 先问用户确认工作区路径，或从工具指引里的「当前工作区目录」读取。
2. 调用 `DiagnoseAclSandbox(workspacePath)` 拿到状态报告。
3. 若报告说缺少能力 SID 授权 → 调用 `RepairAclSandbox(workspacePath)` 补齐。
4. 修复后重试原命令；仍失败则按**普通权限问题**排查（ACL 只是众多原因之一）。

## 边界（如实告知用户）

- 修复只动**工作区目录的 DACL**（加一条能力 SID 的允许 ACE），不触碰其它路径；
- 能力 SID 由工作区路径确定性派生，因此**同一工作区永远用同一个 SID**，
  修复不会累积新的 ACE；
- 沙箱**只约束文件系统写**，不约束读、网络、注册表；
- 需要管理员权限的目录（如 `Program Files`）在沙箱内必然失败——那是预期。
