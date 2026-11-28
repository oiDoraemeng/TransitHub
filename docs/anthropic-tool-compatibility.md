# Claude 工具响应兼容边界

核对日期：2026-11-29。依据 Anthropic Messages、工具文档及官方 Python SDK；兼容处理不依赖 CCTest 提示词或分数。

| 项目 | TransitHub 的处理 | 验证边界 |
| --- | --- | --- |
| 非流 Messages | 保留消息内容、签名、停止原因和已报告的用量；给已经存在的 `usage.server_tool_use` 对象补齐官方默认计数 | `null` 可选对象合法。SDK 校验通过不能代表原生签名通过；不能把第三方的笼统结构判定当作已找到具体字段错误 |
| 搜索 | 检查服务端调用与结果对应关系、结果及引用字段；识别本轮观察到的旧 Kiro 明文续传变体；不能完成时先映射 | 映射必须有真实搜索记录；TransitHub 自有加密状态只能由 TransitHub 验证和转换，不能冒充 Anthropic 密文 |
| 代码执行 | 声明服务端工具后，客户端调用、纯 XML 调用文本、缺少执行结果或 Bash 结果缺少进程输出/退出码，进入能力补充流程 | 映射的 Bash 结果需要真实 hosted shell 进程输出；不把模型写出的代码或自由文本日志包装成已执行结果 |

`tool_choice: auto` 允许不使用工具。正常文本不会仅因请求声明了工具就升级分流。仅纯调用信封的文本属于可辨认的执行尝试；围栏示例、说明文字和客户端自定义函数不使用这项规则。

`usage.server_tool_use` 的搜索、抓取计数在官方 SDK 中都是整数；提供该对象却只给搜索计数会被严格校验拒绝。缺失字段按官方的默认 `0` 补齐，已有字段（包括其他扩展计数）不改。该处理同时覆盖 JSON、`message_start.message.usage` 和 `message_delta.usage`，不更改工具参数中的大整数或不透明内容。

同一请求继续遵守 [Kiro 分流规则](kiro-routing-policy.md)：未命中关键词优先普通号，普通号确认不能完成服务端工具后先映射，映射尝试失败后才可使用企业号。工具配额错误、429 和 503 的策略不因这些兼容检查而改变。检查使用已有的 8 个并发槽和 8 MiB 响应上限，不在中转服务器执行模型代码或运行浏览器。

官方依据：

- [Messages API](https://platform.claude.com/docs/en/api/messages)
- [官方 SDK Message 类型](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/message.py) 和 [Usage 类型](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/usage.py)
- [官方 SDK ServerToolUsage](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/server_tool_usage.py)
- [搜索结果、引用和续传](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)
- [代码执行结果](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)
