# midrun

Evaluate the outcome/performance/output of an Agent during a run at the time of swapping out models/prompts/tools.

## The Goal

It's like a save point in a video game: save once, then load that save 10 times and play each one differently.

```
                                         |
              +--------------------------+--------------------------+
              v                          v                          v
        actor: prompt A            actor: prompt B            actor: model X
              |                          |                          |
              +--------------------> agentevals <-------------------+
                                    compare scores
```



Someone brings their own agent and a config file. midrun runs the agent to a chosen step, saves it, starts N copies per variant, scores them with agentevals and prints a comparison. Its headline number is the difference between variants, with crashed copies counted separately.

The goal is to answer one question: from this exact point in an agent's run, which prompt or model does better?

midrun runs an agent to a chosen step, saves it as a Substrate tag (the resource that saves a copy of an Actors snapshot and prevents the system from deleting it), starts several copies per variant from that tag, and scores each copy with agentevals.

## How Is This Different From Other Evals?

The scoring isn't: agentevals does that, after each copy finishes. The difference is where each copy starts.

A normal eval runs the agent from the beginning every time, so two runs can take different paths before they reach the step you care about. midrun runs the agent once, saves it partway through, and starts every copy from that same moment. The prompt or model is swapped once per copy, at the save point.

You can get part of this by saving the message history and calling the model again with a new prompt. Some frameworks support that directly, such as [LangGraph's time travel](https://docs.langchain.com/oss/python/langgraph/use-time-travel). What differs is how much gets copied:

| | Replaying message history | midrun |
|---|---|---|
| Conversation | Yes | Yes |
| Files the agent changed | Only if you save and restore them | Yes |
| The agent's memory and running processes | No | Yes |
| Works across agent frameworks | You build it for each one | Yes, through the [agent contract](docs/agent-contract.md) |
| Copies isolated from each other | You build it | Yes, one Actor each |

For example, a coding agent may have spent 20 steps cloning a repo, installing packages, editing files and starting a dev server. The message history describes that work, but a new run doesn't have it. A midrun copy does.

**Use midrun when** the agent builds up state as it works, reaching the interesting step is slow or expensive, or you already run agents on Agent Substrate.

**Don't use midrun when** the agent only calls APIs and keeps everything in its messages. Replaying the history is simpler. midrun also can't copy anything outside the Actor, such as a remote database.

## Requirements

- Agent Substrate
- Agentevals
- `kubectl-ate`

## How It Works

- Save at any step the user picks.
- Work with any agent framework that implements the contract below.
- Compare variants of system prompt and model against an unchanged baseline.
- Report infrastructure failures separately from agent failures.

agentevals runs as its own service in the cluster. All of midrun's calls to it are in one file: internal/score/score.go. It's used in two separate steps:

```
1. agent copy   -- traces (OTLP, port 4318) -->  agentevals

2. midrun CLI   -- fetch trace (REST, 8001) -->  agentevals

   midrun CLI   -- score it (gRPC, 8002) ----->  agentevals
```

1. The agent sends its traces

```
┌─────────────────────────────────────────────────────────┬────────────────────────────────────────────────────────────────────┐

│                          File                           │                            What it does                            │

├─────────────────────────────────────────────────────────┼────────────────────────────────────────────────────────────────────┤

│ python/src/midrun_agent/__init__.py:213                 │ Sets up the trace exporter and labels every span with the trial ID │

├─────────────────────────────────────────────────────────┼────────────────────────────────────────────────────────────────────┤

│ examples/incident-agent/manifests/actortemplate.yaml:15 │ Points the exporter at agentevals                                  │

├─────────────────────────────────────────────────────────┼────────────────────────────────────────────────────────────────────┤

│ examples/incident-agent/egress-policy.yaml:4            │ Lets the actor reach agentevals                                    │

└─────────────────────────────────────────────────────────┴────────────────────────────────────────────────────────────────────┘
```

2. midrun fetches and scores them

```
┌───────────────────────────────┬──────────────────────────────────────────────────────────────────────────────────────────┐
│             Where             │                                       What it does                                       │
├───────────────────────────────┼──────────────────────────────────────────────────────────────────────────────────────────┤
│ cmd/midrun/main.go:116        │ Connects, then checks before the run that agentevals is up and knows your metrics        │
├───────────────────────────────┼──────────────────────────────────────────────────────────────────────────────────────────┤
│ internal/runner/runner.go:257 │ After each trial: fetch the trace, check it's complete, score it                         │
├───────────────────────────────┼──────────────────────────────────────────────────────────────────────────────────────────┤
│ internal/score/score.go:87    │ GET /api/streaming/sessions/{id}/otlp fetches the trace                                  │
├───────────────────────────────┼──────────────────────────────────────────────────────────────────────────────────────────┤
│ internal/score/score.go:193   │ EvaluateTraces sends the trace, your eval set and the metric names, and gets scores back │
└───────────────────────────────┴──────────────────────────────────────────────────────────────────────────────────────────┘
```

You choose what gets scored in the scoring section of midrun.yaml: evalSet is the expected behavior, and metrics are agentevals' built-in metric names.


## Components

- `midrun` **CLI, in Go (call).** Commands: `midrun run -f config.yaml` and `midrun validate -f config.yaml`.
- **Substrate access through** `kubectl ate -o json` **and** `kubectl ate proxy actor`**(call).** Substrate's Go connection and auth code is under `internal/`, so midrun cannot import it.
- **Scoring through agentevals.** The agent exports OTLP to it. midrun reads each finished session from`GET /api/streaming/sessions/{id}/otlp`, saves it to disk, and calls  
`EvaluateTraces` with agentevals' generated Go client. Postgres is not needed.
- **Python helper** for the contract.

agentevals holds 100 sessions and evicts the oldest finished one first, so  
midrun saves each trace as soon as its trial ends.

## What It Complements

Within Agent Substrate via the git repo, there's a benchmarking suite under `benchmarking/` which measures how well Substrate performs. Midrun measures how well the agent performs.

## Prerequisites

Tested with:

| Tool | Version |
|---|---|
| Agent Substrate and `kubectl-ate` | v1.1.0, gVisor workers |
| agentevals | v0.20.1 |
| Go | 1.26+ |
| Python, for Python agents only | 3.11+ |
| Docker, `kubectl`, `helm`, `envsubst` | any recent version |

Install Substrate with its [quickstart](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/get-started/quickstart.md). Keep the `--ingress-allowed-spiffe-ids` flag it uses, because midrun reaches agents through `kubectl ate proxy actor`.

## Quickstart

The example agent under `examples/` fixes a failed deploy. Its model is scripted, so it needs no API key. These steps use the kind cluster and the `localhost:5001` registry from the Substrate quickstart. Run them from the root of this repo.

1. Install agentevals:

   ```bash
   helm install agentevals oci://ghcr.io/agentevals-dev/agentevals/helm/agentevals \
     --version 0.20.1 -n agentevals --create-namespace --wait
   ```

2. Build the agent image and get its digest:

   ```bash
   docker build -t localhost:5001/midrun-incident-agent:0.1.0 -f examples/incident-agent/Dockerfile .
   docker push localhost:5001/midrun-incident-agent:0.1.0
   export AGENT_IMAGE=$(docker inspect --format '{{index .RepoDigests 0}}' localhost:5001/midrun-incident-agent:0.1.0)
   ```

   This is the Python version. For the same agent in Go, use `-f examples/incident-agent/go/Dockerfile`.

3. Create the workers. Run this one from your Substrate v1.1.0 checkout, with `MIDRUN` set to the path of this repo:

   ```bash
   export WORKER_IMAGE=ko://go.ate.dev/substrate/cmd/ateworker-gvisor KO_DOCKER_REPO=localhost:5001
   envsubst < "$MIDRUN/examples/incident-agent/manifests/workerpool.yaml" > /tmp/workerpool.yaml
   hack/run-tool.sh ko resolve -f /tmp/workerpool.yaml | kubectl apply -f -
   kubectl -n midrun-example rollout status deployment/incident-agent
   ```

4. Create the agent's template:

   ```bash
   kubectl ate create atespace midrun-example
   envsubst < examples/incident-agent/manifests/actortemplate.yaml | kubectl ate create actor-template -f -
   ```

5. In a second terminal, forward agentevals:

   ```bash
   kubectl -n agentevals port-forward svc/agentevals 8001:8001 8002:8002
   ```

6. Compare the variants:

   ```bash
   go build -o bin/midrun ./cmd/midrun
   bin/midrun run -f examples/incident-agent/midrun.yaml
   ```

   ```text
   tool_trajectory_avg_score
   variant       valid   passed   mean   vs baseline   scores
   baseline      3/3     0        0.00   -             0.00 0.00 0.00
   root-cause    3/3     3        1.00   +1.00         1.00 1.00 1.00
   other-model   3/3     0        0.00   +0.00         0.00 0.00 0.00
   ```

Traces and `results.json` are saved under `out/<run ID>`. Traces can contain prompts and tool output.

## Reading the results

- **valid**: trials that say something about the agent. Crashed actors, lost snapshots and missing or partial traces are invalid and never scored. They are listed under the tables.
- **passed**: trials agentevals passed on that metric.
- **vs baseline**: difference in mean score. A small difference over a few trials can be chance.
- An agent that fails or runs past `trialTimeout` scores 0. Time spent waiting for a worker does not count.

## Use your own agent

Add the library for your agent's language. Put a checkpoint before every model call, and read the prompt and model from the library each time.

Go, with `pkg/midrunagent`:

```go
import "github.com/AdminTurnedDevOps/midrun/pkg/midrunagent"

func loop(s *midrunagent.Session) (string, error) {
	messages := []string{s.Input()}
	for {
		ctx := s.Checkpoint()
		reply, err := callModel(ctx, s.Model(), s.SystemPrompt(), messages)
		...
	}
	return answer, nil
}

err := midrunagent.Serve(ctx, loop, midrunagent.Options{Name: "my-agent", SystemPrompt: "...", Model: "..."})
```

Start every span from the context the latest `Checkpoint` returned, and do not replace the global tracer provider that `Serve` sets.

Python, with `python/`:

```python
from midrun_agent import serve

def loop(ctx):
    messages = [ctx.input]
    while True:
        ctx.checkpoint()
        reply = call_model(ctx.model, ctx.system_prompt, messages)
        ...
    return answer

serve(loop, name="my-agent", system_prompt="...", model="...")
```

Then check these:

- Emit `chat` and `execute_tool` spans with [OpenTelemetry GenAI attributes](https://github.com/agentevals-dev/agentevals/blob/v0.20.1/docs/otel-compatibility.md). See `examples/incident-agent/agent.py` or `examples/incident-agent/go/main.go`.
- Do not set `agentevals.session_name`. Every copy would share it.
- In the template, set `preferredFidelity: SNAPSHOT_FIDELITY_MEMORY` and `OTEL_EXPORTER_OTLP_ENDPOINT`.
- In the egress policy, allow agentevals and your model. Use full service names ending in `.svc.cluster.local`, because short ones may not resolve inside an actor.
- Keep model keys out of the template with Substrate's [egress credential injection](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/egress-credential-injection.md).
- Reopen model connections after the checkpoint returns, or let your client retry. Suspending the actor closes them.
- Copies share random number state. In Python, reseed any generator other than `random` after the checkpoint returns. In Go, use `crypto/rand` for anything that must differ between copies, because the top-level `math/rand` functions cannot be reseeded reliably.
- Tools that change things outside the actor are not undone between copies.
- Write the eval set for what should happen after the save point.

Agents in other languages can implement the three endpoints in the [agent contract](docs/agent-contract.md).

## Cleanup

midrun deletes its actors and tag after every run, including after Ctrl-C. `--keep` leaves them for debugging.

To remove the example:

```bash
kubectl ate delete actor-template incident-agent -a midrun-example
kubectl ate delete atespace midrun-example
kubectl delete namespace midrun-example
helm uninstall agentevals -n agentevals
kubectl delete namespace agentevals
```

## Development

```bash
go test -race ./...
python3 -m venv .venv && .venv/bin/pip install -e 'python[dev]'
.venv/bin/pytest python/tests
```

## FAQ

What if you want to test with existing Actors?

> midrun can't do that today, but Substrate makes it possible. You can suspend an existing actor, tag it, and resume it. The tag is a separate copy, so the test copies never change the original.

What's the Contract?

> It's the agreement between midrun and the agent code running inside the Actor: midrun promises to send certain requests, and the agent promises to respond in a certain way.

What Agent Frameworks/languages are supported?

> Python and Go. A lot of Agents today are written in Python, but the world is moving toward Go as the run for an Agent is much more efficient and faster if it's written in Go
