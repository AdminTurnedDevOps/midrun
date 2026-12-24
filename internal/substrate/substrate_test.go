package substrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fake writes a kubectl-ate stand-in that logs its arguments, then runs body.
func fake(t *testing.T, body string) (*Client, func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n" + body + "\n"
	bin := filepath.Join(dir, "kubectl-ate")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Client{Bin: bin, Atespace: "evals", Template: "tmpl"}, func() string {
		b, _ := os.ReadFile(log)
		return strings.TrimSpace(string(b))
	}
}

func TestArguments(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		want string
		call func(*Client) error
	}{
		{"create actor a1 --template tmpl -a evals", func(c *Client) error { return c.CreateActor(ctx, "a1", "") }},
		{"create actor a1 --template tmpl --tag t1 -a evals", func(c *Client) error { return c.CreateActor(ctx, "a1", "t1") }},
		{"create egress-policy a1 -f p.yaml -a evals", func(c *Client) error { return c.ApplyEgressPolicy(ctx, "a1", "p.yaml") }},
		{"resume actor a1 -a evals", func(c *Client) error { return c.ResumeActor(ctx, "a1") }},
		{"suspend actor a1 --mode=sync -a evals", func(c *Client) error { return c.SuspendActor(ctx, "a1") }},
		{"delete actor a1 -a evals", func(c *Client) error { return c.DeleteActor(ctx, "a1") }},
		{"delete tag t1 -a evals", func(c *Client) error { return c.DeleteTag(ctx, "t1") }},
		{"resume actor a1 -a evals --context kind-x --token-file tok", func(c *Client) error {
			c.Context, c.TokenFile = "kind-x", "tok"
			return c.ResumeActor(ctx, "a1")
		}},
	} {
		c, calls := fake(t, "")
		if err := tc.call(c); err != nil {
			t.Fatal(err)
		}
		if got := calls(); got != tc.want {
			t.Errorf("ran %q, want %q", got, tc.want)
		}
	}
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	c, _ := fake(t, `echo "Warning: no --token-file given; shared" >&2; echo "Error: rpc error: code = ResourceExhausted desc = full" >&2; exit 1`)
	err := c.ResumeActor(ctx, "a1")
	if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "desc = full") || strings.Contains(err.Error(), "token-file") {
		t.Errorf("err = %v", err)
	}
	c, _ = fake(t, `echo "Error: rpc error: code = NotFound desc = gone" >&2; exit 1`)
	if err := c.DeleteActor(ctx, "a1"); err != nil {
		t.Errorf("deleting a missing actor: %v", err)
	}
	if err := c.ResumeActor(ctx, "a1"); err == nil || errors.Is(err, ErrNoCapacity) {
		t.Errorf("err = %v", err)
	}
}

func TestActorState(t *testing.T) {
	c, _ := fake(t, `echo '{"status":{"state":"ACTOR_STATE_CRASHED"}}'`)
	if s, err := c.ActorState(context.Background(), "a1"); err != nil || s != StateCrashed {
		t.Errorf("state = %q, %v", s, err)
	}
}

func TestCreateTagNeedsMemory(t *testing.T) {
	c, _ := fake(t, `echo '{"status":{"snapshot":{"fidelity":"SNAPSHOT_FIDELITY_MEMORY"}}}'`)
	if err := c.CreateTag(context.Background(), "t1", "a1"); err != nil {
		t.Error(err)
	}
	c, _ = fake(t, `echo '{"status":{"snapshot":{"fidelity":"SNAPSHOT_FIDELITY_ROOTFS"}}}'`)
	if err := c.CreateTag(context.Background(), "t1", "a1"); err == nil || !strings.Contains(err.Error(), "preferredFidelity") {
		t.Errorf("err = %v", err)
	}
}

func TestProxy(t *testing.T) {
	c, calls := fake(t, `echo "Warning: x" >&2; echo "Proxying 127.0.0.1:4567 -> evals/a1:8080" >&2; exec sleep 60`)
	url, stop, err := c.Proxy(context.Background(), "a1", 8080)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	stop()
	if time.Since(start) > 4*time.Second {
		t.Error("stop did not kill the proxy")
	}
	if url != "http://127.0.0.1:4567" || calls() != "proxy actor a1 :8080 -a evals" {
		t.Errorf("url %q, ran %q", url, calls())
	}
	c, _ = fake(t, `echo "Error: router refused" >&2; exit 1`)
	if _, _, err := c.Proxy(context.Background(), "a1", 8080); err == nil || !strings.Contains(err.Error(), "router refused") {
		t.Errorf("err = %v", err)
	}
}

// A terminal sends Ctrl-C to midrun's whole process group. A delete that is
// already running must finish.
func TestCommandsLeaveTheProcessGroup(t *testing.T) {
	c, _ := fake(t, `ps -o pgid= -p $$`)
	out, err := c.run(context.Background(), "delete", "actor", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got == "" || got == strconv.Itoa(syscall.Getpgrp()) {
		t.Errorf("child process group = %q, same as midrun", got)
	}
}

func TestWarningsAreShownOnce(t *testing.T) {
	c, _ := fake(t, `echo "Warning: no --token-file given; shared" >&2; echo "other output" >&2`)
	var got []string
	c.Warn = func(msg string) { got = append(got, msg) }
	for range 3 {
		if err := c.ResumeActor(context.Background(), "a1"); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0] != "no --token-file given; shared" {
		t.Errorf("warnings = %q", got)
	}
}
