package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AdminTurnedDevOps/midrun/internal/agent"
	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/report"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
	"github.com/AdminTurnedDevOps/midrun/internal/substrate"
)

// world fakes Substrate, the agents and agentevals. Hooks get the actor name.
type world struct {
	t  *testing.T
	mu sync.Mutex

	calls  []string
	actors map[string]*fakeAgent
	tags   map[string]bool

	fullFor     int                            // resumes that find no worker
	onRun       func(a *fakeAgent)             // defaults to pausing
	onContinue  func(a *fakeAgent)             // defaults to completing
	noMemory    func(name string) bool         // copy comes back without the save point
	drop        func(a *fakeAgent, n int) bool // drops the nth request to an agent
	deleteFails func(name string) bool
	spans       func(trial string) []string // conversation ID of each span in the trace
	resumeDelay func(name string) time.Duration
	noRoom      func(name string) bool
	noTrace     func(trial string) bool
}

type fakeAgent struct {
	name     string
	mu       sync.Mutex
	status   agent.Status
	crashed  bool
	requests int
	got      agent.ContinueRequest
}

func newWorld(t *testing.T) *world {
	return &world{
		t: t, actors: map[string]*fakeAgent{}, tags: map[string]bool{},
		onRun:       func(a *fakeAgent) { a.status.State, a.status.Step = agent.StatePaused, 7 },
		onContinue:  complete,
		noMemory:    func(string) bool { return false },
		drop:        func(*fakeAgent, int) bool { return false },
		deleteFails: func(string) bool { return false },
		spans:       func(trial string) []string { return []string{trial, trial} },
		resumeDelay: func(string) time.Duration { return 0 },
		noRoom:      func(string) bool { return false },
		noTrace:     func(string) bool { return false },
	}
}

func (w *world) log(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, fmt.Sprintf(format, args...))
}

func (w *world) CreateActor(ctx context.Context, name, tag string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a := &fakeAgent{name: name, status: agent.Status{State: agent.StateIdle}}
	if tag != "" {
		if !w.tags[tag] {
			return errors.New("no such tag")
		}
		if !w.noMemory(name) {
			a.status = agent.Status{State: agent.StatePaused, Step: 7, SavepointID: tag}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.actors[name] = a
	return nil
}

func (w *world) ApplyEgressPolicy(_ context.Context, actor, file string) error {
	w.log("policy %s %s", actor, file)
	return nil
}

func (w *world) ResumeActor(_ context.Context, name string) error {
	time.Sleep(w.resumeDelay(name))
	if w.noRoom(name) {
		return substrate.ErrNoCapacity
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fullFor > 0 {
		w.fullFor--
		return substrate.ErrNoCapacity
	}
	w.calls = append(w.calls, "resume "+name)
	return nil
}

func (w *world) SuspendActor(_ context.Context, name string) error {
	w.log("suspend %s", name)
	return nil
}

func (w *world) ActorState(_ context.Context, name string) (string, error) {
	w.mu.Lock()
	a := w.actors[name]
	w.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.crashed {
		return substrate.StateCrashed, nil
	}
	return "ACTOR_STATE_RUNNING", nil
}

func (w *world) CreateTag(_ context.Context, tag, _ string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tags[tag] = true
	return nil
}

func (w *world) DeleteActor(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if w.deleteFails(name) {
		return errors.New("api down")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.actors, name)
	return nil
}

func (w *world) DeleteTag(ctx context.Context, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.actors) > 0 {
		w.t.Errorf("tag deleted while %d actors exist", len(w.actors))
	}
	delete(w.tags, name)
	return ctx.Err()
}

func (w *world) Proxy(_ context.Context, name string, _ int) (string, func(), error) {
	w.mu.Lock()
	a := w.actors[name]
	w.mu.Unlock()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.requests++
		n := a.requests
		if a.crashed {
			panic(http.ErrAbortHandler)
		}
		conflict := false
		switch r.URL.Path {
		case "/midrun/v1/run":
			var req agent.RunRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if conflict = a.status.State != agent.StateIdle; !conflict {
				a.status = agent.Status{State: "running", SavepointID: req.SavepointID}
				w.onRun(a)
			}
		case "/midrun/v1/continue":
			var req agent.ContinueRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if conflict = a.status.State != agent.StatePaused || a.status.SavepointID != req.SavepointID; !conflict {
				a.got = req
				a.status.State, a.status.TrialID = "running", req.TrialID
				w.log("continue %s prompt=%q model=%q", a.name, req.SystemPrompt, req.Model)
				w.onContinue(a)
			}
		}
		if w.drop(a, n) { // after handling it, as a lost response would
			panic(http.ErrAbortHandler)
		}
		if conflict {
			rw.WriteHeader(http.StatusConflict)
		}
		_ = json.NewEncoder(rw).Encode(a.status)
	}))
	return srv.URL, srv.Close, nil
}

