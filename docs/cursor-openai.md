# Cursor Cloud Agents → OpenAI 兼容网关

本项目把 Cursor Cloud Agents 作为一个**仅 API Key 的上游账号类型**接入。
下游客户端继续使用本项目已有的 OpenAI API 格式；Cursor API Key 只保存在
管理员配置的 Cursor 账号中，不会要求客户端提供，也不会从请求体、模型名或
扩展字段中读取。

Cursor 的官方参考文档是仓库根目录的
[`cursor-cloud-api.md`](../cursor-cloud-api.md)。官方 API 覆盖 Agent、Run、
Projects、Environments、Secrets、Automations、Workers 等资源；本项目的
OpenAI 网关只把“提交一次推理任务并返回文本”映射到 Chat Completions /
Responses。原生资源管理保留在可选的 `cursor-cloud` 管理命令中，不暴露为
下游网关端点，因此不会把 Cursor 的仓库、环境、Secrets 或 Worker 权限误当成
普通聊天能力。

## 1. 管理后台配置

1. 在管理后台创建账号。
2. 平台选择 **Cursor Cloud Agents**。
3. 类型固定为 **API Key**。
4. 填写一个或多个 Cursor API Key；Base URL 固定为 `https://api.cursor.com`，不能改成
   OpenAI、Anthropic 或任意第三方地址。创建表单在 Cursor 与其他平台之间切换时会
   清空尚未保存的 Key，避免测试或同步时把一个平台的凭据发给另一个平台。
   如果账号配置了代理，保存后的连接测试、模型同步和推理都使用该账号的代理。
   只有通过代理才能访问 Cursor 时，请先保存账号再同步，不要依赖创建表单的临时预览。
5. 可选地同步 `GET /v1/models` 返回的模型 ID 和 aliases。勾选需要公开的 ID 并保存；
   取消勾选的同步模型仍可在当前账号的下拉列表中重新选择。也可用模型映射自定义公开名。
6. 使用“测试连接”只会调用 `GET /v1/me`，不会创建 Agent，也不会产生一次
   推理 Run。
7. 新建或选择 **Cursor** 分组，将该 Cursor 账号分配给它。为调用方创建或选择
   **绑定该分组的网关 API Key**。客户端的 OpenAI Base URL 指向本网关的 `/v1`，
   使用网关 Key；若配置了模型映射，客户端使用映射对外公开的模型名。

已有组合分组也可新增一条**显式模型路由**：例如公开名 `my-cursor`、目标平台
`cursor`、上游模型 `composer-latest`，并为该组分配对应 Cursor 账号。客户端请求
和响应中的模型名都是 `my-cursor`。不需要改动原 OpenAI 路由；未绑定 Cursor
账号、也未添加显式路由的组合分组不会因本次接入而多出 `cursor-default`。

如果部署启用了自定义上游域名白名单，确认 `security.url_allowlist.upstream_hosts`
包含 `api.cursor.com`；不需要关闭 URL 校验，也不要将管理接口当成自定义 Base URL。

### 多 Key 分配、冷却和额度

每个 Cursor 账号可以保存 1–64 个不同的 Key；原来的单 Key 账号不需要迁移凭据。编辑时会读取全部 Key，可以逐项增删、调整限制或点击「显示所有 Key」。读取明文遵循与导出凭据相同的管理员二次验证策略。账号列表只显示编号和掩码；「容量」列约每 3 秒刷新当前页的逐 Key 状态，不会向 Cursor 发起探测。

| 表格指标 | 含义 |
| --- | --- |
| 本账号近 60 秒 | 通过**这个账号、这个 Key** 分配的推理请求数 / 配置上限（默认 **100**）。采用滚动窗口，而非整分钟清零；达到上限后，在足够多的旧请求移出窗口时自动恢复。 |
| 本账号并发 | 这个账号在该 Key 上的在途请求数 / 此 Key 的最大并发（默认 **3**）。槽位随请求结束释放。账号原有的总并发上限仍然有效。 |
| 剩余额度 | 官方未报告时显示「未知」；上游明确报告额度耗尽后才显示 **0** 并禁用该 Key。不用剩余请求数或已消耗的 token 冒充账单余额。 |

新请求从可用 Key 中随机选取，跳过已满、冷却和禁用的 Key；Included 工具结果只能返回创建该调用的 Key。收到一般 `429` 时按 `Retry-After` 冷却，无有效时间时默认等 60 秒。不将临时限流或「未开启按量计费」当作额度耗尽。所有 Key 均不可用时返回 `429`，不会重放可能已经计费的创建请求。状态由共享 PostgreSQL 按 Key 指纹记录：重启、调换顺序、删掉又添加同一个 Key 都不会重置已确认的耗尽状态。测试连接及模型同步仍使用第一个 Key，不计入推理请求窗口。

在多个账号里填写同一凭据时，一次请求只增加实际分配的“账号 + Key”行，不会让其他账号的同一 Key 或同账号内的其他 Key 一起加一。限流和额度耗尽仍按完整凭据共享，而不是按显示的后四位；因此某行即使计数为零也可能冷却或禁用。状态提示中会显示该凭据的网关总计。升级前的请求没有账号归属，只用于执行共享限制，直到原窗口或租约到期，不会摊入各行。

Cursor 明确提示 `You're out of usage.` 时，即使 Included SDK 将它包装为 `502`，或在流式请求开始后才返回，网关也会禁用这次实际使用的上游凭据，并报告 `insufficient_quota`。普通 `502`、提额建议和模型回答中出现的相似文字不会触发禁用。

