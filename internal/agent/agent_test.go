package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.Poll = time.Millisecond
	return c
}

func TestContinueSendsOnlyWhatChanges(t *testing.T) {
	var got string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
		w.WriteHeader(http.StatusAccepted)
	})
	if err := c.Continue(context.Background(), ContinueRequest{SavepointID: "s", TrialID: "t"}); err != nil {
		t.Fatal(err)
	}
	if want := `POST /midrun/v1/continue {"savepointId":"s","trialId":"t"}`; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
	if err := c.Continue(context.Background(), ContinueRequest{SavepointID: "s", TrialID: "t", SystemPrompt: "p", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if want := `POST /midrun/v1/continue {"savepointId":"s","trialId":"t","systemPrompt":"p","model":"m"}`; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
}

func TestConflict(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"agent is idle"}`, http.StatusConflict)
	})
	err := c.Continue(context.Background(), ContinueRequest{})
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "agent is idle") {
		t.Errorf("err = %v", err)
	}
}

func TestWaitForSurvivesDroppedConnections(t *testing.T) {
	var calls atomic.Int32
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			panic(http.ErrAbortHandler)
		case 2:
			http.Error(w, "no route", http.StatusServiceUnavailable)
		case 3:
			_, _ = io.WriteString(w, `{"state":"running"}`)
		default:
			_, _ = io.WriteString(w, `{"state":"paused","step":2}`)
		}
	})
	s, err := c.WaitFor(context.Background(), nil, StatePaused)
	if err != nil || s.Step != 2 {
		t.Errorf("status = %+v, err = %v", s, err)
	}
}

func TestWaitForStopsAtDeadline(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"state":"running"}`) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.WaitFor(ctx, nil, StatePaused); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNoAnswer) {
		t.Errorf("err = %v", err)
	}
}

func TestWaitForStopsWhenTheActorIsLost(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusBadGateway) })
	crashed := errors.New("crashed")
	if _, err := c.WaitFor(context.Background(), func(context.Context) error { return crashed }, StatePaused); !errors.Is(err, crashed) {
		t.Errorf("err = %v", err)
	}
}

func TestWaitForDeadlineDuringACallIsNotSilence(t *testing.T) {
	var calls atomic.Int32
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{"state":"running","step":4}`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s, err := c.WaitFor(ctx, nil, StatePaused)
	if errors.Is(err, ErrNoAnswer) || !errors.Is(err, context.DeadlineExceeded) || s.Step != 4 {
		t.Errorf("status = %+v, err = %v", s, err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"state":"completed"}`)
	}))
	t.Cleanup(other.Close)
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("status: err = %v", err)
	}
	if err := c.Continue(context.Background(), ContinueRequest{SystemPrompt: "secret"}); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("continue: err = %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("followed %d redirects", n)
	}
}
