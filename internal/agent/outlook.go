package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/88arya/fitbot/internal/db/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The outlook is where the 7-day average weight stands against the target
// weight: whether the state moves toward it, whether it's been reached, and
// when it would be at the planned rate and at the pace of the last two weeks.
// Code works out every date, so the model only repeats them.

const (
	// outlookWeeks is how many weeks back the actual pace is measured.
	outlookWeeks = 2
	// maxOutlookDays is the furthest out a date is given.
	maxOutlookDays = 2 * 365
	// holdBand is how close to the target, in tenths of a pound, a user on
	// maintain counts as at it.
	holdBand = 10
	// driftBand is how far from the target, in tenths of a pound, a maintain
	// that began at it can go before the review says so: wider than
	// holdBand, so day-to-day water doesn't flip it back and forth.
	driftBand = 20
	// driftQuietWeeks is how many weeks apart drift notes are at least.
	driftQuietWeeks = 4
)

// goalOutlook is the numbers behind the outlook. Weights and rates are in
// tenths of a pound, rates signed a week.
type goalOutlook struct {
	state       string
	avg, target int
	// planned is the plan's rate, if hasPlan; actual the pace over the last
	// outlookWeeks weeks, if hasActual.
	planned, actual    int
	hasPlan, hasActual bool
	// plannedDelta is the plan's daily change, which dates the planned rate
	// exactly where planned is rounded to a tenth of a pound a week; 0 dates
	// it from planned.
	plannedDelta int
	// byDate is the day the user aims to reach the target by, if set.
	byDate pgtype.Date
	// start is the weight when the state began, if hasStart, which tells a
	// target passed from one set on the wrong side, and a maintain that
	// began at the target from one that began away from it.
	start    int
	hasStart bool
}

// loadOutlook works out the outlook as of day. It reports false without a
// target weight in force, a state, or a weigh-in in the last week.
func loadOutlook(ctx context.Context, q *store.Queries, userID int64, day pgtype.Date) (goalOutlook, bool, error) {
	t, err := loadWeightTrend(ctx, q, userID, day)
	if err != nil || !t.hasTarget || t.days == 0 {
		return goalOutlook{}, false, err
	}
	states, err := q.BodyStateHistory(ctx, userID)
	if err != nil {
		return goalOutlook{}, false, err
	}
	row, ok := stateRowOn(states, day)
	if !ok {
		return goalOutlook{}, false, nil
	}
	o := goalOutlook{state: row.State, avg: t.avg, target: t.target}
	if o.start, o.hasStart, err = stateStart(ctx, q, userID, runStart(states, day)); err != nil {
		return goalOutlook{}, false, err
	}
	if delta, ok := dailyDelta(row); ok && !isManual(row) {
		o.planned, o.hasPlan = weeklyTenths(delta), true
		o.plannedDelta, o.byDate = delta, row.TargetDate
	}
	before, err := loadWeightTrend(ctx, q, userID, addDays(day, -7*outlookWeeks))
	if err != nil {
		return goalOutlook{}, false, err
	}
	if before.days > 0 {
		o.actual = int(math.Round(float64(t.avg-before.avg) / outlookWeeks))
		o.hasActual = true
	}
	return o, true, nil
}

// runStart is the day the state in force on day began: the earliest of the
// consecutive rows with that state, since a new tier or protein set by hand
// saves a new row without starting the state over.
func runStart(states []store.BodyState, day pgtype.Date) pgtype.Date {
	return startOf(states, day, func(s, row store.BodyState) bool { return s.State == row.State })
}

// planStart is like runStart but stops at a manual row, so it is when code
// began working out targets for the state.
func planStart(states []store.BodyState, day pgtype.Date) pgtype.Date {
	return startOf(states, day, func(s, row store.BodyState) bool { return s.State == row.State && isManual(s) == isManual(row) })
}

