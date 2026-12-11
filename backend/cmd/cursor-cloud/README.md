# Cursor 原生管理命令

这个命令供持有 Cursor Cloud API Key 的管理员使用。它不是网关路由，不接受下游用户的网关 Key；聊天客户端无需安装它。

在 `backend` 目录运行 `go run ./cmd/cursor-cloud -list` 可以查看支持的操作，不需要密钥，也不会创建 agent。执行实际操作时，通过环境变量 `CURSOR_API_KEY` 提供操作者自己的 Cursor 密钥，不要把密钥写入脚本、命令行参数或仓库。

共享网关应使用专用 Cursor 账号或团队，并检查该身份继承的项目权限、环境与 secrets。推理请求不指定仓库，并不等于 agent 无法使用团队已配置的凭据。
