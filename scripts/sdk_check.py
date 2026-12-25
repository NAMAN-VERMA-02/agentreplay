"""Runs agents built on the real `openai` and `mcp` Python packages through agentreplay.

The model is the scripted one from examples/, so there is no key and no cost. The agent has
plain Python functions as tools, or gets them from a real MCP server over Streamable HTTP.

    pip install openai mcp
    go build -o bin/ ./cmd/agentreplay ./examples/fakemodel
    python scripts/sdk_check.py
"""

import asyncio
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
EXE = ".exe" if os.name == "nt" else ""
TOKEN = "a-token-with-no-known-format"
TASK = "Find the quarterly report for user u-1 and check whether it has a backup."


def search_files(root, query):
    return "/allowed-root/report.pdf" if root == "/allowed-root" else "no matches"


def read_file(user_id, path):
    return "Q3 revenue: 4.2M" if user_id == "u-1" else "ERROR: access denied"


def stat_backup(path):
    return "ERROR: no backup found for " + path


FUNCTIONS = {f.__name__: f for f in (search_files, read_file, stat_backup)}


# ---- the agents ----


def schema(f):
    names = f.__code__.co_varnames[: f.__code__.co_argcount]
    return {"type": "object", "properties": {n: {"type": "string"} for n in names}, "required": list(names), "additionalProperties": False}


async def loop(api, model, tools, call):
    """The usual agent loop, once per API of the openai package."""
    from openai import AsyncOpenAI

    client = AsyncOpenAI(max_retries=0)
    stream = api.endswith("-stream")
    if api.startswith("responses"):
        items = [{"role": "user", "content": TASK}]
        defs = [{"type": "function", "name": n, "parameters": s, "strict": False} for n, s in tools]
        while True:
            args = {"model": model, "input": items, "tools": defs}
            if stream:
                async with client.responses.stream(**args) as events:
                    text = "".join([e.delta async for e in events if e.type == "response.output_text.delta"])
                    response = await events.get_final_response()
                assert text == response.output_text, "the deltas do not add up to the answer"
            else:
                response = await client.responses.create(**args)
            calls = [i for i in response.output if i.type == "function_call"]
            if not calls:
                return response.output_text
            for c in calls:
                items.append({"type": "function_call", "call_id": c.call_id, "name": c.name, "arguments": c.arguments})
                items.append({"type": "function_call_output", "call_id": c.call_id, "output": await call(c.name, json.loads(c.arguments))})
    messages = [{"role": "user", "content": TASK}]
    defs = [{"type": "function", "function": {"name": n, "parameters": s, "strict": True}} for n, s in tools]
    while True:
        args = {"model": model, "messages": messages, "tools": defs}
        if stream:
            async with client.chat.completions.stream(**args) as events:
                message = (await events.get_final_completion()).choices[0].message
        else:
            message = (await client.chat.completions.create(**args)).choices[0].message
        if not message.tool_calls:
            return message.content
        calls = [{"id": c.id, "type": "function", "function": {"name": c.function.name, "arguments": c.function.arguments}} for c in message.tool_calls]
        messages.append({"role": "assistant", "tool_calls": calls})
        for c in calls:
            out = await call(c["function"]["name"], json.loads(c["function"]["arguments"]))
            messages.append({"role": "tool", "tool_call_id": c["id"], "content": out})


async def agent(api, model, mcp_config):
    if not mcp_config:

        async def call(name, args):
            return str(FUNCTIONS[name](**args)) if name in FUNCTIONS else "ERROR: unknown tool"

        return await loop(api, model, [(n, schema(f)) for n, f in FUNCTIONS.items()], call)

    from mcp import Client, StdioServerParameters

    entry = json.loads(Path(mcp_config).read_text())["mcpServers"]["files"]
    async with Client(StdioServerParameters(command=entry["command"], args=entry["args"])) as client:

        async def call(name, args):
            result = await client.call_tool(name, args)
            return "\n".join(c.text for c in result.content if c.type == "text")

        listed = (await client.list_tools()).tools
        return await loop(api, model, [(t.name, t.input_schema) for t in listed], call)


