package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/88arya/fitbot/internal/db/store"
	"github.com/88arya/fitbot/internal/llm"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// object builds a strict-mode JSON schema: every property is required, and
// optional ones are made nullable instead.
func object(props map[string]any) map[string]any {
	required := make([]string, 0, len(props))
	for k := range props {
		required = append(required, k)
	}
	// A stable order keeps requests identical, which prompt caching needs.
	sort.Strings(required)
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

// call is one tool call being applied. q is bound to the call's
// transaction.
type call struct {
	q      *store.Queries
	userID int64
	// msgID is the inbound text being answered, and actionID the action row
	// recording this call.
	msgID, actionID int64
	// undo is set by a handler whose change can be reversed, to what
	// reverses it.
	undo *undoRecord
}

// tool is one function the model can call. run decodes the arguments and
// applies the call.
type tool struct {
	spec llm.Tool
	run  func(a *Agent, ctx context.Context, c *call, raw []byte) (string, error)
}

// handle wraps fn so its arguments are decoded into T first. Unknown fields
// and wrong types come back as errors the model can correct.
func handle[T any](fn func(*Agent, context.Context, *call, T) (string, error)) func(*Agent, context.Context, *call, []byte) (string, error) {
	return func(a *Agent, ctx context.Context, c *call, raw []byte) (string, error) {
		var args T
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&args); err != nil {
			return fmt.Sprintf("error: invalid arguments: %v", err), nil
		}
		return fn(a, ctx, c, args)
	}
}

