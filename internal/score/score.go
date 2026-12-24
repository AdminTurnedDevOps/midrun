// Package score reads finished traces from agentevals and scores them.
package score

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	aev1 "github.com/agentevals-dev/agentevals/gen/go/agentevals/api/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"
)

// ErrNoTrace means agentevals never held a finished session for the trial.
var ErrNoTrace = errors.New("no finished trace in agentevals")

// maxTrace is the largest trace document agentevals accepts.
const maxTrace = 10 << 20

type Metric struct {
	Name   string   `json:"name"`
	Score  *float64 `json:"score"`
	Passed bool     `json:"passed"`
	Error  string   `json:"error,omitempty"`
}

type Client struct {
	baseURL string
	http    *http.Client
	eval    aev1.EvaluationServiceClient
	poll    time.Duration

	checkTimeout time.Duration
	evalTimeout  time.Duration // for scoring one trial
}

// New returns a client for the agentevals REST API at baseURL and its gRPC API
// on conn.
func New(baseURL string, conn grpc.ClientConnInterface) *Client {
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 30 * time.Second},
		eval:    aev1.NewEvaluationServiceClient(conn),
		poll:    time.Second,

		checkTimeout: 30 * time.Second,
		evalTimeout:  5 * time.Minute,
	}
}

type session struct {
	SessionID  string `json:"sessionId"`
	IsComplete bool   `json:"isComplete"`
}

// Check reports whether both agentevals APIs answer and know the metrics.
func (c *Client) Check(ctx context.Context, metrics []string) error {
	ctx, cancel := context.WithTimeout(ctx, c.checkTimeout)
	defer cancel()
	if _, err := c.sessions(ctx); err != nil {
		return fmt.Errorf("agentevals REST API at %s: %w", c.baseURL, err)
	}
	resp, err := c.eval.ListMetrics(ctx, &aev1.ListMetricsRequest{})
	if err != nil {
		return fmt.Errorf("agentevals gRPC API: %w", err)
	}
	known := map[string]bool{}
	for _, m := range resp.GetMetrics() {
		known[m.GetName()] = m.GetWorking()
	}
	for _, m := range metrics {
		if !known[m] {
			return fmt.Errorf("agentevals cannot score traces with metric %q", m)
		}
	}
	return nil
}

// FetchTrace waits for the trial's session to finish and returns it as OTLP
// JSON. When ctx ends first it returns ErrNoTrace.
func (c *Client) FetchTrace(ctx context.Context, trialID string) ([]byte, error) {
	var lastErr error
	for {
		sessions, err := c.sessions(ctx)
		if err != nil && ctx.Err() == nil {
			lastErr = err
		}
		for _, s := range sessions {
			if s.SessionID == trialID && s.IsComplete {
				return c.get(ctx, "/api/streaming/sessions/"+url.PathEscape(trialID)+"/otlp")
			}
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("%w: trial %s", ErrNoTrace, trialID), lastErr)
		case <-time.After(c.poll):
		}
	}
}

func (c *Client) sessions(ctx context.Context) ([]session, error) {
	data, err := c.get(ctx, "/api/streaming/sessions")
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []session `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("decoding sessions: %w", err)
	}
	return body.Data, nil
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTrace+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned %s", path, resp.Status)
	}
	if len(data) > maxTrace {
		return nil, fmt.Errorf("GET %s returned more than the %d bytes agentevals can score", path, maxTrace)
	}
	return data, nil
}

// CheckTrace returns an error unless the OTLP JSON trace holds every span the
// agent sent for the trial and nothing else. agentevals scores a partial or
// mixed trace without complaint.
func CheckTrace(trace []byte, trialID string, sent int) error {
	if sent < 1 {
		return errors.New("agent did not report how many spans it sent")
	}
	var doc struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							StringValue string `json:"stringValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(trace, &doc); err != nil {
		return fmt.Errorf("decoding trace: %w", err)
	}
	got := 0
	for _, r := range doc.ResourceSpans {
		for _, s := range r.ScopeSpans {
			for _, span := range s.Spans {
				id := ""
				for _, a := range span.Attributes {
					if a.Key == "gen_ai.conversation.id" {
						id = a.Value.StringValue
					}
				}
				if id != trialID {
					return fmt.Errorf("trace holds a span of conversation %q: copies must reseed random number generators on continue", id)
				}
				got++
			}
		}
	}
	if got < sent {
		return fmt.Errorf("only %d of the %d spans the agent sent arrived", got, sent)
	}
	return nil
}

// Evaluate scores one trace against the eval set.
func (c *Client) Evaluate(ctx context.Context, trace, evalSet []byte, metrics []string) ([]Metric, error) {
	ctx, cancel := context.WithTimeout(ctx, c.evalTimeout)
	defer cancel()
	set := &structpb.Struct{}
	if err := set.UnmarshalJSON(evalSet); err != nil {
		return nil, fmt.Errorf("decoding eval set: %w", err)
	}
	evaluators := make([]*aev1.Evaluator, len(metrics))
	for i, m := range metrics {
		evaluators[i] = &aev1.Evaluator{Kind: &aev1.Evaluator_Builtin{Builtin: &aev1.BuiltinEvaluator{Name: m}}}
	}
	groupBy := aev1.GroupBy_GROUP_BY_CONVERSATION
	stream, err := c.eval.EvaluateTraces(ctx, &aev1.EvaluateTracesRequest{
		Traces: &aev1.TraceInput{Documents: []*aev1.TraceDocument{{
			Content: trace, Format: aev1.TraceFormat_TRACE_FORMAT_OTLP_JSON, Name: "trial.json",
		}}},
		EvalSet: &aev1.EvaluateTracesRequest_AdkEvalSet{AdkEvalSet: set},
		Params:  &aev1.EvalParams{Evaluators: evaluators, GroupBy: groupBy},
	})
	if err != nil {
		return nil, fmt.Errorf("evaluating trace: %w", err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return nil, fmt.Errorf("evaluating trace: %w", err)
		}
		if done := msg.GetDone(); done != nil {
			return results(done, metrics)
		}
	}
}

func results(run *aev1.RunResult, metrics []string) ([]Metric, error) {
	if errs := run.GetErrors(); len(errs) > 0 {
		return nil, fmt.Errorf("agentevals: %v", errs)
	}
	if n := len(run.GetTraceResults()); n != 1 {
		return nil, fmt.Errorf("agentevals returned %d results for one trial", n)
	}
	byName := map[string]*aev1.MetricResult{}
	for _, m := range run.GetTraceResults()[0].GetMetricResults() {
		byName[m.GetMetricName()] = m
	}
	out := make([]Metric, 0, len(metrics))
	for _, name := range metrics {
		m, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("agentevals returned no result for metric %q", name)
		}
		out = append(out, Metric{
			Name:   name,
			Score:  m.Score,
			Passed: m.GetEvalStatus() == aev1.EvalStatus_EVAL_STATUS_PASSED,
			Error:  m.GetError(),
		})
	}
	return out, nil
}
