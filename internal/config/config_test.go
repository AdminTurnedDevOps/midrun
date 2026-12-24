package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const valid = `
agent: {atespace: evals, template: my-agent, egressPolicyFile: egress.yaml}
savepoint: {input: "fix it", afterStep: 7}
trials: 5
trialTimeout: 2m
variants:
- name: baseline
- name: terse
  systemPromptFile: terse.md
- name: other-model
  model: model-b
scoring: {evalSet: evalset.json, metrics: [tool_trajectory_avg_score]}
`

func write(t *testing.T, cfg string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"midrun.yaml": cfg, "terse.md": "Be terse.", "empty.md": " \n",
		"egress.yaml": "rules: []", "evalset.json": `{"eval_set_id":"x"}`, "bad.json": "{",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "midrun.yaml")
}

func TestLoad(t *testing.T) {
	path := write(t, valid)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.Port != 8080 || cfg.Parallelism != 1 || cfg.TrialTimeout != 2*time.Minute {
		t.Errorf("defaults or timeout wrong: %+v", cfg)
	}
	if cfg.Variants[1].SystemPrompt != "Be terse." {
		t.Errorf("prompt = %q", cfg.Variants[1].SystemPrompt)
	}
	if want := filepath.Join(filepath.Dir(path), "egress.yaml"); cfg.Agent.EgressPolicyFile != want {
		t.Errorf("egress policy path = %q, want %q", cfg.Agent.EgressPolicyFile, want)
	}
	if len(cfg.Scoring.EvalSetJSON) == 0 {
		t.Error("eval set was not read")
	}
}

func TestLoadRejects(t *testing.T) {
	for _, tc := range []struct{ name, old, new, want string }{
		{"no baseline", "name: baseline", "name: other", `"baseline" is required`},
		{"baseline changes something", "name: baseline", "name: baseline\n  model: m", "must not change anything"},
		{"duplicate variant", "name: other-model", "name: terse", "used twice"},
		{"bad variant name", "name: other-model", "name: Other_Model", "lowercase"},
		{"step zero", "afterStep: 7", "afterStep: 0", "savepoint.afterStep"},
		{"no trials", "trials: 5", "trials: 0", "trials must"},
		{"unknown key", "trials: 5", "trials: 5\ntrails: 5", "trails"},
		{"missing prompt", "terse.md", "nope.md", "systemPromptFile"},
		{"empty prompt", "terse.md", "empty.md", "is empty"},
		{"missing policy", "egress.yaml", "nope.yaml", "agent.egressPolicyFile"},
		{"missing eval set", "evalset.json", "nope.json", "scoring.evalSet"},
		{"broken eval set", "evalset.json", "bad.json", "not valid JSON"},
		{"no metrics", "[tool_trajectory_avg_score]", "[]", "scoring.metrics"},
		{"no input", `"fix it"`, `""`, "savepoint.input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, strings.Replace(valid, tc.old, tc.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