// rateStart is the day the rate in force on day began: the earliest of the
// consecutive rows with its state, daily change, and manual or not, so
// protein or fat set by hand doesn't restart it but a new pace does.
func rateStart(states []store.BodyState, day pgtype.Date) pgtype.Date {
	return startOf(states, day, func(s, row store.BodyState) bool {
		return s.State == row.State && s.CalorieDelta == row.CalorieDelta && isManual(s) == isManual(row)
	})
}

// startOf walks back from the row in force on day over the rows before it,
// for as long as same reports each one continues it, and returns the
// earliest one's start.
func startOf(states []store.BodyState, day pgtype.Date, same func(s, row store.BodyState) bool) pgtype.Date {
	row, ok := stateRowOn(states, day)
	if !ok {
		return pgtype.Date{}
	}
	start := row.StartDate
	for i := len(states) - 1; i >= 0; i-- {
		s := states[i]
		if s.StartDate.Time.After(row.StartDate.Time) {
			continue
		}
		if !same(s, row) {
			break
		}
		start = s.StartDate
	}
	return start
}

// stateStart is the weight when a state began on start: the 7-day average
// then, or with no weigh-in that week, the first weigh-in after it.
func stateStart(ctx context.Context, q *store.Queries, userID int64, start pgtype.Date) (int, bool, error) {
	t, err := loadWeightTrend(ctx, q, userID, start)
	if err != nil || t.days > 0 {
		return t.avg, t.days > 0, err
	}
	first, err := q.FirstWeightSince(ctx, store.FirstWeightSinceParams{UserID: userID, First: start})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return tenths(int(first.Grams)), true, nil
}

// past reports whether the average is at or past the target in the
// direction the state moves weight.
func (o goalOutlook) past() bool {
	return o.state == stateCut && o.avg <= o.target || o.state == stateBulk && o.avg >= o.target
}

// started reports whether the state began on the far side of the target, so
// it was moving toward it.
func (o goalOutlook) started() bool {
	return o.hasStart && (o.state == stateCut && o.start > o.target || o.state == stateBulk && o.start < o.target)
}

// reached reports whether a cut or bulk has brought the average to the
// target, or a maintain holds it within holdBand.
func (o goalOutlook) reached() bool {
	if o.state == stateMaintain {
		return abs(o.avg-o.target) <= holdBand
	}
	return o.past() && (o.avg == o.target || o.started())
}

// heldAt reports whether a maintain began at the target, within driftBand,
// so it is holding the target rather than a weight away from it.
func (o goalOutlook) heldAt() bool {
	return o.state == stateMaintain && o.hasStart && abs(o.start-o.target) <= driftBand
}

// drifted reports whether a maintain that began at the target has moved
// more than driftBand from it.
func (o goalOutlook) drifted() bool {
	return o.heldAt() && abs(o.avg-o.target) > driftBand
}

// away reports whether the state moves weight away from the target: it
// began on the same side the average is on now.
func (o goalOutlook) away() bool {
	return o.past() && o.avg != o.target && o.hasStart && !o.started()
}

// eta is the day the target is reached moving rate a week from the average
// on day, and whether rate gets there within maxOutlookDays.
func (o goalOutlook) eta(rate int, day pgtype.Date) (pgtype.Date, bool) {
	need := o.target - o.avg
	if rate == 0 || need == 0 || (need > 0) != (rate > 0) {
		return pgtype.Date{}, false
	}
	return etaIn(float64(need)/float64(rate)*7, day)
}

// plannedETA is eta at the planned rate, worked out from the daily change
// when there is one, so an odd custom rate like a date's doesn't drift by
// rounding to a tenth of a pound a week. For the presets the two agree. A
// change too small to round to a tenth a week gets no date, as before.
func (o goalOutlook) plannedETA(day pgtype.Date) (pgtype.Date, bool) {
	if o.plannedDelta == 0 || o.planned == 0 {
		return o.eta(o.planned, day)
	}
	need := o.target - o.avg
	if need == 0 || (need > 0) != (o.plannedDelta > 0) {
		return pgtype.Date{}, false
	}
	return etaIn(float64(need)*caloriesPerPound/10/float64(o.plannedDelta), day)
}