var tools = []tool{
	{
		spec: llm.Tool{
			Name:        "set_profile",
			Description: "Save the user's profile fields and check-in settings. Pass null for fields that are not changing.",
			Parameters: object(map[string]any{
				"name":      map[string]any{"type": []string{"string", "null"}, "description": "What the user wants to be called, capitalized normally."},
				"timezone":  map[string]any{"type": []string{"string", "null"}, "description": "IANA timezone, like America/Toronto."},
				"wake_time": map[string]any{"type": []string{"string", "null"}, "description": "When the user usually wakes up, 24-hour HH:MM."},
				"height_ft": map[string]any{"type": []string{"number", "null"}, "description": "Height's feet, as the user said it, like 5 for 5'10\"."},
				"height_in": map[string]any{"type": []string{"number", "null"}, "description": "Height's inches, as the user said it, with height_ft."},
				"height_cm": map[string]any{"type": []string{"number", "null"}, "description": "Height in cm, only if the user said cm."},
				"age":       map[string]any{"type": []string{"integer", "null"}, "description": "The user's age in years."},
				"sex":       map[string]any{"type": []string{"string", "null"}, "enum": []any{"male", "female", nil}, "description": "For the calorie formula."},
				"activity": map[string]any{"type": []string{"string", "null"}, "enum": append(anySlice(activityLevels), nil),
					"description": "How active the user is: sedentary (desk job, little exercise), light (1-3 days a week), moderate (3-5), active (6-7), very_active (hard daily training or a physical job)."},
				"bedtime": map[string]any{"type": []string{"string", "null"}, "description": "When the user usually goes to bed, 24-hour HH:MM."},
				"morning_checkin": map[string]any{"type": []string{"string", "null"},
					"description": "When the morning check-in goes, 24-hour HH:MM, or default to send it at the wake time."},
				"night_checkin": map[string]any{"type": []string{"string", "null"},
					"description": "When the night check-in goes, 24-hour HH:MM, or default to send it 30 minutes before bedtime."},
				"mute_until": map[string]any{"type": []string{"string", "null"},
					"description": "Mute every scheduled text until this local time, YYYY-MM-DD HH:MM, or off to unmute."},
			}),
		},
		run: handle((*Agent).setProfile),
	},
	{
		spec: llm.Tool{
			Name: "set_state",
			Description: "Set whether the user is bulking, maintaining, or cutting, and how fast. A change starts today; earlier " +
				"days keep the state they had. Code works out and saves their calorie and macro targets from it, and refuses a " +
				"rate that isn't safe for them. Calories are judged at or above the goal on a bulk, at or under it otherwise.",
			Parameters: object(map[string]any{
				"state": map[string]any{"type": "string", "enum": bodyStates},
				"tier": map[string]any{"type": []string{"string", "null"}, "enum": tierNames,
					"description": "Cut: light, moderate, aggressive, or extreme. Bulk: lean, standard, or dirty. manual means the user " +
						"sets their own goals, for any state. auto leaves manual so code works out targets again: enough on maintain; " +
						"on a cut or bulk the pace is then asked. null keeps the current rate (and keeps manual), or leaves it to be asked."},
				"daily_calories": map[string]any{"type": []string{"number", "null"},
					"description": "A custom daily deficit or surplus the user named, positive either way, like 400. null otherwise."},
				"weekly_rate": map[string]any{"type": []string{"number", "null"},
					"description": "A custom pace the user named, like 1.5 for 1.5 lbs a week, positive either way. null otherwise."},
				"rate_unit": map[string]any{"type": []string{"string", "null"}, "enum": []any{"lbs", "kg", nil},
					"description": "weekly_rate's unit; null for lbs."},
				"by_date": map[string]any{"type": []string{"string", "null"},
					"description": "A date the user wants to reach their target weight by, YYYY-MM-DD. Code works out the daily rate " +
						"from it. Needs a target weight (set_goals, the same reply is fine) and a weigh-in. A month alone means its 1st. " +
						"null otherwise."},
			}),
		},
		run: handle((*Agent).setState),
	},
	{
		spec: llm.Tool{
			Name: "set_goals",
			Description: "Set or change the user's goals. List only the metrics that are changing. A change starts today; " +
				"earlier days keep the goal they had. Only save amounts the user gave.",
			Parameters: object(map[string]any{
				"goals": map[string]any{"type": "array", "items": object(map[string]any{
					"metric": map[string]any{"type": "string", "enum": metricNames()},
					"value": map[string]any{"type": []string{"number", "null"},
						"description": "The amount in unit. Daily for calories, macros, and water; nightly hours for sleep; a single target for weight. " +
							"null stops tracking the metric, like when the user says none."},
					"unit": map[string]any{"type": []string{"string", "null"}, "enum": goalUnits(),
						"description": "cal for calories; g for protein, carbs, and fat; ml, l, or oz for water; hours for sleep; lbs or kg for weight. null uses the first of these."},
				})},
			}),
		},
		run: handle((*Agent).setGoals),
	},
	{
		spec: llm.Tool{
			Name: "log_intake",
			Description: "Add amounts the user ate or drank to their daily totals, using only the amounts they gave. Never estimate: " +
				"if they gave no amount, don't call this; ask for one. Protein, carbs, and fat are logged only if the user tracks them.",
			Parameters: object(map[string]any{
				"calories": map[string]any{"type": []string{"number", "null"}, "description": "Calories (kcal), or null if not given."},
				"protein":  map[string]any{"type": []string{"number", "null"}, "description": "Grams of protein, or null if not given."},
				"carbs":    map[string]any{"type": []string{"number", "null"}, "description": "Grams of carbs, or null if not given."},
				"fat":      map[string]any{"type": []string{"number", "null"}, "description": "Grams of fat, or null if not given."},
				"water":    map[string]any{"type": []string{"number", "null"}, "description": "Water in water_unit, or null if not given."},
				"water_unit": map[string]any{"type": []string{"string", "null"}, "enum": []any{"ml", "l", "oz", nil},
					"description": "The unit the user gave water in; null for ml."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day it counts toward, YYYY-MM-DD, when they name one like \"yesterday\". null for today."},
			}),
		},
		run: handle((*Agent).logIntake),
	},
	{
		spec: llm.Tool{
			Name:        "log_food",
			Description: "Log a food or drink the user saved, by its name in Saved foods, adding its saved amounts to the day's totals.",
			Parameters: object(map[string]any{
				"name": map[string]any{"type": "string", "description": "The saved name, as listed in Saved foods."},
				"servings": map[string]any{"type": []string{"number", "null"},
					"description": "How many servings the user had, like 2 or 0.5, if they said; null for one."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day it counts toward, YYYY-MM-DD, when they name one like \"yesterday\". null for today."},
			}),
		},
		run: handle((*Agent).logFood),
	},
	{
		spec: llm.Tool{
			Name: "save_food",
			Description: "Save a food or drink by name with its amounts, so the user can log it again by naming it; or remove one. " +
				"Saving a name that exists replaces it. Use only amounts the user gave, or ones they just logged.",
			Parameters: object(map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"set", "remove"}},
				"name": map[string]any{"type": "string",
					"description": "Short lowercase name the user will text, like \"usual breakfast\", \"protein shake\", or \"bottle\"."},
				"calories": map[string]any{"type": []string{"number", "null"}, "description": "set only: calories (kcal), or null."},
				"protein":  map[string]any{"type": []string{"number", "null"}, "description": "set only: grams of protein, or null."},
				"carbs":    map[string]any{"type": []string{"number", "null"}, "description": "set only: grams of carbs, or null."},
				"fat":      map[string]any{"type": []string{"number", "null"}, "description": "set only: grams of fat, or null."},
				"water":    map[string]any{"type": []string{"number", "null"}, "description": "set only: water in water_unit, or null."},
				"water_unit": map[string]any{"type": []string{"string", "null"}, "enum": []any{"ml", "l", "oz", nil},
					"description": "The unit the user gave water in; null for ml."},
			}),
		},
		run: handle((*Agent).saveFood),
	},
	{
		spec: llm.Tool{
			Name: "set_pause",
			Description: "Pause tracking for a break like a vacation, a sick week, or a deload: the days plan no sessions, aren't " +
				"judged against goals, and don't break streaks. Or end a pause early when the user is back.",
			Parameters: object(map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"set", "end"},
					"description": "set starts or changes a pause; end ends the one covering first_date (or today) as of yesterday, " +
						"or cancels it if it hasn't started."},
				"first_date": map[string]any{"type": []string{"string", "null"},
					"description": "The first paused local day, YYYY-MM-DD; null for today. For end, a day the pause covers, or null."},
				"last_date": map[string]any{"type": []string{"string", "null"},
					"description": "set only: the last paused day, YYYY-MM-DD, the day before they're back."},
				"reason": map[string]any{"type": []string{"string", "null"},
					"description": "set only: a word or two for it, like vacation or sick, if the user said."},
			}),
		},
		run: handle((*Agent).setPause),
	},
	{
		spec: llm.Tool{
			Name: "log_sleep",
			Description: "Log a night of sleep, using only what the user said. Give hours, or bedtime and wake_time, or all three; " +
				"with only the two times, the hours are worked out from them. Never estimate.",
			Parameters: object(map[string]any{
				"hours":     map[string]any{"type": []string{"number", "null"}, "description": "Hours slept, or null if not given."},
				"bedtime":   map[string]any{"type": []string{"string", "null"}, "description": "When they went to bed, 24-hour HH:MM, or null."},
				"wake_time": map[string]any{"type": []string{"string", "null"}, "description": "When they woke up, 24-hour HH:MM, or null."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day they woke up, YYYY-MM-DD, for a night before last night. null for last night."},
			}),
		},
		run: handle((*Agent).logSleep),
	},
	{
		spec: llm.Tool{
			Name: "log_workout",
			Description: "Log whether the user worked out on a day: done, or skipped. Leave sessions null to cover the day's " +
				"planned sessions; a workout on a day with nothing planned counts as extra.",
			Parameters: object(map[string]any{
				"status": map[string]any{"type": "string", "enum": workoutStatuses},
				"sessions": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"},
					"description": "The sessions done or skipped, with the schedule's names, like [\"legs\"], only if the user said " +
						"which. null for the day's planned sessions not logged yet."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day it happened, YYYY-MM-DD, when they name one like \"yesterday\". null for today."},
			}),
		},
		run: handle((*Agent).logWorkout),
	},
	{
		spec: llm.Tool{
			Name: "set_supplement",
			Description: "Add a supplement the user takes, or change it, by name, with its whole plan; or remove one; or save " +
				"that the user takes none. A change starts today.",
			Parameters: object(map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"set", "remove", "none"},
					"description": "set adds or changes one; remove stops it; none means the user takes no supplements."},
				"name": map[string]any{"type": []string{"string", "null"},
					"description": "Short lowercase name, like creatine or fish oil. null only for none."},
				"dose": map[string]any{"type": []string{"string", "null"},
					"description": "set only: the dose as the user said it, like \"5 g\", or null if they gave none."},
				"time": map[string]any{"type": []string{"string", "null"},
					"description": "set only: 24-hour HH:MM, morning (at wake time), night (at bedtime), or null for any time."},
				"days": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string", "enum": weekdays},
					"description": "set only: the weekdays it's taken on, or null for every day."},
			}),
		},
		run: handle((*Agent).setSupplement),
	},
	{
		spec: llm.Tool{
			Name:        "log_supplement",
			Description: "Log supplements the user took or skipped on a day.",
			Parameters: object(map[string]any{
				"names": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"},
					"description": "Supplements by their names on the list, or null for everything due that day and not logged yet."},
				"status": map[string]any{"type": "string", "enum": supplementStatuses},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day it was for, YYYY-MM-DD, when they name one like \"yesterday\". null for today."},
			}),
		},
		run: handle((*Agent).logSupplement),
	},
	{
		spec: llm.Tool{
			Name:        "log_weight",
			Description: "Log a weigh-in, using the number the user gave. Never estimate: if they gave no number, ask for one.",
			Parameters: object(map[string]any{
				"weight": map[string]any{"type": "number", "description": "The weight in unit."},
				"unit": map[string]any{"type": []string{"string", "null"}, "enum": []any{"lbs", "kg", nil},
					"description": "kg only if the user said kg; null for lbs."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day they weighed in, YYYY-MM-DD, when they name one like \"yesterday\". null for today."},
			}),
		},
		run: handle((*Agent).logWeight),
	},
	{
		spec: llm.Tool{
			Name: "get_day",
			Description: "Look up one day: totals against goals (and what's left, for today), everything logged with ids, the " +
				"training plan and workouts, supplements taken or due, and the weight.",
			Parameters: object(map[string]any{
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day, YYYY-MM-DD, like yesterday's date. null for today."},
			}),
		},
		run: handle((*Agent).getDay),
	},
	{
		spec: llm.Tool{
			Name: "get_stats",
			Description: "Work out how the user did on one metric over a period: average, total, days on goal, current and best " +
				"streak, and the period before to compare. Workouts give planned sessions done, skipped, and missed, and extras, " +
				"by session; supplements give due doses taken; weight gives the 7-day average, its change over the period, and " +
				"the distance to the target.",
			Parameters: object(map[string]any{
				"metric": map[string]any{"type": "string", "enum": statsMetrics},
				"name": map[string]any{"type": []string{"string", "null"},
					"description": "workout: one session, like legs; supplement: one supplement, like creatine. null for all."},
				"period": map[string]any{"type": "string", "enum": statsPeriods,
					"description": "last_days: days days ending today; this_week and last_week run Monday to Sunday; this_month " +
						"and last_month; dates: first to last."},
				"days": map[string]any{"type": []string{"integer", "null"},
					"description": "last_days only: how many days ending today, like 14 for the last 2 weeks."},
				"first": map[string]any{"type": []string{"string", "null"}, "description": "dates only: the first day, YYYY-MM-DD."},
				"last": map[string]any{"type": []string{"string", "null"},
					"description": "dates only: the last day, YYYY-MM-DD, or null for today."},
			}),
		},
		run: handle((*Agent).getStats),
	},
	{
		spec: llm.Tool{
			Name: "get_plan",
			Description: "Look up the user's plan: state and rate, targets and how they were worked out, weight against what was " +
				"planned by now, the latest weekly review, why targets changed, and when they'd reach their target weight.",
			Parameters: object(map[string]any{}),
		},
		run: handle((*Agent).getPlan),
	},
	{
		spec: llm.Tool{
			Name:        "edit_log",
			Description: "Change a logged amount, night of sleep, workout, supplement log, or weigh-in. Pass null for the fields that are not changing.",
			Parameters: object(map[string]any{
				"type": map[string]any{"type": "string", "enum": logTypes},
				"id": map[string]any{"type": []string{"integer", "null"},
					"description": "The entry's id, or null for the most recent of this type (for sleep, the latest night; for a workout or supplement, the latest day's)."},
				"amount": map[string]any{"type": []string{"number", "null"}, "description": "The corrected amount, in unit."},
				"unit": map[string]any{"type": []string{"string", "null"}, "enum": intakeUnits,
					"description": "cal for calories; g for protein, carbs, and fat; ml, l, or oz for water; hours for sleep; lbs or kg for weight. null means cal, g, ml, hours, or lbs."},
				"bedtime": map[string]any{"type": []string{"string", "null"},
					"description": "Sleep only: the corrected bedtime, 24-hour HH:MM."},
				"wake_time": map[string]any{"type": []string{"string", "null"},
					"description": "Sleep only: the corrected wake time, 24-hour HH:MM."},
				"status": map[string]any{"type": []string{"string", "null"}, "enum": []any{"done", "taken", "skipped", nil},
					"description": "Workout (done or skipped) or supplement (taken or skipped) only: the corrected status."},
				"sessions": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"},
					"description": "Workout only: the corrected sessions."},
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "Move the entry to this local day, YYYY-MM-DD, like when the user says it was yesterday. For sleep, the day they woke up."},
			}),
		},
		run: handle((*Agent).editLog),
	},
	{
		spec: llm.Tool{
			Name:        "delete_log",
			Description: "Delete a logged amount, night of sleep, workout, supplement log, or weigh-in.",
			Parameters: object(map[string]any{
				"type": map[string]any{"type": "string", "enum": logTypes},
				"id": map[string]any{"type": []string{"integer", "null"},
					"description": "The entry's id, or null for the most recent of this type (for sleep, the latest night; for a workout or supplement, the latest day's)."},
			}),
		},
		run: handle((*Agent).deleteLog),
	},
	{
		spec: llm.Tool{
			Name: "set_schedule",
			Description: "Save the user's whole training schedule, starting today. It replaces the old one; skips and moves from " +
				"today on are cleared.",
			Parameters: object(map[string]any{
				"kind": map[string]any{"type": []string{"string", "null"}, "enum": []any{"weekly", "rotation", nil},
					"description": "weekly pins sessions to weekdays; rotation is a cycle of days that repeats regardless of weekday. " +
						"null if the user doesn't follow a schedule."},
				"days": map[string]any{"type": "array", "description": "Weekly: each training day, once. Rotation: every day of the cycle in order.",
					"items": object(map[string]any{
						"weekday": map[string]any{"type": []string{"string", "null"}, "enum": append(anySlice(weekdays), nil),
							"description": "Weekly only; null for a rotation."},
						"sessions": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
							"description": "Session names, like [\"legs\", \"cardio\"], or [\"rest\"] for a rest day."},
						"time": map[string]any{"type": []string{"string", "null"},
							"description": "This day's training time, 24-hour HH:MM, if it differs from training_time."},
					})},
				"cycle_day_today": map[string]any{"type": []string{"integer", "null"},
					"description": "Rotation only: which day of the cycle today is, from 1, if the user said. null for day 1."},
				"training_time": map[string]any{"type": []string{"string", "null"},
					"description": "When the user usually trains, 24-hour HH:MM, or null."},
			}),
		},
		run: handle((*Agent).setSchedule),
	},
	{
		spec: llm.Tool{
			Name:        "plan_session",
			Description: "Change one day of the training plan, today or later, without changing the schedule.",
			Parameters: object(map[string]any{
				"date": map[string]any{"type": []string{"string", "null"},
					"description": "The user's local day to change, YYYY-MM-DD; null for today."},
				"change": map[string]any{"type": "string", "enum": []string{"skip", "move", "time", "clear"},
					"description": "skip the day's sessions; move them to to_date; time sets when they're going; clear undoes a skip or move."},
				"to_date": map[string]any{"type": []string{"string", "null"},
					"description": "move only: the later day it moves to, YYYY-MM-DD."},
				"time": map[string]any{"type": []string{"string", "null"},
					"description": "time, or optionally move: when they're going, 24-hour HH:MM. null with time clears the day's own time."},
			}),
		},
		run: handle((*Agent).planSession),
	},
	{
		spec: llm.Tool{
			Name: "update_setting",
			Description: "Change one setting that applies to everyone, including turning a scheduled text on or off. " +
				"The prompt's Settings section lists them.",
			Parameters: object(map[string]any{
				"key":   map[string]any{"type": "string", "enum": settingKeys()},
				"value": map[string]any{"type": "string", "description": "The new value, as the Settings section describes, or default to go back to the default."},
			}),
		},
		run: handle((*Agent).updateSetting),
	},
	{
		spec: llm.Tool{
			Name:        "remember",
			Description: "Save a new lasting fact about the user as a short sentence, like \"Trains legs on Mondays\".",
			Parameters:  object(map[string]any{"fact": map[string]any{"type": "string"}}),
		},
		run: handle((*Agent).remember),
	},
	{
		spec: llm.Tool{
			Name:        "update_memory",
			Description: "Replace the fact with this id with a new sentence.",
			Parameters: object(map[string]any{
				"id":   map[string]any{"type": "integer"},
				"fact": map[string]any{"type": "string"},
			}),
		},
		run: handle((*Agent).updateMemory),
	},
	{
		spec: llm.Tool{
			Name:        "forget",
			Description: "Delete the fact with this id.",
			Parameters:  object(map[string]any{"id": map[string]any{"type": "integer"}}),
		},
		run: handle((*Agent).forget),
	},
}

