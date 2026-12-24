# midrun
snapshot an Actor and try several models/prompts from that exact point.

## The Goal

It's like a save point in a video game: save once, then load that save 10 times and play each one differently.

agent runs steps 1-20 -> suspend -> CreateTag "step-20"
```
                                         |
              +--------------------------+--------------------------+
              v                          v                          v
        actor: prompt A            actor: prompt B            actor: model X
              |                          |                          |
              +--------------------> agentevals <-------------------+
                                    compare scores
```

## What Saves

The running agent itself: files, plus memory if the template takes full snapshots (tag).

## What It Compliments

Within Agent Substrate via the git repo, there's a benchmarking suite under `benchmarking/` which measures how well Substrate performs. Midrun measures how well the agent performs.
