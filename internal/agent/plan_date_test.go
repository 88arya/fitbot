package agent_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/sim"
)

func dateCall(state, date string) string {
	return fmt.Sprintf(`{"state":%q,"tier":null,"daily_calories":null,"weekly_rate":null,"rate_unit":null,"by_date":%q}`, state, date)
}

func stateRows(s *sim.Sim) string {
	return fmt.Sprint(s.Rows(`SELECT state, tier, calorie_delta, start_date::text, coalesce(target_date::text, '-') FROM body_states
		WHERE tier <> 'manual' ORDER BY start_date`))
}

// TestPlanByDate takes "cut to 165 by Jan 20" through every refusal, the
// rate code works out, get_plan, a rerun, undo, and what keeps or clears
// the date afterward.
func TestPlanByDate(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	day := func(d int) time.Time { return time.Date(2026, 10, d, 12, 0, 0, 0, loc) }
	s := sim.New(t, day(13))

	// No weigh-in yet, and then no target either.
	one(t, s, "no target", "set_state", dateCall("cut", "2027-01-20"),
		"error: by_date needs a target weight; save it with set_goals first, in the same reply is fine")
	logged(t, s, "target", "set_goals", `{"goals":[{"metric":"weight","value":165,"unit":"lbs"}]}`)
	one(t, s, "no weigh-in", "set_state", dateCall("cut", "2027-01-20"),
		"error: by_date needs a weigh-in; ask what they weigh now and log it with log_weight first")
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	one(t, s, "moderate", "set_state", stateCall("cut", `"moderate"`), "Targets: 2,230 cal")

	// Wed Oct 14. Every refusal leaves the rows as they were.
	s.Set(day(14))
	states, goals, changes := stateRows(s), goalRows(s, "2026-10-14"), fmt.Sprint(s.Rows(`SELECT count(*) FROM target_changes`))
	for _, c := range []struct{ name, args, want string }{
		// 10 lbs is 35,000 cal; over 32 days that's 1,093.75 a day. At the
		// 810 limit it takes 44 days (43 is 34,830).
		{"too fast", dateCall("cut", "2026-11-15"), "error: reaching 165 lbs by Nov 15 takes 1,094 cal a day, but the most Fitbot will set " +
			"for you is 810 cal a day (it would take more than 30% of your 2,730 maintenance). At 810 cal a day they'd reach it around " +
			"Nov 27; ask if they want that date instead."},
		{"wrong way", dateCall("bulk", "2027-01-20"), "error: the 165 lbs target is below the 175 lbs average, so a bulk moves away from it; " +
			"ask whether they mean a cut or a different target"},
		{"with a tier", `{"state":"cut","tier":"moderate","daily_calories":null,"weekly_rate":null,"rate_unit":null,"by_date":"2027-01-20"}`,
			"error: give by_date, a tier, or a custom rate, not more than one"},
		{"with a rate", `{"state":"cut","tier":null,"daily_calories":400,"weekly_rate":null,"rate_unit":null,"by_date":"2027-01-20"}`,
			"error: give by_date, a tier, or a custom rate, not more than one"},
		{"maintain", dateCall("maintain", "2027-01-20"), "error: maintain has no rate"},
		// 730 days out crosses Feb 29, 2028.
		{"13 days", dateCall("cut", "2026-10-27"), "error: by_date must be from Oct 28 to Oct 13, 2028"},
		{"not a date", dateCall("cut", "January"), "error: by_date must be a date, YYYY-MM-DD"},
		// 35,000 cal over 730 days is 47.9 a day.
		{"too small", dateCall("cut", "2028-10-13"), "error: reaching 165 lbs by Oct 13, 2028 is only 48 cal a day, too little to plan; " +
			"suggest maintain or a sooner date"},
	} {
		if got := logged(t, s, c.name, "set_state", c.args); len(got) != 1 || got[0] != c.want {
			t.Errorf("%s: %q\nwant %q", c.name, got, c.want)
		}
	}
	if got := stateRows(s); got != states {
		t.Errorf("states after refusals = %s, want %s", got, states)
	}
	if got := goalRows(s, "2026-10-14"); got != goals {
		t.Errorf("goals after refusals = %s, want %s", got, goals)
	}
	if got := fmt.Sprint(s.Rows(`SELECT count(*) FROM target_changes`)); got != changes {
		t.Errorf("target changes after refusals = %s, want %s", got, changes)
	}

	// Oct 14 to Jan 20 is 98 days: 35,000 / 98 is 357.1 a day. 2,730 less
	// 357 is 2,373; protein 175 g and fat 61 g leave (2,373 - 700 - 549) / 4
	// = 281 g carbs.
	want := "saved, starting today: state custom cut, aiming for 165 lbs by Jan 20, 2027: 10 lbs to go from your 175 lbs average in " +
		"98 days, 357 cal a day. Calories are on goal at or under the goal. Targets: 2,373 cal, 175 g protein, 281 g carbs, 61 g fat. " +
		"Worked out from a BMR of 1,761 cal, times 1.55 for moderate activity, for 2,730 cal maintenance, less 357 for your custom cut: " +
		"losing about 0.7 lbs a week, 3.1 lbs a month. These are estimates; weekly reviews adjust them from your real trend."
	s.Script(sim.Call("set_state", dateCall("cut", "2027-01-20")), sim.Say("ok"))
	s.Text("cut to 165 by jan 20")
	first := lastResults(s)
	if len(first) != 1 || first[0] != want {
		t.Errorf("by date = %q\nwant %q", first, want)
	}
	wantStates := "[cut | moderate | -500 | 2026-10-13 | - cut | custom | -357 | 2026-10-14 | 2027-01-20]"
	if got := stateRows(s); got != wantStates {
		t.Errorf("states = %s", got)
	}
	if got := goalRows(s, "2026-10-14"); got != "[calories | 2373 carbs | 281 fat | 61 protein | 175 weight | 74843]" {
		t.Errorf("goals = %s", got)
	}
	// Running the text again replays it.
	s.Script(sim.Call("set_state", dateCall("cut", "2027-01-20")), sim.Say("ok"))
	s.Rerun()
	if got := lastResults(s); fmt.Sprint(got) != fmt.Sprint(first) {
		t.Errorf("rerun = %q", got)
	}
	if got := stateRows(s); got != wantStates {
		t.Errorf("states after rerun = %s", got)
	}
	one(t, s, "same", "set_state", dateCall("cut", "2027-01-20"), "the state is already custom cut, aiming for 165 lbs by Jan 20, 2027")

	// get_plan says what it aims for, and the planned rate gets there on
	// the day: 100 tenths at 357 cal a day is 98 days.
	one(t, s, "plan?", "get_plan", `{}`, "Plan: custom cut since Oct 14 (the cut began Oct 13), aiming for 165 lbs by Jan 20, 2027, -357 cal a day")
	one(t, s, "when?", "get_plan", `{}`, "at the planned -0.7 lbs a week, reached around Jan 20, 2027 (about 14 weeks), on time for the Jan 20, 2027 date")

	// undo puts back the moderate cut and its targets, with no date.
	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid setting the state to custom cut.") {
		t.Errorf("undo = %q", got)
	}
	if got := stateRows(s); got != "[cut | moderate | -500 | 2026-10-13 | -]" {
		t.Errorf("states after undo = %s", got)
	}
	if got := goalRows(s, "2026-10-14"); !strings.Contains(got, "calories | 2230") {
		t.Errorf("goals after undo = %s", got)
	}
	logged(t, s, "again", "set_state", dateCall("cut", "2027-01-20"))

	// Protein set by hand the next day keeps the date on the row it saves.
	s.Set(day(15))
	one(t, s, "protein", "set_goals", `{"goals":[{"metric":"protein","value":180,"unit":"g"}]}`, "Targets: 2,373 cal, 180 g protein")
	if got := s.Rows(`SELECT calorie_delta, target_date::text FROM body_states WHERE start_date = '2026-10-15'`); fmt.Sprint(got) != "[-357 | 2027-01-20]" {
		t.Errorf("protein row = %v", got)
	}
	// A new target weight keeps the date and says to plan again.
	one(t, s, "160", "set_goals", `{"goals":[{"metric":"weight","value":160,"unit":"lbs"}]}`, "saved, starting today: target weight: 160 lbs. "+
		"The custom cut was planned for 165 lbs by Jan 20, 2027; call set_state with by_date again to plan for the new target.")
	one(t, s, "plan?", "get_plan", `{}`, "aiming for 160 lbs by Jan 20, 2027")
	// The same target again says nothing more.
	one(t, s, "160", "set_goals", `{"goals":[{"metric":"weight","value":160,"unit":"lbs"}]}`, "saved, starting today: target weight: 160 lbs")
	if got := lastResults(s); strings.Contains(got[0], "planned") {
		t.Errorf("same target = %q", got)
	}

	// A calorie goal the user names is their own rate, so the date goes.
	s.Set(day(16))
	one(t, s, "2300", "set_goals", `{"goals":[{"metric":"calories","value":2300,"unit":null}]}`, "less 430 for your custom cut")
	if got := s.Rows(`SELECT calorie_delta, coalesce(target_date::text, '-') FROM body_states WHERE start_date = '2026-10-16'`); fmt.Sprint(got) != "[-430 | -]" {
		t.Errorf("calorie goal row = %v", got)
	}
	// So does a named pace. 15 lbs by Jan 20 from Oct 17 is 52,500 / 95.
	s.Set(day(17))
	one(t, s, "by date", "set_state", dateCall("cut", "2027-01-20"), "aiming for 160 lbs by Jan 20, 2027: 15 lbs to go from your 175 lbs average in 95 days, 553 cal a day")
	one(t, s, "moderate", "set_state", stateCall("cut", `"moderate"`), "state moderate cut.")
	if got := s.Rows(`SELECT tier, coalesce(target_date::text, '-') FROM body_states WHERE start_date = '2026-10-17'`); fmt.Sprint(got) != "[moderate | -]" {
		t.Errorf("moderate row = %v", got)
	}
}

