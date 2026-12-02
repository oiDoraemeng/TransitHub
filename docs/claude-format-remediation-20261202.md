# 非流式与 WebSearch 的协议差异及修复状态

日期：2026-12-02。线上仍为 `8858567`；本页所述候选改动尚未部署，也没有新的 CCTest 通过结果。

## 为什么之前几次修改没有证明成功

官方有完整格式，但第三方的“未按官方格式”是汇总失败提示，不是具体到 JSON 路径的校验错误。此前验证主要检查 SDK 能否解析、字段是否存在，没有把来源摘录、引用状态、续聊行为和直接非流接口丢失元数据等情况验证完整。不能用这些检查通过来代替 CCTest 通过。

依据均为本次重新下载的官方原文：

- [Messages API](https://platform.claude.com/docs/en/api/messages)
- [Web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)
- [Thinking](https://platform.claude.com/docs/en/build-with-claude/thinking)
- [API versioning](https://platform.claude.com/docs/en/api/versioning)
- [当前官方 TypeScript Beta Messages 类型](https://github.com/anthropics/anthropic-sdk-typescript/blob/main/src/resources/beta/messages/messages.ts)

原文、最终 URL、HTTP 状态和哈希保存在 `D:\电力\chatAI\reports\claude-format-investigation-20261202\sources.json`。浏览检索工具报错后使用 HTTPS 直接下载官方文件，没有用第三方文章代替。

SDK 的 `string` 类型不验证“这是否真实来源摘录”，也不验证原生加密状态。SDK 类型中的 nullable 与文档中的条件出现规则也需要结合理解，例如 `fallback_credit` 的文档限定在带对应 token 的请求上出现，不能机械地给所有历史 API 版本补充新字段。

## 非流式

官方完整响应包含 Message 信封、按类型区分的内容块、停止原因和 usage。可选/可空字段要按所用版本与 Beta 理解；签名与搜索状态应原样保留。空 thinking 是官方支持的显示方式，不能仅因其为空就认定格式错误，更不能为填满字段编造推理或用量。

本轮对照测试：

1. 将上一轮普通号非流响应的原始内容块放回 #43936 配置的真实上游续聊，HTTP 200。
2. 去掉 thinking 的文本对照也返回 HTTP 200。

这仅说明该配置上游接受了这两份历史输入，**不能证明它执行了 Anthropic 官方签名验证，也不能定位 CCTest 的内部失败断言**。

继续检查发现普通号两条协议路径的实际差异：上一轮直接非流响应的 `usage.cache_creation` 和 `usage.output_tokens_details` 均为 null，而普通号 SSE 会提供真实缓存细分与 thinking 用量。

候选实现将 Kiro 智能分组普通成员的非流请求改为：

```text
客户端请求非流 JSON
  → 同一普通成员，内部请求 stream=true（一次模型请求）
  → 按官方事件语义汇总内容块、工具输入、引用、签名和累计用量
  → 收到完整 message_stop 后返回 application/json
```

没有让企业号接管这类请求，也没有猜测补充值。工具参数使用 JSON Number 保留大整数；输入用量 null 增量不覆盖此前已报告值；累计用量不相加；signature_delta 保留提供方实际签名。断流、错误或不完整工具 JSON 不包装为成功 Message。

资源限制：最多 4 个此类汇总请求，每个传输体最多 8 MiB；普通客户端流式请求、企业号和映射路线不因该标记改变协议。启动超时、闲置超时、凭据清理沿用现有处理。

实际验证使用 CCTest 原非流题面，向线上普通分组请求真实 SSE，然后用候选代码汇总，并与官方 Python SDK 的聚合结果对照。实际承接账号 **#43899**，Dora 用量记录 **31804426**：

- HTTP 200，2.975 秒；一次普通号请求，映射和企业号为零。
- 输出用量 119，其中实际报告 thinking 用量 118。
- 实际缓存创建 45640，缓存细分为 5 分钟 45640、1 小时 0。
- 汇总 JSON 与官方 SDK 的内容、签名和累计用量一致，SDK 类型校验通过。

原始 SSE 与上一轮 JSON 来自不同时间的请求，不能将 token 数值差异本身认定为错误。这里验证的是候选实现能保留提供方实际报告的细分数据，**尚未证明这些字段就是 CCTest 失败原因**。

原计划把验证二进制上传服务器执行，传输中断，未启动该次模型调用，也没有留下私钥配置。随后采用真实上游录制加本地候选代码回放完成验证，没有启动隔离应用。

## WebSearch

官方响应的关键关系：

| 对象 | 字段与含义 |
| --- | --- |
| `server_tool_use` | 本次真实调用 ID、`name: web_search`、实际 `input.query` |
| `web_search_tool_result` | `tool_use_id` 与调用对应；结果有 URL、标题、页面时间及 `encrypted_content` |
| 文本引用 | `web_search_result_location` 中包含 URL、标题、`cited_text` 与 `encrypted_index`；流式用 `citations_delta` |
| 续聊 | 原样回传结果内容及引用状态，由对应提供方恢复上下文 |

官方把 `cited_text` 定义为所引用来源的内容摘录，最多 150 个字符。结果密文与引用索引分别承担内容恢复和引用定位的角色；公开文档没有公布它们的固定前缀、长度或生成算法。

候选代码修复的已确认缺口：

1. **没有搜索仍返回成功。** 原请求明确要求调用服务端搜索，但 `auto` 在映射中可能返回“无法搜索”的普通文字。现在只从当前用户直接文本中的明确指令加强这一要求，声明自定义同名函数、`tool_choice: none`、历史/系统提示、引用、代码围栏和工具输出不触发；正常客户端工具中间轮次仍保留。没有真实搜索结果时不能冒充完成。
2. **引用没有真实摘录。** 原映射固定写 `cited_text: ""`。现在优先使用提供方实际返回的 snippet/excerpt；没有时只读取被引用来源的网页文本，取最多 150 字符的真实页面摘录，不拿模型生成的回答当来源原文。获取不到时报告该次映射未能完成所要求的引用能力，不编造摘录。
3. **引用没有独立校验。** 原实现复用了结果状态，并未校验续聊中的引用原文。现在结果内容和引用索引分别封装、绑定调用及 URL/标题/摘录；续聊校验引用是否被修改，并恢复已取得的真实摘录。旧版状态只在原有有效期内兼容读取，新回复不再生成空摘录的旧形式。

这些是兼容层语义与完整性改进。**不能仅根据使用两个不同 token 就推断第三方必定通过**；官方原生密文算法不公开，TransitHub 自己的状态仍公开标记为适配器状态，不宣称可由 Anthropic 解密。

### 服务器负担

源页面补充只用 HTTP 文本读取，不运行浏览器、JavaScript、PDF 渲染或 Python：

- 只读取实际引用的来源，不抓取整份搜索列表；每个响应最多 8 个来源。
- 全局最多 4 个读取任务，每页最多 256 KiB；只接受公共 HTTPS 文本页面。
- 整组摘录最多 8 秒；阻止私网、回环、元数据地址、DNS 重绑定与不安全重定向；不向来源发送 API Key、Cookie 或原用户请求。
- 无法完成引用时沿现有普通号→映射→必要时企业号的工具处理流程处理，不新增无关键词企业号资格。

### 实测状态

一次实际 `gpt-6-luna` 映射请求已经发起服务端搜索，上游随后返回 `response.failed`、`service_unavailable_error`、`server_error`，提示流在完成前断开。该请求在到达来源摘录转换前失败，因此**端到端搜索与续聊尚未验证成功**。未重试此故障，未修改用户要求保留的 503/429 策略。计划中的续聊请求没有发出。

候选本地测试已覆盖：真实摘录保持、150 字符和 Unicode 边界、独立引用状态、来源/摘录/索引篡改拒绝、续聊摘录恢复、未执行搜索拒绝及私网地址拦截。它们不是新的 CCTest 得分。

## 当前边界与证据

当前生产继续运行 `8858567`，健康 HTTP 200。没有因验证失败把普通流量固定导向企业号，也没有用固定回复或签名改写提高评分。

本轮实际模型 API 请求共 4 次：#43936 配置上游的两次非流历史对照、一次失败的映射搜索、一次成功的普通号 SSE。未发出映射续聊。临时私钥配置已删除，完整请求/响应和来源哈希均在报告目录中。

主要证据：

- `history-check/`：两次对照的完整输入、输出、状态。
- `live-search/search/upstream-response.body`：服务端搜索开始及上游失败事件。
- `ordinary-stream/response.body`、`aggregated.body`：真实上游 SSE 和候选聚合 JSON。
- `nonstream-validation.json`：官方 SDK 类型与聚合对照。
- `final-evidence.tar.gz`：账号、生产版本、健康状态及全部网络测试记录。
- `final-tests.jsonl`、`final-focused-tests.jsonl`：回归记录；依赖数据库/Redis 的跳过项不计入通过。

在下一轮真实 CCTest 确认前，不能把“协议改进已实现”写成“非流式与搜索已彻底解决”。