func (w *world) FetchTrace(_ context.Context, trial string) ([]byte, error) {
	if w.noTrace(trial) {
		return nil, score.ErrNoTrace
	}
	var spans []string
	for _, id := range w.spans(trial) {
		spans = append(spans, fmt.Sprintf(`{"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":%q}}]}`, id))
	}
	return fmt.Appendf(nil, `{"resourceSpans":[{"scopeSpans":[{"spans":[%s]}]}]}`, strings.Join(spans, ",")), nil
}

func (w *world) Evaluate(_ context.Context, _, _ []byte, metrics []string) ([]score.Metric, error) {
	one := 1.0
	return []score.Metric{{Name: metrics[0], Score: &one, Passed: true}}, nil
}

func cfg() *config.Config {
	return &config.Config{
		Agent:     config.Agent{Port: 8080, EgressPolicyFile: "egress.yaml"},
		Savepoint: config.Savepoint{Input: "fix it", AfterStep: 7},
		Trials:    2, Parallelism: 2, TrialTimeout: 5 * time.Second,
		Variants: []config.Variant{{Name: "baseline"}, {Name: "terse", SystemPrompt: "Be terse.", Model: "model-b"}},
		Scoring:  config.Scoring{Metrics: []string{"m"}},
	}
}

func (w *world) run(ctx context.Context, c *config.Config) (*report.Result, string, error) {
	r := New(w, w, slog.New(slog.DiscardHandler), w.t.TempDir())
	r.Poll, r.StartTimeout = time.Millisecond, 2*time.Second
	res, err := r.Run(ctx, c)
	return res, r.OutDir, err
}

func (w *world) assertClean() {
	w.t.Helper()
	if len(w.actors) > 0 || len(w.tags) > 0 {
		w.t.Errorf("left behind: %d actors, %d tags", len(w.actors), len(w.tags))
	}
}

func isTerse(name string) bool { return strings.Contains(name, "-terse-") }

func TestHappyPath(t *testing.T) {
	w := newWorld(t)
	w.fullFor = 3
	res, out, err := w.run(context.Background(), cfg())
	if err != nil {
		t.Fatal(err)
	}
	w.assertClean()
	for _, tr := range res.Trials {
		if tr.Outcome != report.Scored {
			t.Errorf("%s: %s %s", tr.ID, tr.Outcome, tr.Reason)
		}
		if _, err := os.Stat(filepath.Join(out, res.RunID, "traces", tr.ID+".json")); err != nil {
			t.Error(err)
		}
		want := fmt.Sprintf("continue %s prompt=%q model=%q", tr.ID, "", "")
		if tr.Variant == "terse" {
			want = fmt.Sprintf("continue %s prompt=%q model=%q", tr.ID, "Be terse.", "model-b")
		}
		if !slices.Contains(w.calls, want) {
			t.Errorf("no call %q", want)
		}
		if p, r := slices.Index(w.calls, "policy "+tr.ID+" egress.yaml"), slices.Index(w.calls, "resume "+tr.ID); p < 0 || p > r {
			t.Errorf("%s: policy call %d, resume call %d", tr.ID, p, r)
		}
	}
	if _, err := os.Stat(filepath.Join(out, res.RunID, "results.json")); err != nil {
		t.Error(err)
	}
}