// etaIn is the day days from day, at least the next, and whether that's
// within maxOutlookDays.
func etaIn(days float64, day pgtype.Date) (pgtype.Date, bool) {
	n := int(math.Round(days))
	if n > maxOutlookDays {
		return pgtype.Date{}, false
	}
	return addDays(day, max(n, 1)), true
}

// datePassed reports whether the user's target date is before day.
func (o goalOutlook) datePassed(day pgtype.Date) bool {
	return o.byDate.Valid && o.byDate.Time.Before(day.Time)
}

// dateGap compares a date the target is reached on with the user's target
// date, like ", 12 days after the Jan 20 date", in whose words ("the" or
// "your"). Within a day is on time, which is empty unless onTime. It is
// empty with no date or one that has passed.
func (o goalOutlook) dateGap(d, day pgtype.Date, whose string, onTime bool) string {
	if !o.byDate.Valid || o.datePassed(day) {
		return ""
	}
	date := whose + " " + etaDate(o.byDate, day) + " date"
	switch n := daysBetween(o.byDate, d); {
	case abs(n) <= 1 && onTime:
		return ", on time for " + date
	case abs(n) <= 1:
		return ""
	case n > 0:
		return fmt.Sprintf(", %s after %s", plural(n, "day"), date)
	default:
		return fmt.Sprintf(", %s before %s", plural(-n, "day"), date)
	}
}

// etaDate shows a date, with the year when it isn't day's.
func etaDate(d, day pgtype.Date) string {
	if d.Time.Year() != day.Time.Year() {
		return d.Time.Format("Jan 2, 2006")
	}
	return shortDate(d)
}

// weeksText says roughly how long until d, like "about 5 weeks".
func weeksText(d, day pgtype.Date) string {
	days := int(d.Time.Sub(day.Time).Hours() / 24)
	if days < 14 {
		return plural(days, "day")
	}
	return "about " + plural(int(math.Round(float64(days)/7)), "week")
}

// paceText is a weekly rate, like "0.6 lbs a week" or "+0.2 lbs a week".
func paceText(rate int) string {
	return lbs(abs(rate)) + " a week"
}

// forUser is the outlook for a text, like "At your planned 1 lbs a week,
// you'd reach 170 lbs around Dec 16; at your pace the last 2 weeks (0.6 lbs
// a week), around Jan 6." With a target date, a date that misses it says by
// how much, and once it has passed the line starts by saying so. It is empty
// when there's nothing to add to the distance the weight line already shows.
func (o goalOutlook) forUser(day pgtype.Date) string {
	target := lbs(o.target)
	switch {
	case o.state != stateMaintain && o.reached():
		return fmt.Sprintf("You've reached your %s target.", target)
	case o.away():
		return fmt.Sprintf("Your %s target is %s your average, but a %s moves away from it.", target, aboveBelow(o.target-o.avg), o.state)
	case o.state == stateMaintain, o.past():
		// Past it with no weigh-in from the start: passed it or set it on
		// the wrong side, there's no telling which.
		return ""
	}
	var parts []string
	if o.hasPlan {
		if d, ok := o.plannedETA(day); ok {
			parts = append(parts, fmt.Sprintf("at your planned %s, you'd reach %s around %s%s", paceText(o.planned), target, etaDate(d, day),
				o.dateGap(d, day, "your", false)))
		}
	}
	if o.hasActual {
		d, ok := o.eta(o.actual, day)
		switch {
		case ok && len(parts) > 0:
			parts = append(parts, fmt.Sprintf("at your pace the last %d weeks (%s), around %s%s", outlookWeeks, paceText(o.actual), etaDate(d, day),
				o.dateGap(d, day, "your", true)))
		case ok:
			parts = append(parts, fmt.Sprintf("at your pace the last %d weeks (%s), you'd reach %s around %s%s", outlookWeeks,
				paceText(o.actual), target, etaDate(d, day), o.dateGap(d, day, "your", true)))
		case o.actual == 0 || (o.target-o.avg > 0) != (o.actual > 0):
			parts = append(parts, fmt.Sprintf("the last %d weeks moved %s a week, not toward it yet", outlookWeeks, signedLbs(o.actual)))
		}
	}
	passed := ""
	if o.datePassed(day) {
		passed = fmt.Sprintf("Your %s date for %s has passed.", etaDate(o.byDate, day), target)
	}
	if len(parts) == 0 {
		return passed
	}
	return strings.TrimSpace(passed + " " + upperFirst(strings.Join(parts, "; ")) + ".")
}

