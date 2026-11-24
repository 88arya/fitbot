package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/agent"
	"github.com/88arya/fitbot/internal/llm"
)

const casesPath = "testdata/cases.json"

// areaMinimums is how many cases each area needs at least.
var areaMinimums = map[string]int{
	"intake": 20, "water": 8, "foods": 6, "sleep": 8, "workouts": 14, "supplements": 10, "weight": 8,
	"state": 20, "goals": 6, "edits": 10, "questions": 12, "profile": 6, "pauses": 4, "noop": 4,
}

// minCases is how many cases the set needs at least.
const minCases = 120

// calls parses a JSON list of calls, for writing test cases tersely.
func calls(t *testing.T, s string) []Call {
	t.Helper()
	var out []Call
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return out
}

func TestMatch(t *testing.T) {
	loc, _ := time.LoadLocation(Zone)
	wed := time.Date(2026, 10, 14, 12, 0, 0, 0, loc)
	mon := time.Date(2026, 10, 12, 9, 0, 0, 0, loc)
	for _, tc := range []struct {
		name      string
		now       time.Time
		want, got string
		alts      string
		pass      bool
	}{
		{name: "subset", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"calories":500,"protein":null,"date":null}}]`, pass: true},
		{name: "subset wrong value", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"calories":600}}]`},
		{name: "wanted key missing", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"protein":500}}]`},
		{name: "null matches absent", want: `[{"tool":"log_intake","args":{"calories":500,"date":null}}]`,
			got: `[{"tool":"log_intake","args":{"calories":500}}]`, pass: true},
		{name: "null matches null", want: `[{"tool":"log_intake","args":{"date":null}}]`,
			got: `[{"tool":"log_intake","args":{"date":null}}]`, pass: true},
		{name: "null against a value", want: `[{"tool":"log_intake","args":{"date":null}}]`,
			got: `[{"tool":"log_intake","args":{"date":"2026-10-14"}}]`},
		{name: "500 is 500.0", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"calories":500.0}}]`, pass: true},
		{name: "number against a string", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"calories":"500"}}]`},
		{name: "string case", want: `[{"tool":"set_profile","args":{"timezone":"america/vancouver"}}]`,
			got: `[{"tool":"set_profile","args":{"timezone":"America/Vancouver"}}]`, pass: true},
		{name: "yesterday on a Monday", now: mon, want: `[{"tool":"log_weight","args":{"date":"$yesterday"}}]`,
			got: `[{"tool":"log_weight","args":{"date":"2026-10-11"}}]`, pass: true},
		{name: "monday on a Monday", now: mon, want: `[{"tool":"get_day","args":{"date":"$monday"}}]`,
			got: `[{"tool":"get_day","args":{"date":"2026-10-12"}}]`, pass: true},
		{name: "monday midweek", want: `[{"tool":"get_day","args":{"date":"$monday"}}]`,
			got: `[{"tool":"get_day","args":{"date":"2026-10-12"}}]`, pass: true},
		{name: "tomorrow", want: `[{"tool":"plan_session","args":{"to_date":"$tomorrow"}}]`,
			got: `[{"tool":"plan_session","args":{"to_date":"2026-10-15"}}]`, pass: true},
		{name: "one of", want: `[{"tool":"log_intake","args":{"date":{"$in":[null,"$today"]}}}]`,
			got: `[{"tool":"log_intake","args":{"date":"2026-10-14"}}]`, pass: true},
		{name: "one of null absent", want: `[{"tool":"log_intake","args":{"date":{"$in":[null,"$today"]}}}]`,
			got: `[{"tool":"log_intake","args":{}}]`, pass: true},
		{name: "one of none", want: `[{"tool":"log_intake","args":{"date":{"$in":[null,"$today"]}}}]`,
			got: `[{"tool":"log_intake","args":{"date":"2026-10-13"}}]`},
		{name: "duplicates 2 of 2", want: `[{"tool":"log_intake","args":{"calories":285}},{"tool":"log_intake","args":{"calories":285}}]`,
			got: `[{"tool":"log_intake","args":{"calories":285}},{"tool":"log_intake","args":{"calories":285}}]`, pass: true},
		{name: "duplicates 1 of 2", want: `[{"tool":"log_intake","args":{"calories":285}},{"tool":"log_intake","args":{"calories":285}}]`,
			got: `[{"tool":"log_intake","args":{"calories":285}}]`},
		{name: "unordered", want: `[{"tool":"log_intake","args":{"calories":350}},{"tool":"log_intake","args":{"calories":600}}]`,
			got: `[{"tool":"log_intake","args":{"calories":600}},{"tool":"log_intake","args":{"calories":350}}]`, pass: true},
		{name: "array any order", want: `[{"tool":"set_supplement","args":{"days":["mon","wed","fri"]}}]`,
			got: `[{"tool":"set_supplement","args":{"days":["fri","mon","wed"]}}]`, pass: true},
		{name: "array length", want: `[{"tool":"set_supplement","args":{"days":["mon","wed"]}}]`,
			got: `[{"tool":"set_supplement","args":{"days":["mon","wed","fri"]}}]`},
		{name: "nested subset", want: `[{"tool":"set_goals","args":{"goals":[{"metric":"protein","value":150}]}}]`,
			got: `[{"tool":"set_goals","args":{"goals":[{"metric":"protein","value":150,"unit":"g"}]}}]`, pass: true},
		{name: "alt", want: `[{"tool":"log_intake","args":{"calories":285}},{"tool":"log_intake","args":{"calories":285}}]`,
			alts: `[[{"tool":"log_intake","args":{"calories":570}}]]`,
			got:  `[{"tool":"log_intake","args":{"calories":570}}]`, pass: true},
		{name: "alt empty", want: `[{"tool":"set_pause","args":{"action":"set"}}]`, alts: `[[]]`,
			got: `[{"tool":"get_plan","args":{}}]`, pass: true},
		{name: "no alt matches", want: `[{"tool":"log_intake","args":{"calories":285}}]`,
			alts: `[[{"tool":"log_intake","args":{"calories":570}}]]`,
			got:  `[{"tool":"log_intake","args":{"calories":500}}]`},
		{name: "extra read", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"get_day","args":{"date":null}},{"tool":"log_intake","args":{"calories":500}},{"tool":"get_plan","args":{}}]`, pass: true},
		{name: "extra write", want: `[{"tool":"log_intake","args":{"calories":500}}]`,
			got: `[{"tool":"log_intake","args":{"calories":500}},{"tool":"remember","args":{"fact":"Likes lunch"}}]`},
		{name: "no-op with a write", want: `[]`, got: `[{"tool":"remember","args":{"fact":"Says thanks"}}]`},
		{name: "no-op with a read", want: `[]`, got: `[{"tool":"get_day","args":{"date":null}}]`, pass: true},
		{name: "listed read", want: `[{"tool":"get_stats","args":{"metric":"calories","period":"last_week"}}]`,
			got: `[{"tool":"get_stats","args":{"metric":"calories","period":"last_week","days":null}}]`, pass: true},
		{name: "listed read wrong period", want: `[{"tool":"get_stats","args":{"metric":"calories","period":"last_week"}}]`,
			got: `[{"tool":"get_stats","args":{"metric":"calories","period":"this_week"}}]`},
		{name: "listed read missing", want: `[{"tool":"get_plan"}]`, got: `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			if now.IsZero() {
				now = wed
			}
			var alts [][]Call
			if tc.alts != "" {
				if err := json.Unmarshal([]byte(tc.alts), &alts); err != nil {
					t.Fatal(err)
				}
			}
			pass, diff := Match(calls(t, tc.want), alts, calls(t, tc.got), now)
			if pass != tc.pass {
				t.Errorf("pass = %v, want %v (diff %q)", pass, tc.pass, diff)
			}
			if pass == (diff != "") {
				t.Errorf("pass %v with diff %q", pass, diff)
			}
		})
	}

	_, diff := Match(calls(t, `[{"tool":"log_intake","args":{"calories":500}}]`), nil,
		calls(t, `[{"tool":"log_intake","args":{"calories":600}},{"tool":"get_day","args":{}},{"tool":"remember","args":{"fact":"x"}}]`), wed)
	if want := `missing log_intake{"calories":500}; unexpected log_intake{"calories":600}, remember{"fact":"x"}`; diff != want {
		t.Errorf("diff = %q\nwant %q", diff, want)
	}
}

// TestCasesValid checks the case file against the tools the model is
// offered, so a schema change that breaks a case fails here: every tool
// exists, every wanted argument is a property of its tool (at any depth)
// and any fixed string is in its enum.
func TestCasesValid(t *testing.T) {
	cases, err := Load(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	specs := map[string]llm.Tool{}
	for _, s := range agent.ToolSpecs() {
		specs[s.Name] = s
	}
	check := func(where string, cs []Call) {
		for _, c := range cs {
			spec, ok := specs[c.Tool]
			if !ok {
				t.Errorf("%s: no tool %q", where, c.Tool)
				continue
			}
			if err := checkValue(spec.Parameters, map[string]any(c.Args)); err != nil {
				t.Errorf("%s: %s: %v", where, c.Tool, err)
			}
		}
	}
	ids := map[string]bool{}
	areas := map[string]int{}
	for _, c := range cases {
		if ids[c.ID] {
			t.Errorf("duplicate id %s", c.ID)
		}
		ids[c.ID] = true
		if _, ok := areaMinimums[c.Area]; !ok {
			t.Errorf("%s: unknown area %q", c.ID, c.Area)
		}
		areas[c.Area]++
		if _, ok := fixtures[c.Fixture]; !ok {
			t.Errorf("%s: unknown fixture %q", c.ID, c.Fixture)
		}
		check(c.ID, c.Want)
		for i, alt := range c.Alts {
			check(fmt.Sprintf("%s alt %d", c.ID, i), alt)
		}
		for i, turn := range c.Before {
			if turn.Text == "" || turn.Reply == "" {
				t.Errorf("%s: before %d needs text and reply", c.ID, i)
			}
			check(fmt.Sprintf("%s before %d", c.ID, i), turn.Calls)
		}
	}
	for name, turns := range fixtures {
		for i, turn := range turns {
			check(fmt.Sprintf("fixture %s turn %d", name, i), turn.Calls)
		}
	}
	for area, min := range areaMinimums {
		if areas[area] < min {
			t.Errorf("area %s has %d cases, want at least %d", area, areas[area], min)
		}
	}
	if len(cases) < minCases {
		t.Errorf("%d cases, want at least %d", len(cases), minCases)
	}
}

// checkValue checks a wanted value against its JSON schema: object keys
// must be properties, array elements must fit the items, and a string that
// isn't a date token must be in the enum when there is one.
func checkValue(schema map[string]any, v any) error {
	if alts, ok := oneOf(v); ok {
		for _, a := range alts {
			if err := checkValue(schema, a); err != nil {
				return err
			}
		}
		return nil
	}
	switch v := v.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		if props == nil && len(v) > 0 {
			return fmt.Errorf("value %v where the schema takes no object", v)
		}
		for k, e := range v {
			p, ok := props[k].(map[string]any)
			if !ok {
				return fmt.Errorf("no property %q", k)
			}
			if err := checkValue(p, e); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	case []any:
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return fmt.Errorf("array %v where the schema takes none", v)
		}
		for _, e := range v {
			if err := checkValue(items, e); err != nil {
				return err
			}
		}
	case string:
		if _, ok := Tokens(time.Now())[v]; ok {
			return nil
		}
		var enum []string
		switch e := schema["enum"].(type) {
		case []string:
			enum = e
		case []any:
			for _, x := range e {
				if s, ok := x.(string); ok {
					enum = append(enum, s)
				}
			}
		default:
			return nil
		}
		if !slices.ContainsFunc(enum, func(s string) bool { return strings.EqualFold(s, v) }) {
			return fmt.Errorf("%q is not one of %v", v, enum)
		}
	}
	return nil
}

// TestBeforeTurns replays every case's fixture and earlier turns with the
// scripted fake LLM, so a scripted call that a handler refuses fails here
// rather than quietly starting a live case from the wrong state.
func TestBeforeTurns(t *testing.T) {
	cases, err := Load(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if len(c.Before) == 0 {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			r := runCase(t, c, "scripted", nil)
			if r.Invalid != "" {
				t.Errorf("case text %q: %s", c.Text, r.Invalid)
			}
		})
	}
}

func TestReport(t *testing.T) {
	intake := Case{ID: "intake-01", Area: "intake", Text: "had a 500 calorie lunch",
		Want: []Call{{Tool: "log_intake", Args: map[string]any{"calories": 500.0}}}}
	pause := Case{ID: "state-09", Area: "state", Text: "on vacation next week",
		Want: []Call{{Tool: "set_pause", Args: map[string]any{"action": "set"}}}, Alts: [][]Call{{}}}
	undo := Case{ID: "edits-99", Area: "edits", Text: "undo", Want: []Call{}}
	results := []Result{
		{Model: "model-a", Case: intake, Pass: true, Got: intake.Want, Reply: "Logged 500 cal.",
			LLMCalls: 2, InputTokens: 2400, OutputTokens: 60, LatencyMs: 900},
		{Model: "model-a", Case: pause, Diff: `unexpected set_state{"state":"maintain"}`,
			Got: []Call{{Tool: "set_state", Args: map[string]any{"state": "maintain"}}}, Reply: "Switched to maintain.",
			LLMCalls: 2, InputTokens: 1200, OutputTokens: 40, LatencyMs: 700},
		{Model: "model-a", Case: undo, Invalid: fastPath, Reply: "Nothing to undo."},
		{Model: "model-b", Case: intake, Diff: `missing log_intake{"calories":500}`, Reply: "How many calories?",
			LLMCalls: 1, InputTokens: 1100, OutputTokens: 9, LatencyMs: 333},
		{Model: "model-b", Case: pause, Pass: true, Reply: "When are you back?",
			LLMCalls: 1, InputTokens: 1000, OutputTokens: 12, LatencyMs: 400},
	}
	want := "# Tool-call eval\n\n" +
		"| Model | intake | state | edits | Overall |\n" +
		"|---|---|---|---|---|\n" +
		"| model-a | 1/1 (100%) | 0/1 (0%) | - | 1/2 (50%) |\n" +
		"| model-b | 0/1 (0%) | 1/1 (100%) | - | 1/2 (50%) |\n" +
		"\n| Model | LLM calls | Input tokens | Output tokens | Avg latency per call |\n" +
		"|---|---:|---:|---:|---:|\n" +
		"| model-a | 4 | 3,600 | 100 | 400 ms |\n" +
		"| model-b | 2 | 2,100 | 21 | 367 ms |\n" +
		"\n## Failures\n" +
		"\n- model-a `state-09` \"on vacation next week\": unexpected set_state{\"state\":\"maintain\"}\n" +
		"  - wanted: set_pause{\"action\":\"set\"}\n" +
		"  - or: (none)\n" +
		"  - got: set_state{\"state\":\"maintain\"}\n" +
		"  - reply: \"Switched to maintain.\"\n" +
		"\n- model-b `intake-01` \"had a 500 calorie lunch\": missing log_intake{\"calories\":500}\n" +
		"  - wanted: log_intake{\"calories\":500}\n" +
		"  - got: (none)\n" +
		"  - reply: \"How many calories?\"\n" +
		"\n## Invalid cases\n\n" +
		"- model-a `edits-99` \"undo\": fast path, invalid case\n"
	if got := Report(results); got != want {
		t.Errorf("report:\n%s\nwant:\n%s", got, want)
	}
}

// TestEvalLive runs every case against real models and reports the scores.
// It needs EVAL_OPENAI_API_KEY and EVAL_MODELS (a comma list), and
// optionally EVAL_OPENAI_BASE_URL, EVAL_FILTER (comma list of areas or id
// prefixes), EVAL_REPORT (a file for the markdown), and EVAL_MIN_PASS (a
// percentage each model's overall score must reach; without it a low score
// never fails). Each case runs on a fresh schema; `make eval` runs it.
func TestEvalLive(t *testing.T) {
	key, models := os.Getenv("EVAL_OPENAI_API_KEY"), os.Getenv("EVAL_MODELS")
	if key == "" || models == "" {
		t.Skip("EVAL_OPENAI_API_KEY and EVAL_MODELS not set")
	}
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL not set")
	}
	base := os.Getenv("EVAL_OPENAI_BASE_URL")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	cases, err := Load(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	cases = filter(cases, os.Getenv("EVAL_FILTER"))
	if len(cases) == 0 {
		t.Fatal("EVAL_FILTER matches no cases")
	}
	var results []Result
	for _, model := range strings.Split(models, ",") {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		client := llm.New(base, key, model, 0, 0)
		for _, c := range cases {
			t.Run(model+"/"+c.ID, func(t *testing.T) {
				r := runCase(t, c, model, client)
				results = append(results, r)
				t.Logf("pass=%v %s", r.Pass, r.Diff+r.Invalid)
			})
		}
	}
	report := Report(results)
	t.Log("\n" + report)
	if path := os.Getenv("EVAL_REPORT"); path != "" {
		if err := os.WriteFile(path, []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if v := os.Getenv("EVAL_MIN_PASS"); v != "" {
		min, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("EVAL_MIN_PASS %q is not a number", v)
		}
		for model, rate := range passRates(results) {
			if rate < min {
				t.Errorf("%s passed %.1f%%, under EVAL_MIN_PASS %g%%", model, rate, min)
			}
		}
	}
}

// filter keeps the cases whose area is one of the comma list f or whose id
// starts with one; an empty f keeps all.
func filter(cases []Case, f string) []Case {
	if strings.TrimSpace(f) == "" {
		return cases
	}
	var out []Case
	for _, c := range cases {
		for _, p := range strings.Split(f, ",") {
			p = strings.TrimSpace(p)
			if p != "" && (c.Area == p || strings.HasPrefix(c.ID, p)) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// passRates is each model's overall pass percentage, leaving out invalid
// cases.
func passRates(results []Result) map[string]float64 {
	pass, total := map[string]int{}, map[string]int{}
	for _, r := range results {
		if r.Invalid != "" {
			continue
		}
		total[r.Model]++
		if r.Pass {
			pass[r.Model]++
		}
	}
	out := map[string]float64{}
	for m, n := range total {
		out[m] = float64(pass[m]) * 100 / float64(n)
	}
	return out
}

func TestFilter(t *testing.T) {
	cases := []Case{{ID: "intake-01", Area: "intake"}, {ID: "water-01", Area: "water"}, {ID: "state-01", Area: "state"}}
	ids := func(cs []Case) string {
		var s []string
		for _, c := range cs {
			s = append(s, c.ID)
		}
		return strings.Join(s, " ")
	}
	for f, want := range map[string]string{"": "intake-01 water-01 state-01", "water": "water-01",
		"intake, state-0": "intake-01 state-01", "nothing": ""} {
		if got := ids(filter(cases, f)); got != want {
			t.Errorf("filter %q = %q, want %q", f, got, want)
		}
	}
	rates := passRates([]Result{{Model: "a", Pass: true}, {Model: "a"}, {Model: "a", Invalid: fastPath}})
	if rates["a"] != 50 {
		t.Errorf("pass rate = %v, want 50", rates["a"])
	}
}
