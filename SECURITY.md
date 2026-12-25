# Security

## What a cassette can contain

A cassette is a full trace of an agent run: prompts, model answers, tool arguments and
tool results. That can include personal data, file contents and business data. Treat
cassettes like logs from production.

What agentreplay does about it:

- HTTP headers are never written, so `Authorization`, `x-api-key` and similar never
  reach a cassette. The same goes for the headers of an MCP server over HTTP.
- Before anything is written, every string and object key is scanned for common credential formats
  (`sk-…`, GitHub and Slack tokens, AWS key ids, bearer tokens, PEM private key headers),
  and each match is replaced with `hmac:<fingerprint>`.
- Claude Code sends your device id and account id in `metadata.user_id`. That field is
  dropped before anything is stored. Any other `user_id` is kept; add a path rule for it.
- Streamed answers are joined before they are scanned, so a credential split across two
  chunks is still found. A stream that cannot be read to its end is not stored at all.
- `--redact rules.yaml` adds your own regexes (`patterns`) and JSON paths (`paths`,
  `*` matches any key or index). A path rule replaces the whole value. Paths start at
  `body.` for LLM requests and answers, and at `params.` or `result.` for MCP. A value that
  comes back later, for example in `body.messages.…` of the next request, needs a rule for
  that place too.
- Your own `patterns` are stored encrypted with the same key, because a pattern can be the
  secret itself. Cassettes written by v0.3.0 and older hold them in the clear.
- When an MCP server does not start, only the name of its program is stored, not its arguments.
- A fingerprint is HMAC-SHA256 with the key in `AGENTREPLAY_HMAC_KEY`. Two requests
  that differ only in a secret still hash differently, but the secret is not stored.
  The cassette holds a key check value, never the key. Replaying with a missing or
  different key stops before anything runs (COULD_NOT_RUN); it never falls back to
  unkeyed hashing.
- Cassettes are written with mode 0600 and `*.jsonl` is in `.gitignore`.
- The benchmark plants an API key and a secret inside tool output, then searches every
  cassette it wrote for them. CI fails if either is found.

What it does **not** do:

- Pattern matching cannot find every secret. A password with no recognisable format,
  in a field you did not list, is stored as is. Add `paths` for fields you know hold
  secrets, and read a cassette before sharing it.
- An agent replaying a cassette receives fingerprints where secrets were. That is
  intended; replay is not meant to hand secrets back.
- During a run the HMAC key is written to a temporary file (mode 0600) so MCP server
  processes started by the agent can read it. While recording, so are the URL and headers
  of MCP servers over HTTP. The files are deleted when the run ends, also after Ctrl-C. If
  agentreplay itself is killed, delete the `agentreplay-*` folder in your temporary
  directory.

## Reporting a problem

Open a private security advisory on the GitHub repository.
