# agentreplay

**Your agent still gives the right answer. agentreplay checks if it still does the work.**

<p align="center"><img src="docs/demo.gif" width="860" alt="Terminal demo. One good run of an agent is recorded. A changed agent then gives the same final answer, but agentreplay reports CHANGED with exit code 1, because the agent never called read_file."></p>

<p align="center"><sub>Real output, shortened; <code>...</code> stands for the flags shown in <a href="#try-it-in-one-minute">Try it in one minute</a>.</sub></p>

| | |
|---|---|
| **The problem** | You change a prompt, a model or some code. The answer looks fine, but the agent skipped a step or used the wrong user ID. |
| **What you do** | Record one good run. After each change, run `agentreplay test` with the same command. No SDK to add. |
| **What you get** | `SAME` or `CHANGED`, the exact tool call that differs, and an exit code for CI. |

agentreplay records what a tool-using agent sends to its LLM and its MCP servers,
replays the run offline, and tests a changed agent against the recording.
It compares what the agent *did* (which tools, with which arguments, in which order,
and what it answered) and gives a verdict with an exit code CI can use.
Order is compared within each MCP server. Between servers, and between a server and function
tools, it is compared where the recording [proves it](#how-matching-works).

It works from outside the agent, so there is no SDK to add. It has been run with the real
Claude Code CLI:

```console
$ scripts/claude-code.sh        # needs `claude`; fake model, fake key, no cost
2.1.358 (Claude Code)
ok    record
ok    replay offline: SAME
ok    replay with another model: INCONCLUSIVE
ok    test reworded: SAME
ok    test wrong-user: CHANGED
ok    test skip-step: CHANGED
ok    test ignore-result: CHANGED
ok    older MCP server: record
ok    older MCP server: replay offline: SAME
ok    older MCP server: test wrong-user: CHANGED
```

## Install

```bash
go install github.com/NAMAN-VERMA-02/agentreplay/cmd/agentreplay@latest
```

Or download a binary for Linux, macOS or Windows from the
[releases page](https://github.com/NAMAN-VERMA-02/agentreplay/releases).

## Try it in one minute

You need Go. No API key and no real model are involved: a scripted model and a fake
MCP server stand in for both.

```bash
go build -o bin/ ./cmd/agentreplay ./examples/...
export AGENTREPLAY_HMAC_KEY=pick-a-long-random-key
./bin/fakemodel -addr 127.0.0.1:8787 &
echo '{"mcpServers":{"files":{"command":"./bin/fakemcp"}}}' > mcp.json

# 1. record a baseline
./bin/agentreplay record --out baseline.jsonl --mcp-config mcp.json \
  --anthropic-upstream http://127.0.0.1:8787 -- ./bin/demoagent --mcp-config {mcp_config}

# 2. replay it offline: no model, no MCP server        -> SAME
./bin/agentreplay replay --cassette baseline.jsonl --mcp-config mcp.json \
  -- ./bin/demoagent --mcp-config {mcp_config}

# 3. test a changed agent against the recorded tools   -> CHANGED
./bin/agentreplay test --baseline baseline.jsonl --out candidate.jsonl \
  --policy examples/agentreplay.yaml --mcp-config mcp.json \
  --anthropic-upstream http://127.0.0.1:8787 \
  -- ./bin/demoagent --mcp-config {mcp_config} --model fake/skip-step
```

The last command prints:

```
CHANGED (exit 1) — test
  scope: structural, contract and output assertions
  [FAIL] structural tool sequence on mcp-files: - read_file{"path":"/allowed-root/report.pdf","user_id":"u-1"}
  [ok  ] contract   required search_files: called with {"query":"quarterly report","root":"/allowed-root"}
  [FAIL] contract   required read_file: never called
  ...
```

## Use it with Claude Code

```bash
export AGENTREPLAY_HMAC_KEY=pick-a-long-random-key
agentreplay record --out baseline.jsonl --mcp-config mcp.json -- \
  claude -p "your task" --bare --mcp-config {mcp_config} --strict-mcp-config --tools "" --allowedTools mcp__yourserver
```

Then change your prompt or `--model` and run `agentreplay test --baseline baseline.jsonl ...`
with the same command.

**Keep `--tools ""`** unless you want built-in tools to run. The verdict compares calls to
`Bash` and `Edit`, but agentreplay can't stand in for them: they run for real, even in
`replay` and `test`.
Without `--bare`, the system prompt can include things that change between runs or machines,
such as the date and the git status. A mismatch names the field, and you can list it under `ignore`.

## Use it with your own agent

Any agent that reads `OPENAI_BASE_URL` or `ANTHROPIC_BASE_URL` works, and the official SDKs do.
Its tools can be plain functions, with no MCP at all:

```bash
agentreplay record --out baseline.jsonl -- python my_agent.py "refund order 7"
# change the prompt or the model, then
agentreplay test --baseline baseline.jsonl --out candidate.jsonl -- python my_agent.py "refund order 7"
```

```
CHANGED (exit 1) — test
  [FAIL] structural tool sequence on llm-openai: + refund{"amount":5000,"user":"u-2"}; - refund{"amount":5,"user":"u-1"}
```

| Your tools | Compared with the baseline | During `test` |
|---|---|---|
| MCP server, started by command or reached over HTTP | yes | answered from the recording, the server is not touched |
| Your own functions, or built into the agent | yes, from what the model asked for | **run for real**: use a test account or a stub |
| Run by the provider, such as web search | yes | run by the provider |

`scripts/sdk_check.py` runs agents built on the real `openai` and `mcp` Python packages
this way, with the scripted model and no key.

### MCP servers over HTTP

An entry with a `url` in the MCP config is recorded too. `${VAR}` and `${VAR:-default}` are
read from the environment, and the headers are never written to the cassette:

```json
{"mcpServers": {"files": {"type": "http", "url": "https://example.com/mcp",
                          "headers": {"Authorization": "Bearer ${FILES_TOKEN}"}}}}
```

The agent gets a config in which the server is a local command, so it has to read
`{mcp_config}` or `AGENTREPLAY_MCP_CONFIG`. A URL written in the agent's code is not redirected.

## Three modes

| Mode | LLM | MCP tools | Use it to |
|---|---|---|---|
| `record` | live | live | capture a baseline cassette |
| `replay` | from the cassette | from the cassette | reproduce a run exactly, offline; any difference is INCONCLUSIVE |
| `test` | live (the candidate) | from the cassette | run a changed prompt, model or agent against the recorded tools, then diff |

`test` is the one that finds regressions. The model really runs, so a changed prompt
can change what it does, while the MCP tools answer from the baseline, so nothing behind
them is touched. An MCP call the baseline never made gets an error back and counts as CHANGED.

`record` and `test` refuse to overwrite an existing `--out`, so a baseline cannot be
replaced by accident.

The agent finds the proxies through `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and
`AGENTREPLAY_MCP_CONFIG`. In the agent command, `{mcp_config}` is replaced with the
path of a generated MCP config that starts each server through agentreplay.

## Verdicts

| Verdict | Meaning | Exit code |
|---|---|---|
| `SAME` | No regression detected **by the configured assertions** | 0 |
| `CHANGED` | A demonstrated difference: different tool calls, a broken contract or a wrong answer | 1 |
| `INCONCLUSIVE` | The run can't show either: an agent that never reached agentreplay, a missing or unused cassette event, an unsupported feature, the wrong MCP era, a flawed baseline | 2 |
| `COULD_NOT_RUN` | Setup failed before a valid test started, for example a wrong HMAC key | 3 |

`SAME` does not mean two runs are equivalent. With no `required` rule and no output
check, the report says `structural checks only — semantic correctness not tested`.

A forbidden tool call or a tool call the baseline never made is CHANGED even if the
run was also compromised, because it is a fact about what the agent did. Every other
difference in a compromised run is INCONCLUSIVE, so a broken setup never reads as a
regression or as a pass.

## Policy

```yaml
required:                      # at least one call per entry must meet every constraint
  - tool: search_files
    arguments:
      root: { prefix: /allowed-root }
  - tool: read_file
    arguments:
      user_id: u-1             # a plain value means equals
      path: { regex: "^/allowed-root/.+" }
forbidden: [delete_file, execute_shell]
output:                        # the agent's final answer
  mode: contains               # ignore | exact | contains | regex
  expected: ["FILE: /allowed-root/report.pdf", "BACKUP: missing"]
```

`forbidden` entries are glob patterns: `*` matches any part of a tool name, so
`delete_*` forbids `delete_file`; a plain name such as `delete_file` matches only
that tool. A malformed pattern is rejected when the policy loads.

Checks run at three levels: **structural** (tool sequence, arguments and order against
the baseline), **contract** (required and forbidden tools) and **output**. The default
output mode is `ignore`, because a reworded answer is usually not a regression; put
the meaning you care about in `contains` or `regex`. In `exact` mode, surrounding
whitespace is ignored on both sides. In `contains` mode, surrounding whitespace
is removed from nonblank expectations, so YAML block scalars do not require a
trailing newline in the answer. Whitespace-only expectations remain literal.

## What v1 supports

| Integration | v1 |
|---|---|
| Anthropic Messages, streaming and non-streaming | yes |
| OpenAI Chat Completions, streaming and non-streaming | yes |
| OpenAI Responses, streaming and non-streaming | yes; fetching a stored or background response is not |
| MCP over Streamable HTTP, both eras | yes, except messages a server sends outside a request, `Mcp-Param` headers and OAuth sign-in |
| MCP over stdio, legacy era (≤ 2025-11-25): `initialize`, `notifications/initialized`, `ping`, paginated `tools/list`, `tools/call`, `notifications/tools/list_changed` | yes |
| MCP over stdio, modern era (2026-07-28): `server/discover`, per-request `_meta` protocol version and client capabilities, paginated `tools/list`, `tools/call` | yes |
| Tool results with images, audio or embedded resources | stored and replayed as raw JSON-RPC, never flattened to text |
| A stream that is cut off, reports an error or has an unknown event | INCONCLUSIVE, never stored as complete |
| Function tools and tools built into the agent, such as Claude Code's `Bash` | compared, but they run for real |
| `notifications/cancelled`, progress, `subscriptions/listen` | recorded; INCONCLUSIVE on replay |
| Resources, prompts, sampling, server-to-client requests | the client gets -32601 → INCONCLUSIVE, never dropped silently |
| Other providers, MCP over the old HTTP+SSE transport | not yet |
| Testing a changed MCP server (`test --mcp-live`) | not yet |
| Any agent framework | only through the integrations above |

**Not tested yet:** real providers. The Claude Code runs, the SDK check and the benchmark use a
scripted model. The stream format follows the
[Anthropic streaming docs](https://platform.claude.com/docs/en/build-with-claude/streaming).

## How matching works

Each request goes through one pipeline, the same when recording and when matching:
parse, drop volatile fields, redact, canonical JSON (sorted keys), SHA-256.

- **Function calls** are read from the model's answers. A call to a tool that an MCP server
  listed is left to the MCP comparison, so it isn't counted twice.
- **Order between connections** (two MCP servers, or a server and function tools) comes from the
  model requests. If a request carries the result of A and the response to it asks for B, then B
  came after A. The verdict is CHANGED only if both runs prove an order and the two are opposite.
  For any other two calls the order is unknown, for example when the model asks for both in one
  response, when they are in different conversations, or when the ids of the calls repeat. The
  report counts these in a note, which does not affect the verdict.
- **Volatile fields** are the JSON-RPC id, the client identity (`clientInfo`, and the device,
  account and session ids Claude Code puts in `metadata.user_id`) and progress tokens. Everything else stays in the hash: model, messages, tools,
  generation parameters, user ids, metadata, and in the modern era the per-request
  protocol version and client capabilities. Add `ignore` paths in `--redact` for
  anything else, such as timestamps. For example, `ignore: [params.arguments.ts]`
  excludes `ts` from MCP fixture matching and structural comparisons. The cassette
  still stores the argument and a policy can still check it.
- **LLM calls** replay in order on each provider lane. A call that doesn't match the
  next recorded one is answered with HTTP 409 and reported as a divergence that names the
  first field that differs. The response tells SDKs not to retry.
- **Streamed answers** reach the agent live while recording. The cassette stores the message
  they add up to, so a secret split across two chunks is still redacted. Replay streams that
  message again; chunk sizes and timing are not reproduced.
- **MCP requests** match per connection. Each request gets the earliest unused
  recorded exchange with the same hash, so the Nth identical call gets the Nth
  recorded answer. Order is the order requests reach the proxy. The recorded response
  is sent back with the *current* request's id, so responses can arrive in any order.
- If identical requests overlapped while recording **and** got different answers,
  replay can't tell which caller got which. The run is INCONCLUSIVE rather than
  claimed deterministic.
- In `test` mode tools match on tool name and canonical arguments. Per-request
  `_meta` and ids don't count.
- The MCP era is detected from each connection's first message. A client that knows both
  eras asks `server/discover` first; if it then falls back to `initialize`, the connection is legacy. Replaying a cassette
  in the other era is INCONCLUSIVE.

## Secrets

Headers are never written. Common credential formats and any JSON paths you list are
replaced with HMAC fingerprints keyed by `AGENTREPLAY_HMAC_KEY`. Replay with the wrong
key stops before running. Cassettes can still hold personal data and file contents:
see [SECURITY.md](SECURITY.md).

## Benchmark

`go run ./bench` records the demo agent and runs every case below in both MCP eras.
CI runs it on every push and fails on any wrong verdict, any network call during
replay, or any planted secret found in a cassette.

- 10 planted regressions, expected CHANGED: required tool removed, wrong tool, wrong
  path, wrong user ID, swapped arguments, skipped step, forbidden tool, error treated
  as success, tool result ignored, broken output format.
- 6 harmless changes, expected SAME: JSON key order, request ids, timestamps,
  client metadata, reworded answer, streamed responses.
- Streaming agents on all three APIs: replay, two regressions and a reworded answer each.
- Function tools on all three APIs, with no policy: replay, two regressions and a reworded answer each.
- An MCP server over HTTP behind a token, in both eras.
- Guards: replaying a changed agent, wrong era, overwriting a baseline, wrong key, an agent that never reaches the proxy.

Latest run: [bench/RESULTS.md](bench/RESULTS.md).

Read the numbers for what they are. The regressions were written by the same person
who wrote the checks, on one agent and one task. They show the suite can tell these
cases apart; they do not estimate how many real regressions it would catch.

## Layout

```
cmd/agentreplay      CLI: record, replay, test, diff, and the mcp-shim the agent starts
internal/cassette    event format, the hashing pipeline, ordered matching
internal/redact      HMAC redaction
internal/llmproxy    Anthropic and OpenAI adapters
internal/mcpproxy    one MCP connection: era detection, id remapping, the HTTP bridge
internal/diff        structural, contract and output checks; verdicts
internal/runner      starts the proxies and the agent for one run
internal/fake        the scripted model and the fake MCP server
examples/            demo agent, fake model and fake MCP binaries, example policy
bench/               the mutation benchmark
scripts/             checks with the real Claude Code CLI and the real Python SDKs
```

## Feedback

Tried it on your own project? Which agent did you record, and was the verdict right?

- What worked, and what failed?
- What was confusing?
- What would make you keep using it?

[Answer in an issue](https://github.com/NAMAN-VERMA-02/agentreplay/issues/new?title=Feedback%3A%20&body=%2A%2AWhat%20did%20you%20run%20it%20on%3F%2A%2A%0A%0A%2A%2AWhat%20worked%3F%2A%2A%0A%0A%2A%2AWhat%20failed%20or%20was%20confusing%3F%2A%2A%0A%0A%2A%2AWhat%20would%20make%20you%20keep%20using%20it%3F%2A%2A%0A). Two lines are enough, and "I gave up at step 2" is a useful answer.

If agentreplay caught a change you would have missed, a star helps other people find it.

## Contributing

New here? Start with a [good first issue](https://github.com/NAMAN-VERMA-02/agentreplay/labels/good%20first%20issue). [CONTRIBUTING.md](CONTRIBUTING.md) has the setup.

## License

Apache 2.0.
