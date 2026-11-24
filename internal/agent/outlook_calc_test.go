package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/db/store"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestGoalOutlook(t *testing.T) {
	date := func(y int, m time.Month, d int) pgtype.Date {
		return pgtype.Date{Time: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), Valid: true}
	}
	day := date(2026, 11, 10)
	for _, c := range []struct {
		name    string
		o       goalOutlook
		reached bool
		user    string
		model   string
	}{
		{
			// 4.4 lbs at 1 lb a week is 31 days; at 0.6, 51 days.
			name: "cut on the way, plan and pace",
			o: goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -10, hasPlan: true, actual: -6, hasActual: true,
				start: 1800, hasStart: true},
			user: "At your planned 1 lbs a week, you'd reach 170 lbs around Dec 11; at your pace the last 2 weeks (0.6 lbs a week), around Dec 31.",
			model: "target weight 170 lbs, 7-day average 174.4 lbs; at the planned -1 lbs a week, reached around Dec 11 (about 4 weeks); " +
				"at the last 2 weeks' pace of -0.6 lbs a week, around Dec 31 (about 7 weeks)",
		},
		{
			name:  "cut stalled",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -10, hasPlan: true, actual: 2, hasActual: true},
			user:  "At your planned 1 lbs a week, you'd reach 170 lbs around Dec 11; the last 2 weeks moved +0.2 lbs a week, not toward it yet.",
			model: "the last 2 weeks' pace of +0.2 lbs a week isn't moving toward it",
		},
		{
			name:  "manual tier, pace only, into next year",
			o:     goalOutlook{state: stateBulk, avg: 1600, target: 1700, actual: 5, hasActual: true},
			user:  "At your pace the last 2 weeks (0.5 lbs a week), you'd reach 170 lbs around Mar 30, 2027.",
			model: "around Mar 30, 2027 (about 20 weeks)",
		},
		{
			name:  "no pace yet",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700},
			model: "no pace yet, it needs a weigh-in 2 weeks ago",
		},
		{
			name:    "cut reached from above",
			o:       goalOutlook{state: stateCut, avg: 1698, target: 1700, start: 1800, hasStart: true},
			reached: true,
			user:    "You've reached your 170 lbs target.",
			model:   "reached. Suggest maintain",
		},
		{
			name:    "exactly on it, no start needed",
			o:       goalOutlook{state: stateBulk, avg: 1700, target: 1700},
			reached: true,
			user:    "You've reached your 170 lbs target.",
		},
		{
			name:  "bulk with the target below from the start",
			o:     goalOutlook{state: stateBulk, avg: 1837, target: 1750, start: 1840, hasStart: true},
			user:  "Your 175 lbs target is below your average, but a bulk moves away from it.",
			model: "the target is below the average, so the bulk moves away from it",
		},
		{
			name:  "past it with no starting weigh-in",
			o:     goalOutlook{state: stateCut, avg: 1650, target: 1700},
			model: "no weigh-in from when the cut began",
		},
		{
			name:    "maintain within a pound",
			o:       goalOutlook{state: stateMaintain, avg: 1709, target: 1700},
			reached: true,
			model:   "holding at it on maintain",
		},
		{
			name:  "maintain begun at it, within normal change",
			o:     goalOutlook{state: stateMaintain, avg: 1720, target: 1700, start: 1705, hasStart: true},
			model: "maintain began at the target and the average is within normal day-to-day change of it",
		},
		{
			name:  "maintain begun at it, drifted above",
			o:     goalOutlook{state: stateMaintain, avg: 1721, target: 1700, start: 1680, hasStart: true},
			model: "maintain began at the target but the average has drifted 2.1 lbs above it; a light cut would bring it back",
		},
		{
			name:  "maintain begun at it, drifted below",
			o:     goalOutlook{state: stateMaintain, avg: 1675, target: 1700, start: 1700, hasStart: true},
			model: "drifted 2.5 lbs below it; a lean bulk would bring it back",
		},
		{
			name:  "maintain begun away from it",
			o:     goalOutlook{state: stateMaintain, avg: 1750, target: 1700, start: 1750, hasStart: true},
			model: "maintain won't move toward it",
		},
		{
			name:  "maintain away from it, no start",
			o:     goalOutlook{state: stateMaintain, avg: 1750, target: 1700},
			model: "maintain won't move toward it",
		},
		{
			name:  "too slow to give a date",
			o:     goalOutlook{state: stateCut, avg: 2400, target: 1700, planned: -2, hasPlan: true},
			model: "the planned -0.2 lbs a week takes more than 2 years",
		},
		{
			name:  "pace too slow to give a date",
			o:     goalOutlook{state: stateCut, avg: 2400, target: 1700, actual: -1, hasActual: true},
			model: "pace of -0.1 lbs a week doesn't get there within 2 years",
		},
		{
			// -44 tenths at 500 cal a day is 30.8 days either way.
			name: "preset dated from its daily change",
			o:    goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -10, plannedDelta: -500, hasPlan: true},
			user: "At your planned 1 lbs a week, you'd reach 170 lbs around Dec 11.",
		},
		{
			// 44 * 350 / 357 is 43.1 days, Dec 23; the rounded 0.7 lbs a week
			// would say 44, Dec 24.
			name:  "odd daily change",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -7, plannedDelta: -357, hasPlan: true},
			user:  "At your planned 0.7 lbs a week, you'd reach 170 lbs around Dec 23.",
			model: "at the planned -0.7 lbs a week, reached around Dec 23 (about 6 weeks); no pace yet",
		},
		{
			// The pace, 0.6 lbs a week, is 51.3 days: Dec 31.
			name: "on time for the date",
			o: goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -7, plannedDelta: -357, hasPlan: true, actual: -6, hasActual: true,
				byDate: date(2026, 12, 22)},
			user: "At your planned 0.7 lbs a week, you'd reach 170 lbs around Dec 23; at your pace the last 2 weeks (0.6 lbs a week), " +
				"around Dec 31, 9 days after your Dec 22 date.",
			model: "reached around Dec 23 (about 6 weeks), on time for the Dec 22 date; at the last 2 weeks' pace of -0.6 lbs a week, " +
				"around Dec 31 (about 7 weeks), 9 days after the Dec 22 date.",
		},
		{
			name:  "before the date",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -7, plannedDelta: -357, hasPlan: true, byDate: date(2027, 1, 4)},
			user:  "At your planned 0.7 lbs a week, you'd reach 170 lbs around Dec 23, 12 days before your Jan 4, 2027 date.",
			model: "reached around Dec 23 (about 6 weeks), 12 days before the Jan 4, 2027 date;",
		},
		{
			name:  "after the date",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700, actual: -6, hasActual: true, byDate: date(2026, 12, 18)},
			user:  "At your pace the last 2 weeks (0.6 lbs a week), you'd reach 170 lbs around Dec 31, 13 days after your Dec 18 date.",
			model: "around Dec 31 (about 7 weeks), 13 days after the Dec 18 date.",
		},
		{
			name: "date passed",
			o: goalOutlook{state: stateCut, avg: 1744, target: 1700, planned: -7, plannedDelta: -357, hasPlan: true, actual: -6, hasActual: true,
				byDate: date(2026, 11, 5)},
			user: "Your Nov 5 date for 170 lbs has passed. At your planned 0.7 lbs a week, you'd reach 170 lbs around Dec 23; at your pace " +
				"the last 2 weeks (0.6 lbs a week), around Dec 31.",
			model: "around Dec 31 (about 7 weeks); the user aimed to reach it by Nov 5, which has passed; offer a new date (set_state by_date) " +
				"or a pace. Give these dates",
		},
		{
			name:  "date passed with nothing else to say",
			o:     goalOutlook{state: stateCut, avg: 1744, target: 1700, byDate: date(2026, 11, 5)},
			user:  "Your Nov 5 date for 170 lbs has passed.",
			model: "no pace yet, it needs a weigh-in 2 weeks ago; the user aimed to reach it by Nov 5, which has passed",
		},
		{
			name:    "reached past the date",
			o:       goalOutlook{state: stateCut, avg: 1698, target: 1700, start: 1800, hasStart: true, byDate: date(2026, 11, 5)},
			reached: true,
			user:    "You've reached your 170 lbs target.",
			model:   "reached. Suggest maintain",
		},
	} {
		if got := c.o.reached(); got != c.reached {
			t.Errorf("%s: reached = %v", c.name, got)
		}
		if got := c.o.forUser(day); got != c.user {
			t.Errorf("%s: forUser\n got %q\nwant %q", c.name, got, c.user)
		}
		if got := c.o.forModel(day); !strings.Contains(got, c.model) {
			t.Errorf("%s: forModel\n got %q\nwant it to contain %q", c.name, got, c.model)
		}
	}
}