// anySlice converts a list of strings for a schema enum.
func anySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

var (
	toolSpecs   []llm.Tool
	toolsByName = map[string]tool{}
)

func init() {
	for _, t := range tools {
		toolSpecs = append(toolSpecs, t.spec)
		toolsByName[t.spec.Name] = t
	}
}

// ToolSpecs returns the tools the model is offered, as a new slice, for the
// eval harness outside the package.
func ToolSpecs() []llm.Tool {
	return append([]llm.Tool(nil), toolSpecs...)
}

// errRejected rolls back a call whose handler refused its arguments.
var errRejected = errors.New("tool call rejected")

// runTool applies one tool call made while answering message msgID and
// returns its result for the model. Bad arguments come back as errors the
// model can correct. seen counts identical calls earlier in this run, so a
// repeated call applies again, while running the same message again returns
// the results stored the first time for calls with the same arguments
// instead of applying them twice.
func (a *Agent) runTool(ctx context.Context, userID, msgID int64, tc llm.ToolCall, seen map[string]int) string {
	name := tc.Function.Name
	result, outcome, err := a.applyTool(ctx, userID, msgID, tc, seen)
	if err != nil {
		slog.Error("tool failed", "tool", name, "user_id", userID, "message_id", msgID, "err", err)
		result, outcome = "error: could not save, try again later", "error"
	}
	toolCalls.WithLabelValues(name, outcome).Inc()
	slog.Info("tool call", "tool", name, "user_id", userID, "message_id", msgID, "outcome", outcome)
	return result
}

