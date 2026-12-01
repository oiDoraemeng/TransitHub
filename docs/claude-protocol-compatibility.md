# Claude 协议兼容：2026-12-01 实现与验证

上线进展：用户随后授权部署。运行版本 `8858567` 已于 2026-12-01 23:48（北京时间）上线，CCTest 实测 73 分：流式、Schema、代码执行格式通过；非流式、搜索、thinking 签名仍失败。代码工具实际返回 `too_many_requests`，网站格式通过不代表脚本执行成功。CCTest 本轮企业号 5 次（4 次关键词、1 次普通号与映射均不能执行代码后的工具例外），另有五项接口重放使用企业号 1 次。完整原始输入输出与账号关联见 `D:\电力\chatAI\reports\cctest-live-20261201-8858567\上线测试结果.md`。下文“尚未部署”保留为实现阶段的历史记录，不代表当前运行状态。

## 本次结论

普通 Kiro 可以通过 TransitHub 补充输出约束，生成符合 JSON Schema 的回答。本轮四次真实线上普通分组请求均通过原始 Schema 校验，Dora 用量日志确认承接账号分别为 #43931、#43941，映射和企业号调用数为零。前两次验证补充约束的可行性，后两次运行修改后的成员请求代码；没有启动隔离服务、修改生产路由或部署。

流式协议的字段兼容缺口也已修复，并以原始线上记录回放验证。非流式当前通过公开结构检查，但不能据此认定已解决 CCTest 的失败。搜索记录中存在原生状态能力缺失，不能仅靠补字段修复。

## 与官方一致具体指什么

