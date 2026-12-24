# Agent contract

midrun can run any agent that serves these three HTTP endpoints. Go agents get them from `pkg/midrunagent` and Python agents from the helper in `python/`. Use this page to write an agent in another language.

## Steps

A step is one model call plus every tool call it asked for. The agent pauses after those tools finish and before the next model call, so no request is in flight when it is saved.

## Endpoints

Serve them on the port set as `agent.port` in the midrun config (default 8080). Bodies are JSON.

| Endpoint | Body | Response |
|---|---|---|
| `POST /midrun/v1/run` | `input`, `stopAfterStep`, `savepointId` | `202`, or `409` if the agent is not idle |
| `POST /midrun/v1/continue` | `savepointId`, `trialId`, and optionally `systemPrompt` and `model` | `202`, or `409` if the agent is not paused at `savepointId` |
| `GET /midrun/v1/status` | none | `200` with the fields below |

Return `400` for bad or unknown fields. Ignoring an unknown field could run the baseline under another variant's name.

`run` starts the agent and pauses it after step `stopAfterStep`. `continue` resumes it from there. If `systemPrompt` or `model` is missing, keep the current one.

Answer both right away and do the work in the background. midrun polls `status`, because the Substrate router ends responses after 5 minutes by default.

### Status fields

| Field | Meaning |
|---|---|
| `state` | `idle`, `running`, `paused`, `completed` or `failed` |
| `step` | Steps finished so far, counted from the start of the run |
| `spans` | Spans ended since the last `run` or `continue` |
| `savepointId` | From the `run` request |
| `trialId` | From the `continue` request |
| `error` | Why the agent failed |

midrun marks a trial invalid if `spans` is 0 or if fewer spans than that reach agentevals. OpenTelemetry SDKs can lose a failed export without telling the agent.

## Rules

1. **Keep `savepointId` in memory only.** Substrate can restore a tag without process memory when no compatible worker has room. The agent then starts fresh, and its `409` tells midrun the copy is invalid.
2. **Reseed random number generators on `continue`.** Copies share their state. Some OpenTelemetry SDKs draw trace IDs from it, so copies could send identical trace IDs.
3. **Set `gen_ai.conversation.id` to `trialId`** on every span after `continue`. Do not set the `agentevals.session_name` resource attribute. agentevals prefers it, and it would be the same in every copy.
4. **Start a new trace on `continue`**, with a new `invoke_agent` span that carries the original input. Do not link it to the earlier trace, because agentevals scores linked traces together.
5. **Flush traces before reporting `paused`, `completed` or `failed`.**
6. **Reopen model connections after `continue`.** Suspending an actor closes them.

agentevals also needs `chat` and `execute_tool` spans. See [what agentevals reads](https://github.com/agentevals-dev/agentevals/blob/v0.20.1/docs/otel-compatibility.md).
