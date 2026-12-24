// Package substrate drives Agent Substrate through the kubectl-ate CLI.
//
// Substrate's own Go connection and auth code is internal to its module.
package substrate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrNoCapacity means no eligible worker has room for the actor right now.
var ErrNoCapacity = errors.New("no worker has room")

// StateCrashed is the actor state Substrate reports after a crash.
const StateCrashed = "ACTOR_STATE_CRASHED"

const memoryFidelity = "SNAPSHOT_FIDELITY_MEMORY"

type Client struct {
	Bin       string // path to kubectl-ate
	Context   string // kubeconfig context, or empty for the current one
	TokenFile string // bearer token file, or empty for the shared identity
	Atespace  string
	Template  string

	Warn   func(msg string) // gets each kubectl-ate warning once; may be nil
	warned sync.Map
}

// CreateActor creates a suspended actor. An empty tag starts it fresh.
func (c *Client) CreateActor(ctx context.Context, name, tag string) error {
	args := []string{"create", "actor", name, "--template", c.Template}
	if tag != "" {
		args = append(args, "--tag", tag)
	}
	_, err := c.run(ctx, args...)
	return err
}

// ApplyEgressPolicy gives the actor its own copy of the policy in file.
func (c *Client) ApplyEgressPolicy(ctx context.Context, actor, file string) error {
	_, err := c.run(ctx, "create", "egress-policy", actor, "-f", file)
	return err
}

func (c *Client) ResumeActor(ctx context.Context, name string) error {
	_, err := c.run(ctx, "resume", "actor", name)
	return err
}

// SuspendActor returns once the snapshot is in object storage.
func (c *Client) SuspendActor(ctx context.Context, name string) error {
	_, err := c.run(ctx, "suspend", "actor", name, "--mode=sync")
	return err
}

func (c *Client) ActorState(ctx context.Context, name string) (string, error) {
	out, err := c.run(ctx, "get", "actor", name, "-o", "json")
	if err != nil {
		return "", err
	}
	var actor struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &actor); err != nil {
		return "", fmt.Errorf("decoding actor %s: %w", name, err)
	}
	return actor.Status.State, nil
}

// CreateTag tags the snapshot of a suspended actor. It fails if the snapshot
// has no process memory, because copies would then start over.
func (c *Client) CreateTag(ctx context.Context, tag, actor string) error {
	if _, err := c.run(ctx, "create", "tag", tag, "--actor", actor); err != nil {
		return err
	}
	out, err := c.run(ctx, "get", "tag", tag, "-o", "json")
	if err != nil {
		return err
	}
	var got struct {
		Status struct {
			Snapshot struct {
				Fidelity string `json:"fidelity"`
			} `json:"snapshot"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return fmt.Errorf("decoding tag %s: %w", tag, err)
	}
	if f := got.Status.Snapshot.Fidelity; f != memoryFidelity {
		return fmt.Errorf("tag %s holds %q, not process memory: set snapshotConfig.preferredFidelity to %s in template %s",
			tag, f, memoryFidelity, c.Template)
	}
	return nil
}

// DeleteActor deletes the actor. A missing actor is not an error.
func (c *Client) DeleteActor(ctx context.Context, name string) error {
	return c.delete(ctx, "actor", name)
}

// DeleteTag deletes the tag. A missing tag is not an error. Delete every actor
// created from it first.
func (c *Client) DeleteTag(ctx context.Context, name string) error {
	return c.delete(ctx, "tag", name)
}

func (c *Client) delete(ctx context.Context, kind, name string) error {
	_, err := c.run(ctx, "delete", kind, name)
	if err != nil && strings.Contains(err.Error(), "code = NotFound") {
		return nil
	}
	return err
}

// Proxy forwards a free local port to the actor until stop is called.
func (c *Client) Proxy(ctx context.Context, actor string, port int) (baseURL string, stop func(), err error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := c.command(ctx, "proxy", "actor", actor, ":"+strconv.Itoa(port))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return "", nil, fmt.Errorf("starting proxy: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, fmt.Errorf("starting proxy: %w", err)
	}

	// kubectl-ate prints "Proxying <local address> -> <actor>:<port>" once it listens.
	var seen strings.Builder
	lines := bufio.NewScanner(stderr)
	for lines.Scan() {
		line := lines.Text()
		if rest, ok := strings.CutPrefix(line, "Proxying "); ok {
			addr, _, _ := strings.Cut(rest, " ")
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = io.Copy(io.Discard, stderr)
				_ = cmd.Wait()
			}()
			return "http://" + addr, func() { cancel(); <-done }, nil
		}
		seen.WriteString(line + "\n")
	}
	cancel()
	_ = cmd.Wait()
	return "", nil, fmt.Errorf("proxy to actor %s did not start: %s", actor, clean(seen.String()))
}

func (c *Client) command(ctx context.Context, args ...string) *exec.Cmd {
	args = append(args, "-a", c.Atespace)
	if c.Context != "" {
		args = append(args, "--context", c.Context)
	}
	if c.TokenFile != "" {
		args = append(args, "--token-file", c.TokenFile)
	}
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := c.command(ctx, args...)
	// Ctrl-C reaches the whole process group and would kill a cleanup call.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	c.warn(stderr.String())
	if err == nil {
		return stdout.Bytes(), nil
	}
	what := "kubectl-ate " + strings.Join(args[:min(3, len(args))], " ")
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", what, ctx.Err())
	}
	msg := clean(stderr.String())
	if strings.Contains(msg, "code = ResourceExhausted") {
		return nil, fmt.Errorf("%s: %w: %s", what, ErrNoCapacity, msg)
	}
	return nil, fmt.Errorf("%s: %w: %s", what, err, msg)
}

// warn passes on warnings such as acting as the shared identity. kubectl-ate
// repeats them on every call, so each one is passed on once.
func (c *Client) warn(stderr string) {
	if c.Warn == nil {
		return
	}
	for _, line := range strings.Split(stderr, "\n") {
		if msg, ok := strings.CutPrefix(line, "Warning: "); ok {
			if _, seen := c.warned.LoadOrStore(msg, true); !seen {
				c.Warn(msg)
			}
		}
	}
}

// clean keeps the shared identity warning out of errors. warn reports it.
func clean(stderr string) string {
	var keep []string
	for _, line := range strings.Split(stderr, "\n") {
		if line != "" && !strings.HasPrefix(line, "Warning: no --token-file given") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "; ")
}
