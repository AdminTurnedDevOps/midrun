// Package config loads and checks a midrun config file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"
)

// BaselineName is the variant every other variant is compared against.
const BaselineName = "baseline"

// Variant names become part of actor names, so they follow DNS label rules.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)

type Config struct {
	Agent        Agent         `yaml:"agent"`
	Savepoint    Savepoint     `yaml:"savepoint"`
	Trials       int           `yaml:"trials"`
	Parallelism  int           `yaml:"parallelism"`
	TrialTimeout time.Duration `yaml:"trialTimeout"`
	Variants     []Variant     `yaml:"variants"`
	Scoring      Scoring       `yaml:"scoring"`
}

type Agent struct {
	Atespace         string `yaml:"atespace"`
	Template         string `yaml:"template"`
	Port             int    `yaml:"port"`
	EgressPolicyFile string `yaml:"egressPolicyFile"`
}

type Savepoint struct {
	Input     string `yaml:"input"`
	AfterStep int    `yaml:"afterStep"`
}

type Variant struct {
	Name             string `yaml:"name"`
	SystemPromptFile string `yaml:"systemPromptFile"`
	Model            string `yaml:"model"`

	// SystemPrompt is the content of SystemPromptFile.
	SystemPrompt string `yaml:"-"`
}

type Scoring struct {
	EvalSet string   `yaml:"evalSet"`
	Metrics []string `yaml:"metrics"`

	// EvalSetJSON is the content of EvalSet.
	EvalSetJSON []byte `yaml:"-"`
}

// Load reads the config at path and the files it names. Relative paths in the
// config resolve from the config's own directory.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg := &Config{
		Agent:        Agent{Port: 8080},
		Parallelism:  1,
		TrialTimeout: 15 * time.Minute,
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := cfg.check(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	if err := cfg.readFiles(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) check() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.Agent.Atespace == "" {
		fail("agent.atespace is required")
	}
	if c.Agent.Template == "" {
		fail("agent.template is required")
	}
	if c.Agent.Port < 1 || c.Agent.Port > 65535 {
		fail("agent.port must be between 1 and 65535")
	}
	if c.Savepoint.Input == "" {
		fail("savepoint.input is required")
	}
	if c.Savepoint.AfterStep < 1 {
		fail("savepoint.afterStep must be at least 1")
	}
	if c.Trials < 1 {
		fail("trials must be at least 1")
	}
	if c.Parallelism < 1 {
		fail("parallelism must be at least 1")
	}
	if c.TrialTimeout <= 0 {
		fail("trialTimeout must be positive")
	}
	if c.Scoring.EvalSet == "" {
		fail("scoring.evalSet is required")
	}
	if len(c.Scoring.Metrics) == 0 {
		fail("scoring.metrics needs at least one metric")
	}

	seen := map[string]bool{}
	for _, v := range c.Variants {
		if !nameRE.MatchString(v.Name) {
			fail("variants: name %q must be 1 to 20 lowercase letters, digits or dashes", v.Name)
		}
		if seen[v.Name] {
			fail("variants: name %q is used twice", v.Name)
		}
		seen[v.Name] = true
		changes := v.SystemPromptFile != "" || v.Model != ""
		if v.Name == BaselineName && changes {
			fail("variants: %q must not change anything", BaselineName)
		}
	}
	if !seen[BaselineName] {
		fail("variants: %q is required", BaselineName)
	}
	return errors.Join(errs...)
}

func (c *Config) readFiles(dir string) error {
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	for i := range c.Variants {
		v := &c.Variants[i]
		if v.SystemPromptFile == "" {
			continue
		}
		data, err := os.ReadFile(resolve(v.SystemPromptFile))
		if err != nil {
			return fmt.Errorf("variants: %s: systemPromptFile: %w", v.Name, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return fmt.Errorf("variants: %s: systemPromptFile is empty", v.Name)
		}
		v.SystemPrompt = string(data)
	}
	if c.Agent.EgressPolicyFile != "" {
		c.Agent.EgressPolicyFile = resolve(c.Agent.EgressPolicyFile)
		if _, err := os.Stat(c.Agent.EgressPolicyFile); err != nil {
			return fmt.Errorf("agent.egressPolicyFile: %w", err)
		}
	}
	data, err := os.ReadFile(resolve(c.Scoring.EvalSet))
	if err != nil {
		return fmt.Errorf("scoring.evalSet: %w", err)
	}
	if !json.Valid(data) {
		return errors.New("scoring.evalSet is not valid JSON")
	}
	c.Scoring.EvalSetJSON = data
	return nil
}
