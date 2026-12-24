package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

const example = "../../examples/incident-agent/midrun.yaml"

func execute(args ...string) (string, error) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestCommands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		out     string
		wantErr string
	}{
		{"example config is valid", []string{"validate", "-f", example}, "is valid: 3 variants, 3 trials each", ""},
		{"long file flag", []string{"validate", "--file", example}, "is valid", ""},
		{"help lists commands", []string{"--help"}, "validate", ""},
		{"run help lists flags", []string{"run", "--help"}, "--agentevals-url", ""},
		{"validate needs a file", []string{"validate"}, "", `"file" not set`},
		{"run needs a file", []string{"run"}, "", `"file" not set`},
		{"missing config", []string{"validate", "-f", "nope.yaml"}, "", "nope.yaml"},
		{"unknown command", []string{"rnu"}, "", `unknown command "rnu"`},
		{"stray argument", []string{"validate", "-f", example, "extra"}, "", "extra"},
		{"no kubectl-ate", []string{"run", "-f", example, "--kubectl-ate", "no-such-binary"}, "", "finding kubectl-ate"},
		{"agentevals down", []string{"run", "-f", example, "--kubectl-ate", "true", "--agentevals-url", "http://127.0.0.1:1"}, "", "agentevals REST API"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := execute(tc.args...)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
			if !strings.Contains(out, tc.out) {
				t.Errorf("output %q does not contain %q", out, tc.out)
			}
		})
	}
}
