# Fleet 公共兼容与补丁状态

分支：`fleet/feat/common`。本文说明公共运行时适配及已由上游接管的实现；功能专属差异仍在对应说明中维护。以下集成状态以官方 AO `f9b9405fa` 与 Fleet 固定的 `claude-agent-acp 0.93.0` 为基线。AO 的官方基线仍固定 ACP 0.70，不能把 ACP 依赖自身的修复误写成 AO 已采用同一版本。

## ACP：退役范围与保留范围

AO 官方针对 0.70 的窗口探测与三项 turn 结算补丁来自 [58bb9f853a](https://github.com/Untrivial-ai/agent-orchestrator/commit/58bb9f853a) 和 [424e107e0a](https://github.com/Untrivial-ai/agent-orchestrator/commit/424e107e0a)，并非四项 Fleet 独立修复；同步时因 Fleet 已使用 0.93 而不再应用。当前构建只为 AO 尚需的接口和元数据投影保留窄适配，原生生命周期由适配器负责。

| 历史实现 | 当前状态 | 仍保留的 Fleet 差异 |
| --- | --- | --- |
| 0.70 的上下文窗口发现补丁 | 已由 ACP 0.93 原生实现接管，移除旧补丁 | 不再额外推断或覆盖窗口发现 |
| 0.70 的折叠提示词、idle debt、steer 与 turn 结算补丁 | 已由 ACP 0.93 原生生命周期接管，不再重放旧结算逻辑 | turn 结束后的 retained-context 快照刷新仍是窄适配，并非移除所有 usage 适配 |
| 0.70 的 compaction 生命周期改写 | 旧生命周期改写已退役 | 将 0.93 原生通知转为 AO 的 compaction 元数据；兼容 AIR 元数据中的 token 数和错误，不重复生成工具事件 |
| AO 后台任务与休眠接口、重试等待信息 | 继续保留，已适配 0.93 | 后台任务清单、输出、停止及休眠 RPC；任务终止边沿或完整清单中的消失均进入休眠宽限期；补充重试等待详情 |

历史提交 [1c046320b0](https://github.com/davincerepo/agent-orchestrator/commit/1c046320b0) 升级到 0.93 并撤下当时本地的重试详情与上下文快照补丁；其提交说明不代表当前仍完全无需适配。后续 [9c27f2860](https://github.com/davincerepo/agent-orchestrator/commit/9c27f2860) 恢复窄重试适配，[ae54158d1](https://github.com/davincerepo/agent-orchestrator/commit/ae54158d1) 与 [49735a369](https://github.com/davincerepo/agent-orchestrator/commit/49735a369) 接回仍必需的 AO 接口与快照并修正生命周期桥接。这些提交均保留在历史中；不能把“退役旧补丁”理解为当前构建不再进行任何适配，也不能整笔重放 0.70 实现。

升级 ACP 时先核对其原生能力，再逐项移除等价适配。保留的适配必须匹配固定版本，并以真实原生生命周期验证通知、上下文快照和任务结算；不能仅因旧函数名相同就复用旧补丁。

## Workspace：采用官方的普通目录处理

官方 [63d34d920](https://github.com/Untrivial-ai/agent-orchestrator/commit/63d34d920)（#8701）已停止将普通子目录登记、复制到会话工作区。`main-fleet` 直接采用该行为；历史普通目录形成的 `needs_init` 记录在组装 worktree 配置时跳过，未承诺删除数据库中的历史记录。

根仓库已跟踪的普通目录随根 worktree 出现，实际子 Git 仓库仍有各自的登记与 worktree。未跟踪目录不再因为旧登记而被默认复制；`.worktreeinclude` 的显式包含是另一项机制。Console 重置后不需要为兼容旧复制行为重新创建 `.kanban`、`.data` 等普通目录。此前本机临时绕过未提交到 Console 历史，已经撤回，不能将其记作当前 Fleet 修复。

## 功能专属的替代状态

- Fast 菜单、官方 Effort 与持久参数扩展：[model-parameters.md](model-parameters.md)。
- provider 管道等待与 Windows 宿主处理：[fleet-portable.md](fleet-portable.md)。
- 官方 steer 协议与项目范围、消息长度扩展：[agent-commands.md](agent-commands.md)。