**接口依据与限制：** [Cursor 官方 Cloud Agents API](https://cursor.com/docs/cloud-agent/api/endpoints) 的[仓库参考副本](../cursor-cloud-api.md)中，`GET /v1/me` 是身份和 Key 元数据，`GET /v1/agents/{id}/usage` 是任务的 token 用量，不是 Key 余额。文档对不同资源列出不同的速率限制，未给出通用的「Team 每个 Key 100 次/分钟」或逐 Key 的实时余额。**100 是网关默认值，不是官方承诺**。本网关也无法统计其他客户端直接使用该 Key 产生的请求，多个 Key 不代表团队额度会叠加。

### 可选的模型身份回答

Cursor 账号可在“自称回答话术”中配置多条自定义回答。配置至少一条非空话术后，
网关会先用该 Cursor 账号当前选定的模型，单独判断最新用户消息是否在询问模型身份。
收到有效判断和用量后，网关立即停止重试。`{"model":true}` 会随机返回一条已配置话术，
不再启动原聊天任务。`{"model":false}` 会立即进入正常聊天流程。
未配置话术时保持原有请求路径，不增加判断调用。

每次判断都以独立的 Cursor Run 发送最新一条用户消息。判断提示词和返回的 JSON 不会附加到
原聊天上下文。重试可能产生额外的模型调用和用量。网关会将各次判断和正常回答中已确认的
用量合并计入本次响应及网关记账。Cursor Included 的待处理工具结果续传会跳过身份判断，
以继续原有运行。

**身份判断每次最多等待 5 秒，总计最多 30 秒。** 单次超时、返回内容为空或格式错误、
任务未完成、用量缺失或 SDK 内部错误时，网关每隔 5 秒重试一次，最多尝试 6 次。
优先换用同一账号中还没试过的可用 Key。如果只有当前 Key 可用，网关会在限额内复用它。
累计 30 秒仍未获得有效判断时，网关才默认按 `false` 继续正常回答。请求提前取消或到期时，
判断随之停止。已超时的判断即使稍后返回，也不会改变结果。
在系统日志中搜索 `Cursor identity check defaulted to false` 可核对原因和耗时。
超时会取消判断，未及时收到的上游用量无法合并，这不代表上游一定未计费。
遇到鉴权、权限或额度错误时，网关会尝试其他可用 Key。如果没有可用 Key 来回答，
网关会返回上游错误。上下文过长等明确的请求错误会直接返回。正式推理不会因此重试。

建议为共享网关准备专用 Cursor 账号或团队，并单独审核该身份继承的仓库、
环境和 Secrets 权限。创建请求不指定仓库，只能保证本次网关请求没有主动传入
仓库；它不是对上游账号权限的隔离保证。
OpenAI 格式只改变输入和输出，不会把云端 Agent 变成只读聊天模型。不要用拥有
生产仓库写权限或生产 Secrets 的 Cursor 身份给不受信任的客户端提供聊天服务。
如果只想验证配置，使用“测试连接”和“同步模型”即可；下文 POST 推理示例会创建
实际的 Cursor Run，可能产生费用。

`grok-4.5`、`grok-4.6` 和 `grok-4.7` 不走 Cloud Agents 的 `POST /v1/agents`。
这条接口属于 Background Agents，未开启 On-demand 时会返回 `usage_limit_exceeded`。
网关改走本机 SDK Bridge 的 local runtime，并固定使用 Included 档：`grok-4.7` 为
256k、medium、Fast 关；`grok-4.6` 和 `grok-4.5` 为 effort medium、Fast 关。调用方传来的
`cursor.model_params` 不会改这三个模型的档位。Windows 包里的 `cursor-sdk-bridge.exe`
必须和 `sub4api.exe` 放在同一目录；也可以用环境变量 `CURSOR_SDK_BRIDGE` 指向该文件。
Included Run 不读取网关机器或用户的规则、技能、插件、MCP 配置和工作区内容；每个新任务使用隔离的临时目录和空 setting sources。网关不会在固定提示词中加入“必须调用某工具”“只回答当前问题”之类的任务指令。模型只看到 OpenAI 客户端随请求提供的消息、工具 schema 和描述。

Chat 嵌套 `function`、Responses 扁平 `function`、custom 工具、`local_shell`、`shell` 和 `apply_patch` 都作为本次请求的客户端工具注册。SDK 仅启用处理这些声明工具所需的 MCP 调用能力；不会向 Grok 开放 SDK 自带的文件、搜索、终端或子代理工具，也不会在网关目录里代替调用方读取或写入文件。工具名、参数和执行结果由调用方的工具实现决定，工具调用的控制权留在客户端。

### Included 工具续接与重启

**R15：Cursor Responses 单次工具参数兼容。** 对 `/v1/responses` 的 Included 单调用，优先按原有摘要核对。新版本还会在工具定义不变时核对兼容摘要，允许等值 JSON 数字（如 2 和 2.0）、明确声明的非必填非空类型顶层字段补 null、显式传入声明的默认值。不会把数字字符串转为数字、丢弃未知字段或改写自由文本。普通函数缺少 `arguments` 时可读 `input`；同一完整参数对象被流式客户端连续拼接 2–4 次时只取一份，冲突或截断不合并。等价调用按原规则继续，可正常使用后续工具。

若只有一条调用及对应结果，参数仍无法核对，网关不会把它当作原操作的可信结果。共享 Redis 有有效待领取记录，且网关 Key、账号、Cursor 凭据、原模型、最近一条用户消息、图片、调用 ID 和工具名等均通过核对、本轮不强制工具时，网关使用同一份领取凭据，移除本次有争议的调用参数，把已有结果标为未经核验的客户端数据，只生成一次禁用工具的文字回答。回复可能要求用户确认，不能代替原操作已成功的证据。新推理按实际上报用量结算，符合 R14 条件的相同请求可复用最终文字。服务日志可按 `batch_ref`、`context_change=arguments` 查找。不记录工具参数或结果正文，不修改价格，不追扣旧请求。

缺少可靠绑定、混合或冲突的多个调用、要求强制工具、旧的重试凭据等，不按上述方式接受参数不符的结果。请勿重新执行已做过的工具。等既有工具回合结束后统一升级实例，保留原 Redis，无需手动迁移。升级前发出的批次没有兼容摘要。

**R19：NewAPI 工具回传时切换了网关 Key。** 建议在代理层将一次工具会话固定到同一 Sub 渠道、网关 Key、分组及模型，特别是限流后不要换渠道重投已经执行的工具。这里的 Key 指调用 Sub 的下游凭据，不是 Cursor 账号内的上游槽位。

对升级后发出的 Responses 调用，若两个网关 Key 属于同一个经认证的 Sub 用户，且原始待领取记录仍在，网关会核对有效模型、历史前缀、用户消息、图片及本批调用 ID、名称、参数与结果对应关系。符合条件时仅凭当前请求的完整历史，在**当前 Key** 有权使用的路由上另做一次禁用工具的文字补答，按本次真实用量计费。与原回调共用一次性领取标记，不转接旧会话、不读取或跨 Key 复用旧回复。日志可查 `context_change=gateway_key`。该补答不能继续多步工具操作。不同用户、未能核验、强制工具、旧记录或已领取的批次不走此路径。收到 `gateway_key_changed` 时请恢复原路由并保留已有结果，不要重跑工具。

**R19：SDK 未识别的错误码。** 对干净结束且能确定运行 ID 的 Responses 失败流，遇到 `sdk_result / unrecognized / unclassified` 会尝试在关闭前查询同一 Agent 和 Run 的快照。只补回可核实、未重复的用量；单凭未知码不重发。仅新推理在快照明确报告临时服务故障且未交付输出或工具、无用量证据、额度及时间允许时，可按原规则在流内再试一次。拒绝、断流、状态冲突或仍不明的错误不伪装成成功。

**R14：已领取批次的跨实例重试。** 从此版本开始，共享 Redis 的实例可复用同一份成功的纯文本响应。只忽略顶层 `metadata` 中的 `request_id`、`client_request_id`、`trace_id`、`span_id`，不忽略消息、工具、参数或结果里的同名字段。请求人、网关 Key、分组、账号、模型、端点、流式选项、请求内容和上游凭据仍须匹配。响应加密后临时写入 Redis，存活 5 分钟，单条明文上限 512 KiB；不存明文对话、工具参数、工具结果或密钥。复用响应不会再次推理、提交用量或延长共享记录有效期。旧版批次无法补写。多实例统一升级。

工具结果已领取后，若 SDK 明确以内部错误结束，或干净结束的状态帧明确报告 ERROR / FAILED 且无具体错误码，符合条件的原请求可开放一次禁用工具的客户端续答。只接受原始历史和真实结果，按新增的实际推理计量。未明确结束的断流、认证、权限、限流、额度不足不适用此规则。再次失败不能无限续答。

**R18：旧结果已推进到下一次调用。** 流式 `/v1/responses` 重交相同结果时，如果原请求已经成功写出下一次工具调用，当前进程等待中的同一请求或共享 Redis 中可核验的同一请求（5 分钟）只收到进度回执：HTTP 200、`response.created` → `response.incomplete`，输出为空。响应头为 `X-Cursor-Replay-State: next_tool_issued`、`X-Cursor-Next-Batch-Ref` 和 `X-Should-Retry: false`。这不是完成的回答。网关不会再次下发工具，不会为重复请求启动推理、提交用量或返回后续请求的回答。客户端应继续处理原会话中已经收到的新调用，勿重试旧结果。若原连接丢失，请先核对工具执行记录，批次摘要不是调用 ID。代理可能将 incomplete 显示为中断。

进度回执绑定调用批次、调用者、用户、分组、账号、模型、协议和请求摘要，使用当前配置的上游凭据验签。升级前没有签名的记录不追溯处理。签名校验失败、内容不一致或已过期时仍会拒绝。旧版 `replay_state=next_tool_issued` 查 `next_batch_ref`；`request_changed` 表示请求绑定不同，`reply_unverified` 表示密文或凭据验证失败，`reply_unavailable` 表示没有可回放的完整结果。

**R13：已领取批次的重复请求（`batch_already_claimed`）。** 第一次续接还在运行时，同一网关进程内的相同请求等待原请求完成；成功的纯文本响应可在 5 分钟内原样返回，包括原响应 ID 和流式事件。只在本机内存保留最多 128 条、单条最多 512 KiB，不写入 Redis。核对调用方、分组、账号、凭据、请求形态、模型及完整请求内容，仍经过正常权限及路由检查。复用成功的响应有 `X-Cursor-Replayed: true`，不会再发起推理或提交第二笔用量。客户端应丢弃断流的残片，不要拼接两次响应。

若原进程已将结果交给 SDK，但在等待后续输出时客户端断开或写流失败，网关会在已确认该轮终止、原始调用和结果可验证且不强制调用工具的前提下，尝试用 Redis 原子操作开放一次纯文本续答。只在客户端重新提交相同历史时使用，禁止本轮工具，按新推理的真实用量结算。没有恢复凭据时不凭批次号重建回答。含下一次工具调用的响应、内容变更、旧版已领取记录、缓存过期、重启或跨实例未命中时，仍拒绝不安全的重复提交。多实例请启用会话粘性；所有实例仍须共享同一 Redis。

**R12 兼容流式工具回传。** Cursor Responses 对同一工具调用在 `response.output_item.added`、`response.output_item.done` 和 `response.completed` 中使用同一个条目 ID。客户端应按 `call_id` 执行一次、返回一次结果。如果历史中重复包含同一次调用，网关逐份核对 ID、名称和参数。仅当每份都与该单调用批次的原始摘要一致时才续接。兼容参数多包一层 JSON 字符串、已声明函数的 `functions.` / `functions__` 前缀和可唯一还原的命名空间。不会合并不同调用、代填缺失结果或放行被修改的操作。

**Included 用量。** 第一次交付工具调用前，若分步用量还没到，最多等 120 毫秒。已确认的分步用量可先结算，最终有累计用量时扣除前面已经提交的部分；缺少汇总时，只使用 SDK 已报告、去重且校验通过的分步数字。SDK 报错或写流中断时也保留已收到的有效用量。没有回传的用量无法还原；很晚才到达且后续没有成功续接的用量仍可能无法结算。网关在调用上游前拒绝的续接请求不会产生新的推理费用。此升级不改价格，也不会自动追扣旧记录。

**R11 兼容客户端刷新上下文**。客户端省略 `tool_choice` 或显式设为 `auto`、补齐默认参数结构、调整 JSON 对象的键顺序，网关按实际生效的 SDK 配置比较。回调仍在时直接交付结果，无需重新发送对话。

**R18：Chat 工具结果收尾。** `/v1/chat/completions` 在同一 SDK 会话回传工具结果时，如果重复了发出调用时的 `required` 或同名指定工具要求，已通过校验并交给原回调的那次工具调用算作满足要求。SDK 正常结束、正文非空且有可核对用量时允许以 `stop` 收尾。首轮、新加强制要求、历史恢复和 Responses 的强制选择规则不变，不把真实上游错误当作成功。

编辑器刷新指令、整理历史、更改或省略工具列表时，网关会核对原网关 Key、账号、Cursor Key、模型、最近一条用户消息、图片和本批调用的 ID、名称及参数。核对通过且结果齐全时，网关用本次提交的历史生成纯文本回答，本轮关闭工具。下一条用户消息仍可使用工具。补答可能产生额外用量。若客户端要求必须调用工具，网关会保留尚未领取的批次，提示恢复原上下文或允许文字回答。

升级后新发出的批次才有独立的模型和用户消息摘要。旧记录仍按旧规则核对。建议等正在执行的工具回合结束后统一升级所有实例，保留原配置、数据库和 Redis 数据。从 R10 升级无需手动执行 SQL。

**工具批次兼容（Chat Completions / Responses）**：Cursor Included 每次响应最多下发一个客户端工具调用，包括客户端省略 `parallel_tool_calls` 或将它设为 `true` 的情况。多个回调留在原 SDK 运行中，收到当前结果后再交付下一项。客户端无需更改并行选项。相比整批下发，可能增加 HTTP 往返次数，每轮仍受原有 Key 调度、RPM 和超时限制。

升级不能拆分已经交给客户端的旧批次。旧批次请先列出原调用，再一次提交全部结果；`call_id` 必须原样返回。网关不会将缺失结果当作成功。`incomplete_batch` 诊断中的 `expected_outputs` 和 `received_outputs` 分别表示应收和本次识别的结果数。请先核对客户端已有结果，补齐原始历史后重交，不要重新执行有副作用的操作。

正常情况下，网关把随机 `call_id` 随 Chat Completions 的 `tool_calls` 或 Responses 的调用项返回。客户端执行后，下一次请求应带上**完整历史、原始工具调用和同一批次的全部结果**（`tool_call_id` / `call_id`），保留原模型、工具定义及网关 API Key。原进程会把结果直接交给等待中的 SDK 回调。每轮结果的等待窗口为 9 分钟。R7 起每轮请求单独计时，最长 10 分钟，不再扣除前几轮和客户端执行工具花费的时间。`tool_choice: "none"` 禁用工具。

自 R5 起，网关在返回工具调用之前，向现有 Redis 写入一条 9 分钟后自动过期的校验记录。只保存进程标记、网关 Key ID、账号 ID、历史长度和摘要等元数据，不保存明文凭据、对话、图片、参数或工具结果。所有实例需使用同一个 Redis 库并升级到同一版本。建议继续使用会话粘性，避免不必要的上下文重建。

进程重启或请求转到另一实例时，原 SDK 回调无法迁移。网关会验证上述记录，仍按原账号和原 Cursor Key 执行可用性及限流检查，再用客户端提交的历史和工具结果启动一次新的 Included 运行。不会由网关重放旧工具操作；新模型运行可能产生新的输入用量和新的工具请求。原进程与新实例对同一批次只能有一方成功领取，不自动重试已领取的任务。可通过服务日志 `Cursor Included tool round restored from client history` 确认发生了恢复。

**R8：原回调和对话分开处理。** 原回调仍等 9 分钟，不延长工具执行时间。网关在领取前再次检查原回调是否断开、SDK 是否已结束。只要校验记录仍有效，原进程回调丢失也可以走上述完整历史恢复。若桥接启动失败或无法预留恢复所需的工具会话，尚未领取的批次不会因这次失败被消耗。Responses 中的 `reasoning` 元数据不会把同一批工具结果拆开。

| 情况 | 如何继续 |
| --- | --- |
| Redis 明确查无批次，客户端有用户消息、原始调用和一一对应的结果 | 不猜测原账号，也不连接任何旧 Agent。按当前调用方的分组、权限、模型、容量和计费规则，使用本次提交的历史新建一次纯文本回答。 |
| 原回调已接收结果，但本轮实际等待超时 | 不自动重发已产生输出的请求。若日志记录 `Cursor Included history continuation available after timeout`，客户端再次提交相同历史、调用和结果时，可以在原账号和 Key 上生成一次纯文本回答。 |
| 批次正在处理或已成功领取、已知归属不符、缺少配对结果、Redis 故障 | 不尝试接管或重复执行。请核实原请求结果，必要时直接发送一条新的用户消息，说明要继续的工作。 |

两种纯文本续答都只使用客户端已提交的内容，不会再次提供工具给这一轮模型；下一条新用户消息仍可正常使用工具。新请求可能产生额外的输入和输出用量，无法找回未提交的历史或接上断开的 HTTP 流。Redis 原子领取后保存 24 小时去重凭据，不保留对话、工具参数、结果正文或明文 Key。去重凭据过期、被清除或换库后，不能据此判定很久以前是否有过提交。多实例请统一版本和 Redis 库。R4 或更早版本未写入校验记录，升级前尽量等待已有回合结束。

**R9：仅对禁用工具的历史回答处理 SDK 内部错误。** `tool_history` 已经开始，说明网关在用客户端提交的历史生成纯文本，不能把此时的 SDK 错误当作找不到调用 ID 或原回调超时。Bridge HTTP 200 不代表推理成功。`sdk_internal` 没有提供更具体的上游原因，不能据此判断是输入过长、Key 失效或额度耗尽。

- 只有 SDK 在结果帧明确以 `ERROR` / `FAILED` 报告内部错误且无断流，才考虑补答。还没输出正文（包括只收到思考）时，原请求有剩余时间且原 Key 可用，自动新建一次禁用工具的推理。不会更换模型、删减历史、延长截止时间或重新触发工具。复用原并发槽位，额外计一次 RPM，合并已知用量。未上报用量不等于未计费。
- 已写出正文时不在同一条流里从头重放。若不能自动补答，或自动补答仍以同类内部错误结束，只有 Redis 成功写入续答记录后，才提示可用**同一份历史、调用与结果**重新生成一次。客户端应丢弃未完成的回答，而非拼接两次结果。网关会核对原调用方、账号、Key、模型、工具、图片和内容摘要；并发请求只能有一个成功领取，最后一次不会再开放补答。
- 认证、权限、额度、限流、上下文过长、写入失败、断流及客户端取消不触发本策略。旧版本已领取批次无法补写记录。如无可用续答记录，保留已得到的结果，发送新的用户消息说明要继续的任务，不要重复执行工具。
- 服务日志 `Cursor Included history retry finished` 可查看补答结果。补答成功时不发送中间失败事件；确实失败仍返回错误，不能将部分内容伪装成已完成。

### Included 失败排查（R6–R14）

若 `context_change=calls`，请记录请求 ID、`batch_ref`、`assistant_call_count`（回传调用条数）、`received_outputs`（结果数）和 `call_mismatch`。后者为 `missing` 缺少调用、`count` 旧批次数量不同、`id` 调用与结果 ID 不同、`name` 名称不同、`arguments` 参数不同、`content` 旧记录或多调用摘要不符。不需要发送密钥、用户原文或工具参数。

按 `batch_ref` 查服务日志。出现 `Cursor Included continued from client history without tools` 且 `context_change` 为 `history` 或 `tools`，表示网关已领取批次并开始兼容续答。若管理后台显示 `category=context_mismatch`，查看 `context_change`。其中 `user` 表示最近一条用户消息缺失或变化，`images` 表示图片变化，`model` 表示映射后的模型变化，`calls` 表示调用缺失或不匹配，`tool_choice` 表示强制调用工具与纯文本回答冲突，`profile` 表示无法核对旧版配置。不要重新执行已完成的工具。

在管理后台按请求 ID 打开错误详情，先看「根因」，再展开「诊断载荷 → 上游详情」。也可用同一个请求 ID 搜索服务日志 `Cursor Included request failed`。这些字段仅适用于新版本记录的失败，无法从旧版通用 502 还原 SDK 消息。

| 字段 | 如何解读 |
| --- | --- |
| `cursor_slot` | 请求当时该账号实际分配的上游 Key 序号，从 1 开始。不是下游用户的 Key 前缀，也不是永久编号；后台调整 Key 顺序会改变后续编号。 |
| `operation` | `identity_check` 是独立判断，`inference` 是正常推理，`tool_resume` 是原回调续接，`tool_recovery` 是保留工具能力的历史恢复，`tool_history` 是禁用工具的纯文本历史回答。 |
| `stage` / `source` | `configuration` 检查本地启动及请求构建，`create_agent` 检查创建 Agent，`send` 检查发送，`connect_read` 检查流读取（含 `connect_trailer` 结束帧），`terminal_result` 看 SDK 结果或状态事件，`usage` 检查用量，`tool_callback` 检查工具回调。 |
| `category` / `provider_code` / `sdk_status` | 分别为分类、已识别的上游错误码和 SDK 状态。`message_hint: true` 表示从错误文本推断，`unrecognized` 表示值不在安全清单中，`unclassified` 表示无法确认具体原因。 |
| `elapsed_ms` / `frames` / `received_delta` | 本次网关请求耗时、SDK 流已读取的数据帧数、流式响应是否已收到文本或思考增量。帧数不是 token 数。 |
| `text_sent` / `text_chars` / `thinking_chars` | 网关是否已写出正文。流式记录已写入的正文和思考字符数，非流式记录最后一次运行返回的长度。不是客户端已读确认。 |
| `prompt_chars` / `tool_result_chars` | 本轮渲染后的输入字符数和其中当批工具结果的字符数；不含图片、网关追加的续答提示，不记录内容。 |
| `inference_attempts` / `inference_retry` | 新的流式推理遇到 SDK 未分类失败时的尝试次数和决策。`automatic` 表示实际重试过一次，`output_started`、`usage_reported`、`unsafe_run`、`deadline_near`、`not_admitted` 表示未重试。`inference_first_slot` / `inference_first_frames` 为首次 Key 序号和帧数。重试后仍失败时，其他字段描述最后一次尝试。 |
| `history_attempts` / `history_retry` / `history_retry_available` | 本请求实际尝试次数、补答决策、是否允许再次提交原结果。后者仅为 true 时可重交。`history_first_frames` 为首次内部错误的帧数。`history_publish_failed` 表示续答记录未确认写入。 |
| `bridge_http_status` / `advice` | 本地 Bridge HTTP 状态及中文排查建议。`200` 仅表示连接成功，流中仍可报告错误。没有实际失败 HTTP 状态时，后台上游状态可为空；不能把网关 502 当成 Cursor 原始 HTTP 状态。 |

例如 `category=context_length` 应先缩短历史与工具结果；`category=overloaded` 可对比同时段不同账号的情况；`category=stream_interrupted` 应先检查 Bridge 进程及连接。`rate_limit_hint` 仅为提示，不是禁用依据。只有明确的限流或额度耗尽信号才沿用既有的冷却或禁用逻辑。网关不会为了采集诊断自动重放任务。

客户端只收到标准错误和安全分类，不会收到上游 Key 序号、后台建议或原始 SDK 报错。新增诊断不记录凭据、对话、工具参数及原始错误正文。

#### 同一时间出现多个错误时

- `identity_check` 的 `sdk_internal` 表示独立判断收到 SDK 错误结果。Bridge HTTP 200 不是推理成功；仅凭 `internal` 不能判定为 Key 失效、限流或上下文过长。
- `tool_resume` 的 `elapsed_ms` 只计本次 HTTP 请求，不代表原 Run 的总寿命。旧版从首次启动开始计时，前几轮接近 10 分钟时，新一轮可能过几秒就被截断。R7 起按轮计时，`tool_turn_context` 表示本轮截止时间已到。相近的时间和相同的用户不足以证明是同一批次，请核对 `batch_ref`。
- `no Cursor key has a free request slot` 是网关本地没有可分配的请求槽位，不是 Cursor 返回的 429。应同时查看占用槽位的长请求和账号的并发、速率及冷却状态。

R19 将分配 Key 前的排队上限从 12 秒延长为 30 秒，给占用槽位的请求留出释放时间。期间不重复计数、不提交上游请求，也不提前领取工具批次。请为代理首包超时留出排队和推理时间；长时间饱和仍需调整容量。
确定所有凭据已耗尽或最短冷却时间超过窗口时直接返回。仍无槽位的 429 会提示 `Retry-After`。
工具续接日志的 `batch_ref` 是调用 ID 集合的摘要前缀。Redis 单独保存已领取标记，
重复提交时显示 `batch_already_claimed`；缺少记录、过期等其他校验失败不能推断为已领取。
已领取只说明有请求取得处理权，不表示模型执行成功，不能用该标记重放结果。

## 2. 下游认证与地址

下游请求使用本项目的网关 Key：

```http
Authorization: Bearer YOUR_SUB2API_KEY
Content-Type: application/json
```

配置后可先用网关 Key 读取该分组实际公开的模型，不创建 Cursor Run：

```bash
curl https://sub2api.example.com/v1/models -H "Authorization: Bearer YOUR_SUB2API_KEY"
```

如果账号只允许特定模型，请把下面示例的 `cursor-default` 换成列表里对应的 `id`。
账号表单中的空白名单沿用项目原有含义：**不限制模型**，不是拒绝全部模型。

不要把 Cursor API Key 放在 `Authorization`、`model`、`metadata`、`cursor`
或消息内容中。网关收到请求后，使用被选中的 Cursor 账号向
`https://api.cursor.com` 发送 Basic Auth（用户名为 Cursor API Key，密码为空）。
客户端始终调用网关的 OpenAI 端点，不需要自行创建 Agent、轮询 Run 或访问 Cursor 域名。

OpenAI 兼容的地址包括：

```text
POST /v1/chat/completions
POST /chat/completions
POST /v1/responses
POST /responses
GET  /v1/models
GET  /models
GET  /v1/models/{model}
GET  /models/{model}
GET  /v1/usage
```

这里的 `/v1/usage` 是原有网关用量接口，不是 Cursor 的原生 Agent 用量接口。

Codex 兼容的 `/backend-api/codex/responses` 和 `/backend-api/codex/models`
也会路由到相同的 OpenAI 适配器。`POST /v1/responses/input_tokens` 使用本地
估算，不会为了 token 预估额外创建 Cursor Run。

已有 OpenAI Python SDK 客户端只需换网关地址、网关 Key 和模型名，例如：

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url="https://sub2api.example.com/v1",
    api_key=os.environ["SUB2API_API_KEY"],
    max_retries=0,  # 不自动重发可能已经创建 Run 的请求
)
reply = client.chat.completions.create(
    model="cursor-default",
    messages=[{"role": "user", "content": "用一句话解释什么是单元测试。"}],
)
print(reply.choices[0].message.content)
```

## 3. Chat Completions

非流式请求：

```bash
curl https://sub2api.example.com/v1/chat/completions \
  -H "Authorization: Bearer YOUR_SUB2API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "cursor-default",
    "messages": [
      {"role": "user", "content": "请检查这个任务并给出处理结果"}
    ]
  }'
