package midrunagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type harness struct {
	t        *testing.T
	url      string
	exporter *tracetest.InMemoryExporter
}

func start(t *testing.T, loop Loop) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	exp := tracetest.NewInMemoryExporter()
	h, shutdown, err := newHandler(ctx, loop, Options{Name: "test-agent", SystemPrompt: "original", Model: "model-a", Exporter: exp})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); cancel(); shutdown() })
	return &harness{t: t, url: srv.URL, exporter: exp}
}

func (h *harness) post(path, body string) (int, string) {
	h.t.Helper()
	resp, err := http.Post(h.url+"/midrun/v1/"+path, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func (h *harness) must(code int, path, body string) {
	h.t.Helper()
	if got, reply := h.post(path, body); got != code {
		h.t.Fatalf("%s %s returned %d %s, want %d", path, body, got, reply, code)
	}
}

func (h *harness) wait(states ...string) status {
	h.t.Helper()
	var s status
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		resp, err := http.Get(h.url + "/midrun/v1/status")
		if err != nil {
			h.t.Fatal(err)
		}
		err = json.NewDecoder(resp.Body).Decode(&s)
		_ = resp.Body.Close()
		if err != nil {
			h.t.Fatal(err)
		}
		if slices.Contains(states, s.State) {
			return s
		}
	}
	h.t.Fatalf("never reached %v: %+v", states, s)
	return s
}

const (
	runTwo = `{"input":"do it","stopAfterStep":2,"savepointId":"sp-1"}`
	runOne = `{"input":"do it","stopAfterStep":1,"savepointId":"sp-1"}`
	cont   = `{"savepointId":"sp-1","trialId":"trial-1"}`
)

// steps runs n steps with one chat span each and records what each step saw.
func steps(n int, seen *[]string) Loop {
	return func(s *Session) (string, error) {
		for range n {
			ctx := s.Checkpoint()
			_, span := otel.Tracer("test").Start(ctx, "chat")
			if seen != nil {
				*seen = append(*seen, s.SystemPrompt()+"/"+s.Model())
			}
			span.End()
		}
		return "the answer", nil
	}
}

func TestPausesThenAppliesTheVariant(t *testing.T) {
	var seen []string
	h := start(t, steps(4, &seen))
	h.must(202, "run", runTwo)
	if s := h.wait("paused"); s.Step != 2 || s.SavepointID != "sp-1" || len(seen) != 2 {
		t.Fatalf("status %+v after %d steps", s, len(seen))
	}
	h.must(202, "continue", `{"savepointId":"sp-1","trialId":"trial-1","systemPrompt":"new","model":"model-b"}`)
	if s := h.wait("completed"); s.Step != 4 || s.TrialID != "trial-1" {
		t.Errorf("status = %+v", s)
	}
	if want := []string{"original/model-a", "original/model-a", "new/model-b", "new/model-b"}; !slices.Equal(seen, want) {
		t.Errorf("steps saw %v, want %v", seen, want)
	}
}

func TestBaselineContinueChangesNothing(t *testing.T) {
	var seen []string
	h := start(t, steps(3, &seen))
	h.must(202, "run", runTwo)
	h.wait("paused")
	h.must(202, "continue", cont)
	h.wait("completed")
	if seen[2] != "original/model-a" {
		t.Errorf("last step saw %s", seen[2])
	}
}

func TestContinueNeedsTheSavepoint(t *testing.T) {
	h := start(t, steps(3, nil))
	// A copy restored without memory looks like this: a fresh, idle process.
	h.must(409, "continue", cont)
	h.must(202, "run", runOne)
	h.wait("paused")
	h.must(409, "run", runOne)
	h.must(409, "continue", `{"savepointId":"other","trialId":"t"}`)
	h.must(202, "continue", cont)
	h.wait("completed")
	h.must(409, "continue", cont)
}

func TestBadRequests(t *testing.T) {
	h := start(t, steps(3, nil))
	for _, tc := range [][2]string{
		{"run", `{}`}, {"run", `not json`}, {"run", `{"input":"x","savepointId":"s"}`},
		{"run", `{"input":"x","stopAfterStep":0,"savepointId":"s"}`},
		{"run", `{"input":"","stopAfterStep":1,"savepointId":"s"}`},
		{"run", `{"input":"x","stopAfterStep":1,"savepointId":"s","prompt":"p"}`},
		{"continue", `{"savepointId":"s"}`},
		{"continue", `{"savepointId":"s","trialId":"t","model":""}`},
		// Ignoring this one would run the baseline under a variant's name.
		{"continue", `{"savepointId":"s","trialId":"t","system_prompt":"p"}`},
	} {
		h.must(400, tc[0], tc[1])
	}
	h.wait("idle")
}

func TestLoopEnds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		loop  Loop
		state string
		step  int
		err   string
	}{
		{"before the save point", steps(1, nil), "completed", 1, ""},
		// There is no next model call, so there is nothing left to branch.
		{"right after the last step", steps(2, nil), "completed", 2, ""},
		{"with an error", func(s *Session) (string, error) { s.Checkpoint(); return "", errors.New("tool exploded") }, "failed", 1, "tool exploded"},
		{"with a panic", func(s *Session) (string, error) { s.Checkpoint(); panic("boom") }, "failed", 1, "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := start(t, tc.loop)
			h.must(202, "run", runTwo)
			s := h.wait("completed", "failed", "paused")
			if s.State != tc.state || s.Step != tc.step || !strings.Contains(s.Error, tc.err) {
				t.Errorf("status = %+v", s)
			}
		})
	}
}

