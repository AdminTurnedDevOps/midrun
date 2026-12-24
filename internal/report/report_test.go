package report

import (
	"strings"
	"testing"

	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
)

func scored(variant string, n int, v float64) Trial {
	return Trial{Variant: variant, Number: n, Outcome: Scored,
		Metrics: []score.Metric{{Name: "m", Score: &v, Passed: v >= 0.5}}}
}

func TestReport(t *testing.T) {
	cfg := &config.Config{
		Savepoint: config.Savepoint{AfterStep: 7},
		Variants:  []config.Variant{{Name: "terse"}, {Name: "baseline"}, {Name: "gone"}},
		Scoring:   config.Scoring{Metrics: []string{"m"}},
	}
	res := Summarize(cfg, "r1", []Trial{
		scored("baseline", 1, 0.5), scored("baseline", 2, 0),
		scored("terse", 1, 1), {Variant: "terse", Number: 2, Outcome: Failed, Reason: "timed out"},
		{Variant: "gone", Number: 1, Outcome: Invalid, Reason: "actor crashed"},
	})
	var b strings.Builder
	if err := res.Print(&b); err != nil {
		t.Fatal(err)
	}
	want := `run r1, saved after step 7

m
variant    valid   passed   mean   vs baseline   scores
terse      2/2     1        0.50   +0.25         1.00 0.00
baseline   2/2     1        0.25   -             0.50 0.00
gone       0/1     0        n/a    n/a           ` + `

failed: terse #2 (timed out)
invalid: gone #1 (actor crashed)
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	if res.ValidTrials() != 4 {
		t.Errorf("valid trials = %d", res.ValidTrials())
	}
	data, err := res.JSON()
	if err != nil || !strings.Contains(string(data), `"mean": null`) {
		t.Errorf("json = %s, %v", data, err)
	}
}
