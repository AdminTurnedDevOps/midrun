// Package midrunagent lets midrun pause a Go agent at a step and continue
// copies of it.
//
// Call Checkpoint before every model call and hand the loop to Serve:
//
//	func loop(s *midrunagent.Session) (string, error) {
//		for {
//			ctx := s.Checkpoint()
//			reply, err := callModel(ctx, s.Model(), s.SystemPrompt(), messages)
//			...
//		}
//	}
//
// Read SystemPrompt and Model on every step. They change when midrun continues
// a copy. Use the context from the latest Checkpoint for everything in the
// step, or its spans land in the wrong trace.
package midrunagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const flushTimeout = 30 * time.Second

const conversationKey = attribute.Key("gen_ai.conversation.id")

// Loop is the agent. It returns the final answer.
type Loop func(s *Session) (string, error)

type Options struct {
	Name         string // agent name in traces
	SystemPrompt string
	Model        string
	Addr         string                // listen address, ":8080" if empty
	Exporter     sdktrace.SpanExporter // OTLP over HTTP, set by the OTEL_* variables, if nil
}

// Session is what the agent loop sees.
type Session struct {
	base     context.Context
	name     string
	provider *sdktrace.TracerProvider
	spans    *conversation

	ctx  context.Context // carries the current turn's span
	turn trace.Span

	mu          sync.Mutex
	input       string
	prompt      string
	model       string
	state       string
	step        int
	checkpoints int
	stopAfter   int
	savepointID string
	trialID     string
	err         string
	resumed     chan struct{}
}

// Input returns the task midrun gave the agent.
func (s *Session) Input() string { return s.get(&s.input) }

// SystemPrompt returns the prompt to use for this step.
func (s *Session) SystemPrompt() string { return s.get(&s.prompt) }

// Model returns the model to use for this step.
func (s *Session) Model() string { return s.get(&s.model) }

func (s *Session) get(field *string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *field
}

// Checkpoint marks the start of a step and returns the context to use for it.
// At the save point it blocks until midrun continues. Call it from the
// goroutine that runs the loop, with no request in flight. The context is
// canceled when the server shuts down.
func (s *Session) Checkpoint() context.Context {
	s.mu.Lock()
	s.step = s.checkpoints
	s.checkpoints++
	pause := s.trialID == "" && s.step == s.stopAfter
	s.mu.Unlock()
	if !pause {
		return s.ctx
	}
	s.endTurn()
	s.set("paused", "")
	select {
	case <-s.resumed:
	case <-s.base.Done():
	}
	s.startTurn()
	return s.ctx
}

func (s *Session) set(state, err string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.err = state, err
}

func (s *Session) work(loop Loop) {
	s.startTurn()
	answer, err := call(loop, s)
	state, msg := "completed", ""
	if err != nil {
		state, msg = "failed", err.Error()
		s.turn.SetAttributes(attribute.String("error.type", fmt.Sprintf("%T", err)))
		s.turn.SetStatus(codes.Error, msg)
	} else {
		s.turn.SetAttributes(message("gen_ai.output.messages", "assistant", answer))
	}
	s.endTurn()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.step, s.state, s.err = s.checkpoints, state, msg
}

// call turns a panic in the loop into an error, so midrun sees a failed agent
// and not a lost one.
func call(loop Loop, s *Session) (answer string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("agent panicked: %v", r)
		}
	}()
	return loop(s)
}

// startTurn opens a new trace that is linked to nothing.
func (s *Session) startTurn() {
	s.ctx, s.turn = s.provider.Tracer("midrunagent").Start(s.base, "invoke_agent "+s.name,
		trace.WithNewRoot(),
		trace.WithAttributes(
			attribute.String("gen_ai.operation.name", "invoke_agent"),
			attribute.String("gen_ai.agent.name", s.name),
			message("gen_ai.input.messages", "user", s.Input()),
		))
}

func (s *Session) endTurn() {
	s.turn.End()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.base), flushTimeout)
	defer cancel()
	if err := s.provider.ForceFlush(ctx); err != nil {
		slog.Warn("could not flush traces", "error", err)
	}
}

func message(key, role, text string) attribute.KeyValue {
	type part struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	type msg struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	data, _ := json.Marshal([]msg{{role, []part{{"text", text}}}}) // strings always encode
	return attribute.String(key, string(data))
}

// conversation stamps every span with the current trial, so agentevals can
// tell copies apart. It also counts them: midrun compares the count with the
// trace that arrived to notice a lost export.
type conversation struct {
	mu    sync.Mutex
	id    string
	ended int
}

func (c *conversation) reset(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id, c.ended = id, 0
}

func (c *conversation) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}

func (c *conversation) OnStart(_ context.Context, span sdktrace.ReadWriteSpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != "" {
		span.SetAttributes(conversationKey.String(c.id))
	}
}

func (c *conversation) OnEnd(span sdktrace.ReadOnlySpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range span.Attributes() {
		if a.Key == conversationKey && a.Value.AsString() == c.id {
			c.ended++
			return
		}
	}
}

func (c *conversation) Shutdown(context.Context) error   { return nil }
func (c *conversation) ForceFlush(context.Context) error { return nil }