func TestSpansAfterContinueBelongToTheTrial(t *testing.T) {
	h := start(t, steps(3, nil))
	h.must(202, "run", runOne)
	if s := h.wait("paused"); s.Spans != 2 { // one chat and the turn
		t.Errorf("spans at the save point = %d, want 2", s.Spans)
	}
	before := h.exporter.GetSpans()
	h.must(202, "continue", cont)
	if s := h.wait("completed"); s.Spans != 3 { // two chats and the turn
		t.Errorf("spans after continue = %d, want 3", s.Spans)
	}
	all := h.exporter.GetSpans()
	if len(before) != 2 || len(all) != 5 {
		t.Fatalf("exported %d then %d spans, want 2 then 5", len(before), len(all))
	}
	trialTrace := all[2].SpanContext.TraceID()
	for i, s := range all {
		attrs := map[string]string{}
		for _, a := range s.Attributes {
			attrs[string(a.Key)] = a.Value.String()
		}
		want := "trial-1"
		if i < 2 {
			want = "sp-1"
		}
		if attrs["gen_ai.conversation.id"] != want {
			t.Errorf("span %d: conversation %q, want %q", i, attrs["gen_ai.conversation.id"], want)
		}
		if (s.SpanContext.TraceID() == trialTrace) != (i >= 2) {
			t.Errorf("span %d is in the wrong trace", i)
		}
		if i == 4 { // the turn ends last
			if s.Parent.IsValid() || len(s.Links) != 0 || attrs["gen_ai.operation.name"] != "invoke_agent" || attrs["gen_ai.agent.name"] != "test-agent" {
				t.Errorf("turn span = %+v", s)
			}
			if attrs["gen_ai.input.messages"] != `[{"role":"user","parts":[{"type":"text","content":"do it"}]}]` || !strings.Contains(attrs["gen_ai.output.messages"], "the answer") {
				t.Errorf("messages = %q, %q", attrs["gen_ai.input.messages"], attrs["gen_ai.output.messages"])
			}
		}
	}
}

func TestShutdownReleasesAPausedLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	h, shutdown, err := newHandler(ctx, func(s *Session) (string, error) {
		s.Checkpoint()
		got <- s.Checkpoint().Err()
		return "", nil
	}, Options{Name: "a", Exporter: tracetest.NewInMemoryExporter()})
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/midrun/v1/run", strings.NewReader(runOne)))
	cancel()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("context error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loop is still paused")
	}
}
