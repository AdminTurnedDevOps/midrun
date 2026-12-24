// Package runner makes the save point, runs the trials and cleans up.
package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AdminTurnedDevOps/midrun/internal/agent"
	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/report"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
	"github.com/AdminTurnedDevOps/midrun/internal/substrate"
)

type Substrate interface {
	CreateActor(ctx context.Context, name, tag string) error
	ApplyEgressPolicy(ctx context.Context, actor, file string) error
	ResumeActor(ctx context.Context, name string) error
	SuspendActor(ctx context.Context, name string) error
	ActorState(ctx context.Context, name string) (string, error)
	CreateTag(ctx context.Context, tag, actor string) error
	DeleteActor(ctx context.Context, name string) error
	DeleteTag(ctx context.Context, name string) error
	Proxy(ctx context.Context, actor string, port int) (baseURL string, stop func(), err error)
}

type Scorer interface {
	FetchTrace(ctx context.Context, trialID string) ([]byte, error)
	Evaluate(ctx context.Context, trace, evalSet []byte, metrics []string) ([]score.Metric, error)
}

type Runner struct {
	Substrate Substrate
	Scorer    Scorer
	Log       *slog.Logger
	OutDir    string // traces and results go to OutDir/<run ID>
	Keep      bool   // leave actors and the tag for debugging

	Poll           time.Duration // between retries and status calls
	StartTimeout   time.Duration // for a copy to get a worker and take its request
	TraceTimeout   time.Duration // for a finished trial's trace to show up
	CleanupTimeout time.Duration
}

// New returns a Runner with the default timings.
func New(s Substrate, sc Scorer, log *slog.Logger, outDir string) *Runner {
	return &Runner{
		Substrate: s, Scorer: sc, Log: log, OutDir: outDir,
		Poll: time.Second, StartTimeout: 15 * time.Minute, TraceTimeout: time.Minute, CleanupTimeout: 5 * time.Minute,
	}
}

var (
	errCrashed   = errors.New("actor crashed")
	errRestarted = errors.New("copy did not hold the save point")
)

// run is the state of one Run call.
type run struct {
	*Runner
	cfg         *config.Config
	id          string
	dir         string
	tag         string
	tagged      bool
	savepointID string

	mu     sync.Mutex
	actors []string
}

// Run executes the config and returns the comparison. It deletes what it
// created even when ctx is canceled.
func (r *Runner) Run(ctx context.Context, cfg *config.Config) (res *report.Result, err error) {
	raw := make([]byte, 4)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("making run ID: %w", err)
	}
	id := hex.EncodeToString(raw)
	x := &run{
		Runner: r, cfg: cfg, id: id, dir: filepath.Join(r.OutDir, id),
		tag: "midrun-" + id, savepointID: "midrun-" + id,
	}
	if err := os.MkdirAll(filepath.Join(x.dir, "traces"), 0o700); err != nil {
		return nil, fmt.Errorf("making output directory: %w", err)
	}
	defer func() {
		if cleanErr := x.cleanup(ctx); cleanErr != nil {
			err = errors.Join(err, cleanErr)
		}
	}()

	if err := x.savepoint(ctx); err != nil {
		return nil, fmt.Errorf("making the save point: %w", err)
	}
	trials := x.trials(ctx)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("run %s stopped: %w", id, ctx.Err())
	}
	res = report.Summarize(cfg, id, trials)
	data, err := res.JSON()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(x.dir, "results.json"), data, 0o600); err != nil {
		return nil, fmt.Errorf("writing results: %w", err)
	}
	return res, nil
}

