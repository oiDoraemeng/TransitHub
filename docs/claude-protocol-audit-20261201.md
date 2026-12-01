# Claude 官方协议与 Dora #43936 定向核对

日期：2026-12-01。范围：按用户要求先查官方文档，使用 Dora 账号 #43936 核对流式、非流式、JSON Schema、Web Search，再确定 TransitHub 修改位置。本次未修改运行时代码、生产分流或部署版本。

后续进展：本页保留该轮诊断记录。普通号 Schema 的线上验证、随后完成的代码修改及最终回归结果见 [Claude 协议兼容实现](claude-protocol-compatibility.md)。代码已修改，尚未部署。

## 官方依据

- [Messages API](https://platform.claude.com/docs/en/api/messages)
- [Streaming Messages](https://platform.claude.com/docs/en/build-with-claude/streaming)
- [Structured outputs](https://platform.claude.com/docs/en/build-with-claude/structured-outputs)
- [Web search tool](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)
- [官方 TypeScript SDK 的 Beta Messages 类型，sdk-v0.112.1](https://github.com/anthropics/anthropic-sdk-typescript/blob/sdk-v0.112.1/src/resources/beta/messages/messages.ts)

官方 Markdown 已通过 HTTPS 下载保存；检索工具不可用时没有用第三方文章代替协议文档。来源、HTTP 状态与 SHA-256 见报告目录中的 official/sources.json。SDK 类型与当前上游响应也存在差异，应按 API 版本和 Beta 条件解释，不能把参考账号本身当作完整规范。

## 测试方法和边界

使用已记录的线上 CCTest 四道真实请求，保留题面、工具、Schema 和客户端头。#43936 是 Dora 数据库中启用、可调度、属于 Claude｜kiro 企业号分组的 API Key 账号。

第一层直接使用 #43936 **配置的真实上游、凭证、模型映射、出口代理**，保证没有由同组其他账号代答。这是实际联网请求，没有搭建隔离服务器；它验证的是该账号配置对应的上游能力，不等于经过 Dora 或 TransitHub 的完整链路。

首次四个请求因测试客户端头不符合其上游的 Claude Code 客户端准入限制，均收到 503，错误为仅允许 Claude Code 客户端。随后重放原 CCTest 的完整客户端头，四个请求均成功。这四次准入失败不作为能力不合格的证据。

第二层额外从 Dora 正式公网网关发起一个非流请求，使用独立诊断会话的临时粘性缓存尝试定向 #43936。Dora 实际用量记录仍选中 **#43930**（usage log 31437201），因此立即停止后续网关请求。此返回不得归入 #43936 测试结果。临时诊断粘性缓存已在 finally 删除，并确认不存在；未修改账号、分组、Key、优先级或调度配置。

本轮共 9 次 HTTP 请求：4 次初始准入拒绝、4 次 #43936 配置上游有效请求、1 次 Dora 正式网关请求（实际 #43930）。没有请求 503 或 429 的重试补丁。

## 四项有效结果

| 项目 | #43936 配置上游实测 | 线上 TransitHub 普通号记录 | 结论 |
| --- | --- | --- | --- |
| 非流 JSON | HTTP 200，2.375 秒，官方 Python SDK 类型校验通过 | 同样通过 SDK 类型校验及本次核对的必需字段存在性检查；CCTest 仍失败 | 尚不能确定 CCTest 的具体失败断言，不能宣称已修好或继续靠补 null 猜测 |
| SSE | HTTP 200，7.974 秒；本次检查的事件顺序、块起止、结束事件正常 | 本次检查的事件顺序也正常，但初始消息缺少当前 Beta 类型中的多项可空元数据，结束增量也未统一处理 | 字段兼容覆盖不完整是真实代码缺口，但不是 CCTest 失败原因的完整证明 |
| JSON Schema | HTTP 200，5.644 秒；实际文本可解析为 JSON，且通过请求中的原始 Schema 校验 | 普通号返回自然语言介绍，`stop_reason=end_turn`，实际不是 JSON | 普通号忽略约束；TransitHub 的校验只覆盖映射响应，未检查普通号最终输出 |
| Web Search | HTTP 200，12.244 秒；1 次服务端搜索调用、9 条结果、17 个流式引用增量；结果及引用具有对应的非明文状态字段 | 10 条结果的 `encrypted_content` 实际是可读摘要；没有引用增量 | 不是缺少一个字段；目前把搜索兼容结果误当成原生搜索成功放行 |

这些结果没有经新一轮 CCTest 评分，不代表 #43936 已获该网站通过，也不验证上游实际使用的基础模型身份。

### 非流问题为什么仍不能下结论

线上非流 JSON 的公开 SDK 类型校验通过，核对的可空字段也已经存在。它比参考响应多了 `usage.credit_unit`、`credit_unit_plural`、`credit_usage` 等上游计费扩展；这属于差异，不是官方明确禁止的证据。官方协议要求客户端考虑向前兼容，不能仅因为出现未知字段就认定无效。

参考 #43936 的响应自身也省略了当前 TypeScript Beta 类型中的 `usage.iterations`、`usage.server_tool_use` 等可空属性。Python SDK 会以默认值接受缺失字段。因此既不能只凭 Python SDK 验证宣布完整合规，也不能整份照抄参考账号返回就宣布修复完成。

签名、加密续传和服务端执行真实性不在字段类型校验的证明范围内。不能复制 #43936 的签名到其他响应，也不能将其他提供方的状态改名为 Anthropic 原生密文。

## TransitHub 的具体修改点

### 1. 将非流字段兼容扩展到 SSE 对应事件

位置：`backend/internal/modules/model_proxy/response_mapping.go`、`anthropic_nonstream_response.go`。

目前 `rewriteMappedJSON` 在 `!streaming` 时才调用非流完整消息兼容。SSE 内嵌的 `message_start.message` 以及 `message_delta` 的结构没有同等覆盖。

需要按各自的官方事件类型处理：

- `message_start.message`：补齐适用版本/Beta 的必须存在且可为 null 的元数据；保持 `content=[]`、起始停止原因为 null。
- `message_delta`：按 Delta 与 DeltaUsage 类型处理可空字段，不将完整 Message 的所有 usage 字段机械复制进增量。
- `content_block_start`：只对相应块处理所需的可空属性。
- 不改变累计 token 数、上游已有容器/诊断内容、未知未来事件、签名和不透明状态。普通聊天继续逐事件转换，避免为了补字段缓冲整轮输出。

验收：真实记录回放；按当前请求的版本/Beta 检查每个事件；官方 SDK 消费流与聚合消息；确认上游提供的状态数据逐字节保留。字段修复后还需要实际 CCTest 复测，不能提前报成功。

### 2. 普通号也要验证结构化最终输出，失败后先尝试映射

位置：`public_proxy.go` 中普通号响应检查，以及 `ordinary_server_tools.go` 现有有界缓冲逻辑；复用 `member_responses_adapter.go` 的原始 Schema 编译/验证逻辑。

目前映射响应会做 Schema 校验，普通号却会把自然语言作为 HTTP 200 直接交给调用方。需要在声明 `output_config.format.type=json_schema` 时，重组最终文本并按原始 Schema 验证。

- 对正常完成的最终回答检查 JSON 及 Schema，不能用正则提取/改写内容伪装合格。
- 官方说明 `refusal`、`max_tokens` 可以无法满足 Schema；客户端 `tool_use`、服务端 `pause_turn` 也可能是正常中间轮次，必须保留实际停止原因。
- 普通号最终输出不合格，交由现有备用调度先尝试映射；使用独立的结构化输出失败类型，避免误归为搜索/代码能力不足。
- **单纯 Schema 失败不赋予无关键词调用企业号的资格**。同时声明工具也不等于实际需要工具，仍遵守 `kiro-routing-policy.md`。
- 沿用有界响应体与并发限制，限制额外内存；不能把所有普通聊天改为整轮缓冲。

### 3. 搜索要区分接口形状与状态能力

位置：`ordinary_server_tools.go` 的 `validateOrdinaryServerToolResult`、`mapped_server_tools.go`、`capability_fallback.go`。

当前检查只识别曾经观察到的 `krs1:` 明文续传格式。这次实际返回又出现直接把可读摘要放入 `encrypted_content` 的变体，旧检查无法覆盖。

官方明确要求搜索结果状态在后续轮次原样回传，并由原生接口解密恢复。只把摘要 Base64 编码、补 `page_age` 或改字段名不能补出该能力。

可执行方向：

- 为已知上游的搜索兼容能力建立明确的能力记录，在实际发生服务器搜索时判断能否提供所声明的状态和引用；不能靠猜测密文长度/前缀识别任意提供方。
- 普通号不能完成该服务端能力时，先走映射的真实搜索。映射自有续传状态由 TransitHub 消费，公开标记为适配器状态，不能声称可由 Anthropic 解密。
- 同一次工具处理流程中，映射确实也不能完成要求，才允许企业号；无关键词普通聊天仍不能因此转企业号。
- 保留真实搜索错误及其原有状态，不把 429、503 或暂时失败改成能力不足。

若 CCTest 要求的是原生状态验证，而不只是结构与真实搜索，映射层无法承诺提供 Anthropic 原生密文；这一项只能用实际支持该能力的线路完成。需要先确认失败断言，不能把所有搜索直接固定走企业号。

## 证据与当前代码状态

完整证据目录：`D:\电力\chatAI\reports\claude-43936-protocol-audit-20261201`。

- `all-recordings.tar.gz`：本轮所有线上请求、响应、状态及摘要；认证信息已排除。
- `account43936/header-replay/*`：四项有效 #43936 配置上游记录。
- `protocol-comparison.json`：与上一轮线上 TransitHub 四道题的逐项比较。
- `analyze_protocol.py`：包括 `citations_delta` 的 SSE 重组、事件检查、SDK 类型及原始 Schema 校验，避免旧报告解析器漏掉流式引用。
- `remote-timeline.jsonl`：执行过程及文件哈希清单。
- 官方原文及来源清单：`D:\电力\chatAI\reports\claude-official-account43936-20261201\official`。

本次完成诊断与修改设计，运行时代码未变，未部署。非流式的第三方失败断言、Dora 正式网关未命中指定账号的原因、映射搜索能否满足检测网站的状态要求，仍需分别验证；不能用本次账号上游的 HTTP 200 将这些事项标为完成。
