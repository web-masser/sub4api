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
4. 填写 Cursor API Key；Base URL 固定为 `https://api.cursor.com`，不能改成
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
工具名不区分大小写，并忽略下划线和连字符。`WriteFile`、`EditFile`、`EditNotebook` 与 `write_file` 一样会关掉内置 `edit`、`delete`、`applyAgentDiff`、`generateImage`、`task` 和 `writeCanvas`。`RunTerminalCmd`、`AwaitShell` 与 `run_terminal_cmd` 一样会关掉内置 `shell`、`execute`、`await` 和 `task`。
这条通道接受文本、OpenAI function tools、custom tools，以及本机文件和 shell 工具。Chat 的嵌套 `function` 工具和 Responses 的扁平 `function` 工具都接受；custom 工具（包括字符串简写）也接受。`local_shell`、`shell`、`apply_patch` 也接受。请求里带了 `tools` 时，仍然不传工具名单，SDK 默认工具集保留，同时把这些函数挂到 `local.customTools`。客户端自己带了写文件工具（`apply_patch`、`write`、`write_file`、`write_to_file`、`search_replace`、`replace_in_file`、`edit`、`str_replace`、`delete`）时，会关掉内置的 `edit`、`delete`、`applyAgentDiff`、`generateImage` 和 `task`。内置 `edit` 同时包含 Write 和 StrReplace，SDK 没有单独的 `write` 工具名。`task` 的子代理仍带文件和 shell，不关掉就会在网关目录写文件。关掉后文件不会写进网关临时目录，调用方收到这次调用。客户端自己带了读文件或搜索工具（`read`、`read_file`、`grep`、`grep_search`、`search_files`、`glob`、`ls`、`list_dir`）时，会关掉对应的内置 `read`、`grep`、`glob`、`ls`。客户端自己带了 `shell`、`local_shell`、`bash`、`exec`、`execute_command` 或 `run_terminal_cmd` 时，会关掉内置的 `shell`、`execute`、`await` 和 `task`。`shell` 同时去掉 shell 标准输入。模型调用客户端函数时，Chat 返回 `tool_calls`。Responses 里，普通函数返回 `function_call`，custom 工具返回 `custom_tool_call`，`local_shell` 返回 `local_shell_call`（`action.type` 为 `exec`，`action.command` 为参数数组），`shell` 返回 `shell_call`（`action.commands` 为命令字符串数组），`apply_patch` 返回 `apply_patch_call`（`operation` 为 `create_file`、`update_file` 或 `delete_file`）。调用方执行这些调用；下一轮把 `tool`、`function_call_output`、`custom_tool_call_output`、`local_shell_call_output`、`shell_call_output` 或 `apply_patch_call_output` 传回来。没有被关掉的本机 read、grep、glob、ls、edit、shell 仍在该账号的工作目录里执行。只传 `tools: ["mcp"]` 会删掉这些默认工具，所以不这么做。请求没带 `tools` 时同样不传工具名单。`tool_choice: "none"` 传空名单，只出文本。Chat Completions 和 Responses 仍然是网关对外的两种 OpenAI 格式。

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
支持 PNG、JPEG、GIF、WebP，以及 HTTP(S) URL 或合法的 base64 data URL。
传 URL 时由 Cursor 获取图片；网关不会代为下载，也不会把客户端的 Cookie 转给图片站点。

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

上游 Cursor 的 `prompt.text` 是把 system、developer、user、assistant
消息按顺序压平后的文本；这保证 Cursor 的 Agent 能看到完整的对话上下文，
但不会假装把 Cursor 的 Agent 工具调用转换成客户端工具调用。
多轮对话请在每次请求中带上需要保留的历史消息。每次调用都是新的 Run，不会
通过上一次响应中的 OpenAI `id` 找回 Cursor 工作区。

## 5. OpenAI SSE 输出

`stream: true` 时，网关输出现有 OpenAI SSE 格式，但**不是逐 token 输出**。
客户端可以先收到开始事件和心跳，最终文本要等 Cursor Run 完成并取得该 Run
的有效用量后才发送。Chat 请求示例：

```json
{"model":"cursor-default","messages":[{"role":"user","content":"你好"}],"stream":true,"stream_options":{"include_usage":true}}
```

对应的 Responses 请求体为：

```json
{"model":"cursor-default","input":"你好","stream":true}
```

用 `curl` 调试时可加 `-N` 禁用客户端输出缓冲，直接观察每个 SSE 事件。

Chat Completions 会输出：

1. 初始 assistant role chunk；
2. 可选的网关 keepalive 注释；
3. Cursor Run 完成后的最终 assistant 文本；
4. finish reason；
5. `stream_options.include_usage=true` 时的 usage chunk；
6. `data: [DONE]`。

Responses SSE 使用项目已有的 `response.output_text.delta`、
`response.completed` 等事件。Cursor 的 `assistant` 工作笔记、`thinking`、
`tool_call`、`interaction_update` 和私有工具参数不会原样泄漏到 OpenAI
客户端；网关只发送权威的最终答复，避免先发送的工作笔记无法撤回。

官方 SSE 的 `id` 会被当成不透明字符串保存。断线恢复使用
`Last-Event-ID`；如果事件保留期已过而 Cursor 返回 `410`，网关会轮询同一个
Run 的状态。恢复、轮询、读取 usage 都不会再次创建 Run。

## 6. 用量、失败和取消

每个下游推理请求最多调用一次 `POST /v1/agents`。创建响应丢失时不会自动重试
这个 POST，因为重试可能创建第二个计费 Run。网关对创建和等待共设 10 分钟上限，
客户端更短的超时仍然生效。客户端或前置代理重发 POST 属于**新的网关请求**，
不在这一保证之内。网关在响应头尚未提交的 Cursor 错误中发送 `X-Should-Retry: false`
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
