// Package eval scores how well the model turns texts into tool calls. Each
// case runs the real agent on a simulated user and compares the actions it
// recorded against the calls the case wants. The runner lives in the tests,
// since it drives internal/sim; this package holds the cases, the matching,
// and the report.
package eval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// Base is the day cases run on, a Wednesday, in Zone.
var Base = time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC)

// Zone is the simulated user's timezone.
const Zone = "America/Toronto"

// DefaultAt is the local time a case runs at when it doesn't give one.
const DefaultAt = "12:00"

// Call is one tool call: wanted by a case, scripted in a fixture or earlier
// turn, or made by the agent.
type Call struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args,omitempty"`
}

// Turn is an earlier text in a case, answered by the scripted fake LLM
// before the case's text: Calls (with every argument given) and then Reply.
type Turn struct {
	Text  string `json:"text"`
	Calls []Call `json:"calls,omitempty"`
	Reply string `json:"reply"`
}

// Case is one text and the calls it should make.
type Case struct {
	ID   string `json:"id"`
	Area string `json:"area"`
	// Fixture is the state the user starts in: manual, plan, or setup.
	Fixture string `json:"fixture"`
	// At is the local time of the text, HH:MM; empty means DefaultAt.
	At   string `json:"at,omitempty"`
	Text string `json:"text"`
	// Want is the calls the text should make; empty means it should change
	// nothing. Alts are other acceptable sets, which may be empty too.
	Want []Call   `json:"want"`
	Alts [][]Call `json:"alts,omitempty"`
	// Before is earlier turns, replayed after the fixture.
	Before []Turn `json:"before,omitempty"`
}

// Load reads the cases in path.
func Load(path string) ([]Case, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cases []Case
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cases); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, c := range cases {
		if c.ID == "" || c.Area == "" || c.Fixture == "" || c.Text == "" || c.Want == nil {
			return nil, fmt.Errorf("%s: case %d (%q) needs id, area, fixture, text, and want", path, i, c.ID)
		}
		if _, err := c.Time(); err != nil {
			return nil, fmt.Errorf("%s: case %s: %w", path, c.ID, err)
		}
	}
	return cases, nil
}

// Time is when the case's text is sent.
func (c Case) Time() (time.Time, error) {
	loc, err := time.LoadLocation(Zone)
	if err != nil {
		return time.Time{}, err
	}
	at := c.At
	if at == "" {
		at = DefaultAt
	}
	tod, err := time.Parse("15:04", at)
	if err != nil {
		return time.Time{}, fmt.Errorf("at %q is not HH:MM", c.At)
	}
	return time.Date(Base.Year(), Base.Month(), Base.Day(), tod.Hour(), tod.Minute(), 0, 0, loc), nil
}

// Tokens are the date words a case's arguments may use, worked out from the
// case's time: $today, $yesterday, $tomorrow, and $monday (this week's).
func Tokens(now time.Time) map[string]string {
	day := func(n int) string { return now.AddDate(0, 0, n).Format(time.DateOnly) }
	back := (int(now.Weekday()) + 6) % 7
	return map[string]string{"$today": day(0), "$yesterday": day(-1), "$tomorrow": day(1), "$monday": day(-back)}
}

// Resolve returns v with every string that is a token replaced by its date,
// at any depth.
func Resolve(v any, now time.Time) any {
	return resolve(v, Tokens(now))
}

func resolve(v any, tokens map[string]string) any {
	switch v := v.(type) {
	case string:
		if d, ok := tokens[v]; ok {
			return d
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = resolve(e, tokens)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = resolve(e, tokens)
		}
		return out
	}
	return v
}

// ResolveCalls resolves the tokens in each call's arguments.
func ResolveCalls(calls []Call, now time.Time) []Call {
	tokens := Tokens(now)
	out := make([]Call, len(calls))
	for i, c := range calls {
		args, _ := resolve(c.Args, tokens).(map[string]any)
		if c.Args == nil {
			args = nil
		}
		out[i] = Call{Tool: c.Tool, Args: args}
	}
	return out
}

// ArgsJSON encodes a call's arguments for a scripted LLM answer.
func (c Call) ArgsJSON() string {
	if c.Args == nil {
		return "{}"
	}
	b, _ := json.Marshal(c.Args)
	return string(b)
}

// String shows a call like log_intake{"calories":500}.
func (c Call) String() string {
	return c.Tool + c.ArgsJSON()
}