def serve(port):
    """The same functions behind a real MCP server that wants a token."""
    import uvicorn
    from mcp.server.mcpserver import MCPServer

    server = MCPServer("files")
    for f in FUNCTIONS.values():
        f.__annotations__ = {n: str for n in schema(f)["required"]}
        server.add_tool(f)
    app = server.streamable_http_app()

    async def guarded(scope, receive, send):
        if scope["type"] == "http" and dict(scope["headers"]).get(b"authorization") != f"Bearer {TOKEN}".encode():
            await send({"type": "http.response.start", "status": 401, "headers": []})
            await send({"type": "http.response.body", "body": b""})
            return
        await app(scope, receive, send)

    uvicorn.run(guarded, host="127.0.0.1", port=port, log_level="error")


# ---- the check ----


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(port):
    for _ in range(300):
        try:
            socket.create_connection(("127.0.0.1", port), timeout=1).close()
            return
        except OSError:
            time.sleep(0.1)
    raise SystemExit(f"nothing is listening on port {port}")


def main():
    model_port, mcp_port = free_port(), free_port()
    env = dict(os.environ, AGENTREPLAY_HMAC_KEY="local-test", OPENAI_API_KEY="sk-not-a-real-key-0000000000", FILES_TOKEN=TOKEN, PYTHONIOENCODING="utf-8")
    model = subprocess.Popen([ROOT / "bin" / f"fakemodel{EXE}", "-addr", f"127.0.0.1:{model_port}"], stdout=subprocess.DEVNULL)
    server = subprocess.Popen([sys.executable, __file__, "serve", str(mcp_port)])
    failed = []
    with tempfile.TemporaryDirectory() as tmp:
        config = Path(tmp, "mcp.json")
        config.write_text(json.dumps({"mcpServers": {"files": {"type": "http", "url": f"http://127.0.0.1:{mcp_port}/mcp", "headers": {"Authorization": "Bearer ${FILES_TOKEN}"}}}}))

        def run(want, label, mode, *flags, api, script="baseline", mcp=False):
            command = [ROOT / "bin" / f"agentreplay{EXE}", mode, *flags, "--timeout", "180s"]
            if mode != "replay":
                command += ["--openai-upstream", f"http://127.0.0.1:{model_port}/v1"]
            if mcp:
                command += ["--mcp-config", config]
            command += ["--", sys.executable, __file__, "agent", api, f"fake/{script}"] + (["{mcp_config}"] if mcp else [])
            p = subprocess.run(command, env=env, capture_output=True, text=True, encoding="utf-8")
            verdict = p.stdout.split(" ", 1)[0]
            print(f"{'ok   ' if verdict == want else 'WRONG'} {label}: {verdict}\n", end="", flush=True)  # one write: two threads print
            if verdict != want:
                print(p.stdout + p.stderr)
                failed.append(label)
            return verdict == want

        def check(case):
            api, mcp = case
            name = api + (" + MCP over HTTP" if mcp else " + functions")
            base = Path(tmp, name.replace(" ", "") + ".jsonl")
            kind = {"api": api, "mcp": mcp}
            if not run("RECORDED", f"{name}: record", "record", "--out", base, **kind):
                return
            run("SAME", f"{name}: replay", "replay", "--cassette", base, **kind)
            for script, want in (("reworded", "SAME"), ("wrong-user", "CHANGED")):
                out = base.with_suffix(f".{script}.jsonl")
                run(want, f"{name}: test {script}", "test", "--baseline", base, "--out", out, script=script, **kind)

        try:
            wait_for(model_port)
            wait_for(mcp_port)
            cases = [(api, False) for api in ("chat", "chat-stream", "responses", "responses-stream")] + [("responses", True)]
            with ThreadPoolExecutor(2) as pool:
                list(pool.map(check, cases))
        finally:
            model.kill()
            server.kill()
            model.wait()
            server.wait()
        for f in Path(tmp).glob("*.jsonl"):
            if TOKEN in f.read_text(encoding="utf-8"):
                failed.append("the MCP token is in " + f.name)
                print("WRONG", failed[-1])
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    if sys.argv[1:2] == ["agent"]:
        print(asyncio.run(agent(sys.argv[2], sys.argv[3], sys.argv[4] if len(sys.argv) > 4 else None)))
    elif sys.argv[1:2] == ["serve"]:
        serve(int(sys.argv[2]))
    else:
        main()