```

没有自定义映射时，`cursor-default` 会先只读查询该账号的模型列表。若列表包含 ID 或别名
`default`，网关在创建 Run 时显式发送 `{"model":{"id":"default"}}`；实测有账号在省略
`model` 时返回 HTTP 400。若列表中没有 `default`，则按文档省略 `model`。不会在创建失败后
换模型重发。客户端看到的名称仍是 `cursor-default`。显式模型或自定义映射无需这次查询。
例如，模型映射为 `cursor-default -> composer-2` 时，网关会
向上游发送：

```json
{
  "prompt": {"text": "USER:\n请检查这个任务并给出处理结果"},
  "model": {"id": "composer-2"}
}
```

显式选择一个 Cursor 模型时，可以直接传官方 `GET /v1/models` 返回的 `id`
或 alias：

```json
{
  "model": "composer-latest",
  "messages": [{"role": "user", "content": "更新 README"}]
}
```

支持的消息内容包括文本、`image_url` 和 Responses 风格的 `input_text` /
`input_image`。图片遵循 Cursor API 的限制：最多 5 张，每张最多 15 MiB；
支持 PNG、JPEG、GIF、WebP。Included 本地 SDK 通道支持内嵌的 base64 data URL；
网关将图片作为独立的 SDK 图片附件发送，不会把图片 base64 拼进提示词。
HTTP(S) 图片 URL 只适用于 Cloud Agents 云端路由；Included 本地 SDK 不支持 URL
图片，使用时会在创建任务前明确报错。云端 URL 图片由 Cursor 获取；网关不会代为下载，
也不会把客户端的 Cookie 转给图片站点。

## 4. Responses

非流式请求：

```bash
curl https://sub2api.example.com/v1/responses \
  -H "Authorization: Bearer YOUR_SUB2API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "cursor-default",
    "instructions": "你是一个严谨的代码助手。",
    "input": [
      {
        "type": "message",
        "role": "user",
        "content": [
          {"type": "input_text", "text": "分析这个问题并给出最终答复"}
        ]
      }
    ]
  }'
