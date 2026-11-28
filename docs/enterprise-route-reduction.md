Kiro 企业号分流优化

2026-11-28 的 30 分钟观察中，942 条进入路由选择的请求里，有 86 条因原生状态直接选择企业号，另有 2 条经过普通号超时、映射 403 后进入企业号。历史日志没有保留触发状态的字段名，因此不能认定这 86 条都可通过本次归一化转移，也不能据此估算线上节省量。

本次调整在 TransitHub 处理选路和重试，在 Dora 保留脱敏后仍可识别的错误分类。两个组件需要配套更新；只更新 TransitHub 时，旧 Dora 的通用 403 仍无法可靠区分原因。

| 请求或错误 | 处理 |
|---|---|
| 空容器对象、空 ID、没有 ID/技能的容器配置 | 不再单独算作原生状态 |
| 空 context_management、空 edits 列表、空 mcp_servers 列表 | 不再单独算作原生状态 |
| 启用 thinking，并仅携带上述空配置 | 遵循现有模拟 thinking 开关，允许映射 |
| 非空容器 ID、技能、编辑策略、MCP 连接、原生工具历史、redacted_thinking | 保留原生状态限制 |
| 未知字段或不认识的配置类型 | 保留原生状态限制 |
| 明确 content_policy_rejection / content_policy_violation | 返回 403，停止自动跨账号回退 |
| GPT 映射返回 403，且带 upstream_stream_incomplete 或 smart_route_stream_commit_failure 错误码 | 在原有总启动预算内最多重试一次映射；失败后仍保留现有兜底 |
| 只有通用断流文案、未知 403、鉴权失败 | 不作为临时流故障重试；沿用既有账号回退规则 |
| 503、429 | 沿用既有处理 |

空配置归一化遵循固定字段及已知结构，不递归删除任意空数据。转换为 Responses 时清理这些空配置，保留原始请求供原生线路使用。容器 ID、技能及 context_management、mcp_servers 的字段结构参考 [Claude Messages API](https://platform.claude.com/docs/en/api/http/beta/messages/create)。

selection 日志新增 native_state_sources，只输出固定原因名：container、context_management、mcp_servers、redacted_thinking、server_tool_history、document_file_reference、native_tool_definition。日志不写容器 ID、MCP URL/令牌、思考文本或签名。

Dora 对外保留固定 error.code（content_policy_rejection 或 upstream_stream_incomplete），继续脱敏原始错误消息。JSON 和已开始的 SSE 都保留分类码。已有明确的 error.code 不被覆盖，也不会把任意上游错误或正常输出中的文字提升为重试信号。

上线后按 native_state_sources 分组核对企业号入口，重点观察：空配置请求是否落到映射/普通号、内容策略拒绝是否记录 fallback_stopped、流故障的第二次映射是否成功。选中次数、派发次数和成功完成次数分别统计；减少回退不能当作请求已经成功。