func (x *run) savepoint(ctx context.Context) error {
	name := "midrun-" + x.id + "-source"
	step := x.cfg.Savepoint.AfterStep
	x.Log.Info("running agent to the save point", "actor", name, "afterStep", step)

	startCtx, cancelStart := context.WithTimeout(ctx, x.StartTimeout)
	defer cancelStart()
	client, stop, err := x.start(startCtx, ctx, name, "")
	if err != nil {
		return err
	}
	defer stop()
	err = x.send(startCtx, client,
		func() error {
			return client.Run(startCtx, agent.RunRequest{Input: x.cfg.Savepoint.Input, StopAfterStep: step, SavepointID: x.savepointID})
		},
		func(s agent.Status) bool { return s.SavepointID == x.savepointID })
	if err != nil {
		return err
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, x.cfg.TrialTimeout)
	defer cancelWait()
	s, err := client.WaitFor(waitCtx, x.lost(name), agent.StatePaused, agent.StateCompleted, agent.StateFailed, agent.StateIdle)
	if err != nil {
		return err
	}
	switch s.State {
	case agent.StateCompleted:
		return fmt.Errorf("agent finished after %d steps, so it never paused after step %d", s.Step, step)
	case agent.StateFailed:
		return fmt.Errorf("agent failed at step %d: %s", s.Step, s.Error)
	case agent.StateIdle:
		return errors.New("agent restarted before the save point")
	}
	if err := x.Substrate.SuspendActor(ctx, name); err != nil {
		return err
	}
	x.tagged = true // even a failed create can leave a tag behind
	if err := x.Substrate.CreateTag(ctx, x.tag, name); err != nil {
		return err
	}
	x.Log.Info("saved", "tag", x.tag, "step", s.Step)
	return nil
}

func (x *run) trials(ctx context.Context) []report.Trial {
	var trials []report.Trial
	// Alternate variants, so a slow patch on the cluster hits all of them.
	for n := 1; n <= x.cfg.Trials; n++ {
		for _, v := range x.cfg.Variants {
			trials = append(trials, report.Trial{
				ID: fmt.Sprintf("midrun-%s-%s-%d", x.id, v.Name, n), Variant: v.Name, Number: n,
			})
		}
	}
	slots := make(chan struct{}, x.cfg.Parallelism)
	var wg sync.WaitGroup
	for i := range trials {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			t := &trials[i]
			x.trial(ctx, t, x.cfg.Variants[i%len(x.cfg.Variants)])
			if ctx.Err() == nil {
				x.Log.Info("trial done", "trial", t.ID, "outcome", t.Outcome, "reason", t.Reason)
			}
		}()
	}
	wg.Wait()
	return trials
}

// trial runs one copy and records how it ended.
func (x *run) trial(ctx context.Context, t *report.Trial, v config.Variant) {
	spans, outcome, err := x.play(ctx, t.ID, v)
	x.release(ctx, t.ID)
	if err != nil {
		t.Outcome, t.Reason = outcome, err.Error()
		return
	}
	if err := x.score(ctx, t, spans); err != nil {
		t.Outcome, t.Reason, t.Metrics = report.Invalid, err.Error(), nil
		return
	}
	t.Outcome = report.Scored
}

// play continues one copy until the agent finishes and returns how many spans
// it sent. The outcome says what an error means for the trial.
//
// The agent's own time starts once it has the request. Waiting for a worker
// must not count against it.
func (x *run) play(ctx context.Context, id string, v config.Variant) (int, report.Outcome, error) {
	startCtx, cancelStart := context.WithTimeout(ctx, x.StartTimeout)
	defer cancelStart()
	client, stop, err := x.start(startCtx, ctx, id, x.tag)
	if err != nil {
		return 0, report.Invalid, err
	}
	defer stop()
	err = x.send(startCtx, client,
		func() error {
			return client.Continue(startCtx, agent.ContinueRequest{
				SavepointID: x.savepointID, TrialID: id, SystemPrompt: v.SystemPrompt, Model: v.Model,
			})
		},
		func(s agent.Status) bool { return s.TrialID == id })
	if errors.Is(err, agent.ErrConflict) {
		return 0, report.Invalid, fmt.Errorf("%w: %w", errRestarted, err)
	}
	if err != nil {
		return 0, report.Invalid, err
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, x.cfg.TrialTimeout)
	defer cancelWait()
	s, err := client.WaitFor(waitCtx, x.lost(id), agent.StateCompleted, agent.StateFailed, agent.StateIdle)
	switch {
	case errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, agent.ErrNoAnswer):
		return 0, report.Failed, fmt.Errorf("timed out after %s: %w", x.cfg.TrialTimeout, err)
	case err != nil:
		return 0, report.Invalid, err
	case s.State == agent.StateIdle:
		return 0, report.Invalid, errors.New("agent restarted mid-trial")
	case s.State == agent.StateFailed:
		return 0, report.Failed, fmt.Errorf("agent failed at step %d: %s", s.Step, s.Error)
	}
	return s.Spans, report.Scored, nil
}

