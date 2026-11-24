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

// The weekly review goes out on Monday with the summary and compares the last
// two Monday-to-Sunday weeks' change in average weight with the rate the plan
// expects. One odd week is only noted, since water and food volume move
// weight for days. Two weeks off the same way, with enough logged and calories
// near the target, move the maintenance estimate by a small step. Targets
// change only in this text, so a user always hears why, and a target_reviews
// row keeps a review to once a week however many times its text is built.
// The review also works out the targets again once the average weight has
// moved retargetBand from the weight they were worked out at, so maintenance
// follows the weight and the adjustment holds only what reviews learned.

const (
	kindReview = "target_review"
	// reviewTolerance is how far from the planned rate a week can be and
	// still be on track, in tenths of a pound.
	reviewTolerance = 3
	// reviewWeighIns is how many days a week must be weighed, and
	// reviewLogged how many must have calories logged.
	reviewWeighIns = 3
	reviewLogged   = 5
	// reviewIntakeRange is how far average calories can be from the target
	// for the target to be what was tested.
	reviewIntakeRange = 200
	// reviewMinStep and reviewMaxStep bound a change, in calories a day.
	// reviewStepCalories is half what a tenth of a pound a week is worth, so
	// a change closes half the gap and the next review sees what it did.
	reviewMinStep      = 100
	reviewMaxStep      = 200
	reviewStepCalories = caloriesPerWeeklyPound / 20
	// retargetBand is how far, in tenths of a pound, the week's average can
	// move from the weight the targets were worked out at before the review
	// works them out again.
	retargetBand = 50
)

// reviewCheck is one review's numbers. Changes are in tenths of a pound.
type reviewCheck struct {
	// planned is the plan's change a week, last the latest week's, and before
	// the week before that's.
	planned, last, before int
	// hasLast and hasBefore say each week had enough weigh-ins, and settled
	// that the plan was unchanged for both weeks being compared.
	hasLast, hasBefore, settled bool
	// logged says both weeks have calories logged, and near that both
	// averages were close to the target.
	logged, near bool
}

// reviewVerdict is what a review decided. step is the change to maintenance,
// signed.
type reviewVerdict struct {
	outcome string
	step    int
}

// judge decides a review from its numbers.
func (r reviewCheck) judge() reviewVerdict {
	if !r.hasLast {
		return reviewVerdict{outcome: "unknown"}
	}
	off := r.last - r.planned
	if abs(off) <= reviewTolerance {
		return reviewVerdict{outcome: "on_track"}
	}
	prev := r.before - r.planned
	sustained := r.hasBefore && r.settled && abs(prev) > reviewTolerance && (off > 0) == (prev > 0)
	if !sustained {
		return reviewVerdict{outcome: "watching"}
	}
	if !r.logged || !r.near {
		return reviewVerdict{outcome: "held"}
	}
	gap := float64(abs(off)+abs(prev)) / 2
	step := int(math.Round(gap*reviewStepCalories/50)) * 50
	step = min(max(step, reviewMinStep), reviewMaxStep)
	// Gaining faster than planned means maintenance is lower than thought.
	if off > 0 {
		step = -step
	}
	return reviewVerdict{outcome: "changed", step: step}
}

func abs(n int) int {
	return max(n, -n)
}

// reviewText is the week's review, run once and stored. It is empty when
// there is nothing to tell the user.
func (a *Agent) reviewText(ctx context.Context, user store.User, day pgtype.Date) (string, error) {
	var body string
	err := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		q := a.Store.WithTx(tx)
		if _, err := q.LockUser(ctx, user.ID); err != nil {
			return err
		}
		week := addDays(weekStart(day), -7)
		old, err := q.TargetReview(ctx, store.TargetReviewParams{UserID: user.ID, WeekStart: week})
		if err == nil {
			body = old.Body
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		fresh, err := q.GetUser(ctx, user.ID)
		if err != nil {
			return err
		}
		body, err = a.runReview(ctx, q, fresh, week, day)
		return err
	})
	return body, err
}