// TestRunStart checks the state's start reaches back over rows that only
// changed the tier or protein, and stops at a different state.
func TestRunStart(t *testing.T) {
	d := func(day int) pgtype.Date {
		return pgtype.Date{Time: time.Date(2026, 9, day, 0, 0, 0, 0, time.UTC), Valid: true}
	}
	states := []store.BodyState{
		{State: stateCut, StartDate: d(1)},
		{State: stateMaintain, StartDate: d(5)},
		{State: stateMaintain, StartDate: d(9)},
		{State: stateBulk, StartDate: d(12)},
		{State: stateBulk, StartDate: d(15)},
	}
	for _, c := range []struct{ day, want int }{{1, 1}, {4, 1}, {5, 5}, {10, 5}, {11, 5}, {12, 12}, {20, 12}} {
		if got := runStart(states, d(c.day)); !got.Time.Equal(d(c.want).Time) {
			t.Errorf("Sep %d: start %s, want Sep %d", c.day, got.Time.Format(time.DateOnly), c.want)
		}
	}
	if got := runStart(nil, d(1)); got.Valid {
		t.Errorf("no states: %v", got)
	}
}

// TestDriftText checks the drift note's wording both ways, and without a
// cut for a user who shouldn't cut.
func TestDriftText(t *testing.T) {
	above := goalOutlook{state: stateMaintain, avg: 1754, target: 1730}
	if got, want := driftText(above, true), `Your average weight last week was 175.4 lbs, 2.4 lbs above the 173 lbs you're holding. `+
		`To get back to it, reply "light cut" (about 0.5 lbs a week), or tell me a new target.`; got != want {
		t.Errorf("above = %q", got)
	}
	if got, want := driftText(above, false), "Your average weight last week was 175.4 lbs, 2.4 lbs above the 173 lbs you're holding. "+
		"Tell me if you'd like a new target."; got != want {
		t.Errorf("no cut = %q", got)
	}
	below := goalOutlook{state: stateMaintain, avg: 1700, target: 1730}
	if got := driftText(below, false); !strings.HasSuffix(got, `3 lbs below the 173 lbs you're holding. To get back to it, reply "lean bulk" `+
		`(about 0.2 lbs a week), or tell me a new target.`) {
		t.Errorf("below = %q", got)
	}
}

