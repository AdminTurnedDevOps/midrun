// Package report summarizes trials and prints the comparison.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
)

// Outcome says how a trial ended.
type Outcome string

const (
	Scored  Outcome = "scored"  // the agent finished and agentevals scored it
	Failed  Outcome = "failed"  // the agent failed or ran out of time, so it scores 0
	Invalid Outcome = "invalid" // the trial says nothing about the agent
)

type Trial struct {
	ID      string         `json:"id"`
	Variant string         `json:"variant"`
	Number  int            `json:"number"`
	Outcome Outcome        `json:"outcome"`
	Reason  string         `json:"reason,omitempty"`
	Metrics []score.Metric `json:"metrics,omitempty"`
}

type Summary struct {
	Variant string `json:"variant"`
	Metric  string `json:"metric"`
	Trials  int    `json:"trials"`
	Valid   int    `json:"valid"`
	Passed  int    `json:"passed"`
	// Mean and VsBaseline are null when there is no valid trial to average.
	Mean       *float64  `json:"mean"`
	VsBaseline *float64  `json:"vsBaseline"`
	Scores     []float64 `json:"scores"`
}

type Result struct {
	RunID     string    `json:"runId"`
	AfterStep int       `json:"afterStep"`
	Summaries []Summary `json:"summaries"`
	Trials    []Trial   `json:"trials"`
}

// Summarize groups trials by metric and variant, in config order.
func Summarize(cfg *config.Config, runID string, trials []Trial) *Result {
	res := &Result{RunID: runID, AfterStep: cfg.Savepoint.AfterStep, Trials: trials}
	for _, metric := range cfg.Scoring.Metrics {
		first := len(res.Summaries)
		for _, v := range cfg.Variants {
			res.Summaries = append(res.Summaries, summarize(v.Name, metric, trials))
		}
		rows := res.Summaries[first:]
		var base *float64
		for _, s := range rows {
			if s.Variant == config.BaselineName {
				base = s.Mean
			}
		}
		for i := range rows {
			if rows[i].Variant != config.BaselineName && rows[i].Mean != nil && base != nil {
				diff := *rows[i].Mean - *base
				rows[i].VsBaseline = &diff
			}
		}
	}
	return res
}

func summarize(variant, metric string, trials []Trial) Summary {
	s := Summary{Variant: variant, Metric: metric, Scores: []float64{}}
	sum := 0.0
	for _, t := range trials {
		if t.Variant != variant {
			continue
		}
		s.Trials++
		switch t.Outcome {
		case Failed:
			s.Valid++
			s.Scores = append(s.Scores, 0)
		case Scored:
			for _, m := range t.Metrics {
				if m.Name != metric || m.Score == nil {
					continue
				}
				s.Valid++
				s.Scores = append(s.Scores, *m.Score)
				sum += *m.Score
				if m.Passed {
					s.Passed++
				}
			}
		}
	}
	if s.Valid > 0 {
		mean := sum / float64(s.Valid)
		s.Mean = &mean
	}
	return s
}

// ValidTrials counts the trials that say something about the agent.
func (r *Result) ValidTrials() int {
	n := 0
	for _, t := range r.Trials {
		if t.Outcome != Invalid {
			n++
		}
	}
	return n
}

// Print writes the comparison tables.
func (r *Result) Print(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "run %s, saved after step %d\n", r.RunID, r.AfterStep)
	tw := tabwriter.NewWriter(&b, 0, 0, 3, ' ', 0)
	metric := ""
	for _, s := range r.Summaries {
		if s.Metric != metric {
			metric = s.Metric
			_, _ = fmt.Fprintf(tw, "\n%s\nvariant\tvalid\tpassed\tmean\tvs baseline\tscores\n", metric)
		}
		diff := "n/a"
		switch {
		case s.Variant == config.BaselineName:
			diff = "-"
		case s.VsBaseline != nil:
			diff = fmt.Sprintf("%+.2f", *s.VsBaseline)
		}
		mean := "n/a"
		if s.Mean != nil {
			mean = fmt.Sprintf("%.2f", *s.Mean)
		}
		scores := make([]string, len(s.Scores))
		for i, v := range s.Scores {
			scores[i] = fmt.Sprintf("%.2f", v)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d/%d\t%d\t%s\t%s\t%s\n",
			s.Variant, s.Valid, s.Trials, s.Passed, mean, diff, strings.Join(scores, " "))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	header := false
	for _, t := range r.Trials {
		if t.Outcome == Scored {
			continue
		}
		if !header {
			b.WriteString("\n")
			header = true
		}
		fmt.Fprintf(&b, "%s: %s #%d (%s)\n", t.Outcome, t.Variant, t.Number, t.Reason)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// JSON returns the result as indented JSON.
func (r *Result) JSON() ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding results: %w", err)
	}
	return append(data, '\n'), nil
}