func (a *Agent) applyTool(ctx context.Context, userID, msgID int64, tc llm.ToolCall, seen map[string]int) (result, outcome string, err error) {
	t, ok := toolsByName[tc.Function.Name]
	if !ok {
		return "error: unknown tool", "error", nil
	}
	args, err := canonical(tc.Function.Arguments)
	if err != nil {
		return "error: arguments are not valid JSON", "error", nil
	}
	if err := a.refreshSettings(ctx); err != nil {
		return "", "", err
	}
	key := t.spec.Name + "\x00" + string(args)
	seen[key]++
	claim := store.ClaimActionParams{
		UserID:     userID,
		MessageID:  msgID,
		Tool:       t.spec.Name,
		Args:       string(args),
		Occurrence: int32(seen[key]),
	}

	outcome = "ok"
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		q := a.Store.WithTx(tx)
		// Takes turns with "undo", so an undo never picks its action while a
		// newer one is half written.
		if _, err := q.LockUser(ctx, userID); err != nil {
			return err
		}
		id, err := q.ClaimAction(ctx, claim)
		if errors.Is(err, pgx.ErrNoRows) {
			outcome = "replayed"
			result, err = q.ActionResult(ctx, store.ActionResultParams{
				MessageID: claim.MessageID, Tool: claim.Tool, Args: claim.Args, Occurrence: claim.Occurrence,
			})
			return err
		}
		if err != nil {
			return err
		}
		c := &call{q: q, userID: userID, msgID: msgID, actionID: id}
		if result, err = t.run(a, ctx, c, args); err != nil {
			return err
		}
		if strings.HasPrefix(result, "error") {
			return errRejected
		}
		var undo []byte
		if c.undo != nil {
			if undo, err = json.Marshal(c.undo); err != nil {
				return err
			}
		}
		return q.SetActionResult(ctx, store.SetActionResultParams{ID: id, Result: result, Undo: undo})
	})
	if errors.Is(err, errRejected) {
		return result, "error", nil
	}
	return result, outcome, err
}

