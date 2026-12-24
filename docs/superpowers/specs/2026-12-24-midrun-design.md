# midrun v1 design

Status: approved and built
Date: 2026-12-24
Checked against: Agent Substrate v1.1.0, agentevals v0.20.1

Items marked **(call)** are proposals nobody has confirmed yet.

## Intent

Answer one question: from this exact point in an agent's run, which prompt or
model does better?

midrun runs an agent to a chosen step, saves it as a Substrate tag, starts
several copies per variant from that tag, and scores each copy with agentevals.
People point it at their own agents.

Substrate's `benchmarking/` measures how well Substrate performs. midrun
measures how well the agent performs.

## Goals

- Save at any step the user picks.
- Work with any agent framework that implements the contract below.
- Compare variants of system prompt and model against an unchanged baseline.
- Report infrastructure failures separately from agent failures.

## Non-goals for v1

- Agents that cannot be modified. A model proxy could cover them later.
- Undoing effects outside the actor, such as tickets or database writes.
- More than one save point per run.
- Changing Substrate or agentevals.
- A web UI.

## Anti-goal

A comparison that looks valid but is not. If a copy did not start from the
save point, or its trace is missing, midrun marks it invalid and never scores it.

## Approaches

| | Approach | Trade-off |
|---|---|---|
| **A (picked)** | Agent implements a small HTTP contract | Exact save points, any framework. Users change their agent. |
| B | Proxy between agent and model | No agent change. Must support each provider's API, and suspend can cut off a live model call. |
| C | Different A2A message per copy | Little work for A2A agents. Cannot stop mid-task. |

Michael picked A for exact mid-task save points without tying midrun to model
provider APIs.

## Flow

```text
1. create actor from the template, resume it
2. POST run, poll until the agent is paused at step N
3. suspend (--mode=sync), create tag
4. for each variant x trial: create actor from the tag, resume it
5. POST continue, poll until the agent finishes
6. fetch each trial's trace, score it with agentevals
7. print the comparison, delete trial actors, then delete the tag
```

The tag goes last. Actors created from a tag borrow its snapshot, and cannot
resume if it is deleted first.

## Config

```yaml
agent:
  atespace: evals
  template: my-agent
  port: 8080
  egressPolicyFile: egress-policy.yaml   # applied to every copy
savepoint:
  input: "Fix the failing deploy"
  afterStep: 7            # any step >= 1
trials: 5                 # per variant
parallelism: 5
trialTimeout: 15m
variants:
  - name: baseline        # required, changes nothing
  - name: terse
    systemPromptFile: prompts/terse.md
  - name: other-model
    model: <model-id>
scoring:
  evalSet: evalset.json
  metrics: [tool_trajectory_avg_score]
```

Egress policy belongs to one actor and does not come with a tag, so midrun
applies the file to each actor before it resumes.

A **step** is one model call plus every tool call it asked for. The agent
pauses after those tools finish and before the next model call, so no request
is in flight. **(call)**

The eval set describes what should happen after the save point, not the whole run.

## Agent contract

| Endpoint | Body | Result |
|---|---|---|
| `POST /midrun/v1/run` | `input`, `stopAfterStep`, `savepointId` | `202` |
| `POST /midrun/v1/continue` | `savepointId`, `trialId`, `systemPrompt?`, `model?` | `202`, or `409` if this process does not hold `savepointId` |
| `GET /midrun/v1/status` | | `state`, `step`, `spans`, `savepointId`, `trialId`, `error` |

`state` is `idle`, `running`, `paused`, `completed` or `failed`.

`spans` counts the spans ended since the last `run` or `continue`. midrun marks
a trial invalid if fewer arrive, because a failed export can otherwise pass
unnoticed. Unknown fields get `400`.

Calls return immediately and midrun polls, because the Substrate router limits
responses to 5 minutes by default.

The agent must:

1. **Keep `savepointId` in memory only.** Substrate can restore a tag without
   process memory when no compatible worker has room. The agent then boots
   fresh, and the `409` tells midrun the copy is invalid.