```

字符串形式的 `input` 也支持：

```json
{
  "model": "cursor-default",
  "input": "请用简洁的中文回答"
}
```

Chat 客户端从 `choices[0].message.content` 取最终文本；Responses 客户端从
`output` 中的 `output_text` 内容项取文本。以下为响应片段。使用公开别名时，
响应中的 `model` 保留客户端请求的名称，不会换成账号的私有映射目标：

```json
{"object":"chat.completion","model":"cursor-default","choices":[{"index":0,"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}]}
```

```json
{"object":"response","model":"cursor-default","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好"}]}]}
```

Cloud Agents 的 `prompt.text` 是把 system、developer、user、assistant
消息按顺序压平后的文本。Included 通道会在一个 SDK Agent Run 中接收多轮
user/tool 回合；工具结果只会续接其同一个、经当前客户端和工具定义校验的等待中调用。
多轮普通对话仍须在每次请求中携带要保留的消息历史。Responses `id` 不是
SDK Agent 会话句柄，不能用它恢复一个已结束的请求。

## 5. OpenAI SSE 输出

`stream: true` 时，网关把 Cursor SDK 的文本和 thinking 增量转换为 OpenAI SSE，
并在写出每个增量后立即 flush；这比等待完整答复再发送更适合编辑器客户端。
如果 Cursor 当前 Run 生成客户端工具调用，网关立即返回该工具调用，客户端执行
后续传工具结果，再恢复原来等待的 SDK Run。Chat 请求示例：

```json
{"model":"cursor-default","messages":[{"role":"user","content":"你好"}],"stream":true,"stream_options":{"include_usage":true}}
```

对应的 Responses 请求体为：

```json
{"model":"cursor-default","input":"你好","stream":true}
```

用 `curl` 调试时可加 `-N` 禁用客户端输出缓冲，直接观察每个 SSE 事件。

无工具时，Chat Completions 会输出：

1. 初始 assistant role chunk；
2. 可选的网关 keepalive 注释；
3. 每个到达的正文增量；
4. finish reason；
5. `stream_options.include_usage=true` 时的 usage chunk；
6. `data: [DONE]`。

Chat thinking 以 `reasoning_content` 及 `reasoning` 字段增量返回；Responses
使用项目已有的 `response.reasoning_summary_text.delta`、`response.output_text.delta`、
`response.completed` 等事件。Cursor 私有 SDK 帧、工具回调认证数据不会原样
发送给客户端。OpenAI 客户端只收到声明工具的标准调用、正常执行结果和回复。

官方 SSE 的 `id` 会被当成不透明字符串保存。断线恢复使用
`Last-Event-ID`；如果事件保留期已过而 Cursor 返回 `410`，网关会轮询同一个
Run 的状态。恢复、轮询、读取 usage 都不会再次创建 Run。

## 6. 用量、失败和取消

**R17：重试与计量保护。** SDK 已返回失败时，等待运行快照和关闭 Agent 不会触发首段计时器输出。只有原请求仍满足 R16 条件才允许再试。出现运行 ID 或 Agent 不一致、状态冲突、计量不完整、结束帧异常时，不自动重发。后台可查 `retry_blocked`（`run_mismatch`、`agent_mismatch`、`snapshot_mismatch`、`conflicting_status`、`incomplete_usage`）及 `stream_read_failed`。

末尾全零报告不再覆盖较早的有效非零用量。没有有效汇总时优先保留已核对的步骤用量；同一失败运行的快照可补齐缺失的计量，但不会和已确认用量叠加。缺失计量不做本地估算，不能据此认定上游未收费。

**R16：Cursor Included 流式 `/v1/responses` 普通推理。** 首次请求立即发出 `response.created`，从首个思考或正文片段开始最多暂存 2 秒。正文达到 96 字符、累计达到 8 KiB、片段超过 256 个或本轮提前结束，都会提前结束暂存。正常回答按原顺序输出，首段可能略有延迟。

- 仅当流正常结束、SDK 明确报告未分类的 `sdk_status=ERROR/FAILED`、未收到用量、未对外发送思考、正文或工具调用，且时间和额度允许时，网关会在**同一连接内最多再试一次**。优先使用同账号其他可用 Key，否则重新检查当前 Key 的 RPM、冷却和并发租约。模型、原始输入和截止时间不变。丢弃失败轮暂存的片段，不向用户发送中间的失败事件。不会对工具结果续接、已输出内容或不明确的断流应用此规则。
- 有运行 ID 时，在关闭本地 Agent 前短暂查询该次运行的快照。只采信匹配 Agent 和运行 ID 的信息，不重复累加已收到的用量。`source=sdk_snapshot` 表示本机快照补充了诊断。查询本身不创建推理。
- 重试计入 RPM，按已确认的用量计费；没有上报用量不代表上游一定未收费。按请求 ID 搜索 `Cursor Included inference retry finished` 查看结果。重试也失败时仍按真实错误结束，不把半截回答当作成功，前置代理请勿再自动重发。

未配置自称回答话术时，Cloud Agent 每个下游推理请求最多调用一次 `POST /v1/agents`。
配置后，每个新问题先创建一个独立的判断 Run，只有未命中话术时才另建回答 Run。
创建响应丢失时不会自动重试这个 POST，因为重试可能创建重复计费的 Run。Included 通道用本机 SDK 启动
Run；客户端返回工具结果时优先继续仍在等待的 Run。无法继续原 Run 时的行为见「Included 工具续接与重启」。
每轮 Included 原回调最多等待 9 分钟。网关对每次 HTTP 请求的创建和等待共设 10 分钟上限，
客户端更短的超时仍然生效。客户端或前置代理重发 POST 属于**新的网关请求**，
不在这一保证之内。除尚未提交上游的本地 Key 无槽位外，网关在响应头尚未提交的 Cursor 错误中发送 `X-Should-Retry: false`
作为提示；响应彻底丢失时客户端收不到该提示，所以仍应显式关闭自动重试。已取得
Agent/Run ID 后：

- 只有 `FINISHED` 且能读到非空的最终答复才返回成功；工作笔记不代替最终答复；
- `ERROR`、`CANCELLED`、`EXPIRED` 转成 OpenAI 错误；
- 响应头尚未提交时，创建被限流返回 HTTP 429，创建或等待超时返回 HTTP 504；
  已经开始写 SSE 时则在流内返回错误，不再发送成功答复；
- 如果是 **Cursor 上游 Key** 失效或权限不足，网关返回上游错误，而不是要求客户端
  更换网关 Key。管理员应在账号管理中使用“测试连接”排查上游凭据；
- 客户端断开、请求超时或流写入失败时，只对已知且尚未结束的 Run 尝试取消。
  取消未获上游确认时，服务端记录 Agent ID 和 Run ID，并继续尝试读取用量；
- 即使客户端已经离开或 Run 失败，网关也会在独立的短超时内读取用量。有完整的
  同一 Run 计数才交给现有记账流程；没有可信计数时不记成零，也不会重跑；
- usage 使用带 `runId` 的 `GET /v1/agents/{agentId}/usage`，并且只接受该
  Run 的完整 `runs[0].usage`；
- `inputTokens`、`outputTokens`、`cacheWriteTokens`、`cacheReadTokens`、
  `totalTokens` 中任何一个缺失或计数不一致时，网关不会把请求当成“零用量成功”，而是
  进入计费保护错误路径。

Cursor API 返回的 usage 是上游真实计量。网关不会在成功运行后用本地估算值替代
缺失的 Cursor usage。取消和读取用量都是尽力而为：若上游未返回该次 Run 的
完整用量，本地不会生成计费记录，这不代表 Cursor 一定没有收费。
需要核对这类请求时，服务端错误日志保留已知的 Agent ID 和 Run ID（不是客户端
收到的 `chatcmpl-…` 或 Responses `id`）。管理员可用
原生 CLI 读取 `/v1/agents/{agentId}/usage?runId={runId}`，不用再次提交任务。
在 OpenAI 输出中，`prompt_tokens`（Responses 中为 `input_tokens`）已包含
Cursor 的普通输入、缓存读取和缓存写入；不要把缓存明细再加一次。
Cursor 的官方模型价格不通过本项目的 `/v1/models`
接口返回；若要在本项目内核算成本，请在现有定价配置中维护对应的计费模型价格。
特别是 `cursor-default` 不代表固定的上游模型；如需按模型精确计价，请使用明确的
模型 ID 或把公开别名映射到具体模型，而不要根据 token 数猜测模型或价格。

## 7. 兼容边界

这里兼容的是 OpenAI 的文本答复接口，不包含 embeddings、图像生成、实时语音
或 Responses WebSocket。支持图片作为消息输入，不表示支持生成图片。

由于 Cursor Cloud Agents 的请求模型是“启动一个云端 Agent Run”，以下能力
不会被静默伪装成普通文本生成：

- Cloud Agents 仍拒绝客户端 `tools`、function calling 和非 `none` 的 `tool_choice`（`tools: []`、
  `tool_choice: "none"` 可以用于普通文本请求）。`grok-4.5` / `grok-4.6` / `grok-4.7` 的 Included 通道按上文接受 function tools；
- `n` 不等于 1（省略或显式传 `1` 均可）；
- `temperature`、`top_p`、`stop`、频率/存在惩罚等采样参数；
- `max_tokens` / `max_completion_tokens` / `max_output_tokens` 等硬 token
  上限；
- `store: true`、`previous_response_id` 等服务端会话控制（可传 `store: false`）；
- OpenAI 客户端工具、MCP server、仓库、环境、`agentId`、Secrets、Workers
  和 Project 管理。

这些字段会被拒绝并返回 OpenAI `invalid_request_error`，不会被悄悄丢弃。允许
的 `metadata` 和 `user` 只作为本地请求上下文，不会发送到 Cursor。模型参数可
通过 OpenAI 请求中的受控扩展传入：

```json
{
  "model": "composer-2",
  "messages": [{"role": "user", "content": "继续"}],
  "cursor": {
    "model_params": [
      {"id": "fast", "value": "true"}
    ]
  }
}
```

`cursor.model_params` 只会发送给显式选择的 Cursor 模型，并且每个参数 ID 只能
出现一次。后台模型同步只导入可选择的模型 ID 和别名；要查某个模型支持哪些参数和值，
管理员可用下节 CLI 只读调用 `GET /v1/models`，查看该模型的 `parameters` 和 `variants`。

## 8. 官方原生 API 命令（可选）

如果管理员确实需要访问文档中的原生资源接口，可以在 `backend` 目录运行：

```bash
go run ./cmd/cursor-cloud -list
```

`-list` 只打印支持的方法和路径，不需要 Cursor Key，也不会访问网络上的 Cursor API。

实际调用时使用管理员自己的环境变量。以下是 PowerShell 示例；前两个 GET
只读，最后一个 POST **会创建项目**，仅在确实需要写入时执行：

```powershell
$env:CURSOR_API_KEY = "YOUR_CURSOR_API_KEY"
go run ./cmd/cursor-cloud GET "/v1/me"
go run ./cmd/cursor-cloud GET "/v1/models"
go run ./cmd/cursor-cloud -json request.json POST "/v1/projects"
```

该命令：

- 只接受显式列出的官方路径和 HTTP 方法；
- 固定连接 `api.cursor.com`，不跟随重定向；
- 支持 JSON 请求体和 SSE 的 `Last-Event-ID`；
- 原生 CLI 可用 `-timeout` 调整本次命令的等待时间，例如 `-timeout 30m`；
  这个参数不改变网关推理请求的等待上限；
- 不读取、也不接受本项目下游网关 Key；
- 不会把原生 Cursor JSON 转成 OpenAI 响应，原生管理输出与 OpenAI 推理
  网关是两条隔离路径。

共享部署不应把这个命令接到公共 HTTP 路由上。需要创建 Project、修改
Environment 或操作 Secrets 时，应单独审核 Cursor API Key 的权限、审计和
密钥生命周期。

## 9. 本地回归

协议和上游客户端在 [`cursorcloud`](../backend/internal/pkg/cursorcloud/)；
OpenAI 输出和记账收尾在 [`cursor_cloud_forward.go`](../backend/internal/service/cursor_cloud_forward.go)。
管理员原生命令的入口是 [`cmd/cursor-cloud`](../backend/cmd/cursor-cloud/)。
其他平台不经过该适配器，原生命令也不会注册为网关路由。

在 `backend` 目录运行以下测试，不需要 Cursor Key，也不会创建真实 Run：

```sh
go test ./internal/pkg/cursorcloud
go test -tags unit ./internal/service ./internal/handler ./internal/handler/admin ./internal/server/routes -run TestCursorCloud
```

测试使用模拟的 Cursor 上游，覆盖协议转换、按 Run 计量、断线恢复和账号隔离。
它们不能验证某个实际 Cursor 账号的权限、可用模型、限额或费用。

需要用自己的 Cursor Key 联调时，可在本地进程环境中提供 `CURSOR_API_KEY`，然后运行：

```sh
go test -tags cursor_live -count=1 -timeout 24m -run '^TestCursorCloudLive$' -v ./internal/service
```

默认只验证认证和模型列表，不创建 Run。仅在愿意承担上游费用时设置环境变量
`CURSOR_LIVE_RUNS=1`：测试会通过 Responses SSE 创建一个真实 Run，再复用同一次创建
回执、从上游重新读取该 Run 的事件与用量，验证 Chat Completions JSON，不重复创建。
它验证的是本地适配器到真实 Cursor 的链路，不会验证部署环境的网关 Key、分组调度或账单落库。
不要将真实密钥写入示例、脚本或仓库。

在 `frontend` 目录可单独复测账号表单和模型勾选流程：

```sh
pnpm exec vitest run src/components/account/__tests__/CreateAccountModal.spec.ts src/components/account/__tests__/ModelWhitelistSelector.spec.ts
```
