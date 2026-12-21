package work

import (
	"strings"
	"testing"
	"time"

	"nightbot/internal/config"
	"nightbot/internal/model"
)

func TestBudgetAsk_NamesTheMinutesAndTheTurnsOnlyWhereTheCLICountsThem(t *testing.T) {
	capped := &Worker{Runner: &model.Runner{CLI: config.CLI{Argv: []string{"claude", "--max-turns", "{max_turns}"}}}}
	if got := capped.budgetAsk(120*time.Minute, 300, false); !strings.Contains(got, "This call has up to 120 minutes and 300 turns (its own limit).") {
		t.Errorf("a turn-capped CLI: %q", got)
	}
	plain := &Worker{Runner: &model.Runner{CLI: config.CLI{Argv: []string{"gemini", "--model", "{model}"}}}}
	if got := plain.budgetAsk(40*time.Minute, 300, true); !strings.Contains(got, "This call has up to 40 minutes (what is left of this job's time budget).") {
		t.Errorf("a CLI that counts no turns, bound by the job: %q", got)
	}
	if got := plain.budgetAsk(20*time.Second, 0, true); !strings.Contains(got, "up to 1 minutes") {
		t.Errorf("under a minute rounds up to one: %q", got)
	}
}
