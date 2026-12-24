package score

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	aev1 "github.com/agentevals-dev/agentevals/gen/go/agentevals/api/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeEval struct {
	aev1.UnimplementedEvaluationServiceServer
	got    *aev1.EvaluateTracesRequest
	result *aev1.RunResult
	hang   bool
}

func (f *fakeEval) ListMetrics(ctx context.Context, _ *aev1.ListMetricsRequest) (*aev1.ListMetricsResponse, error) {
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &aev1.ListMetricsResponse{}, nil
}

func (f *fakeEval) EvaluateTraces(req *aev1.EvaluateTracesRequest, s grpc.ServerStreamingServer[aev1.EvaluateTracesResponse]) error {
	f.got = req
	if f.hang {
		<-s.Context().Done()
		return s.Context().Err()
	}
	if err := s.Send(&aev1.EvaluateTracesResponse{Event: &aev1.EvaluateTracesResponse_Progress{Progress: &aev1.EvaluationProgress{}}}); err != nil {
		return err
	}
	return s.Send(&aev1.EvaluateTracesResponse{Event: &aev1.EvaluateTracesResponse_Done{Done: f.result}})
}

func dial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func newClient(t *testing.T, f *fakeEval, h http.HandlerFunc) *Client {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	aev1.RegisterEvaluationServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	web := httptest.NewServer(h)
	t.Cleanup(web.Close)
	c := New(web.URL, dial(t, lis.Addr().String()))
	c.poll = time.Millisecond
	return c
}

func TestFetchTraceWaitsForTheSessionToFinish(t *testing.T) {
	var lists atomic.Int32
	c := newClient(t, &fakeEval{}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/streaming/sessions/t-1/otlp" {
			_, _ = io.WriteString(w, `{"resourceSpans":[]}`)
			return
		}
		done := "false"
		if lists.Add(1) > 2 {
			done = "true"
		}
		_, _ = io.WriteString(w, `{"data":[{"sessionId":"t-0","isComplete":true},{"sessionId":"t-1","isComplete":`+done+`}]}`)
	})
	got, err := c.FetchTrace(context.Background(), "t-1")
	if err != nil || string(got) != `{"resourceSpans":[]}` {
		t.Fatalf("got %s, %v", got, err)
	}
	if lists.Load() != 3 {
		t.Errorf("listed %d times, want 3", lists.Load())
	}
}

func TestFetchTraceGivesUp(t *testing.T) {
	c := newClient(t, &fakeEval{}, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.FetchTrace(ctx, "t-1"); !errors.Is(err, ErrNoTrace) {
		t.Errorf("err = %v", err)
	}
}

func TestEvaluate(t *testing.T) {
	half := 0.5
	f := &fakeEval{result: &aev1.RunResult{TraceResults: []*aev1.TraceResult{{MetricResults: []*aev1.MetricResult{
		{MetricName: "b", EvalStatus: aev1.EvalStatus_EVAL_STATUS_NOT_EVALUATED},
		{MetricName: "a", Score: &half, EvalStatus: aev1.EvalStatus_EVAL_STATUS_PASSED},
	}}}}}
	c := newClient(t, f, http.NotFound)
	got, err := c.Evaluate(context.Background(), []byte("{}"), []byte(`{"eval_set_id":"x"}`), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Name != "a" || *got[0].Score != 0.5 || !got[0].Passed || got[1].Score != nil || got[1].Passed {
		t.Errorf("metrics = %+v", got)
	}
	if f.got.GetParams().GetGroupBy() != aev1.GroupBy_GROUP_BY_CONVERSATION {
		t.Error("trial was not scored as one conversation")
	}
}

func TestEvaluateRejectsUnusableResults(t *testing.T) {
	for name, r := range map[string]*aev1.RunResult{
		"error":          {Errors: []string{"judge down"}},
		"no result":      {},
		"missing metric": {TraceResults: []*aev1.TraceResult{{}}},
	} {
		c := newClient(t, &fakeEval{result: r}, http.NotFound)
		if _, err := c.Evaluate(context.Background(), nil, []byte("{}"), []string{"a"}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestHungAgentevalsTimesOut(t *testing.T) {
	c := newClient(t, &fakeEval{hang: true}, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) })
	c.checkTimeout, c.evalTimeout = 50*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Check(ctx, nil); status.Code(errors.Unwrap(err)) != codes.DeadlineExceeded {
		t.Errorf("check: err = %v", err)
	}
	if _, err := c.Evaluate(ctx, nil, []byte("{}"), nil); status.Code(errors.Unwrap(err)) != codes.DeadlineExceeded {
		t.Errorf("evaluate: err = %v", err)
	}
	if ctx.Err() != nil {
		t.Error("only the caller's deadline stopped it")
	}
}

func TestCheckTrace(t *testing.T) {
	span := func(id string) string {
		return `{"attributes":[{"key":"x","value":{"intValue":"1"}},{"key":"gen_ai.conversation.id","value":{"stringValue":"` + id + `"}}]}`
	}
	for _, tc := range []struct {
		name, spans string
		sent        int
		want        string
	}{
		{"complete", span("t-1") + "," + span("t-1"), 2, ""},
		{"span missing", span("t-1"), 2, "1 of the 2 spans"},
		{"foreign span", span("t-1") + "," + span("t-2"), 2, `"t-2"`},
		{"span without an ID", span("t-1") + ",{}", 2, `""`},
		{"agent does not count spans", span("t-1"), 0, "did not report"},
	} {
		err := CheckTrace([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[`+tc.spans+`]}]}]}`), "t-1", tc.sent)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestLive scores a session held by a real agentevals server:
// MIDRUN_LIVE=<rest url>,<grpc addr>,<session id>,<eval set file>
func TestLive(t *testing.T) {
	env := os.Getenv("MIDRUN_LIVE")
	if env == "" {
		t.Skip("MIDRUN_LIVE is not set")
	}
	p := strings.Split(env, ",")
	c := New(p[0], dial(t, p[1]))
	metrics := []string{"tool_trajectory_avg_score", "response_match_score"}
	if err := c.Check(context.Background(), metrics); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(context.Background(), []string{"no_such_metric"}); err == nil {
		t.Error("unknown metric was accepted")
	}
	trace, err := c.FetchTrace(context.Background(), p[2])
	if err != nil {
		t.Fatal(err)
	}
	set, err := os.ReadFile(p[3])
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Evaluate(context.Background(), trace, set, metrics)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.Score == nil || *m.Score != 1 || !m.Passed {
			t.Errorf("%+v, want a perfect score", m)
		}
	}
}