// forModel is the outlook for a tool result or the prompt.
func (o goalOutlook) forModel(day pgtype.Date) string {
	s := fmt.Sprintf("target weight %s, 7-day average %s", lbs(o.target), lbs(o.avg))
	switch {
	case o.state != stateMaintain && o.reached():
		return s + "; reached. Suggest maintain to hold it, or a new target"
	case o.away():
		return s + fmt.Sprintf("; the target is %s the average, so the %s moves away from it", aboveBelow(o.target-o.avg), o.state)
	case o.state == stateMaintain && o.reached():
		return s + "; holding at it on maintain"
	case o.drifted():
		fix := "a light cut"
		if o.avg < o.target {
			fix = "a lean bulk"
		}
		return s + fmt.Sprintf("; maintain began at the target but the average has drifted %s %s it; %s would bring it back, "+
			"if set_state allows it",
			lbs(abs(o.avg-o.target)), aboveBelow(o.avg-o.target), fix)
	case o.heldAt():
		return s + "; maintain began at the target and the average is within normal day-to-day change of it"
	case o.state == stateMaintain:
		return s + "; maintain won't move toward it, a cut or bulk would"
	case o.past():
		return s + fmt.Sprintf("; the average is %s the target, and there's no weigh-in from when the %s began to tell whether "+
			"they passed it", aboveBelow(o.avg-o.target), o.state)
	}
	if o.hasPlan {
		if d, ok := o.plannedETA(day); ok {
			s += fmt.Sprintf("; at the planned %s a week, reached around %s (%s)%s", signedLbs(o.planned), etaDate(d, day), weeksText(d, day),
				o.dateGap(d, day, "the", true))
		} else {
			s += fmt.Sprintf("; the planned %s a week takes more than 2 years", signedLbs(o.planned))
		}
	}
	if o.hasActual {
		if d, ok := o.eta(o.actual, day); ok {
			s += fmt.Sprintf("; at the last %d weeks' pace of %s a week, around %s (%s)%s", outlookWeeks, signedLbs(o.actual), etaDate(d, day),
				weeksText(d, day), o.dateGap(d, day, "the", true))
		} else if o.actual == 0 || (o.target-o.avg > 0) != (o.actual > 0) {
			s += fmt.Sprintf("; the last %d weeks' pace of %s a week isn't moving toward it", outlookWeeks, signedLbs(o.actual))
		} else {
			s += fmt.Sprintf("; the last %d weeks' pace of %s a week doesn't get there within 2 years", outlookWeeks, signedLbs(o.actual))
		}
	} else {
		s += fmt.Sprintf("; no pace yet, it needs a weigh-in %d weeks ago", outlookWeeks)
	}
	if o.datePassed(day) {
		s += fmt.Sprintf("; the user aimed to reach it by %s, which has passed; offer a new date (set_state by_date) or a pace", etaDate(o.byDate, day))
	}
	return s + ". Give these dates as given; never work one out yourself"
}

func aboveBelow(d int) string {
	if d > 0 {
		return "above"
	}
	return "below"
}

// outlookFor is the outlook as of day for the model, or empty.
func (a *Agent) outlookFor(ctx context.Context, q *store.Queries, userID int64, day pgtype.Date) (string, error) {
	o, ok, err := loadOutlook(ctx, q, userID, day)
	if err != nil || !ok {
		return "", err
	}
	return "Target weight outlook: " + o.forModel(day) + ".", nil
}
