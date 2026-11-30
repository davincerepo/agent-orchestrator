# Model parameters

分支：`fleet/feat/model-parameters`。Effort 配置、Session 快照、存储和选择控件使用官方实现；Fleet 补充 Codex Fast 的持久默认值与原生参数恢复、反显。官方 `fastMode` 只在当前 Chat 控制器内保存，重启后回到常规模式；Fleet 的 `serviceTier` 负责项目默认值和会话参数的持久保存与恢复。本分支因依赖官方新增的 Session `Effort` 字段而更新 common，普通官方同步不再要求各功能分支跟进。

- `serviceTier`：`priority` 开启 Fast，`default` 明确关闭，未设置时继承。只向 Codex 传递；界面仅对能力目录声明支持的模型显示 Fast，未知自定义模型不借用其他模型的能力。
- Codex Chat 沿用官方模型菜单中的 Fast 控件，按 `serviceTier` 显示和保存；不在输入框添加菜单重复提供 Fast 开关。尚未指定 tier 时沿用官方临时 `fastMode` 选择。手动开关写入 `priority` / `default` 并清除临时选择，确保关闭可覆盖项目配置的 Fast 默认值；切换模型时只向支持 Fast 的目标保留开启状态。
- Worker、Orchestrator、Reviewer 可独立保存默认值；新任务和 Chat 下一轮可覆盖。Reviewer 角色配置优先于公共配置，恢复已有会话不套用后来修改的项目默认值。
- Chat 重连持久 provider 后按需读取已加载线程的真实设置；线程通知更新反显。进入会话重新查询，失败显示未确认，不拿全局默认或旧缓存冒充真实值。
- Codex 模型查询先读取 `model/list`，随后与 turn 下发串行确认线程参数并构造返回值，避免进入会话时恰逢发送消息、`turn/start` 使缓存失效而误报 `Model parameters could not be confirmed`。目录读取期间仍可发送消息；真实参数读取失败仍显示未确认，重新进入会话可重试。
- Terminal 每次进入读取当前运行代际对应的 Codex 原生历史，显示 Model / Effort / Fast。请求发往会话所属主机，缓存按主机、会话及运行代际隔离，远程未连接时不读取本机。只读已保存记录，未落盘变化下次进入才可见；未知值和读取失败保留为未确认。
- Chat / Terminal 切换在源端停止并落盘后读取参数，与控制权切换一起提交；Chat 明确的下一轮选择优先于原生快照，Terminal 原生状态优先于旧 Chat 设置。读取失败中止切换，保留官方回滚机制。
- Session 只读写官方 `Effort/effort`。升级时一次性搬迁旧 `sessions.reasoning_effort` 数据并删除旧列；已有非空官方值优先。官方 Chat 设置中的 `ReasoningEffort` 与 provider 协议字段保持原样。
- Claude 网关目录区分"未申报"与"不支持"：`/v1/models` 不带 `capabilities` 的网关模型标记 `effortUnknown`，配置的 effort 原样透传，由 Claude Code（真正的模型元数据所有者，ACP 会话内校验具体档位）接受或拒绝；只有 provider 明确申报档位列表（或明确 `supported:false`）时 AO 才做白名单校验和拒绝。第一方 Anthropic API 的空列表仍是"该模型不支持 effort"的真实答案。
- Fleet 的 Fast 列通过独立、幂等的 schema 扩展管理，不再占用官方 goose 迁移编号。旧 Fleet 使用过的 0140/0148 仅在确认官方对应 schema 未执行时释放，保留已有 Fast 数据。

## 已替代部分与历史提交

旧提交仍保留在 `main-fleet` 历史中；“已替代”指当前不再保留对应的独立本地实现，不表示整个提交或模型参数功能已撤回。

| 历史实现 | 替代方与移除范围 | 继续保留 |
| --- | --- | --- |
| [19ecd87678](https://github.com/davincerepo/agent-orchestrator/commit/19ecd87678) 中旧 composer 添加菜单及收藏项的 Fast 接入 | 官方 [270a201c9e](https://github.com/Untrivial-ai/agent-orchestrator/commit/270a201c9e)（#8877）的参数菜单和 [8349b8138c](https://github.com/Untrivial-ai/agent-orchestrator/commit/8349b8138c)（#9039）的重复入口清理接管菜单结构 | Fast 与持久 `serviceTier` 的映射、项目和角色默认值、会话恢复及原生反显；[83240b9077](https://github.com/davincerepo/agent-orchestrator/commit/83240b9077) 中相关配置入口未整体退役 |
| 编辑、分支重启时单独覆盖 model/effort 的重复编排 | 官方 [c3e7a1dc1e](https://github.com/Untrivial-ai/agent-orchestrator/commit/c3e7a1dc1e)（#8713）的共享设置 helper 接管覆盖 | Fleet 仅在共享 helper 中补充 `serviceTier`，历史编辑的 Agent 选择与上下文截断见 [edit-provider-switch.md](edit-provider-switch.md) |
| 本地 Session `reasoning_effort` 字段及业务读写链 | 使用官方 `Session.Effort/effort`，不再维护并行字段 | 旧数据的一次性迁移和独立 Fast schema 扩展 |

不能为移除旧菜单而整笔撤销混合提交，也不能因为旧提交仍可见就重新引入已取消的字段、入口或设置覆盖链。

## 回显：官方基线与 Fleet 差异

官方按"下一轮参数由谁执行"分层回显，Fleet 保留该分层，只收紧 Codex 侧显示值的来源：

- 官方基线：ACP 系 harness（如 Claude Code）输入框显示 provider 会话的实时 config options，`default` 占位按官方实现改名显示；Codex 输入框显示 AO 自存的下一轮设置，未显式选择时回落线程默认值，该默认来自 `thread/start` / `thread/resume` 响应记录的线程状态；Start/Resume 均把自存 model/effort 作为 override 下发，意图与实测是两个分别保留的事实。
- 官方缺口：复用持久 host 的 live-rejoin 把 AO 意图直接当作线程状态写入显示缓存；不消费 `thread/settings/updated` 通知；重进会话不重读线程真实设置；没有 Terminal 显示与 Chat/Terminal 切换场景。
- Fleet 差异：live-rejoin 不预填意图；进入会话经 loaded-thread 成员检查后以 bare `thread/resume` 读取真实设置；设置通知即时更新缓存且视为更新证据，每轮 `turn/start` 后缓存失效、下次进入重读；未知或读取失败显示未确认，不用意图、全局默认或旧缓存冒充实测。Terminal 显示与切换规则见上。官方同步时若改动了 ACP config options 或 Codex 线程状态语义，需对照本节核对差异。
- 已知边界：输入框的模型/参数控件同时承担"用户选择"与"回显生效值"两个职责，且回显语义随 harness 而不同——ACP 系显示 provider 已确认的生效值，写入为非乐观更新（请求期间控件禁用，回包原子替换目录，失败保持旧值并显示错误，均为官方实现）；Codex 显示 AO 已保存的下一轮意图，保存成功即回显、下一轮下发。两层语义均正确且不存在假回显，但界面未标注当前显示的到底是哪一层，是排障时"显示值含义不清"的根源。后续若改进，方向是显式标注回显来源并提供 provider 实测值的对比视图，而不是改写更新时序。

验收以相对官方的代码差异为准：不再引入第二套 Session Effort 字段或业务读写链，不整笔重放旧模型参数补丁。同步时核对 Codex thread/resume 与设置通知、能力目录和控制权切换事务。参数读取不代表本轮已采用该设置，Chat 下一轮覆盖与 provider 实际返回值分别保留。
