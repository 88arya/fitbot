package eval

import (
	"strings"
	"testing"

	"github.com/88arya/fitbot/internal/sim"
)

// fixtures are the states a case's user starts in, as texts the scripted
// fake LLM answers with these calls, so the real handlers build the state.
// manual is the sim's user as it starts: setup done, setting their own goals
// with none tracked. setup is handled in seed: a new user who has had the
// intro.
var fixtures = map[string][]Turn{
	"manual": nil,
	"setup":  nil,
	"plan": {
		{Text: "I weigh 175", Reply: "Logged 175 lbs.", Calls: []Call{
			{Tool: "log_weight", Args: map[string]any{"weight": 175, "unit": nil, "date": nil}},
		}},
		{Text: "I'm 5'10, 30, male, and moderately active", Reply: "Got it.", Calls: []Call{
			{Tool: "set_profile", Args: map[string]any{"height_ft": 5, "height_in": 10, "age": 30, "sex": "male", "activity": "moderate"}},
		}},
		{Text: "I want to cut at a moderate pace", Reply: "You're on a moderate cut.", Calls: []Call{
			{Tool: "set_state", Args: map[string]any{"state": "cut", "tier": "moderate", "daily_calories": nil, "weekly_rate": nil, "rate_unit": nil}},
		}},
		{Text: "goal weight 165, 3L of water a day, and 8 hours of sleep", Reply: "Goals saved.", Calls: []Call{
			{Tool: "set_goals", Args: map[string]any{"goals": []any{
				map[string]any{"metric": "weight", "value": 165, "unit": "lbs"},
				map[string]any{"metric": "water", "value": 3, "unit": "l"},
				map[string]any{"metric": "sleep", "value": 8, "unit": "hours"},
			}}},
		}},
		{Text: "push monday, pull wednesday, legs friday, at 6pm", Reply: "Schedule saved.", Calls: []Call{
			{Tool: "set_schedule", Args: map[string]any{"kind": "weekly", "cycle_day_today": nil, "training_time": "18:00", "days": []any{
				map[string]any{"weekday": "mon", "sessions": []any{"push"}, "time": nil},
				map[string]any{"weekday": "wed", "sessions": []any{"pull"}, "time": nil},
				map[string]any{"weekday": "fri", "sessions": []any{"legs"}, "time": nil},
			}}},
		}},
		{Text: "5g of creatine every night", Reply: "Saved creatine.", Calls: []Call{
			{Tool: "set_supplement", Args: map[string]any{"action": "set", "name": "creatine", "dose": "5 g", "time": "night", "days": nil}},
		}},
		{Text: "save my usual breakfast as 450 cal and 30g protein", Reply: "Saved usual breakfast.", Calls: []Call{
			{Tool: "save_food", Args: map[string]any{"action": "set", "name": "usual breakfast", "calories": 450, "protein": 30,
				"carbs": nil, "fat": nil, "water": nil, "water_unit": nil}},
		}},
		{Text: "had 600 cal and 40g protein", Reply: "Logged.", Calls: []Call{
			{Tool: "log_intake", Args: map[string]any{"calories": 600, "protein": 40, "carbs": nil, "fat": nil, "water": nil,
				"water_unit": nil, "date": nil}},
		}},
	},
}

// seed builds a case's starting state on s: the fixture, then the case's
// earlier turns, each answered by the scripted fake LLM. Any scripted call
// that is refused, or a turn a fast path answers (leaving the script
// unused), fails the test, since the case would then start from the wrong
// state.
func seed(t *testing.T, s *sim.Sim, c Case) {
	t.Helper()
	turns, ok := fixtures[c.Fixture]
	if !ok {
		t.Fatalf("case %s: unknown fixture %q", c.ID, c.Fixture)
	}
	if c.Fixture == "setup" {
		s.ResetSetup()
		s.Text("hi") // the intro
	}
	now, err := c.Time()
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range append(append([]Turn(nil), turns...), c.Before...) {
		replay(t, s, turn, ResolveCalls(turn.Calls, now))
	}
}

// replay sends one scripted turn and checks every call was applied.
func replay(t *testing.T, s *sim.Sim, turn Turn, calls []Call) {
	t.Helper()
	var answers []string
	if len(calls) > 0 {
		var nameArgs []string
		for _, c := range calls {
			nameArgs = append(nameArgs, c.Tool, c.ArgsJSON())
		}
		answers = append(answers, sim.Call(nameArgs...))
	}
	s.Script(append(answers, sim.Say(turn.Reply))...)
	actions, llmCalls := maxID(t, s, "actions"), maxID(t, s, "llm_calls")
	s.Text(turn.Text)
	if maxID(t, s, "llm_calls") == llmCalls {
		t.Fatalf("turn %q was answered by a fast path, so its script went unused", turn.Text)
	}
	if len(calls) == 0 {
		return
	}
	reqs := s.Requests()
	for _, m := range reqs[len(reqs)-1] {
		if m.Role == "tool" && strings.HasPrefix(m.Content, "error") {
			t.Fatalf("turn %q: a scripted call was refused: %s", turn.Text, m.Content)
		}
	}
	if got := actionsAfter(t, s, actions); len(got) != len(calls) {
		t.Fatalf("turn %q: %d actions recorded for %d calls: %v", turn.Text, len(got), len(calls), got)
	}
}

// TestFixtures builds each fixture and checks a few of the rows it should
// leave; seed fails on any refused call.
func TestFixtures(t *testing.T) {
	for name := range fixtures {
		t.Run(name, func(t *testing.T) {
			c := Case{ID: "fixture-" + name, Fixture: name}
			now, _ := c.Time()
			s := sim.New(t, now)
			seed(t, s, c)
			switch name {
			case "plan":
				want := map[string]string{
					`SELECT state || ' ' || tier FROM body_states ORDER BY start_date DESC, id DESC LIMIT 1`: "cut moderate",
					`SELECT count(*) FROM schedule_days`:                                                     "3",
					`SELECT name FROM supplements`:                                                           "creatine",
					`SELECT name FROM saved_foods WHERE deleted_at IS NULL`:                                  "usual breakfast",
					`SELECT sum(amount) FROM intake_logs WHERE metric = 'calories'`:                          "600",
				}
				for q, w := range want {
					if got := strings.Join(s.Rows(q), ","); got != w {
						t.Errorf("%s = %q, want %q", q, got, w)
					}
				}
			case "setup":
				if got := s.Rows(`SELECT count(*) FROM users WHERE name IS NULL`); got[0] != "1" {
					t.Errorf("setup user named: %v", got)
				}
			}
		})
	}
}
