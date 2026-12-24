# Design

midrun answers one question: from this exact point in an agent's run, which prompt or model does better?

The failure it guards against most is a comparison that looks valid but is not. If a copy did not start from the save point, or its trace is missing or incomplete, midrun marks the trial invalid and never scores it.

## How a run works

```text
1. create an actor from the template and resume it
2. run the agent until it pauses after the chosen step
3. suspend the actor and tag its snapshot
4. for each trial: create an actor from the tag, resume it, continue the agent
5. fetch the trial's trace from agentevals, check it, score it
6. delete the actors, then the tag
```

The tag goes last. Actors created from a tag borrow its snapshot and cannot resume without it.

Egress policy belongs to one actor and does not come with a tag, so midrun applies the policy file to every actor before it resumes.

agentevals keeps 100 sessions and drops the oldest finished one first, so midrun saves each trace as soon as its trial ends.

## Why agents implement a contract

| Approach | Trade-off |
|---|---|
| **Small HTTP contract (chosen)** | Exact save points and any framework. Users change their agent. |
| Proxy between the agent and its model | No agent change. midrun would have to support each provider's API, and a suspend could cut off a model call. |
| A different A2A message per copy | Little work for A2A agents. Cannot stop mid-task. |

The contract is in [agent-contract.md](agent-contract.md).

## Why midrun calls `kubectl-ate`

Substrate's Go connection and auth code is under `internal/`, so other modules cannot import it.

## What counts as invalid or failed

An invalid trial says nothing about the agent and is left out of the scores. A failed trial scores 0.

| What happened | Result |
|---|---|
| No worker had room for 15 minutes | Invalid. Waiting does not use up `trialTimeout`. |
| Actor crashed, or the agent restarted or stopped answering | Invalid |
| Copy came back without the save point in memory | Invalid |
| Trace is missing, incomplete or holds another copy's spans | Invalid |
| agentevals could not score the trace | Invalid |
| Agent reported `failed` | Failed |
| Agent was still working at `trialTimeout` | Failed |
| Agent finished before the save point | The run stops with an error |

With few trials, differences can be chance. The report shows every score and does not claim statistical significance.

## Out of scope

- Agents that cannot be modified.
- Undoing effects outside the actor, such as tickets or database writes.
- More than one save point per run.
- Agents that do not run as Substrate Actors.
