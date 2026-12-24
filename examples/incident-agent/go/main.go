// The incident agent from ../agent.py, in Go. The model is scripted, so it
// needs no API key and gives the same answer every time.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/AdminTurnedDevOps/midrun/pkg/midrunagent"
)

var facts = map[string]string{
	"get_status":  "checkout v2 is crash looping",
	"read_logs":   "panic: DB_URL is not set",
	"diff_config": "v2 removed DB_URL from the config",
}

// scriptedModel returns the next tool to call, or the final answer.
func scriptedModel(systemPrompt string, used []string) (tool, answer string) {
	plan, answer := []string{"get_status", "read_logs", "restart"}, "Restarted checkout."
	if strings.Contains(strings.ToLower(systemPrompt), "root cause") {
		plan = []string{"get_status", "read_logs", "diff_config", "rollback"}
		answer = "Rolled back checkout to v1. v2 removed DB_URL from the config."
	}
	for _, t := range plan {
		if !slices.Contains(used, t) {
			return t, ""
		}
	}
	return "", answer
}

// runTool keeps its effects inside this actor: a file stands in for the cluster.
func runTool(name string) (string, error) {
	if fact, ok := facts[name]; ok {
		return fact, nil
	}
	f, err := os.OpenFile("/tmp/actions.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("recording action: %w", err)
	}
	_, err = fmt.Fprintln(f, name)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return "ok", err
}

func loop(s *midrunagent.Session) (string, error) {
	tracer := otel.Tracer("incident-agent")
	var used []string
	for {
		ctx := s.Checkpoint()
		_, chat := tracer.Start(ctx, "chat "+s.Model())
		chat.SetAttributes(
			attribute.String("gen_ai.operation.name", "chat"),
			attribute.String("gen_ai.request.model", s.Model()),
		)
		tool, answer := scriptedModel(s.SystemPrompt(), used)
		chat.End()
		if tool == "" {
			return answer, nil
		}
		if err := execute(ctx, tool, len(used)+1); err != nil {
			return "", err
		}
		used = append(used, tool)
	}
}

func execute(ctx context.Context, tool string, call int) error {
	_, span := otel.Tracer("incident-agent").Start(ctx, "execute_tool "+tool)
	defer span.End()
	result, err := runTool(tool)
	if err != nil {
		return err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encoding result: %w", err)
	}
	span.SetAttributes(
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", tool),
		attribute.String("gen_ai.tool.call.id", fmt.Sprintf("call-%d", call)),
		attribute.String("gen_ai.tool.call.arguments", "{}"),
		attribute.String("gen_ai.tool.call.result", string(data)),
	)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := midrunagent.Serve(ctx, loop, midrunagent.Options{
		Name: "incident-agent", SystemPrompt: "You fix failed deploys. Be quick.", Model: "scripted",
	})
	if err != nil {
		log.Print(err)
	}
}