func (x *run) score(ctx context.Context, t *report.Trial, spans int) error {
	fetchCtx, cancel := context.WithTimeout(ctx, x.TraceTimeout)
	defer cancel()
	trace, err := x.Scorer.FetchTrace(fetchCtx, t.ID)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(x.dir, "traces", t.ID+".json"), trace, 0o600); err != nil {
		return fmt.Errorf("saving trace: %w", err)
	}
	if err := score.CheckTrace(trace, t.ID, spans); err != nil {
		return err
	}
	t.Metrics, err = x.Scorer.Evaluate(ctx, trace, x.cfg.Scoring.EvalSetJSON, x.cfg.Scoring.Metrics)
	if err != nil {
		return err
	}
	for _, m := range t.Metrics {
		if m.Error != "" || m.Score == nil {
			return fmt.Errorf("agentevals gave no %s score: %s", m.Name, m.Error)
		}
	}
	return nil
}

// start creates an actor, resumes it and connects to it. The connection lasts
// until proxyCtx ends or the returned func is called.
func (x *run) start(ctx, proxyCtx context.Context, name, tag string) (*agent.Client, func(), error) {
	x.mu.Lock()
	x.actors = append(x.actors, name) // before the call: a failed create can still leave an actor
	x.mu.Unlock()
	if err := x.Substrate.CreateActor(ctx, name, tag); err != nil {
		return nil, nil, err
	}
	// Policies belong to one actor and do not come with a tag. Without one
	// before resume, the first trace exports fail.
	if file := x.cfg.Agent.EgressPolicyFile; file != "" {
		if err := x.Substrate.ApplyEgressPolicy(ctx, name, file); err != nil {
			return nil, nil, err
		}
	}
	for {
		err := x.Substrate.ResumeActor(ctx, name)
		if err == nil {
			break
		}
		if !errors.Is(err, substrate.ErrNoCapacity) {
			return nil, nil, err
		}
		if !x.pause(ctx) {
			return nil, nil, err
		}
	}
	url, stop, err := x.Substrate.Proxy(proxyCtx, name, x.cfg.Agent.Port)
	if err != nil {
		return nil, nil, err
	}
	client := agent.New(url)
	client.Poll = x.Poll
	return client, stop, nil
}

// send delivers a request once. After a dropped connection the agent may or
// may not have it, so a conflict on retry is fine when accepted says it does.
func (x *run) send(ctx context.Context, client *agent.Client, call func() error, accepted func(agent.Status) bool) error {
	for {
		err := call()
		if err == nil {
			return nil
		}
		if errors.Is(err, agent.ErrConflict) {
			if s, statusErr := client.Status(ctx); statusErr == nil && accepted(s) {
				return nil
			}
			return err
		}
		if !x.pause(ctx) {
			return err
		}
	}
}

// lost reports a crashed actor, so a dead copy does not use up its timeout.
func (x *run) lost(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		if state, err := x.Substrate.ActorState(ctx, name); err == nil && state == substrate.StateCrashed {
			return errCrashed
		}
		return nil
	}
}

// pause waits one poll interval. It returns false once ctx is done.
func (x *run) pause(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(x.Poll):
		return true
	}
}

// release frees a finished trial's worker for the next one.
func (x *run) release(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), x.CleanupTimeout)
	defer cancel()
	if x.Keep {
		if err := x.Substrate.SuspendActor(ctx, name); err != nil {
			x.Log.Warn("could not suspend kept actor", "actor", name, "error", err)
		}
		return
	}
	if err := x.Substrate.DeleteActor(ctx, name); err != nil {
		x.Log.Warn("could not delete actor, will retry at the end", "actor", name, "error", err)
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.actors = slices.DeleteFunc(x.actors, func(a string) bool { return a == name })
}

// cleanup deletes the remaining actors, then the tag. An actor created from
// the tag cannot resume without it, so the tag stays while any actor does.
func (x *run) cleanup(ctx context.Context) error {
	if x.Keep {
		x.Log.Info("kept for debugging", "actors", strings.Join(x.actors, " "), "tag", x.tag)
		return nil
	}
	x.Log.Info("cleaning up")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), x.CleanupTimeout)
	defer cancel()
	var errs []error
	for _, name := range x.actors {
		if err := x.Substrate.DeleteActor(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("cleanup left actors and tag %s behind: %w", x.tag, errors.Join(errs...))
	}
	if !x.tagged {
		return nil
	}
	if err := x.Substrate.DeleteTag(ctx, x.tag); err != nil {
		return fmt.Errorf("cleanup left tag %s behind: %w", x.tag, err)
	}
	return nil
}
