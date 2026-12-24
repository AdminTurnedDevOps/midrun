// Package agent talks to an agent that implements the midrun contract.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// ErrConflict means the agent's state does not fit the request. After a
// continue it means the copy did not come back with the save point in memory.
var ErrConflict = errors.New("agent refused the request")

// ErrNoAnswer means the agent was not answering when time ran out.
var ErrNoAnswer = errors.New("agent stopped answering")

// States an agent reports.
const (
	StateIdle      = "idle"
	StatePaused    = "paused"
	StateCompleted = "completed"
	StateFailed    = "failed"
)

type RunRequest struct {
	Input         string `json:"input"`
	StopAfterStep int    `json:"stopAfterStep"`
	SavepointID   string `json:"savepointId"`
}

type ContinueRequest struct {
	SavepointID  string `json:"savepointId"`
	TrialID      string `json:"trialId"`
	SystemPrompt string `json:"systemPrompt,omitempty"`
	Model        string `json:"model,omitempty"`
}

type Status struct {
	State       string `json:"state"`
	Step        int    `json:"step"`
	Spans       int    `json:"spans"` // ended since the last run or continue
	SavepointID string `json:"savepointId"`
	TrialID     string `json:"trialId"`
	Error       string `json:"error"`
}

type Client struct {
	BaseURL string
	HTTP    *http.Client
	Poll    time.Duration
}

func New(baseURL string) *Client {
	return &Client{BaseURL: baseURL, Poll: time.Second, HTTP: &http.Client{
		Timeout: 30 * time.Second,
		// An agent must not be able to send midrun to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) Run(ctx context.Context, req RunRequest) error {
	return c.do(ctx, http.MethodPost, "/midrun/v1/run", req, nil)
}

func (c *Client) Continue(ctx context.Context, req ContinueRequest) error {
	return c.do(ctx, http.MethodPost, "/midrun/v1/continue", req, nil)
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.do(ctx, http.MethodGet, "/midrun/v1/status", nil, &s)
	return s, err
}

// WaitFor polls until the agent reports one of states. A failed call says
// nothing about the agent, so it calls lost and keeps polling unless lost
// returns an error. Lost may be nil.
func (c *Client) WaitFor(ctx context.Context, lost func(context.Context) error, states ...string) (Status, error) {
	var last Status
	answering := false
	for {
		s, err := c.Status(ctx)
		if err == nil {
			last, answering = s, true
			if slices.Contains(states, s.State) {
				return s, nil
			}
		} else if ctx.Err() == nil { // a call cut off by ctx says nothing either
			answering = false
			if lost != nil {
				if lostErr := lost(ctx); lostErr != nil {
					return last, lostErr
				}
			}
		}
		select {
		case <-ctx.Done():
			if !answering {
				return last, fmt.Errorf("%w: %w", ErrNoAnswer, ctx.Err())
			}
			return last, fmt.Errorf("agent was still %s at step %d: %w", last.State, last.Step, ctx.Err())
		case <-time.After(c.Poll):
		}
	}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("calling agent: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("reading agent response: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrConflict, bytes.TrimSpace(data))
	case resp.StatusCode >= 300:
		return fmt.Errorf("agent returned %s for %s: %s", resp.Status, path, bytes.TrimSpace(data))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding agent response: %w", err)
	}
	return nil
}
