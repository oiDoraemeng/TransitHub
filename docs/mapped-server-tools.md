# Mapped server tools

Messages-to-Responses compatibility uses real upstream tool output. Native
thinking signatures and reference replies are outside this adapter.

## Web search

`web_search_20250305` maps to Responses `web_search`, requesting source metadata.
The adapter emits paired `server_tool_use` / `web_search_tool_result` blocks,
`web_search_result_location` citations and server-tool usage. Streaming emits
tool inputs as `input_json_delta`, complete result blocks at block start, and
citations as `citations_delta`.

The `th_search_v1` tokens are authenticated TransitHub continuation state. They
are **not Anthropic ciphertext** and are marked as such in response metadata.
They bind the actual query and visible sources to the selected route and
credential, expire after 24 hours, and are validated before restoring visible
context to Responses. They must never be forwarded to a native Anthropic API.
Native Anthropic tool state continues to require a native member. Credential
rotation requires a fresh conversation if the old continuation cannot be read.

OpenAI URL annotations do not include source quotations. The adapter leaves
`cited_text` empty rather than presenting generated answer text as a source quote.
It does not fetch arbitrary source URLs on the gateway server.

Some compatible upstreams reject `max_tool_calls`. The adapter avoids sending
this global parameter, gives the requested search budget to the upstream, and
rejects a completed response that exceeds it. This validates the response budget;
it does **not** provide a hard limit on already incurred upstream tool charges.

## Code execution

`code_execution_20250825` maps to OpenAI hosted shell with `container_auto`.
Real `shell_call` / `shell_call_output` pairs supply commands, stdout, stderr and
integer exit outcomes, which become `bash_code_execution_tool_result` blocks
with `return_code`. A nonzero exit remains nonzero. Text answers, incomplete
outputs and execution logs without process outcomes do not become successful
Bash results. Missing execution fails this member once before group fallback.

This does not implement OpenAI/Anthropic file-ID or container-ID transfer, native
container continuation, newer persistent Python REPL versions, or generated-file
downloads. Those requests still require an appropriate native member. Legacy
OpenAI Code Interpreter requests retain their existing log output behavior.

## Native capability backup

Follow [the Kiro routing policy](kiro-routing-policy.md). Keywords select their
configured enterprise member. Unmatched requests use ordinary members first.
If an ordinary member cannot complete a requested server tool, try mapping;
only if that mapping attempt also fails may the same request reach enterprise
without a keyword. A plain ordinary timeout or authentication failure does not
grant this exception, even if mapping subsequently fails.

Reserved server tools returned as client calls, missing results for an attempted
server call, and explicit unsupported-tool errors confirm ordinary tool
incompatibility. Client-defined functions and optional unused tools do not.
Ordinary Messages JSON/SSE responses are inspected before forwarding, bounded
by eight concurrent inspections and 8 MiB per response. Valid bytes and native
tool errors are preserved; no local execution or fabricated results are added.
A paused/full mapping that was never attempted cannot authorize enterprise.
Opaque native state remains subject to protocol checks and does not itself
bypass keywords.

The per-request `native_backup_gate` log records `ordinary_needs_tool`,
`mapping_attempted`, `native_allowed` and the pending mapping count. Nothing is
cached as eligibility for later requests. Explicit keyword policies continue
to apply to capability members.

## Verification and current provider limits (2026-11-28)

One real GPT-6 Luna search returned 13 visible sources and one citation; both
JSON and SSE conversions passed. One hosted-shell probe against the current
mapped pool returned text saying the tool was unavailable, with no execution.
One native enterprise probe returned the official tool error
`bash_code_execution_tool_result_error / too_many_requests`. It did not run code.
This quota error is preserved without fabricating output or retrying it.

Official references:

- [Anthropic web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)
- [Anthropic code execution](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)
- [Anthropic streaming](https://platform.claude.com/docs/en/build-with-claude/streaming)
- [OpenAI hosted shell](https://developers.openai.com/api/docs/guides/tools-shell)