// TestPlanByDateBulk checks a bulk to a date, and one too fast for the
// 1,000 cal cap.
func TestPlanByDateBulk(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	s := sim.New(t, time.Date(2026, 10, 14, 12, 0, 0, 0, loc))
	logged(t, s, "weighed", "log_weight", `{"weight":150,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "target", "set_goals", `{"goals":[{"metric":"weight","value":160,"unit":"lbs"}]}`)
	// 35,000 cal over 18 days is 1,944 a day; at 1,000 it takes 35 days.
	one(t, s, "too fast", "set_state", dateCall("bulk", "2026-11-01"), "error: reaching 160 lbs by Nov 1 takes 1,944 cal a day, but the most "+
		"Fitbot will set for you is 1,000 cal a day (7,000 cal a week is the most Fitbot will set). At 1,000 cal a day they'd reach it "+
		"around Nov 18; ask if they want that date instead.")
	if got := stateRows(s); got != "[]" {
		t.Errorf("states after refusal = %s", got)
	}
	one(t, s, "by date", "set_state", dateCall("bulk", "2027-01-20"), "saved, starting today: state custom bulk, aiming for 160 lbs by Jan 20, "+
		"2027: 10 lbs to go from your 150 lbs average in 98 days, 357 cal a day. Calories are on goal at or above the goal. Targets:")
	if got := stateRows(s); got != "[bulk | custom | 357 | 2026-10-14 | 2027-01-20]" {
		t.Errorf("states = %s", got)
	}
}

// TestPlanByDateSummary checks the weekly summary's outlook against the
// date: ahead of it, then past it without reaching the target.
func TestPlanByDateSummary(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "target", "set_goals", `{"goals":[{"metric":"weight","value":165,"unit":"lbs"}]}`)
	// Sep 7 to Dec 14 is 98 days, so 357 cal a day again.
	one(t, s, "by date", "set_state", dateCall("cut", "2026-12-14"), "357 cal a day")

	summary := func(monday time.Time) string {
		t.Helper()
		s.Set(time.Date(monday.Year(), monday.Month(), monday.Day(), 8, 0, 0, 0, loc))
		got, err := s.Agent.CheckinText(s.Ctx, s.UserID, time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, time.UTC), "weekly_summary", "")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	weekOf(t, s, week(1), 175, 0)
	weekOf(t, s, week(2), 173.5, 0)
	weekOf(t, s, week(3), 172, 0)
	// Sun Sep 27: 7 lbs to go. At 357 cal a day that's 68.6 days, Dec 5;
	// at the 1.5 lbs a week since Sep 13's 175, 32.7 days, Oct 30.
	if got := summary(week(4)); !strings.Contains(got, "\nAt your planned 0.7 lbs a week, you'd reach 165 lbs around Dec 5, 9 days before "+
		"your Dec 14 date; at your pace the last 2 weeks (1.5 lbs a week), around Oct 30, 45 days before your Dec 14 date.") {
		t.Errorf("ahead = %q", got)
	}

	// Sun Dec 20, past the date at 168: 3 lbs at 357 cal a day is 29.4
	// days, Jan 18; at 0.5 lbs a week since Dec 6's 169, 42 days, Jan 31.
	weekOf(t, s, week(13), 169, 0)
	weekOf(t, s, week(15), 168, 0)
	if got := summary(week(16)); !strings.Contains(got, "\nYour Dec 14 date for 165 lbs has passed. At your planned 0.7 lbs a week, you'd "+
		"reach 165 lbs around Jan 18, 2027; at your pace the last 2 weeks (0.5 lbs a week), around Jan 31, 2027.") {
		t.Errorf("passed = %q", got)
	}
	one(t, s, "plan?", "get_plan", `{}`, "the user aimed to reach it by Dec 14, which has passed; offer a new date (set_state by_date) or a pace")
}
