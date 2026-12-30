# code-reviewer

Standalone Go library, CLI, and MCP server for structured LLM-powered code review, backed by [`softwares.drimotta.dev/llm-connector`](https://softwares.drimotta.dev/llm-connector).

## Features

- **Reusable Go library (`review`)**: schema-enforced structured `Verdict` (`APPROVE`, `REQUEST_CHANGES`, `BLOCKED`), per-criterion evaluations, line-level `Findings`, actionable `Feedback`, post-refactor re-review mode, and always-on PII/secret redaction.
- **Multi-provider via `llm-connector`**: works with HTTP chat providers (`ollama`, `anthropic`, `gemini`, `openai-compat`) and external coding-agent CLIs (`agy`, `claude-code`, `codex`, `opencode`, `extcli`).
- **CLI (`code-reviewer`)**: review working trees, staged changes, commit ranges, or raw unified diffs (`--diff -`), in Markdown or JSON, with `--fail-on-changes` for CI/hooks.
- **MCP server (`code-reviewer mcp`)**: line-delimited JSON-RPC 2.0 stdio server exposing `review_diff`, `review_repo`, and `review_doctor`.
- **Privacy by default**: fail-closed local-only enforcement unless `--allow-remote` is explicitly passed.

## Build & Test

```sh
make build
make test
make vet
make eval
```

## License

GPL-3.0-or-later — see [LICENSE](./LICENSE).
