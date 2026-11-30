# Claude 工具响应兼容边界

核对日期：2026-11-29。依据 Anthropic Messages、工具文档及官方 Python SDK；兼容处理不依赖 CCTest 提示词或分数。

2026-12-01 复测修正：普通成员关闭模型映射时曾重建响应上下文，丢失 Anthropic 标记，使非流补齐被绕过。现在只清除别名策略字段，保留入站协议信息；回归覆盖实际 `performAttempt` 路径，而不只调用归一化函数。

| 项目 | TransitHub 的处理 | 验证边界 |
| --- | --- | --- |
| 非流 Messages | 按稳定版/Beta 响应类型为缺失的可空元数据字段补 `null`，保留上游已有值；给已经存在的 `usage.server_tool_use` 对象补齐官方默认计数 | 可空不等于可省略。Python SDK 的默认值会掩盖原始 JSON 缺字段，必须另外核对原始字段是否存在；结构通过仍不能代表原生签名通过 |
| 搜索 | 检查服务端调用与结果对应关系、结果及引用字段；识别本轮观察到的旧 Kiro 明文续传变体；不能完成时先映射 | 映射必须有真实搜索记录；TransitHub 自有加密状态只能由 TransitHub 验证和转换，不能冒充 Anthropic 密文 |
| 代码执行 | 声明服务端工具后，客户端调用、纯 XML 调用文本、缺少执行结果或 Bash 结果缺少进程输出/退出码，进入能力补充流程 | 映射的 Bash 结果需要真实 hosted shell 进程输出；不把模型写出的代码或自由文本日志包装成已执行结果 |

`tool_choice: auto` 允许不使用工具。正常文本不会仅因请求声明了工具就升级分流。仅纯调用信封的文本属于可辨认的执行尝试；围栏示例、说明文字和客户端自定义函数不使用这项规则。

当当前用户以直接指令要求运行/执行代码，并已声明原生代码执行工具时，代码执行结果属于这次请求的明确要求。普通号仅返回代码或看似输出的文字时，进入现有“普通→映射→必要时企业”流程。指令识别只做保守的英文/中文首行肯定判断，不从系统、历史、附件、工具返回或引用中推断；工具禁用和普通代码讨论保留原行为。映射只有 hosted shell 一个工具时使用 `tool_choice: required`，最终仍须校验真实 stdout、stderr 和退出码。

搜索的响应类型 `WebSearchResultBlock` / `BetaWebSearchResultBlock` 要求 `page_age: string | null`；对应请求/历史类型中的 `page_age?` 不能用作响应可省略的依据。映射构造结果和原生响应归一化均补齐缺失的 `page_age: null`，保留已有页面时间、加密内容和引用状态；JSON、SSE 使用一致规则。这项结构兼容不意味着 TransitHub 状态可被 Anthropic 原生接口验证。

`usage.server_tool_use` 的搜索、抓取计数在官方 SDK 中都是整数；提供该对象却只给搜索计数会被严格校验拒绝。缺失字段按官方的默认 `0` 补齐，已有字段（包括其他扩展计数）不改。该处理同时覆盖 JSON、`message_start.message.usage` 和 `message_delta.usage`，不更改工具参数中的大整数或不透明内容。

## 非流字段是否存在

对照本轮客户端所报告的 TypeScript SDK `0.112.1` 生成自 OpenAPI 的响应类型：`container: Container | null` 表示字段应出现、允许值为 `null`；这不同于带 `?` 的可省略字段。Python SDK 对这类字段使用默认 `None`，仅运行 `model_validate` 不能发现原始 JSON 遗漏了字段。

非流归一化只补缺失的可空字段：稳定版消息的 `container`、`stop_details`、适用时的 `stop_sequence`；文本块的 `citations`；用量的可空缓存、地域、思考、工具和服务级别元数据。Beta 请求另补 `context_management`、`diagnostics`、`usage.iterations`、`usage.speed`；`2026-10-21` 稳定版另包含 `diagnostics`、`usage.speed`。判断 Beta 使用真实请求头或 `beta=true` 查询参数。

未知的缓存 TTL、服务级别、执行容器、思考 token 数均保持未知，不制造 `standard`、零思考或虚假容器 ID。上游已给出的 `null`、对象、数组、数字和不透明数据原样保留。`stop_reason: stop_sequence` 却没给具体停止串时，不用 `null` 掩盖该错误。此项不改 SSE，不改变分流。

官方 thinking 文档还明确：Opus 5.5 默认省略思考文本，`thinking: ""` 配合原始签名是允许的响应形式。因此不会为迎合检测而删除空 thinking 块或改造其签名。

同一请求继续遵守 [Kiro 分流规则](kiro-routing-policy.md)：未命中关键词优先普通号，普通号确认不能完成服务端工具后先映射，映射尝试失败后才可使用企业号。工具配额错误、429 和 503 的策略不因这些兼容检查而改变。检查使用已有的 8 个并发槽和 8 MiB 响应上限，不在中转服务器执行模型代码或运行浏览器。

官方依据：

- [Messages API](https://platform.claude.com/docs/en/api/messages)
- [官方 SDK Message 类型](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/message.py) 和 [Usage 类型](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/usage.py)
- [官方 SDK ServerToolUsage](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/server_tool_usage.py)
- [本轮客户端版本的稳定响应类型](https://github.com/anthropics/anthropic-sdk-typescript/blob/sdk-v0.112.1/src/resources/messages/messages.ts) 和 [Beta 响应类型](https://github.com/anthropics/anthropic-sdk-typescript/blob/sdk-v0.112.1/src/resources/beta/messages/messages.ts)
- [Thinking 的显示及省略行为](https://platform.claude.com/docs/en/build-with-claude/thinking#controlling-thinking-display)
- [搜索结果、引用和续传](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)
- [代码执行结果](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)