func TestTrialOutcomes(t *testing.T) {
	crash := func(a *fakeAgent) { a.crashed = true }
	for _, tc := range []struct {
		name   string
		setup  func(*world, *config.Config)
		want   report.Outcome
		reason string
	}{
		{"crash", func(w *world, _ *config.Config) { w.onContinue = onlyTerse(crash) }, report.Invalid, "actor crashed"},
		{"memory lost", func(w *world, _ *config.Config) { w.noMemory = isTerse }, report.Invalid, "did not hold the save point"},
		{"restarted mid-trial", func(w *world, _ *config.Config) {
			w.onContinue = onlyTerse(func(a *fakeAgent) { a.status = agent.Status{State: agent.StateIdle} })
		}, report.Invalid, "restarted"},
		{"no trace", func(w *world, _ *config.Config) { w.noTrace = isTerse }, report.Invalid, "no finished trace"},
		{"another copy's spans in the trace", func(w *world, _ *config.Config) {
			w.spans = func(trial string) []string {
				if isTerse(trial) {
					return []string{trial, trial, "another-trial"}
				}
				return []string{trial, trial}
			}
		}, report.Invalid, "another-trial"},
		{"span lost on export", func(w *world, _ *config.Config) {
			w.spans = func(trial string) []string {
				if isTerse(trial) {
					return []string{trial}
				}
				return []string{trial, trial}
			}
		}, report.Invalid, "1 of the 2 spans"},
		{"slow to get a worker", func(w *world, c *config.Config) {
			c.TrialTimeout = 300 * time.Millisecond
			w.resumeDelay = func(name string) time.Duration {
				if isTerse(name) {
					return 500 * time.Millisecond
				}
				return 0
			}
		}, report.Scored, ""},
		{"never gets a worker", func(w *world, _ *config.Config) { w.noRoom = isTerse }, report.Invalid, "no worker has room"},
		{"agent failed", func(w *world, _ *config.Config) {
			w.onContinue = onlyTerse(func(a *fakeAgent) { a.status.State, a.status.Error = agent.StateFailed, "tool broke" })
		}, report.Failed, "tool broke"},
		{"timeout", func(w *world, c *config.Config) {
			c.TrialTimeout = 200 * time.Millisecond
			w.onContinue = onlyTerse(func(*fakeAgent) {})
		}, report.Failed, "timed out"},
		{"agent goes silent", func(w *world, c *config.Config) {
			c.TrialTimeout = 200 * time.Millisecond
			w.onContinue = onlyTerse(func(*fakeAgent) {})
			w.drop = func(a *fakeAgent, n int) bool { return isTerse(a.name) && n > 1 }
		}, report.Invalid, "stopped answering"},
		{"dropped connections", func(w *world, _ *config.Config) {
			w.drop = func(a *fakeAgent, n int) bool { return n == 1 || n == 4 }
		}, report.Scored, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, c := newWorld(t), cfg()
			tc.setup(w, c)
			res, _, err := w.run(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			w.assertClean()
			for _, tr := range res.Trials {
				want, reason := tc.want, tc.reason
				if tr.Variant == "baseline" {
					want, reason = report.Scored, ""
				}
				if tr.Outcome != want || !strings.Contains(tr.Reason, reason) {
					t.Errorf("%s: %s %q, want %s %q", tr.ID, tr.Outcome, tr.Reason, want, reason)
				}
			}
			terse := res.Summaries[1]
			if tc.want == report.Invalid && (terse.Mean != nil || terse.Valid != 0) {
				t.Errorf("invalid trials were averaged: %+v", terse)
			}
			if tc.want == report.Failed && (terse.Mean == nil || *terse.Mean != 0) {
				t.Errorf("failed trials did not score 0: %+v", terse)
			}
		})
	}
}

func onlyTerse(f func(*fakeAgent)) func(*fakeAgent) {
	return func(a *fakeAgent) {
		if isTerse(a.name) {
			f(a)
			return
		}
		complete(a)
	}
}

func complete(a *fakeAgent) { a.status.State, a.status.Spans = agent.StateCompleted, 2 }

func TestSavepointFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		onRun func(*fakeAgent)
		want  string
	}{
		{"finished early", func(a *fakeAgent) { a.status.State, a.status.Step = agent.StateCompleted, 3 }, "finished after 3 steps"},
		{"failed", func(a *fakeAgent) { a.status.State, a.status.Error = agent.StateFailed, "bad key" }, "bad key"},
		{"crashed", func(a *fakeAgent) { a.crashed = true }, "actor crashed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.onRun = tc.onRun
			if _, _, err := w.run(context.Background(), cfg()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			w.assertClean()
		})
	}
}

func TestInterruptCleansUp(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.onContinue = func(*fakeAgent) { cancel() }
	if _, _, err := w.run(ctx, cfg()); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	w.assertClean()
}

func TestTagStaysWhileAnActorDoes(t *testing.T) {
	w := newWorld(t)
	w.deleteFails = func(name string) bool { return strings.HasSuffix(name, "terse-1") }
	_, _, err := w.run(context.Background(), cfg())
	if err == nil || !strings.Contains(err.Error(), "left actors and tag") {
		t.Errorf("err = %v", err)
	}
	if len(w.tags) != 1 {
		t.Error("tag was deleted under a live actor")
	}
}

func TestKeep(t *testing.T) {
	w := newWorld(t)
	r := New(w, w, slog.New(slog.DiscardHandler), t.TempDir())
	r.Poll, r.Keep = time.Millisecond, true
	if _, err := r.Run(context.Background(), cfg()); err != nil {
		t.Fatal(err)
	}
	if len(w.actors) != 5 || len(w.tags) != 1 {
		t.Errorf("kept %d actors and %d tags, want 5 and 1", len(w.actors), len(w.tags))
	}
}