2. **Reseed random number generators on `continue`.** Copies share generator
   state. The OpenTelemetry Python SDK draws trace IDs from Python's `random`,
   so without this, copies can emit identical trace IDs.
3. **Set `gen_ai.conversation.id` to `trialId`** on spans after `continue`.
   Do not set the `agentevals.session_name` resource attribute: agentevals
   prefers it, and it would be the same in every copy.
4. **Start a new trace with a new `invoke_agent` span on `continue`**, with no
   span link to the earlier one. agentevals scores linked traces together.
5. **Flush traces before reporting `paused`, `completed` or `failed`.**
6. **Reopen model connections after resume.** Suspend closes them.

A small Python helper implements all of this except the agent's own loop. **(call)**

## Parts

- **`midrun` CLI, in Go (call).** Commands: `midrun run -f config.yaml` and
  `midrun validate -f config.yaml`.
- **Substrate access through `kubectl ate -o json` and `kubectl ate proxy actor`
  (call).** Substrate's Go connection and auth code is under `internal/`, so
  midrun cannot import it.
- **Scoring through agentevals.** The agent exports OTLP to it. midrun reads
  each finished session from
  `GET /api/streaming/sessions/{id}/otlp`, saves it to disk, and calls
  `EvaluateTraces` with agentevals' generated Go client. Postgres is not needed.
- **Python helper** for the contract.
- **Example agent** with tools whose effects stay inside its actor.

agentevals holds 100 sessions and evicts the oldest finished one first, so
midrun saves each trace as soon as its trial ends.

## Results

```text
savepoint: step 7    trials: 5 per variant

variant       valid  passed  mean score  vs baseline
baseline      5/5    3       0.62        -
terse         5/5    4       0.81        +0.19
other-model   4/5    2       0.55        -0.07

invalid: other-model #3 (actor crashed)
```

Numbers above are made up. midrun also writes `results.json` and the raw traces
to an output directory, so a run can be scored again without rerunning the agent.

With few trials, differences can be noise. The report shows every trial's score
and does not claim statistical significance.

## Failures

| What happened | midrun does |
|---|---|
| No worker has room (`RESOURCE_EXHAUSTED`) | Wait and retry for up to 15 minutes, then mark invalid. This does not use up `trialTimeout`. |
| Actor crashed, `continue` returned `409`, or the trace is missing, partial or mixed with another copy's | Mark trial invalid |
| Agent reported `failed` | Count as a failed trial |
| Agent ran past `trialTimeout` | Count as a failed trial, reported as a timeout **(call)** |
| Agent finished before `afterStep` | Stop with an error, there is no save point |
| midrun interrupted | Clean up. `--keep` skips cleanup for debugging |

## Security

- Model keys stay out of config, actors and snapshots. Use Substrate's egress
  credential injection.
- `EgressPolicy` allows only the model endpoint and the OTLP receiver.
- Contract endpoints are reached only through the Substrate router.
- agentevals has no authentication by default, so it stays inside the cluster
  behind a NetworkPolicy.
- Saved traces can contain prompts and tool output. The output directory is gitignored.

## Testing

- Unit tests: config, step and trial handling, report, against a fake agent and
  a fake `kubectl-ate`.
- Contract tests anyone can run against their own agent.
- End to end on a kind cluster with gVisor, including two identical variants to
  see how much scores vary by chance. microVM is checked when KVM nodes are available.

## Proved first

All four held on kind with gVisor on 2026-12-24. The fourth needs the full
service name: `agentevals.agentevals.svc` did not resolve inside an actor, and
`agentevals.agentevals.svc.cluster.local` did.

1. Two copies of one tag resume with memory intact and both continue from step N.
2. After reseeding, their trace IDs differ and agentevals shows two sessions.
3. agentevals matches a post-save-point trace to the right eval case.
4. An actor can send OTLP to agentevals through `atenet-egress`.

## Left to the builder

Package layout, polling intervals, retry backoff, resource names, and the
example agent's task and framework.