// runReview reviews the week starting on week and records the outcome.
func (a *Agent) runReview(ctx context.Context, q *store.Queries, user store.User, week, today pgtype.Date) (string, error) {
	states, err := q.BodyStateHistory(ctx, user.ID)
	if err != nil {
		return "", err
	}
	row, ok := stateRowOn(states, today)
	if !ok || isManual(row) {
		return "", nil
	}
	delta, ok := dailyDelta(row)
	if !ok {
		return "", nil
	}
	last, err := q.LatestTargetChange(ctx, user.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// The newest change to the plan, leaving out targets worked out again
	// only for a new weight.
	plan, err := q.LatestPlanChange(ctx, user.ID)
	if err != nil {
		return "", err
	}
	sunday := addDays(week, 6)
	recent, err := loadWeightTrend(ctx, q, user.ID, sunday)
	if err != nil {
		return "", err
	}
	// A cut or bulk that got to the target weight is done: the review says
	// so and changes nothing, since going past it isn't what the plan is for.
	o, hasOutlook, err := loadOutlook(ctx, q, user.ID, sunday)
	if err != nil {
		return "", err
	}
	// The outlook is as of Sunday, so a state changed since then (this
	// morning, say) isn't the one it judged.
	sameState := hasOutlook && o.state == row.State
	if sameState && row.State != stateMaintain && recent.days >= reviewWeighIns && o.reached() {
		body := fmt.Sprintf("You've reached your %s target: your average weight last week was %s. Want to hold it there? "+
			"Reply \"maintain\" and I'll set your calories to maintenance, or tell me a new target.", lbs(recent.target), lbs(recent.avg))
		if err := q.InsertTargetReview(ctx, store.InsertTargetReviewParams{UserID: user.ID, WeekStart: week, Outcome: "reached", Body: body}); err != nil {
			return "", err
		}
		return body, nil
	}
	// A break in either week means the weeks don't show what the targets do,
	// so nothing changes and nothing is said.
	paused, err := loadPauses(ctx, q, user.ID, addDays(week, -7), sunday)
	if err != nil {
		return "", err
	}
	if len(paused) > 0 {
		return "", q.InsertTargetReview(ctx, store.InsertTargetReviewParams{UserID: user.ID, WeekStart: week, Outcome: "held"})
	}
	earlier, err := loadWeightTrend(ctx, q, user.ID, addDays(sunday, -7))
	if err != nil {
		return "", err
	}
	r := reviewCheck{
		planned:   weeklyTenths(delta),
		last:      recent.avg - recent.prev,
		before:    earlier.avg - earlier.prev,
		hasLast:   recent.days >= reviewWeighIns && recent.prevDays >= reviewWeighIns,
		hasBefore: earlier.days >= reviewWeighIns && earlier.prevDays >= reviewWeighIns,
		// Both weeks have to have run on the current targets. Targets
		// worked out again for a new weight keep the plan, so they don't
		// count.
		settled: !plan.LocalDate.Time.After(addDays(week, -7).Time),
	}
	// A week that didn't all run at the current rate can't be judged
	// against it, so the review says nothing.
	if rateStart(states, today).Time.After(week.Time) {
		r.hasLast = false
	}
	logged := true
	near := true
	var average int
	for _, first := range []pgtype.Date{addDays(week, -7), week} {
		rows, err := q.IntakeDaily(ctx, store.IntakeDailyParams{UserID: user.ID, Metric: "calories", First: first, Last: addDays(first, 6)})
		if err != nil {
			return "", err
		}
		total := 0
		for _, d := range rows {
			total += int(d.Total)
		}
		if len(rows) < reviewLogged {
			logged = false
			continue
		}
		if avg := total / len(rows); abs(avg-int(last.Calories)) > reviewIntakeRange {
			near, average = false, avg
		}
	}
	r.logged, r.near = logged, near

	// The numbers above judge the targets the weeks ran on. With the average
	// far enough from the weight those were worked out at, they're worked
	// out again at it, keeping what reviews learned, and anything the review
	// changes goes on top of them.
	tested := int(last.Calories)
	retarget := ""
	if from := tenths(int(last.WeightGrams)); retargetDue(recent.days, recent.avg, from) {
		detail := fmt.Sprintf("your average weight went from %s to %s", lbs(from), lbs(recent.avg))
		res, _, err := a.updateTargets(ctx, q, user, today, targetOpts{reason: "weight", detail: detail, grams: gramsOf(recent.avg)})
		if err != nil {
			return "", err
		}
		if res != nil {
			retarget, last = retargetText(from, recent.avg, res), res.change
		}
	}

	v := r.judge()
	moved := fmt.Sprintf("Your average weight changed %s last week and %s the week before, against %s a week planned",
		signedLbs(r.last), signedLbs(r.before), signedLbs(r.planned))
	var body string
	var changeID pgtype.Int8
	switch v.outcome {
	case "watching":
		body = fmt.Sprintf("Progress check: your average weight changed %s last week, against %s a week planned. One week can just be water, "+
			"so no change yet. I'll look again next Monday.", signedLbs(r.last), signedLbs(r.planned))
	case "held":
		if !r.logged {
			body = fmt.Sprintf("%s. I need calories logged at least %d days a week to tell if your target is off, so no change yet.", moved, reviewLogged)
		} else {
			body = fmt.Sprintf("%s. Your calories averaged %s against a %s target, so the target wasn't really tested. No change yet.",
				moved, commas(average), commas(tested))
		}
	case "changed":
		step := v.step
		if floor := minCalories(user.Sex.String); int(last.Calories)+step < floor {
			step = floor - int(last.Calories)
		}
		if step >= 0 && v.step < 0 {
			v.outcome = "held"
			body = fmt.Sprintf("%s. Your target is already at the %s cal minimum, so I can't lower it. Consider a slower rate.",
				moved, commas(minCalories(user.Sex.String)))
			break
		}
		adjustment := int(last.Adjustment) + step
		detail := fmt.Sprintf("weekly review: weight changed %s then %s against %s a week planned", signedLbs(r.before), signedLbs(r.last), signedLbs(r.planned))
		res, _, err := a.updateTargets(ctx, q, user, today, targetOpts{reason: "review", detail: detail, adjustment: &adjustment, keepEstimate: true})
		if err != nil {
			return "", err
		}
		if res == nil {
			return "", nil
		}
		changeID = pgtype.Int8{Int64: res.change.ID, Valid: true}
		verb := "raised"
		if step < 0 {
			verb, step = "lowered", -step
		}
		body = fmt.Sprintf("%s. That's two weeks off pace, so I %s your calories by %s, from %s to %s. New targets: %s.",
			moved, verb, commas(step), commas(int(last.Calories)), commas(int(res.change.Calories)), targetLine(res.change))
	}
	// A maintain that began at the target and has drifted from it gets a
	// note, at most every driftQuietWeeks, suggesting how to get back. Code
	// never switches the state itself, and a week that changed calories
	// already says enough.
	drifted := false
	if sameState && recent.days >= reviewWeighIns && o.drifted() && v.outcome != "changed" {
		noted, err := q.DriftedSince(ctx, store.DriftedSinceParams{UserID: user.ID, Since: addDays(week, -7*(driftQuietWeeks-1))})
		if err != nil {
			return "", err
		}
		if !noted {
			// Suggest a light cut only if set_state would set one.
			limit, _ := deficitLimit(int(last.Tdee+last.Adjustment), recent.avg, user.Sex.String)
			note := driftText(o, cutRefusal(user, today, gramsOf(recent.avg)) == "" && limit >= -tierDeltas["light"])
			drifted = true
			if body == "" {
				body = note
			} else {
				body += " " + note
			}
		}
	}
	if retarget != "" {
		body = strings.TrimSpace(retarget + " " + body)
	}
	if err := q.InsertTargetReview(ctx, store.InsertTargetReviewParams{UserID: user.ID, WeekStart: week, Outcome: v.outcome, Body: body,
		ChangeID: changeID, Drifted: drifted}); err != nil {
		return "", err
	}
	return body, nil
}

// retargetDue reports whether a week with days weighed and an average of avg
// has moved far enough, either way, from from, the weight the targets were
// worked out at, to work them out again. Weights are in tenths of a pound.
func retargetDue(days, avg, from int) bool {
	return days >= reviewWeighIns && abs(avg-from) >= retargetBand
}

// retargetText says the targets were worked out again for a new average
// weight, like "Your average weight is down 5 lbs since your targets were
// last worked out (175 lbs to 170 lbs), so I updated them for it: 2,200 cal,
// 170 g protein, 247 g carbs, 59 g fat.", and why a cut moved if the new
// weight made it unsafe.
func retargetText(from, to int, res *targetResult) string {
	dir := "down"
	if to > from {
		dir = "up"
	}
	s := fmt.Sprintf("Your average weight is %s %s since your targets were last worked out (%s to %s), so I updated them for it: %s.",
		dir, lbs(abs(to-from)), lbs(from), lbs(to), targetLine(res.change))
	switch {
	case res.held:
		s += ` At this weight a cut isn't safe anymore, so your calories are at maintenance. Reply "maintain" to make it official, ` +
			"or tell me a new target."
	case res.limited:
		s += fmt.Sprintf(" The deficit came down to %s cal a day, the most that's safe at your weight.", commas(int(-res.change.CalorieDelta)))
	}
	return s
}

// driftText is the note for a maintain that drifted from its target, like
// "Your average weight last week was 175.4 lbs, 2.4 lbs above the 173 lbs
// you're holding. To get back to it, reply "light cut" (about 0.5 lbs a
// week), or tell me a new target." canCut is false for a user who
// shouldn't cut, who is only asked about the target.
func driftText(o goalOutlook, canCut bool) string {
	off := o.avg - o.target
	s := fmt.Sprintf("Your average weight last week was %s, %s %s the %s you're holding.", lbs(o.avg), lbs(abs(off)), aboveBelow(off), lbs(o.target))
	state, tier := stateBulk, "lean"
	if off > 0 {
		if !canCut {
			return s + " Tell me if you'd like a new target."
		}
		state, tier = stateCut, "light"
	}
	return s + fmt.Sprintf(" To get back to it, reply %q (about %s a week), or tell me a new target.",
		planName(state, pgtype.Text{String: tier, Valid: true}), lbs(weeklyTenths(abs(tierDeltas[tier]))))
}
