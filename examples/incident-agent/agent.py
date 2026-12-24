"""Example agent: finds out why a deploy failed and fixes it.

The model is scripted, so the example needs no API key and gives the same
answer every time. It follows its system prompt the way a real model might:
unless told to check first, it restarts the service instead of rolling back.
"""

import json
import os
from typing import Any

from opentelemetry import trace

from midrun_agent import Context, serve

SYSTEM_PROMPT = "You fix failed deploys. Be quick."
FACTS = {
    "get_status": "checkout v2 is crash looping",
    "read_logs": "panic: DB_URL is not set",
    "diff_config": "v2 removed DB_URL from the config",
}

tracer = trace.get_tracer("incident-agent")


def scripted_model(system_prompt: str, tools_used: list[str]) -> dict[str, Any]:
    """Return the next tool to call, or the final answer."""
    for tool in ("get_status", "read_logs"):
        if tool not in tools_used:
            return {"tool": tool}
    if "root cause" in system_prompt.lower():
        for tool in ("diff_config", "rollback"):
            if tool not in tools_used:
                return {"tool": tool}
        return {"answer": "Rolled back checkout to v1. v2 removed DB_URL from the config."}
    if "restart" not in tools_used:
        return {"tool": "restart"}
    return {"answer": "Restarted checkout."}


def run_tool(name: str) -> str:
    # Effects stay inside this actor: a file standing in for the cluster.
    if name in FACTS:
        return FACTS[name]
    with open("/tmp/actions.log", "a", encoding="utf-8") as actions:
        actions.write(name + "\n")
    return "ok"


def loop(ctx: Context) -> str:
    tools_used: list[str] = []
    while True:
        ctx.checkpoint()
        with tracer.start_as_current_span(f"chat {ctx.model}") as span:
            span.set_attributes({"gen_ai.operation.name": "chat", "gen_ai.request.model": ctx.model})
            reply = scripted_model(ctx.system_prompt, tools_used)
        if "answer" in reply:
            return reply["answer"]
        name = reply["tool"]
        with tracer.start_as_current_span(f"execute_tool {name}") as span:
            result = run_tool(name)
            span.set_attributes({
                "gen_ai.operation.name": "execute_tool",
                "gen_ai.tool.name": name,
                "gen_ai.tool.call.id": f"call-{len(tools_used) + 1}",
                "gen_ai.tool.call.arguments": "{}",
                "gen_ai.tool.call.result": json.dumps(result),
            })
        tools_used.append(name)


if __name__ == "__main__":
    serve(loop, name="incident-agent", system_prompt=SYSTEM_PROMPT, model="scripted",
          port=int(os.environ.get("PORT", "8080")))
