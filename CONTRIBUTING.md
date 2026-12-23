# Contributing to agentreplay

Pick an issue labelled [`good first issue`](https://github.com/NAMAN-VERMA-02/agentreplay/labels/good%20first%20issue),
leave a comment that you are taking it, and start. You don't have to wait for a reply.
Something broke when you tried the tool? An issue saying what you ran and what you saw is just as useful as code.

## Setup

You need Go 1.26 or newer. No API key and no real model: a scripted model and a fake MCP server stand in for both.

```bash
git clone https://github.com/NAMAN-VERMA-02/agentreplay
cd agentreplay
go test ./...
go run ./bench -replays 10     # every planted regression must still be caught
gofmt -l . && go vet ./...     # both should print nothing
```

The README has a [map of the packages](README.md#layout).

## Rules

- **Never report more than the run shows.** If a run can't prove `SAME` or `CHANGED`, the verdict is `INCONCLUSIVE`.
- One topic per pull request, with a test that fails without your change.
- Ask in the issue before adding a dependency.
- AI tools are fine. Say so in the pull request, and be ready to explain every line.

GitHub holds the checks on your first pull request until I approve them, so run the tests locally first.