// canonical re-encodes JSON with sorted keys and no spacing, so the same
// arguments always compare equal. Numbers keep their exact text, so large
// IDs are not rounded through float64.
func canonical(raw string) ([]byte, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data after JSON value")
	}
	return json.Marshal(v)
}

type profileArgs struct {
	Name           *string `json:"name"`
	Timezone       *string `json:"timezone"`
	WakeTime       *string `json:"wake_time"`
	Bedtime        *string `json:"bedtime"`
	MorningCheckin *string `json:"morning_checkin"`
	NightCheckin   *string `json:"night_checkin"`
	MuteUntil      *string `json:"mute_until"`
	statArgs
}

func (a *Agent) setProfile(ctx context.Context, c *call, args profileArgs) (string, error) {
	p := store.UpdateProfileParams{ID: c.userID}
	if args.Name != nil {
		name := strings.TrimSpace(*args.Name)
		if name == "" || len(name) > 100 {
			return "error: name must be 1 to 100 characters", nil
		}
		p.Name = pgtype.Text{String: name, Valid: true}
	}
	if args.Timezone != nil {
		tz := strings.TrimSpace(*args.Timezone)
		if _, err := time.LoadLocation(tz); err != nil || tz == "" || tz == "Local" {
			return fmt.Sprintf("error: %q is not an IANA timezone like America/Toronto", tz), nil
		}
		p.Timezone = pgtype.Text{String: tz, Valid: true}
	}
	for _, f := range []struct {
		name string
		arg  *string
		dst  *pgtype.Time
	}{{"wake_time", args.WakeTime, &p.WakeTime}, {"bedtime", args.Bedtime, &p.Bedtime}} {
		if f.arg == nil {
			continue
		}
		t, ok := timeOfDay(*f.arg)
		if !ok {
			return fmt.Sprintf("error: %s %q is not a 24-hour time like 07:30", f.name, *f.arg), nil
		}
		*f.dst = t
	}
	old, err := c.q.GetUser(ctx, c.userID)
	if err != nil {
		return "", err
	}
	// Check-in times and the mute are set exactly, so default and off can
	// clear them.
	checkins := store.SetCheckinsParams{ID: c.userID, MorningCheckin: old.MorningCheckin, NightCheckin: old.NightCheckin,
		MutedUntil: old.MutedUntil}
	var settings []string
	for _, f := range []struct {
		name, label, def string
		arg              *string
		dst              *pgtype.Time
	}{
		{"morning_checkin", "morning check-in", "the wake time", args.MorningCheckin, &checkins.MorningCheckin},
		{"night_checkin", "night check-in", "30 minutes before bedtime", args.NightCheckin, &checkins.NightCheckin},
	} {
		if f.arg == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(*f.arg), "default") {
			*f.dst = pgtype.Time{}
			settings = append(settings, f.label+" back to "+f.def)
			continue
		}
		t, ok := timeOfDay(*f.arg)
		if !ok {
			return fmt.Sprintf("error: %s %q is not a 24-hour time like 07:30, or default", f.name, *f.arg), nil
		}
		*f.dst = t
		settings = append(settings, f.label+" to "+clock(micros(t), "3:04 PM"))
	}
	if args.MuteUntil != nil {
		tz := old.Timezone
		if p.Timezone.Valid {
			tz = p.Timezone
		}
		loc := a.location(store.User{Timezone: tz})
		arg := strings.TrimSpace(*args.MuteUntil)
		if strings.EqualFold(arg, "off") {
			if !old.MutedUntil.Valid || !old.MutedUntil.Time.After(a.now()) {
				return "error: scheduled texts aren't muted", nil
			}
			checkins.MutedUntil = pgtype.Timestamptz{}
			settings = append(settings, "mute off")
		} else {
			until, err := time.ParseInLocation(muteLayout, arg, loc)
			switch {
			case err != nil:
				return fmt.Sprintf("error: mute_until %q is not a local time like 2026-10-30 09:00, or off", arg), nil
			case !until.After(a.now()):
				return "error: mute_until is in the past; it's " + a.now().In(loc).Format(muteLayout) + " now", nil
			case until.Sub(a.now()) > maxMute:
				return fmt.Sprintf("error: scheduled texts can be muted for at most %d days", int(maxMute/(24*time.Hour))), nil
			}
			checkins.MutedUntil = pgtype.Timestamptz{Time: until, Valid: true}
			settings = append(settings, "mute until "+until.Format("Mon Jan 2, 3:04 PM"))
		}
	}
	profile := p.Name.Valid || p.Timezone.Valid || p.WakeTime.Valid || p.Bedtime.Valid
	stats := args.statArgs.given()
	if !profile && !stats && len(settings) == 0 {
		return "error: no fields given", nil
	}
	today := a.localDate(old)
	sp := statsParams(old)
	if errText := applyStats(&sp, args.statArgs, today); errText != "" {
		return "error: " + errText, nil
	}
	if profile {
		if _, err := c.q.UpdateProfile(ctx, p); err != nil {
			return "", err
		}
	}
	if len(settings) > 0 {
		if err := c.q.SetCheckins(ctx, checkins); err != nil {
			return "", err
		}
	}
	if stats {
		if err := c.q.SetBodyStats(ctx, sp); err != nil {
			return "", err
		}
	}
	var changed []string
	if p.Name.Valid {
		changed = append(changed, "name to "+p.Name.String)
	}
	if p.Timezone.Valid {
		changed = append(changed, "timezone to "+p.Timezone.String)
	}
	if p.WakeTime.Valid {
		changed = append(changed, "wake time to "+clock(micros(p.WakeTime), "3:04 PM"))
	}
	if p.Bedtime.Valid {
		changed = append(changed, "bedtime to "+clock(micros(p.Bedtime), "3:04 PM"))
	}
	if stats {
		changed = append(changed, "body stats")
	}
	c.undo = &undoRecord{
		Op:      undoRestoreProfile,
		Desc:    "setting your " + strings.Join(append(changed, settings...), ", "),
		Profile: profileOf(old),
	}
	user, err := c.q.GetUser(ctx, c.userID)
	if err != nil {
		return "", err
	}
	targets := ""
	if stats {
		c.undo.Stats = statsOf(old)
		res, _, err := a.updateTargets(ctx, c.q, user, today, targetOpts{reason: "profile", detail: "your stats changed"})
		if err != nil {
			return "", err
		}
		if res != nil {
			c.undo.Targets, targets = &res.before, " "+res.text
		}
	}
	// A change that moves the check-ins says where they are now.
	if len(settings) == 0 && !p.WakeTime.Valid && !p.Bedtime.Valid {
		return "saved" + targets, nil
	}
	return "saved. Now: " + a.checkinTimes(user) + "." + targets, nil
}