// TestRateStart checks the rate's start reaches back over rows with the same
// state and daily change, a protein row or a tier with the same change, and
// stops at a new change, a new state, or a manual row; and the plan's start
// stops at the manual row where the state's start doesn't.
func TestRateStart(t *testing.T) {
	d := func(day int) pgtype.Date {
		return pgtype.Date{Time: time.Date(2026, 9, day, 0, 0, 0, 0, time.UTC), Valid: true}
	}
	delta := func(n int32) pgtype.Int4 { return pgtype.Int4{Int32: n, Valid: true} }
	tier := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
	states := []store.BodyState{
		{State: stateCut, Tier: tier(tierManual), StartDate: d(1)},
		{State: stateCut, Tier: tier("moderate"), CalorieDelta: delta(-500), StartDate: d(3)},
		{State: stateCut, Tier: tier("moderate"), CalorieDelta: delta(-500), StartDate: d(5)},
		{State: stateCut, Tier: tier(tierCustom), CalorieDelta: delta(-500), StartDate: d(7)},
		{State: stateCut, Tier: tier("light"), CalorieDelta: delta(-250), StartDate: d(9)},
		{State: stateMaintain, CalorieDelta: delta(0), StartDate: d(12)},
	}
	for _, c := range []struct{ day, want int }{{2, 1}, {3, 3}, {6, 3}, {8, 3}, {9, 9}, {11, 9}, {12, 12}, {20, 12}} {
		if got := rateStart(states, d(c.day)); !got.Time.Equal(d(c.want).Time) {
			t.Errorf("Sep %d: start %s, want Sep %d", c.day, got.Time.Format(time.DateOnly), c.want)
		}
	}
	if got := rateStart(nil, d(1)); got.Valid {
		t.Errorf("no states: %v", got)
	}
	// The cut's targets began Sep 3, after the manual row, though the cut
	// itself began Sep 1.
	if got := planStart(states, d(11)); !got.Time.Equal(d(3).Time) {
		t.Errorf("plan start = %s, want Sep 3", got.Time.Format(time.DateOnly))
	}
	if got := runStart(states, d(11)); !got.Time.Equal(d(1).Time) {
		t.Errorf("run start = %s, want Sep 1", got.Time.Format(time.DateOnly))
	}
}
