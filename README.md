# code-reviewer

Standalone Go library, CLI, and MCP server for structured LLM-powered code review, backed by [`softwares.drimotta.dev/llm-connector`](https://softwares.drimotta.dev/llm-connector).

## Features

- **Reusable Go library (`review`)**: schema-enforced structured `Verdict` (`APPROVE`, `REQUEST_CHANGES`, `BLOCKED`), per-criterion evaluations, line-level `Findings` (`BLOCKER`, `CRITICAL`, `HIGH`, `MEDIUM`, `LOW`, `NIT`), prose-tolerant JSON verdict extraction, non-empty summary enforcement, deterministic verification/criteria consistency guardrails (`WithStrictConsistency`), actionable `Feedback`, post-refactor re-review mode, and always-on PII/secret redaction.
- **Multi-provider via `llm-connector`**: works with HTTP chat providers (`ollama`, `anthropic`, `gemini`, `openai-compat`) and external coding-agent CLIs (`agy`, `claude-code`, `codex`, `opencode`, `extcli`), with `AgentBackend` automatically inheriting `runner.Model()`.
- **CLI (`code-reviewer`)**: review working trees, staged changes, commit ranges, or raw unified diffs (`--diff -`), in Markdown or JSON, with `--fail-on-changes` for CI/hooks.
- **MCP server (`code-reviewer mcp`)**: line-delimited JSON-RPC 2.0 stdio server exposing `review_diff`, `review_repo`, and `review_doctor` with nested tool input schemas, `initialize` instructions and VCS build revision metadata, silent `id: null` notification handling, per-call `allow_remote` overrides, and `isError: true` on unhealthy `review_doctor` reports.
- **Privacy by default**: fail-closed local-only enforcement unless `--allow-remote` (or MCP `allow_remote: true`) is explicitly passed.

## Build, Install & Test

```sh
make build
make install
make test
make vet
make eval
```

## License

GPL-3.0-or-later — see [LICENSE](./LICENSE).