依据为官方 [Messages](https://platform.claude.com/docs/en/api/messages)、[Streaming](https://platform.claude.com/docs/en/build-with-claude/streaming)、[Structured outputs](https://platform.claude.com/docs/en/build-with-claude/structured-outputs)、[Web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool) 和 [TypeScript Beta 响应类型](https://github.com/anthropics/anthropic-sdk-typescript/blob/sdk-v0.112.1/src/resources/beta/messages/messages.ts)。本次使用已保存的官方原文，逐项核对 JSON、各 SSE 事件及内容块，另用官方 Python SDK 消费完整流。测试不依赖对网站题面或模型身份问题的特殊处理。

### JSON 与 SSE 是两个不同的响应合同

非流 JSON 是完整 Message：`id`、`type: message`、`role: assistant`、`model`、`content`、停止原因和 `usage`。内容块按 `type` 使用各自的字段。必须存在但允许为 null 的字段，和可省略的字段不是一回事；不能为上游未报告的缓存、区域、服务等级等信息编造实际数值。

SSE 则依次包含：

```text
message_start
  content_block_start(index)
  content_block_delta(index) × 0..n
  content_block_stop(index)
  ...
message_delta × 1..n
message_stop
```

`ping` 可以穿插，未知未来事件应保留。事件名应与数据内的 `type` 一致，块的索引和起止需要对应。

本次发现并修复的实际代码缺口：

- 原来只对非流 JSON 补字段，SSE 内嵌的 `message_start.message` 没有使用完整 Message 的字段兼容。
- `message_delta` 应按 Delta 与 DeltaUsage 处理，不能直接复制完整 Usage。其可空的缓存计数、输入计数、输出细分、服务端工具用量及适用的 Beta 字段分别处理。
- 文本块起始事件补缺失的 `citations: null`。
- thinking 块起始事件按官方示例补缺失的 `signature: ""`，它只是累积字段。真正的 `signature_delta`、已完成的签名和内容全部保留，不能生成或替换原生签名。

**累计用量不能相加。** DeltaUsage 中的 null 表示本次增量未报告该项，聚合消息时应保留此前已知值，不能让 null 覆盖已知的 `input_tokens`。本轮证据解析器也按官方 SDK 行为修正了这一点，并额外以官方 SDK 的真实流聚合结果复核。

不删除未知字段来迎合猜测。线上普通号的 `usage.credit_*` 扩展与参考账号不同，但目前没有证据证明它们是 CCTest 的失败原因。

### 普通号如何获得 Schema 兼容

官方原生结构化输出通过 Schema 编译出的语法约束生成。TransitHub 无法给一个忽略参数的上游补出相同的底层解码器，但可以在普通号上提供受验证的兼容路径：

1. 原样保留 `output_config.format.schema`，不修改 required、enum、additionalProperties 或值类型。
2. 在原有系统指令后追加最终输出约束和原始 Schema，要求最终回答只输出一个 JSON 值。保留原始系统块、缓存设置、消息、工具和数值精度。
3. 在任何响应正文发给调用方前重组文本，对正常结束的 `end_turn` 回答做 JSON 解析和原始 Schema 校验。
4. 首次不合格，最多向同一成员请求纠正一次；不猜测字段值、不把整段自然语言塞进一个对象冒充符合 Schema，也不把字符串自动改成数字。
5. 第二次仍不合格，使用独立的结构化输出错误，按现有备用策略先尝试映射。单纯 Schema 失败不能赋予无关键词企业号资格。

官方明确允许 `refusal` 和 `max_tokens` 情况不满足 Schema。客户端 `tool_use`、服务端 `pause_turn` 也不是最终 JSON 回答。本次保留这些停止状态，不强制改写。实际服务端工具未执行的证据先于 Schema 检查，避免被格式错误掩盖。

响应头 `X-TransitHub-Structured-Output: prompt-and-validation` 表明采用此兼容方式。它不是原生语法约束能力的声明。

仅带 Schema 的请求进入现有有界缓冲检查：响应最多 8 MiB、检查槽最多 8 个；原始 Schema 上限沿用 64 KiB，不获取远程 `$ref`。普通聊天不因此改为整轮缓冲。正常一次成功时不增加模型调用，本轮后两次实测均一次成功。

### 搜索的官方格式与无法仅改字段的部分

完整返回涉及以下对应关系：

```text
server_tool_use
  id: 本次真实调用 ID
  name: web_search
  input.query: 实际查询

web_search_tool_result
  tool_use_id: 与调用 ID 对应
  content[]:
    type: web_search_result
    title / url / page_age
    encrypted_content: 上游提供的续聊状态

text
  text: 回答
  citations[]:
    type: web_search_result_location
    url / title / cited_text / encrypted_index
```

流式引用以 `citations_delta` 发送；`usage.server_tool_use.web_search_requests` 与实际搜索用量对应。已有的 `page_age` 缺失补 null、服务端工具用量对象内未报告的搜索/抓取计数补 0 的处理继续保留。

但本次普通号记录是：结果块有 10 条结果，`encrypted_content` 装的是可读摘要，最终回答是按固定编号模板拼接的链接清单，没有官方引用增量。官方要求续聊时原样回传状态，并由提供方解密恢复；给摘要换字段名或编码不能得到此能力。

本次新增对**已观察到的明确兼容格式**的检查：同一结果的 `encrypted_content` 与编号正文中、对应标题和来源下的摘要逐字相同，且正文是已记录的 `Search results for` 信封。它不使用任意密文的长度、字符集或前缀猜测；也不单凭没有引用或出现链接就判失败。

确认普通号不能完成这项服务端搜索要求后，按既有规则先映射，映射仍失败才允许企业号。映射必须来自真实搜索，并由现有适配器生成调用、结果、引用和其自身续聊状态。TransitHub 的状态不能宣称可由 Anthropic 解密，格式通过也不等于原生状态验证通过。

这项检查覆盖本轮记录中的明确变体，不宣称能识别任意上游是否真的持有 Anthropic 原生状态。要保证普通号本身具备原生续聊验证能力，还需要其上游提供对应能力。

## 验证与未决项

证据目录：`D:\电力\chatAI\reports\claude-protocol-implementation-20261201`。

| 实测 | 请求次数 | 实际普通账号 | 结果 |
| --- | --- | --- | --- |
| CCTest 原始 Schema 题，补充约束原型 | 1 | #43931 | 原始 Schema 通过 |
| 嵌套对象、数组、布尔和数值范围原型 | 1 | #43941 | 原始 Schema 通过 |
| CCTest 原始 Schema 题，修改后的成员请求代码 | 1 | #43931 | 6.155 秒，原始 Schema 通过 |
| 嵌套 Schema，修改后的成员请求代码 | 1 | #43941 | 1.749 秒，原始 Schema 通过 |

用量关联以响应头请求 ID 精确匹配 Dora `usage_logs`，四条记录全部属于普通 Key 847、分组 35；记录 ID 为 31441149、31441156、31444020、31444024。

最终代码对已有流式、非流式、搜索记录的回放均通过本次逐事件字段和 SDK 类型检查，官方 SDK 可完整消费流；明文搜索记录同时被能力检查拒绝，不会被当成原生搜索成功放行。格式合格与语义能力判定分别记录。

针对本次改动的 21 个顶层测试、126 个含子测试的通过事件全部通过，0 失败、0 跳过；模型代理全套测试包通过，234 个顶层测试通过、126 个依赖数据库/Redis等环境的测试跳过，0 失败。数据库迁移包测试通过。没有把跳过项计作验证通过，也没有在生产数据库运行会写入测试数据的集成测试。

本轮没有新 CCTest 得分，也未部署：

- 普通号 Schema 的可行性和适配代码已有真实验证，但不是对所有任意 Schema 的数学保证。
- 流式的已发现结构缺口已修复；真实签名的服务端验证不由本次字段兼容替代。
- 非流式公开结构检查通过，但第三方具体失败断言仍未知，不能报告这一项已彻底解决。
- 搜索补充线路能否满足第三方的原生状态验证，需要部署后真实复测，不能根据 SDK 类型通过提前宣布通过。

生产容器和镜像前后保持一致；诊断私钥配置文件已删除。后两次联网测试编译在最终补充 thinking 起始字段、调整组合能力检查顺序之前；最终代码使用已保存的真实响应另行回放，未重复产生模型调用。