// checkinTimes shows when the check-ins go and any mute, like "morning
// check-in at 8:00 AM (the wake time), night check-in at 9:30 PM (30
// minutes before bedtime)".
func (a *Agent) checkinTimes(user store.User) string {
	timed := a.timed(user)
	morning, night := " (the wake time)", " (30 minutes before bedtime)"
	switch {
	case user.MorningCheckin.Valid:
		morning = ""
	case !user.WakeTime.Valid:
		morning = " (the default wake time)"
	}
	switch {
	case user.NightCheckin.Valid:
		night = ""
	case nightTime(timed) == lastNight:
		night = " (the latest it goes, for a bedtime after midnight)"
	case !user.Bedtime.Valid:
		night = " (30 minutes before the default bedtime)"
	}
	s := "morning check-in at " + clock(morningTime(timed), "3:04 PM") + morning +
		", night check-in at " + clock(nightTime(timed), "3:04 PM") + night
	if user.MutedUntil.Valid && user.MutedUntil.Time.After(a.now()) {
		s += "; scheduled texts muted until " + user.MutedUntil.Time.In(a.location(user)).Format("Mon Jan 2, 3:04 PM")
	}
	return s
}

func cleanFact(s string) (string, bool) {
	s = strings.TrimSpace(s)
	return s, s != "" && len(s) <= 300
}