// osRandomIDs draws IDs from the operating system. The SDK's default uses
// math/rand/v2, whose state is part of the snapshot and cannot be reseeded, so
// copies would send identical trace IDs.
type osRandomIDs struct{}

func (g osRandomIDs) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	var id trace.TraceID
	for !id.IsValid() {
		_, _ = rand.Read(id[:]) // never returns an error since Go 1.24
	}
	return id, g.NewSpanID(ctx, id)
}

func (osRandomIDs) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	var id trace.SpanID
	for !id.IsValid() {
		_, _ = rand.Read(id[:])
	}
	return id
}

type status struct {
	State       string `json:"state"`
	Step        int    `json:"step"`
	Spans       int    `json:"spans"`
	SavepointID string `json:"savepointId"`
	TrialID     string `json:"trialId"`
	Error       string `json:"error"`
}

func (s *Session) status() status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return status{s.state, s.step, s.spans.count(), s.savepointID, s.trialID, s.err}
}

// Serve serves the midrun contract for loop until ctx ends. It sets the global
// OpenTelemetry tracer provider. Do not replace it, or midrun rejects the
// agent's traces.
func Serve(ctx context.Context, loop Loop, opts Options) error {
	h, shutdown, err := newHandler(ctx, loop, opts)
	if err != nil {
		return err
	}
	defer shutdown()
	addr := opts.Addr
	if addr == "" {
		addr = ":8080"
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err := srv.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serving the midrun contract: %w", err)
	}
	return nil
}

func newHandler(ctx context.Context, loop Loop, opts Options) (http.Handler, func(), error) {
	if opts.Name == "" {
		return nil, nil, errors.New("midrunagent: Options.Name is required")
	}
	exp := opts.Exporter
	if exp == nil {
		var err error
		if exp, err = otlptracehttp.New(ctx); err != nil {
			return nil, nil, fmt.Errorf("creating trace exporter: %w", err)
		}
	}
	spans := &conversation{}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithIDGenerator(osRandomIDs{}),
		sdktrace.WithSampler(sdktrace.AlwaysSample()), // agentevals needs whole traces
		sdktrace.WithSpanProcessor(spans),
		sdktrace.WithBatcher(exp),
	)
	otel.SetTracerProvider(provider)
	s := &Session{
		base: ctx, name: opts.Name, provider: provider, spans: spans,
		prompt: opts.SystemPrompt, model: opts.Model, state: "idle", resumed: make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, map[string]bool{"ok": true}) })
	mux.HandleFunc("GET /midrun/v1/status", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, s.status()) })
	mux.HandleFunc("POST /midrun/v1/run", func(w http.ResponseWriter, r *http.Request) { handle(w, r, s, s.run(loop)) })
	mux.HandleFunc("POST /midrun/v1/continue", func(w http.ResponseWriter, r *http.Request) { handle(w, r, s, s.resume) })
	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
		defer cancel()
		_ = provider.Shutdown(ctx)
	}
	return mux, shutdown, nil
}

type runRequest struct {
	Input         string `json:"input"`
	StopAfterStep int    `json:"stopAfterStep"`
	SavepointID   string `json:"savepointId"`
}

type continueRequest struct {
	SavepointID  string  `json:"savepointId"`
	TrialID      string  `json:"trialId"`
	SystemPrompt *string `json:"systemPrompt"`
	Model        *string `json:"model"`
}

// conflict means the request does not fit the agent's current state.
type conflict string

func (c conflict) Error() string { return string(c) }

func (s *Session) run(loop Loop) func(runRequest) error {
	return func(req runRequest) error {
		if req.Input == "" || req.SavepointID == "" || req.StopAfterStep < 1 {
			return errors.New("input, savepointId and a stopAfterStep of at least 1 are required")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.state != "idle" {
			return conflict("agent is " + s.state + ", not idle")
		}
		s.input, s.stopAfter, s.savepointID, s.state = req.Input, req.StopAfterStep, req.SavepointID, "running"
		s.spans.reset(req.SavepointID)
		go s.work(loop)
		return nil
	}
}

func (s *Session) resume(req continueRequest) error {
	if req.SavepointID == "" || req.TrialID == "" {
		return errors.New("savepointId and trialId are required")
	}
	if req.SystemPrompt != nil && *req.SystemPrompt == "" || req.Model != nil && *req.Model == "" {
		return errors.New("systemPrompt and model must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "paused" || s.savepointID != req.SavepointID {
		return conflict(fmt.Sprintf("agent is %s and does not hold save point %q", s.state, req.SavepointID))
	}
	if req.SystemPrompt != nil {
		s.prompt = *req.SystemPrompt
	}
	if req.Model != nil {
		s.model = *req.Model
	}
	s.trialID, s.state = req.TrialID, "running"
	s.spans.reset(req.TrialID)
	close(s.resumed)
	return nil
}

func handle[T any](w http.ResponseWriter, r *http.Request, s *Session, do func(T) error) {
	var req T
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20))
	dec.DisallowUnknownFields() // ignoring a field would run the wrong variant
	err := dec.Decode(&req)
	if err == nil {
		err = do(req)
	}
	var c conflict
	switch {
	case errors.As(err, &c):
		reply(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		reply(w, http.StatusAccepted, s.status())
	}
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body) // the client is gone if this fails
}
