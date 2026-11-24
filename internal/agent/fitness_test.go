package agent_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/sim"
)

func stateCall(state, tier string) string {
	return fmt.Sprintf(`{"state":%q,"tier":%s,"daily_calories":null,"weekly_rate":null,"rate_unit":null}`, state, tier)
}

const stats175 = `{"height_cm":178,"age":30,"sex":"male","activity":"moderate"}`

func one(t *testing.T, s *sim.Sim, body, tool, args, want string) {
	t.Helper()
	if got := logged(t, s, body, tool, args); len(got) != 1 || !strings.Contains(got[0], want) {
		t.Errorf("%s: results %q, want %q", body, got, want)
	}
}

func goalRows(s *sim.Sim, day string) string {
	return fmt.Sprint(s.Rows(`SELECT metric, value FROM (SELECT DISTINCT ON (metric) metric, value FROM goals WHERE start_date <= $1::date
		ORDER BY metric, start_date DESC) g WHERE value IS NOT NULL ORDER BY metric`, day))
}

// planned sets the 175 lbs user up on a plan.
func planned(t *testing.T, s *sim.Sim, tier string) {
	t.Helper()
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "cut", "set_state", stateCall("cut", tier))
}

// TestPlanTargets takes targets through every way they change: stats arriving
// in any order, each kind of rate, a state change, hand-set goals, a stat
// that makes the rate unsafe, and undo. Logs stay through all of it.
func TestPlanTargets(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	day := func(d int) time.Time { return time.Date(2026, 10, d, 12, 0, 0, 0, loc) }
	s := sim.New(t, day(5))

	// The state comes first; the targets wait for the last stat.
	one(t, s, "cut", "set_state", stateCall("cut", `"moderate"`), "saved, starting today: state moderate cut.")
	one(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`, "logged")
	one(t, s, "height", "set_profile", `{"height_ft":5,"height_in":10}`, "saved")
	one(t, s, "age", "set_profile", `{"age":30}`, "saved")
	one(t, s, "sex", "set_profile", `{"sex":"male"}`, "saved")
	if got := goalRows(s, "2026-10-05"); got != "[]" {
		t.Errorf("targets before the last stat = %s", got)
	}
	// BMR 793.8 + 1,111.3 - 150 + 5 = 1,760, times 1.55 is 2,728, so 2,730.
	want := "Targets: 2,230 cal, 175 g protein, 245 g carbs, 61 g fat. Worked out from a BMR of 1,760 cal, times 1.55 for moderate " +
		"activity, for 2,730 cal maintenance, less 500 for your moderate cut: losing about 1 lbs a week, 4.3 lbs a month."
	one(t, s, "moderate", "set_profile", `{"activity":"moderate"}`, want)
	if got := goalRows(s, "2026-10-05"); got != "[calories | 2230 carbs | 245 fat | 61 protein | 175]" {
		t.Errorf("goals = %s", got)
	}

	// Trackers use the targets, and carbs are tracked without being asked.
	one(t, s, "ate", "log_intake", intake("500", "carbs", "40"), "500 / 2,230 cal today, 1,730 cal left")
	one(t, s, "plan?", "get_plan", `{}`, "Plan: moderate cut since Oct 5, -500 cal a day from maintenance")

	// An unsafe rate is refused with what to do instead, and nothing changes.
	one(t, s, "extreme", "set_state", stateCall("cut", `"extreme"`),
		"error: a 1,000 cal a day deficit isn't safe for you: it would take more than 30% of your 2,730 maintenance. The most Fitbot will set is 810 cal a day")
	one(t, s, "3 lbs a week", "set_state", `{"state":"cut","tier":null,"daily_calories":null,"weekly_rate":3,"rate_unit":null}`,
		"error: 1,500 cal a day is more than the 1,000 cal a day (7,000 a week)")
	one(t, s, "wrong tier", "set_state", stateCall("cut", `"lean"`), "error:")

	// A custom pace, and the same pace in kg.
	s.Set(day(6))
	one(t, s, "1.5 lbs", "set_state", `{"state":"cut","tier":null,"daily_calories":null,"weekly_rate":1.5,"rate_unit":null}`,
		"less 750 for your custom cut: losing about 1.5 lbs a week")
	one(t, s, "same", "set_state", stateCall("cut", "null"), "the state is already custom cut")
	one(t, s, "0.5 kg", "set_state", `{"state":"cut","tier":null,"daily_calories":null,"weekly_rate":0.5,"rate_unit":"kg"}`, "less 551 for your custom cut")

	// Changing state recalculates everything, and past days keep their goals.
	s.Set(day(7))
	one(t, s, "lean bulk", "set_state", stateCall("bulk", `"lean"`), "Targets: 2,830 cal, 140 g protein")
	if got := goalRows(s, "2026-10-05"); got != "[calories | 2230 carbs | 245 fat | 61 protein | 175]" {
		t.Errorf("Oct 5's goals = %s", got)
	}
	if got := s.Rows(`SELECT count(*) FROM intake_logs WHERE deleted_at IS NULL`); fmt.Sprint(got) != "[2]" {
		t.Errorf("logs after changing state = %v", got)
	}
	if got := s.Rows(`SELECT state, tier, calorie_delta, start_date::text FROM body_states WHERE tier <> 'manual' ORDER BY start_date`); fmt.Sprint(got) !=
		"[cut | moderate | -500 | 2026-10-05 cut | custom | -551 | 2026-10-06 bulk | lean | 100 | 2026-10-07]" {
		t.Errorf("states = %v", got)
	}

	// undo puts the state and the targets back, and removes the history row.
	if got := s.Text("undo"); got != "Undid setting the state to lean bulk. State: custom cut." {
		t.Errorf("undo = %q", got)
	}
	if got := goalRows(s, "2026-10-07"); !strings.Contains(got, "calories | 2179") {
		t.Errorf("goals after undo = %s", got)
	}

	// A calorie goal the user names sets the rate, and an amount they set
	// stays when targets are worked out again.
	s.Set(day(8))
	one(t, s, "eat 2,000", "set_goals", `{"goals":[{"metric":"calories","value":2000,"unit":null}]}`, "less 730 for your custom cut")
	one(t, s, "protein", "set_goals", `{"goals":[{"metric":"protein","value":190,"unit":"g"},{"metric":"water","value":3,"unit":"l"}]}`,
		"Targets: 2,000 cal, 190 g protein")
	one(t, s, "bulk", "set_state", stateCall("bulk", `"standard"`), "Targets: 2,980 cal, 190 g protein")
	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid setting the state to standard bulk.") {
		t.Errorf("undo = %q", got)
	}
	one(t, s, "too much", "set_goals", `{"goals":[{"metric":"protein","value":900,"unit":"g"}]}`, "error: 900 g protein and 61 g fat leave no calories")
	one(t, s, "over", "set_goals", `{"goals":[{"metric":"calories","value":2900,"unit":null}]}`, "error: 2,900 cal isn't a deficit")
	one(t, s, "unsafe", "set_goals", `{"goals":[{"metric":"calories","value":1800,"unit":null}]}`, "error: a 930 cal a day deficit isn't safe")
	one(t, s, "off", "set_goals", `{"goals":[{"metric":"calories","value":null,"unit":null}]}`, "error: calories drive the plan")
	// Carbs are what's left, and one the user stops stays stopped.
	one(t, s, "no carbs", "set_goals", `{"goals":[{"metric":"carbs","value":null,"unit":null}]}`, "saved")
	one(t, s, "bulk", "set_state", stateCall("bulk", `"lean"`), "Targets: 2,830 cal")
	if got := goalRows(s, "2026-10-08"); strings.Contains(got, "carbs") {
		t.Errorf("carbs should stay off: %s", got)
	}
	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid setting the state to lean bulk.") {
		t.Errorf("undo = %q", got)
	}

	// A lower activity level shrinks maintenance, so the deficit comes down
	// to what's safe, and undo restores both.
	s.Set(day(9))
	one(t, s, "aggressive", "set_state", stateCall("cut", `"aggressive"`), "less 750 for your aggressive cut")
	one(t, s, "desk job", "set_profile", `{"activity":"sedentary"}`, "The deficit came down to 610 cal a day")
	if got := s.Rows(`SELECT tier, calorie_delta FROM body_states ORDER BY start_date DESC LIMIT 1`); fmt.Sprint(got) != "[custom | -610]" {
		t.Errorf("state after the limit = %v", got)
	}
	s.Text("undo")
	if got := s.Rows(`SELECT u.activity, b.tier, b.calorie_delta FROM users u JOIN body_states b ON b.user_id = u.id ORDER BY b.start_date DESC LIMIT 1`); fmt.Sprint(got) !=
		"[moderate | aggressive | -750]" {
		t.Errorf("after undo = %v", got)
	}

	// A hand-set goal undoes in one short line.
	one(t, s, "protein", "set_goals", `{"goals":[{"metric":"protein","value":170,"unit":"g"}]}`, "Targets:")
	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid setting goals (calorie and macro targets).") {
		t.Errorf("undo = %q", got)
	}

	// Going manual hands the goals back and stops the reviews.
	s.Set(day(10))
	one(t, s, "my own", "set_state", stateCall("cut", `"manual"`), "saved, starting today: state cut.")
	one(t, s, "1800", "set_goals", `{"goals":[{"metric":"calories","value":1800,"unit":null}]}`, "saved, starting today: calories: 1,800 cal a day")
	one(t, s, "plan?", "get_plan", `{}`, "The user sets their own goals")
}

// TestPlanSafety checks users a cut isn't safe for at all, and the calorie
// floor.
func TestPlanSafety(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	start := time.Date(2026, 10, 5, 12, 0, 0, 0, loc)

	s := sim.New(t, start)
	logged(t, s, "weighed", "log_weight", `{"weight":160,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", `{"height_cm":175,"age":16,"sex":"male","activity":"moderate"}`)
	one(t, s, "cut", "set_state", stateCall("cut", `"light"`), "error: Fitbot doesn't set a calorie deficit for anyone under 18")
	one(t, s, "stats", "set_state", stateCall("bulk", `"lean"`), "Targets:")

	s = sim.New(t, start)
	logged(t, s, "weighed", "log_weight", `{"weight":115,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", `{"height_cm":178,"age":25,"sex":"female","activity":"light"}`)
	one(t, s, "cut", "set_state", stateCall("cut", `"light"`), "error: a cut isn't safe at a BMI of 16.5")

	// A small sedentary user can only cut down to the floor.
	s = sim.New(t, start)
	logged(t, s, "weighed", "log_weight", `{"weight":130,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", `{"height_cm":160,"age":60,"sex":"female","activity":"sedentary"}`)
	one(t, s, "cut", "set_state", stateCall("cut", `"moderate"`), "under 1,200 cal a day, the lowest Fitbot will set. The most Fitbot will set is 160 cal a day")
	one(t, s, "bad age", "set_profile", `{"age":7}`, "error: age must be")
	one(t, s, "bad sex", "set_profile", `{"sex":"x"}`, "error: sex must be")
	one(t, s, "bad height", "set_profile", `{"height_cm":20}`, "error: height must be")
}

// TestManualToPlan checks a user with hand-set goals and no weigh-in is asked
// for everything targets need when they choose a rate.
func TestManualToPlan(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	s := sim.New(t, time.Date(2026, 10, 5, 12, 0, 0, 0, loc))
	one(t, s, "2000", "set_goals", `{"goals":[{"metric":"calories","value":2000,"unit":null}]}`, "saved")
	s.Script(sim.Call("set_state", stateCall("cut", `"moderate"`)), sim.Say("Got it."))
	if got := s.Text("work out a moderate cut for me"); got != "Got it. What do you weigh right now?" {
		t.Errorf("reply = %q", got)
	}
	s.Script(sim.Call("log_weight", `{"weight":175,"unit":null,"date":null}`), sim.Say("Got it."))
	if got := s.Text("175"); got != "Got it. How tall are you?" {
		t.Errorf("reply = %q", got)
	}
	one(t, s, "stats", "set_profile", stats175, "Targets: 2,230 cal")

	// Maintain targets maintenance, and a calorie goal named there moves the
	// estimate, which a later state keeps.
	s.Set(time.Date(2026, 10, 6, 12, 0, 0, 0, loc))
	one(t, s, "maintain", "set_state", stateCall("maintain", "null"), "Targets: 2,730 cal")
	one(t, s, "2,600 holds me", "set_goals", `{"goals":[{"metric":"calories","value":2600,"unit":null}]}`, "less 130 from your weight trend")
	s.Set(time.Date(2026, 10, 7, 12, 0, 0, 0, loc))
	one(t, s, "lean", "set_state", stateCall("bulk", `"lean"`), "Targets: 2,700 cal")
}

// weekOf logs a week's weigh-ins at avg and, unless cal is 0, its calories.
func weekOf(t *testing.T, s *sim.Sim, monday time.Time, avg float64, cal int) {
	t.Helper()
	s.Set(monday.AddDate(0, 0, 6))
	var calls []string
	for _, d := range []int{0, 2, 4} {
		calls = append(calls, "log_weight", fmt.Sprintf(`{"weight":%g,"unit":null,"date":%q}`, avg, monday.AddDate(0, 0, d).Format(time.DateOnly)))
	}
	for d := 0; d < 6 && cal > 0; d++ {
		calls = append(calls, "log_intake", intakeCall(cal, `"`+monday.AddDate(0, 0, d).Format(time.DateOnly)+`"`))
	}
	logged(t, s, "seed", calls...)
}

func reviewOn(t *testing.T, s *sim.Sim, monday time.Time) string {
	t.Helper()
	s.Set(time.Date(monday.Year(), monday.Month(), monday.Day(), 8, 0, 0, 0, monday.Location()))
	got, err := s.Agent.CheckinText(s.Ctx, s.UserID, time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, time.UTC), "target_review", "")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestWeeklyReviewCut runs the spec's cutting example, then a stall that
// lasts, through the scheduler.
func TestWeeklyReviewCut(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	planned(t, s, `"light"`)
	s.Set(week1.AddDate(0, 0, 1))
	logged(t, s, "faster", "set_state", stateCall("cut", `"moderate"`))

	weekOf(t, s, week(1), 175, 2230)
	weekOf(t, s, week(2), 174.2, 2230)
	if got := reviewOn(t, s, week(3)); got != "" {
		t.Errorf("a first week's review = %q", got)
	}
	weekOf(t, s, week(3), 173.4, 2230)
	if got := reviewOn(t, s, week(4)); got != "" {
		t.Errorf("-0.8 lbs on a 1 lb pace should be on track: %q", got)
	}
	// One slow week is noted, and no target moves.
	weekOf(t, s, week(4), 173.3, 2230)
	want := "Progress check: your average weight changed -0.1 lbs last week, against -1 lbs a week planned. One week can just be water, " +
		"so no change yet. I'll look again next Monday."
	if got := reviewOn(t, s, week(5)); got != want {
		t.Errorf("slow week = %q", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes WHERE reason = 'review'`); fmt.Sprint(got) != "[0]" {
		t.Errorf("changes = %v", got)
	}

	// A second slow week moves calories, through the scheduler, in order.
	weekOf(t, s, week(5), 173.2, 2230)
	monday := time.Date(2026, 10, 12, 8, 0, 0, 0, loc)
	s.Set(monday)
	if got, _ := s.Agent.DueTexts(s.Ctx, s.UserID, monday); fmt.Sprint(got) == "" || !strings.Contains(fmt.Sprint(got), "target_review at 08:00") {
		t.Errorf("due = %v", got)
	}
	before := len(s.Sends())
	s.Tick()
	sends := s.WaitSends(before + 3)
	wantText := "Your average weight changed -0.1 lbs last week and -0.1 lbs the week before, against -1 lbs a week planned. That's two " +
		"weeks off pace, so I lowered your calories by 200, from 2,230 to 2,030. New targets: 2,030 cal, 175 g protein, 195 g carbs, 61 g fat."
	if sends[before+1] != wantText {
		t.Errorf("sends = %q\nwant %q", sends[before:], wantText)
	}
	if !strings.HasPrefix(sends[before], "Last week (") || !strings.HasPrefix(sends[before+2], "Good morning") {
		t.Errorf("order = %q", sends[before:])
	}

	// Running it again changes nothing and says the same thing.
	if got := reviewOn(t, s, week(6)); got != wantText {
		t.Errorf("rerun = %q", got)
	}
	s.Tick()
	if got := s.Rows(`SELECT tdee, adjustment, calories, reason FROM target_changes WHERE reason = 'review'`); fmt.Sprint(got) != "[2730 | -200 | 2030 | review]" {
		t.Errorf("changes = %v", got)
	}
	if got := s.Rows(`SELECT week_start::text, outcome FROM target_reviews ORDER BY week_start`); fmt.Sprint(got) !=
		"[2026-09-14 | on_track 2026-09-21 | on_track 2026-09-28 | watching 2026-10-05 | changed]" {
		t.Errorf("reviews = %v", got)
	}
	if got := goalRows(s, "2026-10-12"); got != "[calories | 2030 carbs | 195 fat | 61 protein | 175]" {
		t.Errorf("goals = %s", got)
	}
	if got := goalRows(s, "2026-10-11"); !strings.Contains(got, "calories | 2230") {
		t.Errorf("last week's goals = %s", got)
	}
	one(t, s, "why", "get_plan", `{}`, "Oct 12: 2,030 cal, weekly review: weight changed -0.1 lbs then -0.1 lbs against -1 lbs a week planned")
	// 34 days at 500 cal a day is 4.9 lbs.
	one(t, s, "by now?", "get_plan", `{}`, "the 7-day average went from 175 lbs to 173.2 lbs (-1.8 lbs), against about -4.9 lbs planned by now")

	// A slow week right after a change isn't sustained yet.
	weekOf(t, s, week(6), 173.1, 2030)
	if got := reviewOn(t, s, week(7)); !strings.HasPrefix(got, "Progress check") {
		t.Errorf("a week after a change = %q", got)
	}

	// Undoing an older change keeps what the review learned: 2,720 for the
	// lighter weight now, less 200, less the light cut's 250.
	if _, err := s.Pool.Exec(s.Ctx, `UPDATE actions SET undone_at = now() WHERE tool <> 'set_state'`); err != nil {
		t.Fatal(err)
	}
	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid setting the state to moderate cut. State: light cut.") {
		t.Errorf("undo = %q", got)
	}
	if got := goalRows(s, "2026-10-19"); !strings.Contains(got, "calories | 2270") {
		t.Errorf("goals after undoing the older change = %s", got)
	}
}

// TestWeeklyReviewBulk checks a bulk that's too slow gets more calories, and
// that nothing moves when the weigh-ins or calories can't show why.
func TestWeeklyReviewBulk(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }

	s := sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "bulk", "set_state", stateCall("bulk", `"standard"`))
	for i := 1; i <= 3; i++ {
		weekOf(t, s, week(i), 175, 2980)
	}
	if got := reviewOn(t, s, week(4)); !strings.Contains(got, "I raised your calories by 150, from 2,980 to 3,130") {
		t.Errorf("slow bulk = %q", got)
	}

	// Calories nowhere near the target leave it alone.
	s = sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "bulk", "set_state", stateCall("bulk", `"standard"`))
	for i := 1; i <= 3; i++ {
		weekOf(t, s, week(i), 175, 2500)
	}
	if got := reviewOn(t, s, week(4)); !strings.Contains(got, "Your calories averaged 2,500 against a 2,980 target") {
		t.Errorf("off target = %q", got)
	}

	// So do calories nobody logged.
	s = sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	logged(t, s, "bulk", "set_state", stateCall("bulk", `"standard"`))
	for i := 1; i <= 3; i++ {
		weekOf(t, s, week(i), 175, 0)
	}
	if got := reviewOn(t, s, week(4)); !strings.Contains(got, "I need calories logged at least 5 days a week") {
		t.Errorf("not logged = %q", got)
	}

	// The setting stops the text, and a manual user never gets one.
	logged(t, s, "off", "update_setting", `{"key":"target_review","value":"off"}`)
	if got, _ := s.Agent.DueTexts(s.Ctx, s.UserID, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)); strings.Contains(fmt.Sprint(got), "target_review") {
		t.Errorf("due with the setting off = %v", got)
	}
	s = sim.New(t, week1)
	if got, _ := s.Agent.DueTexts(s.Ctx, s.UserID, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)); strings.Contains(fmt.Sprint(got), "target_review") {
		t.Errorf("due for a manual user = %v", got)
	}
}

// TestTargetReached follows a light cut to its target weight: get_plan
// gives the dates, the summary the outlook, and the Monday review once the
// average reaches the target says so and changes nothing.
func TestTargetReached(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	planned(t, s, `"light"`)
	one(t, s, "target 173", "set_goals", `{"goals":[{"metric":"weight","value":173,"unit":"lbs"}]}`, "")

	weekOf(t, s, week(1), 175, 2480)
	weekOf(t, s, week(2), 174.4, 2480)
	// Mon Sep 21: 1.4 lbs at 0.5 a week is 20 days; at the 0.3 a week since
	// Sep 7's 175, 33 days.
	s.Set(week(3))
	one(t, s, "when will I get there", "get_plan", `{}`,
		"Target weight outlook: target weight 173 lbs, 7-day average 174.4 lbs; at the planned -0.5 lbs a week, reached around Oct 11 "+
			"(about 3 weeks); at the last 2 weeks' pace of -0.3 lbs a week, around Oct 24 (about 5 weeks).")
	sum, err := s.Agent.CheckinText(s.Ctx, s.UserID, time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), "weekly_summary", "")
	if err != nil || !strings.Contains(sum, "\nAt your planned 0.5 lbs a week, you'd reach 173 lbs around Oct 10") {
		t.Errorf("summary = %q, %v", sum, err)
	}

	weekOf(t, s, week(3), 173.6, 2480)
	if got := reviewOn(t, s, week(4)); got != "" {
		t.Errorf("on track = %q", got)
	}
	weekOf(t, s, week(4), 172.8, 2480)
	want := "You've reached your 173 lbs target: your average weight last week was 172.8 lbs. Want to hold it there? " +
		`Reply "maintain" and I'll set your calories to maintenance, or tell me a new target.`
	if got := reviewOn(t, s, week(5)); got != want {
		t.Errorf("reached = %q\nwant %q", got, want)
	}
	if got := reviewOn(t, s, week(5)); got != want {
		t.Errorf("rerun = %q", got)
	}
	if got := s.Rows(`SELECT outcome FROM target_reviews ORDER BY week_start DESC LIMIT 1`); fmt.Sprint(got) != "[reached]" {
		t.Errorf("outcome = %v", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes WHERE reason = 'review'`); fmt.Sprint(got) != "[0]" {
		t.Errorf("review changes = %v", got)
	}
	one(t, s, "am I done", "get_plan", `{}`, "target weight 173 lbs, 7-day average 172.8 lbs; reached. Suggest maintain to hold it, or a new target.")
}

// TestReviewPaused checks two slow weeks that would lower calories change
// nothing when a pause falls in them.
func TestReviewPaused(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	planned(t, s, `"moderate"`)
	for i, avg := range []float64{175, 174.2, 173.4, 173.3, 173.2} {
		weekOf(t, s, week(i+1), avg, 2230)
	}
	if _, err := s.Pool.Exec(s.Ctx, `INSERT INTO pauses (user_id, first_date, last_date, reason) VALUES ($1, '2026-10-06', '2026-10-07', 'sick')`,
		s.UserID); err != nil {
		t.Fatal(err)
	}
	if got := reviewOn(t, s, week(6)); got != "" {
		t.Errorf("review = %q", got)
	}
	if got := s.Rows(`SELECT outcome FROM target_reviews WHERE week_start = '2026-10-05'`); fmt.Sprint(got) != "[held]" {
		t.Errorf("outcome = %v", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes WHERE reason = 'review'`); fmt.Sprint(got) != "[0]" {
		t.Errorf("review changes = %v", got)
	}
}

// TestMaintainDrift holds a maintain begun at its 173 lbs target while the
// average creeps up, on track each week but one: exactly 2 lbs over gets
// only that week's progress check, past 2 lbs the review says so alone,
// the next three weeks stay quiet, and the fourth says it again. Protein set by hand after the
// first note saves a new state row, which doesn't move where maintain
// began.
func TestMaintainDrift(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":173,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	// The simulator's user is manual; auto leaves that.
	logged(t, s, "maintain", "set_state", stateCall("maintain", `"auto"`))
	one(t, s, "target 173", "set_goals", `{"goals":[{"metric":"weight","value":173,"unit":"lbs"}]}`, "")

	for i, avg := range []float64{173, 173.3, 173.6, 173.9, 174.2, 174.5} {
		weekOf(t, s, week(i+1), avg, 0)
		if got := reviewOn(t, s, week(i+2)); got != "" {
			t.Errorf("week %d review = %q", i+1, got)
		}
	}
	// 175.0 is 2 lbs over, not past it, so only the jump is noted.
	weekOf(t, s, week(7), 175, 0)
	if got := reviewOn(t, s, week(8)); !strings.HasPrefix(got, "Progress check") || strings.Contains(got, "holding") {
		t.Errorf("2 lbs over = %q", got)
	}
	weekOf(t, s, week(8), 175.3, 0)
	want := `Your average weight last week was 175.3 lbs, 2.3 lbs above the 173 lbs you're holding. To get back to it, reply "light cut" ` +
		"(about 0.5 lbs a week), or tell me a new target."
	if got := reviewOn(t, s, week(9)); got != want {
		t.Errorf("drifted = %q\nwant %q", got, want)
	}
	if got := reviewOn(t, s, week(9)); got != want {
		t.Errorf("rerun = %q", got)
	}
	// Protein set now saves a state row starting at 175.3 lbs; maintain
	// still began at 173.
	s.Set(week(9))
	one(t, s, "protein 180", "set_goals", `{"goals":[{"metric":"protein","value":180,"unit":"g"}]}`, "180")
	if got := s.Rows(`SELECT count(*) FROM body_states`); fmt.Sprint(got) != "[2]" {
		t.Fatalf("state rows = %v, want the protein to have saved a second", got)
	}
	one(t, s, "how am I doing", "get_plan", `{}`, "Latest weekly review, for the week of Oct 26: on track, and it noted the weight has drifted")
	one(t, s, "how am I doing", "get_plan", `{}`, "maintain began at the target but the average has drifted 2.3 lbs above it; a light cut would bring it back")
	for n := 9; n <= 11; n++ {
		weekOf(t, s, week(n), 175.6, 0)
		if got := reviewOn(t, s, week(n+1)); got != "" {
			t.Errorf("week %d review = %q", n, got)
		}
	}
	weekOf(t, s, week(12), 175.6, 0)
	if got := reviewOn(t, s, week(13)); !strings.HasPrefix(got, "Your average weight last week was 175.6 lbs, 2.6 lbs above") {
		t.Errorf("four weeks on = %q", got)
	}
	if got := s.Rows(`SELECT week_start::text FROM target_reviews WHERE drifted ORDER BY week_start`); fmt.Sprint(got) != "[2026-10-26 2026-11-23]" {
		t.Errorf("drift notes = %v", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes WHERE reason = 'review'`); fmt.Sprint(got) != "[0]" {
		t.Errorf("review changes = %v", got)
	}
}

// TestMaintainDriftBelow checks a drop past 2 lbs in one week gets the
// progress check and the drift note together, suggesting a lean bulk, and
// a maintain begun away from its target gets no note.
func TestMaintainDriftBelow(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	logged(t, s, "weighed", "log_weight", `{"weight":173,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)
	// The simulator's user is manual; auto leaves that.
	logged(t, s, "maintain", "set_state", stateCall("maintain", `"auto"`))
	one(t, s, "target 173", "set_goals", `{"goals":[{"metric":"weight","value":173,"unit":"lbs"}]}`, "")
	for i, avg := range []float64{173, 172.7, 172.4, 172.1, 171.8} {
		weekOf(t, s, week(i+1), avg, 0)
	}
	weekOf(t, s, week(6), 170.9, 0)
	want := "Progress check: your average weight changed -0.9 lbs last week, against 0 lbs a week planned. One week can just be water, " +
		`so no change yet. I'll look again next Monday. Your average weight last week was 170.9 lbs, 2.1 lbs below the 173 lbs you're holding. ` +
		`To get back to it, reply "lean bulk" (about 0.2 lbs a week), or tell me a new target.`
	if got := reviewOn(t, s, week(7)); got != want {
		t.Errorf("below = %q\nwant %q", got, want)
	}

	// A target of 165 set while maintaining at 170.9 isn't one maintain
	// began at, so nothing is said about it.
	s.Set(week(7))
	one(t, s, "target 165", "set_goals", `{"goals":[{"metric":"weight","value":165,"unit":"lbs"}]}`, "")
	for n := 7; n <= 10; n++ {
		weekOf(t, s, week(n), 170.9, 0)
	}
	if got := reviewOn(t, s, week(11)); got != "" {
		t.Errorf("maintain away from the target = %q", got)
	}
	s.Set(week(11))
	one(t, s, "how far", "get_plan", `{}`, "maintain won't move toward it, a cut or bulk would")
}

// TestManualMaintain checks a manual user can ask for worked-out maintain
// targets with tier auto: null keeps manual, auto works them out and undo
// puts the hand-set goal back, auto on a plan changes nothing, and a cut
// with auto asks the pace.
func TestManualMaintain(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	day := func(d int) time.Time { return time.Date(2026, 10, d, 12, 0, 0, 0, loc) }
	s := sim.New(t, day(5))
	one(t, s, "2000", "set_goals", `{"goals":[{"metric":"calories","value":2000,"unit":null}]}`, "saved")
	logged(t, s, "weighed", "log_weight", `{"weight":175,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", stats175)

	if got := logged(t, s, "maintaining", "set_state", stateCall("maintain", "null")); len(got) != 1 || strings.Contains(got[0], "Targets:") {
		t.Errorf("maintain on manual = %q", got)
	}
	if got := goalRows(s, "2026-10-05"); !strings.Contains(got, "calories | 2000") {
		t.Errorf("goals after maintain on manual = %s", got)
	}
	s.Set(day(6))
	one(t, s, "maintaining", "set_state", stateCall("maintain", "null"), "the state is already maintain")
	if got := logged(t, s, "auto", "set_state", stateCall("maintain", `"auto"`)); len(got) != 1 || !strings.Contains(got[0], "Targets: 2,730 cal") {
		t.Errorf("maintain auto = %q", got)
	}
	if got := goalRows(s, "2026-10-06"); !strings.Contains(got, "calories | 2730") {
		t.Errorf("goals after auto = %s", got)
	}
	if got := s.Rows(`SELECT tier IS NULL, calorie_delta FROM body_states ORDER BY start_date DESC LIMIT 1`); fmt.Sprint(got) != "[true | 0]" {
		t.Errorf("state row = %v", got)
	}
	one(t, s, "plan", "get_plan", `{}`, "Plan: maintain since Oct 6")
	one(t, s, "auto again", "set_state", stateCall("maintain", `"auto"`), "the state is already maintain")
	one(t, s, "auto with a rate", "set_state", `{"state":"maintain","tier":"auto","daily_calories":300,"weekly_rate":null,"rate_unit":null}`,
		"error: give a tier or a custom rate")

	if got := s.Text("undo"); !strings.HasPrefix(got, "Undid") {
		t.Errorf("undo = %q", got)
	}
	if got := goalRows(s, "2026-10-06"); !strings.Contains(got, "calories | 2000") {
		t.Errorf("goals after undo = %s", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes`); fmt.Sprint(got) != "[0]" {
		t.Errorf("target changes after undo = %v", got)
	}

	// A cut with auto leaves manual but has no pace yet, so setup asks it.
	s.Script(sim.Call("set_state", stateCall("cut", `"auto"`)), sim.Say("Got it."))
	if got := s.Text("work out a cut for me"); !strings.HasPrefix(got, "Got it. How fast? Light (-250 cal a day") {
		t.Errorf("cut auto = %q", got)
	}
}

// TestManualMaintainNoStats checks auto with no weigh-in asks for one.
func TestManualMaintainNoStats(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	s := sim.New(t, time.Date(2026, 10, 5, 12, 0, 0, 0, loc))
	s.Script(sim.Call("set_state", stateCall("maintain", `"auto"`)), sim.Say("Got it."))
	if got := s.Text("work out my maintenance"); got != "Got it. What do you weigh right now?" {
		t.Errorf("reply = %q", got)
	}
}

// maintainAt sets the simulated user maintaining at a target of lbs, with
// stats given as set_profile arguments.
func maintainAt(t *testing.T, s *sim.Sim, lbs float64, stats string) {
	t.Helper()
	logged(t, s, "weighed", "log_weight", fmt.Sprintf(`{"weight":%g,"unit":null,"date":null}`, lbs))
	logged(t, s, "stats", "set_profile", stats)
	logged(t, s, "maintain", "set_state", stateCall("maintain", `"auto"`))
	one(t, s, "target", "set_goals", fmt.Sprintf(`{"goals":[{"metric":"weight","value":%g,"unit":"lbs"}]}`, lbs), "")
}

// TestReviewAfterChange checks a week that didn't all run at the current
// rate isn't judged: a cut changed to maintain on a Thursday gets no review
// the Monday after, and the week after that is judged as usual.
func TestReviewAfterChange(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	planned(t, s, `"moderate"`)
	for i, avg := range []float64{175, 174, 173} {
		weekOf(t, s, week(i+1), avg, 2230)
	}
	s.Set(week(3).AddDate(0, 0, 3))
	logged(t, s, "maintain now", "set_state", stateCall("maintain", "null"))
	if got := reviewOn(t, s, week(4)); got != "" {
		t.Errorf("review of the week that changed = %q", got)
	}
	if got := s.Rows(`SELECT outcome FROM target_reviews WHERE week_start = '2026-09-21'`); fmt.Sprint(got) != "[unknown]" {
		t.Errorf("outcome = %v", got)
	}
	weekOf(t, s, week(4), 172, 2730)
	if got := reviewOn(t, s, week(5)); !strings.HasPrefix(got, "Progress check: your average weight changed -1 lbs last week, against 0 lbs") {
		t.Errorf("first full week on maintain = %q", got)
	}
}

// TestReviewMondayChange checks a state changed on Monday before the review
// isn't judged by Sunday's state: a maintain holding at its target that
// becomes a cut isn't told it reached the target, and a drifted one that
// becomes a cut isn't told to cut.
func TestReviewMondayChange(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	for _, c := range []struct {
		name  string
		weeks []float64
	}{
		{"holding", []float64{173, 173, 173}},
		{"drifted", []float64{173, 173, 175.5}},
	} {
		s := sim.New(t, week1)
		maintainAt(t, s, 173, stats175)
		for i, avg := range c.weeks {
			weekOf(t, s, week(i+1), avg, 0)
		}
		s.Set(time.Date(2026, 9, 28, 7, 0, 0, 0, loc))
		logged(t, s, "light cut", "set_state", stateCall("cut", `"light"`))
		if got := reviewOn(t, s, week(4)); got != "" {
			t.Errorf("%s: review = %q", c.name, got)
		}
	}
}

// TestDriftNoSafeCut checks a user whose deficit limit is under a light
// cut's 250 cal isn't told to reply "light cut".
func TestDriftNoSafeCut(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	maintainAt(t, s, 130, `{"height_cm":160,"age":60,"sex":"female","activity":"sedentary"}`)
	for i, avg := range []float64{130, 130.3, 130.6, 130.9, 131.2, 131.5, 131.8, 132.1} {
		weekOf(t, s, week(i+1), avg, 0)
	}
	want := "Your average weight last week was 132.1 lbs, 2.1 lbs above the 130 lbs you're holding. Tell me if you'd like a new target."
	if got := reviewOn(t, s, week(9)); got != want {
		t.Errorf("review = %q\nwant %q", got, want)
	}
}

// TestPlanSince checks get_plan counts the plan from where it began: protein
// set midway doesn't restart it, and after a slower pace it says when the
// pace and the cut began and plans each day at the rate it had.
func TestPlanSince(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	planned(t, s, `"moderate"`)
	weekOf(t, s, week(1), 175, 2230)
	weekOf(t, s, week(2), 174, 2230)
	s.Set(week(3))
	one(t, s, "protein 180", "set_goals", `{"goals":[{"metric":"protein","value":180,"unit":"g"}]}`, "180")
	weekOf(t, s, week(3), 173, 2230)
	// Mon Sep 28: 21 days at 500 cal is 10,500 cal, 3 lbs.
	s.Set(week(4))
	one(t, s, "plan", "get_plan", `{}`, "Plan: moderate cut since Sep 7, -500 cal a day")
	one(t, s, "plan", "get_plan", `{}`, "Since the plan started 21 days ago, the 7-day average went from 175 lbs to 173 lbs (-2 lbs), "+
		"against about -3 lbs planned by now.")

	// Thu Oct 1 slows to a light cut. Mon Oct 5: 24 days at 500 and 4 at
	// 250 is 13,000 cal, 3.7 lbs.
	s.Set(week(4).AddDate(0, 0, 3))
	one(t, s, "slower", "set_state", stateCall("cut", `"light"`), "light cut")
	weekOf(t, s, week(4), 172.5, 2480)
	s.Set(week(5))
	one(t, s, "plan", "get_plan", `{}`, "Plan: light cut since Oct 1 (the cut began Sep 7), -250 cal a day")
	one(t, s, "plan", "get_plan", `{}`, "Since the plan started 28 days ago, the 7-day average went from 175 lbs to 172.5 lbs (-2.5 lbs), "+
		"against about -3.7 lbs planned by now.")
}

// retargetWeeks logs a week at each average from week n on, at cal a day.
func retargetWeeks(t *testing.T, s *sim.Sim, week func(int) time.Time, n int, cal int, avgs ...float64) {
	t.Helper()
	for i, avg := range avgs {
		weekOf(t, s, week(n+i), avg, cal)
	}
}

// TestRetargetWeight follows a moderate cut from 175 lbs losing on pace: the
// weeks under 5 lbs from the weight the targets were worked out at say
// nothing, and the week the average reaches 170 works them out again there,
// keeping the plan, says so, and is silent again after.
func TestRetargetWeight(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	// 175 lbs is 79,379 g: BMR 793.79 + 1,112.5 - 150 + 5 = 1,761, times
	// 1.55 is 2,730 maintenance, less 500 is 2,230.
	planned(t, s, `"moderate"`)
	// 1 lb a week is the plan's pace, so every week is on track.
	for i, avg := range []float64{175, 174, 173, 172, 171} {
		weekOf(t, s, week(i+1), avg, 2230)
		if got := reviewOn(t, s, week(i+2)); got != "" {
			t.Errorf("week %d (%g lbs) review = %q", i+1, avg, got)
		}
	}
	// 170 lbs is 77,111 g: BMR 771.11 + 1,112.5 - 150 + 5 = 1,739, times
	// 1.55 is 2,695.45, rounding to 2,700 maintenance, less 500 is 2,200.
	// Protein 170 g; fat is 0.35 * 170, just under 59.5 in floating point
	// since 0.35 isn't exact, so 59 g; carbs get (2,200 - 680 - 531) / 4 =
	// 247 g.
	weekOf(t, s, week(6), 170, 2230)
	want := "Your average weight is down 5 lbs since your targets were last worked out (175 lbs to 170 lbs), so I updated them for it: " +
		"2,200 cal, 170 g protein, 247 g carbs, 59 g fat."
	if got := reviewOn(t, s, week(7)); got != want {
		t.Errorf("5 lbs down = %q\nwant %q", got, want)
	}
	weightRow := "[2026-10-19 | weight | 1739 | 2700 | 0 | -500 | 2200 | 77111 | your average weight went from 175 lbs to 170 lbs]"
	rows := func() string {
		return fmt.Sprint(s.Rows(`SELECT local_date::text, reason, bmr, tdee, adjustment, calorie_delta, calories, weight_grams, detail
			FROM target_changes WHERE reason = 'weight'`))
	}
	if got := rows(); got != weightRow {
		t.Errorf("weight rows = %s", got)
	}
	if got := goalRows(s, "2026-10-19"); got != "[calories | 2200 carbs | 247 fat | 59 protein | 170]" {
		t.Errorf("Monday's goals = %s", got)
	}
	// 175 lbs: protein 175 g, fat 61.25 rounds to 61 g, carbs (2,230 - 700
	// - 549) / 4 = 245 g.
	if got := goalRows(s, "2026-10-18"); got != "[calories | 2230 carbs | 245 fat | 61 protein | 175]" {
		t.Errorf("Sunday's goals = %s", got)
	}
	if got := s.Rows(`SELECT outcome, change_id IS NULL FROM target_reviews WHERE week_start = '2026-10-12'`); fmt.Sprint(got) != "[on_track | true]" {
		t.Errorf("review = %v", got)
	}
	if got := reviewOn(t, s, week(7)); got != want {
		t.Errorf("rerun = %q", got)
	}
	if got := rows(); got != weightRow {
		t.Errorf("weight rows after the rerun = %s", got)
	}
	one(t, s, "why did my target change", "get_plan", `{}`, "Oct 19: 2,200 cal, your average weight went from 175 lbs to 170 lbs")

	// 1 lb down from 170 is on track and well inside 5 lbs of it.
	weekOf(t, s, week(7), 169, 2230)
	if got := reviewOn(t, s, week(8)); got != "" {
		t.Errorf("the week after = %q", got)
	}
	if got := s.Rows(`SELECT count(*) FROM target_changes`); fmt.Sprint(got) != "[2]" {
		t.Errorf("target changes = %v, want the plan and the weight", got)
	}
}

// TestRetargetWithChange checks the targets worked out again for a new
// weight in the same text as a calorie change, which goes on top of them,
// and that targets worked out again for a weight don't stop a review two
// weeks off pace from changing calories the week after.
func TestRetargetWithChange(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }

	// Losing 2.5 lbs a week on a 1 lb plan: -15 tenths off pace both weeks
	// is a gap of 15, 15 * 25 / 50 = 7.5 rounds to 8 steps of 50, capped at
	// 200, raised since the loss is too fast.
	s := sim.New(t, week1)
	planned(t, s, `"moderate"`)
	retargetWeeks(t, s, week, 1, 2230, 175, 172.5, 170)
	// On top of the 2,200 worked out at 170 lbs (TestRetargetWeight):
	// 2,700 + 200 - 500 = 2,400, carbs (2,400 - 680 - 531) / 4 = 297 g.
	want := "Your average weight is down 5 lbs since your targets were last worked out (175 lbs to 170 lbs), so I updated them for it: " +
		"2,200 cal, 170 g protein, 247 g carbs, 59 g fat. Your average weight changed -2.5 lbs last week and -2.5 lbs the week before, " +
		"against -1 lbs a week planned. That's two weeks off pace, so I raised your calories by 200, from 2,200 to 2,400. New targets: " +
		"2,400 cal, 170 g protein, 297 g carbs, 59 g fat."
	if got := reviewOn(t, s, week(4)); got != want {
		t.Errorf("both = %q\nwant %q", got, want)
	}
	if got := s.Rows(`SELECT reason, tdee, adjustment, calories, weight_grams FROM target_changes WHERE local_date = '2026-09-28' ORDER BY id`); fmt.Sprint(got) !=
		"[weight | 2700 | 0 | 2200 | 77111 review | 2700 | 200 | 2400 | 77111]" {
		t.Errorf("changes = %v", got)
	}
	if got := s.Rows(`SELECT r.outcome, c.reason FROM target_reviews r JOIN target_changes c ON c.id = r.change_id
		WHERE r.week_start = '2026-09-21'`); fmt.Sprint(got) != "[changed | review]" {
		t.Errorf("review = %v", got)
	}
	if got := goalRows(s, "2026-09-28"); got != "[calories | 2400 carbs | 297 fat | 59 protein | 170]" {
		t.Errorf("goals = %s", got)
	}

	// On pace (-1 or -1.2 lbs a week, within 0.3 of the plan) down to
	// 170.4, then a slow week to 170 that works the targets out again.
	s = sim.New(t, week1)
	planned(t, s, `"moderate"`)
	retargetWeeks(t, s, week, 1, 2230, 175, 174, 172.8, 171.6, 170.4, 170)
	want = "Your average weight is down 5 lbs since your targets were last worked out (175 lbs to 170 lbs), so I updated them for it: " +
		"2,200 cal, 170 g protein, 247 g carbs, 59 g fat. Progress check: your average weight changed -0.4 lbs last week, against -1 lbs " +
		"a week planned. One week can just be water, so no change yet. I'll look again next Monday."
	if got := reviewOn(t, s, week(7)); got != want {
		t.Errorf("slow week = %q\nwant %q", got, want)
	}
	// A second slow week, on the new 2,200: -0.2 and -0.4 against -1 are
	// gaps of 8 and 6, 7 * 25 / 50 = 3.5 rounds to 4 steps, 200 lower. The
	// weight row from Oct 19 falls inside the weeks compared (Oct 12 to
	// 25); the plan itself is from Sep 7, so both weeks count. 2,700 - 200
	// - 500 = 2,000, carbs (2,000 - 680 - 531) / 4 = 197 g.
	weekOf(t, s, week(7), 169.8, 2200)
	want = "Your average weight changed -0.2 lbs last week and -0.4 lbs the week before, against -1 lbs a week planned. That's two weeks " +
		"off pace, so I lowered your calories by 200, from 2,200 to 2,000. New targets: 2,000 cal, 170 g protein, 197 g carbs, 59 g fat."
	if got := reviewOn(t, s, week(8)); got != want {
		t.Errorf("two slow weeks = %q\nwant %q", got, want)
	}
	if got := s.Rows(`SELECT reason, adjustment, calories FROM target_changes ORDER BY id`); fmt.Sprint(got) !=
		"[plan | 0 | 2230 weight | 0 | 2200 review | -200 | 2000]" {
		t.Errorf("changes = %v", got)
	}
}

// TestRetargetLimited checks a cut at the most that's safe gets its deficit
// lowered when the lighter weight lowers the limit, says so in the text,
// and saves the lower rate.
func TestRetargetLimited(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	s := sim.New(t, week1)
	// 150 lbs is 68,039 g: BMR 680.39 + 1,125 - 125 + 5 = 1,685, times 1.9
	// is 3,201.5, rounding to 3,200. The limit is the smallest of 1,000,
	// 30% of 3,200 (960), 1% of 150 lbs a week (750), and 3,200 - 1,500
	// (1,700): 750, so an aggressive cut's 750 is allowed, at 2,450.
	logged(t, s, "weighed", "log_weight", `{"weight":150,"unit":null,"date":null}`)
	logged(t, s, "stats", "set_profile", `{"height_cm":180,"age":25,"sex":"male","activity":"very_active"}`)
	one(t, s, "cut", "set_state", stateCall("cut", `"aggressive"`), "Targets: 2,450 cal")
	// -1.7, -1.7, and -1.6 lbs a week against -1.5 are on track.
	for i, avg := range []float64{150, 148.3, 146.6} {
		weekOf(t, s, week(i+1), avg, 2450)
		if got := reviewOn(t, s, week(i+2)); got != "" {
			t.Errorf("week %d review = %q", i+1, got)
		}
	}
	// 145 lbs is 65,771 g: BMR 657.71 + 1,125 - 125 + 5 = 1,663, times 1.9
	// is 3,159.7, rounding to 3,160. 1% of 145 lbs a week is 725 cal a day,
	// under 948 (30%) and 1,660 (the floor), so 720 in tens: 3,160 - 720 =
	// 2,440. Protein 145 g, fat 50.75 rounds to 51 g, carbs (2,440 - 580 -
	// 459) / 4 = 350 g.
	weekOf(t, s, week(4), 145, 2450)
	want := "Your average weight is down 5 lbs since your targets were last worked out (150 lbs to 145 lbs), so I updated them for it: " +
		"2,440 cal, 145 g protein, 350 g carbs, 51 g fat. The deficit came down to 720 cal a day, the most that's safe at your weight."
	if got := reviewOn(t, s, week(5)); got != want {
		t.Errorf("limited = %q\nwant %q", got, want)
	}
	if got := s.Rows(`SELECT start_date::text, state, tier, calorie_delta FROM body_states ORDER BY start_date DESC LIMIT 1`); fmt.Sprint(got) !=
		"[2026-10-05 | cut | custom | -720]" {
		t.Errorf("state = %v", got)
	}
	if got := s.Rows(`SELECT reason, tdee, calorie_delta, calories FROM target_changes ORDER BY id DESC LIMIT 1`); fmt.Sprint(got) != "[weight | 3160 | -720 | 2440]" {
		t.Errorf("change = %v", got)
	}
	// The new rate began on Monday, so the next week ran on it all and is
	// judged at its 720 cal a day: 720 * 7 / 3,500 is -1.4 lbs a week, and
	// 145 to 143.6 is on track.
	weekOf(t, s, week(5), 143.6, 2440)
	if got := reviewOn(t, s, week(6)); got != "" {
		t.Errorf("the week after = %q", got)
	}
	if got := s.Rows(`SELECT outcome FROM target_reviews WHERE week_start = '2026-10-05'`); fmt.Sprint(got) != "[on_track]" {
		t.Errorf("outcome = %v", got)
	}
}

// TestRetargetSkipped checks a 5 lbs move works nothing out again in a
// paused week or a week that reached the target, and nothing is due with
// the review turned off.
func TestRetargetSkipped(t *testing.T) {
	loc, _ := time.LoadLocation("America/Toronto")
	week1 := time.Date(2026, 9, 7, 12, 0, 0, 0, loc)
	week := func(n int) time.Time { return week1.AddDate(0, 0, 7*(n-1)) }
	weightRows := func(s *sim.Sim) string {
		return fmt.Sprint(s.Rows(`SELECT count(*) FROM target_changes WHERE reason = 'weight'`))
	}

	s := sim.New(t, week1)
	planned(t, s, `"moderate"`)
	retargetWeeks(t, s, week, 1, 2230, 175, 174, 173, 172, 171, 170)
	if _, err := s.Pool.Exec(s.Ctx, `INSERT INTO pauses (user_id, first_date, last_date, reason) VALUES ($1, '2026-10-13', '2026-10-14', 'sick')`,
		s.UserID); err != nil {
		t.Fatal(err)
	}
	if got := reviewOn(t, s, week(7)); got != "" {
		t.Errorf("paused = %q", got)
	}
	if got := s.Rows(`SELECT outcome FROM target_reviews WHERE week_start = '2026-10-12'`); fmt.Sprint(got) != "[held]" {
		t.Errorf("paused outcome = %v", got)
	}
	if got := weightRows(s); got != "[0]" {
		t.Errorf("paused weight rows = %s", got)
	}

	s = sim.New(t, week1)
	planned(t, s, `"moderate"`)
	one(t, s, "target 170", "set_goals", `{"goals":[{"metric":"weight","value":170,"unit":"lbs"}]}`, "")
	retargetWeeks(t, s, week, 1, 2230, 175, 174, 173, 172, 171, 170)
	want := "You've reached your 170 lbs target: your average weight last week was 170 lbs. Want to hold it there? " +
		`Reply "maintain" and I'll set your calories to maintenance, or tell me a new target.`
	if got := reviewOn(t, s, week(7)); got != want {
		t.Errorf("reached = %q", got)
	}
	if got := weightRows(s); got != "[0]" {
		t.Errorf("reached weight rows = %s", got)
	}

	s = sim.New(t, week1)
	planned(t, s, `"moderate"`)
	retargetWeeks(t, s, week, 1, 2230, 175, 174, 173, 172, 171, 170)
	logged(t, s, "off", "update_setting", `{"key":"target_review","value":"off"}`)
	if got, _ := s.Agent.DueTexts(s.Ctx, s.UserID, time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)); strings.Contains(fmt.Sprint(got), "target_review") {
		t.Errorf("due with the review off = %v", got)
	}
	if got := weightRows(s); got != "[0]" {
		t.Errorf("weight rows with the review off = %s", got)
	}
}