type rememberArgs struct {
	Fact string `json:"fact"`
}

func (a *Agent) remember(ctx context.Context, c *call, args rememberArgs) (string, error) {
	fact, ok := cleanFact(args.Fact)
	if !ok {
		return "error: fact must be 1 to 300 characters", nil
	}
	n, err := c.q.CountMemories(ctx, c.userID)
	if err != nil {
		return "", err
	}
	if n >= maxMemories {
		return fmt.Sprintf("error: memory is full (%d facts); update or forget one first", maxMemories), nil
	}
	m, err := c.q.InsertMemory(ctx, store.InsertMemoryParams{UserID: c.userID, Fact: fact})
	if err != nil {
		return "", err
	}
	c.undo = &undoRecord{Op: undoDeleteMemory, Desc: fmt.Sprintf("saving %q", fact), ID: m.ID}
	return fmt.Sprintf("saved as #%d", m.ID), nil
}

type updateMemoryArgs struct {
	ID   int64  `json:"id"`
	Fact string `json:"fact"`
}

func (a *Agent) updateMemory(ctx context.Context, c *call, args updateMemoryArgs) (string, error) {
	fact, ok := cleanFact(args.Fact)
	if !ok {
		return "error: fact must be 1 to 300 characters", nil
	}
	old, err := c.q.GetMemory(ctx, store.GetMemoryParams{ID: args.ID, UserID: c.userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Sprintf("error: no fact #%d", args.ID), nil
	}
	if err != nil {
		return "", err
	}
	if _, err := c.q.UpdateMemory(ctx, store.UpdateMemoryParams{ID: args.ID, UserID: c.userID, Fact: fact}); err != nil {
		return "", err
	}
	c.undo = &undoRecord{Op: undoSetMemory, Desc: fmt.Sprintf("changing %q to %q", old.Fact, fact), ID: old.ID, Fact: old.Fact}
	return "updated", nil
}

type forgetArgs struct {
	ID int64 `json:"id"`
}

func (a *Agent) forget(ctx context.Context, c *call, args forgetArgs) (string, error) {
	old, err := c.q.GetMemory(ctx, store.GetMemoryParams{ID: args.ID, UserID: c.userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Sprintf("error: no fact #%d", args.ID), nil
	}
	if err != nil {
		return "", err
	}
	if _, err := c.q.DeleteMemory(ctx, store.DeleteMemoryParams{ID: args.ID, UserID: c.userID}); err != nil {
		return "", err
	}
	c.undo = &undoRecord{Op: undoRestoreMemory, Desc: fmt.Sprintf("forgetting %q", old.Fact), ID: old.ID, Fact: old.Fact}
	return "forgotten", nil
}
