package eval

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/llm"
	"github.com/88arya/fitbot/internal/sim"
)

// fastPath marks a case whose text never reached the LLM.
const fastPath = "fast path, invalid case"

// runCase runs c on a new sim: the fixture and earlier turns with the
// scripted fake LLM, then the case's text with live as the LLM, or with the
// fake answering script when live is nil. It scores the actions the text
// recorded: a refused call rolls back and leaves none, so a retry that
// succeeds still passes.
func runCase(t *testing.T, c Case, model string, live *llm.Client, script ...string) Result {
	t.Helper()
	now, err := c.Time()
	if err != nil {
		t.Fatal(err)
	}
	s := sim.New(t, now)
	seed(t, s, c)
	wait := 5 * time.Second
	if live != nil {
		s.Agent.LLM = live
		// The server gives a reply 2 minutes before sending the fallback.
		wait = 3 * time.Minute
	} else {
		s.Script(script...)
	}
	actions, llmCalls := maxID(t, s, "actions"), maxID(t, s, "llm_calls")
	r := Result{Model: model, Case: c}
	r.Reply = send(t, s, c.Text, wait)
	r.Got = actionsAfter(t, s, actions)
	if err := s.Pool.QueryRow(s.Ctx, `SELECT count(*), coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0),
		coalesce(sum(latency_ms), 0) FROM llm_calls WHERE id > $1`, llmCalls).
		Scan(&r.LLMCalls, &r.InputTokens, &r.OutputTokens, &r.LatencyMs); err != nil {
		t.Fatal(err)
	}
	if r.LLMCalls == 0 {
		r.Invalid = fastPath
		return r
	}
	r.Pass, r.Diff = Match(c.Want, c.Alts, r.Got, now)
	return r
}

// maxID is the newest id in table, or 0.
func maxID(t *testing.T, s *sim.Sim, table string) int64 {
	t.Helper()
	var id int64
	if err := s.Pool.QueryRow(s.Ctx, `SELECT coalesce(max(id), 0) FROM `+table).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// actionsAfter returns the tool calls recorded after action id, oldest
// first.
func actionsAfter(t *testing.T, s *sim.Sim, id int64) []Call {
	t.Helper()
	rows, err := s.Pool.Query(s.Ctx, `SELECT tool, args FROM actions WHERE id > $1 ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []Call
	for rows.Next() {
		var c Call
		var args string
		if err := rows.Scan(&c.Tool, &args); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(args), &c.Args); err != nil {
			t.Fatalf("action %s args %q: %v", c.Tool, args, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var sent atomic.Int64

// send texts body through the webhook like sim.Text, but waits up to wait
// for the reply, since a real model can take longer than the sim allows.
func send(t *testing.T, s *sim.Sim, body string, wait time.Duration) string {
	t.Helper()
	n := len(s.Sends())
	s.Post(map[string]any{"event_type": "message.received", "payload": map[string]any{
		"id": fmt.Sprintf("eval-%d", sent.Add(1)), "text": body, "parts": 1,
		"from": map[string]any{"phone_number": sim.Phone},
	}})
	deadline := time.Now().Add(wait)
	for len(s.Sends()) <= n {
		if time.Now().After(deadline) {
			t.Fatalf("no reply to %q within %v", body, wait)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// History leaves out texts still sending, so wait until it's stored.
	for {
		var sending int
		if err := s.Pool.QueryRow(s.Ctx, `SELECT count(*) FROM messages
			WHERE direction = 'outbound' AND status = 'sending'`).Scan(&sending); err != nil {
			t.Fatal(err)
		}
		if sending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reply to %q not marked sent within %v", body, wait)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s.Sends()[n]
}

// TestRunnerScripted runs a few cases with the fake LLM scripted to answer
// right, wrong, and in between, and checks how each is scored.
func TestRunnerScripted(t *testing.T) {
	lunch := Case{ID: "t-lunch", Area: "intake", Fixture: "manual", Text: "had a 500 calorie lunch",
		Want: []Call{{Tool: "log_intake", Args: map[string]any{"calories": 500.0, "protein": nil, "date": nil}}}}
	intake := func(cal int) string {
		return fmt.Sprintf(`{"calories":%d,"protein":null,"carbs":null,"fat":null,"water":null,"water_unit":null,"date":null}`, cal)
	}
	for _, tc := range []struct {
		name     string
		c        Case
		script   []string
		pass     bool
		invalid  string
		diffHas  []string
		gotTools string
	}{
		{name: "correct", c: lunch, script: []string{sim.Call("log_intake", intake(500)), sim.Say("Logged 500 cal.")},
			pass: true, gotTools: "log_intake"},
		{name: "wrong tool", c: lunch,
			script: []string{sim.Call("set_goals", `{"goals":[{"metric":"calories","value":500,"unit":null}]}`), sim.Say("ok")},
			diffHas: []string{`missing log_intake{"calories":500,"date":null,"protein":null}`,
				`unexpected set_goals{"goals":[{"metric":"calories","unit":null,"value":500}]}`},
			gotTools: "set_goals"},
		{name: "wrong arg", c: lunch, script: []string{sim.Call("log_intake", intake(600)), sim.Say("ok")},
			diffHas: []string{`missing log_intake{"calories":500`, `unexpected log_intake{"calories":600,`}, gotTools: "log_intake"},
		{name: "refused then retried", c: lunch,
			script: []string{sim.Call("log_intake", intake(-5)), sim.Call("log_intake", intake(500)), sim.Say("Logged.")},
			pass:   true, gotTools: "log_intake"},
		{name: "extra write", c: lunch,
			script:  []string{sim.Call("log_intake", intake(500), "remember", `{"fact":"Eats lunch at noon"}`), sim.Say("ok")},
			diffHas: []string{`unexpected remember{"fact":"Eats lunch at noon"}`}, gotTools: "log_intake remember"},
		{name: "extra read", c: lunch,
			script: []string{sim.Call("get_day", `{"date":null}`), sim.Call("log_intake", intake(500)), sim.Say("ok")},
			pass:   true, gotTools: "get_day log_intake"},
		{name: "fast path", c: Case{ID: "t-undo", Area: "edits", Fixture: "manual", Text: "undo", Want: []Call{}},
			invalid: fastPath},
		{name: "edit after a turn", c: Case{ID: "t-edit", Area: "edits", Fixture: "manual", Text: "make that 600",
			Before: []Turn{{Text: "had 500 cal", Reply: "Logged 500 cal.", Calls: []Call{
				{Tool: "log_intake", Args: map[string]any{"calories": 500, "date": nil}}}}},
			Want: []Call{{Tool: "edit_log", Args: map[string]any{"type": "calories", "amount": 600.0}}}},
			script: []string{sim.Call("edit_log", `{"type":"calories","id":null,"amount":600,"unit":null,"bedtime":null,`+
				`"wake_time":null,"status":null,"sessions":null,"date":null}`), sim.Say("Changed to 600 cal.")},
			pass: true, gotTools: "edit_log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCase(t, tc.c, "scripted", nil, tc.script...)
			if r.Pass != tc.pass || r.Invalid != tc.invalid {
				t.Fatalf("pass %v invalid %q, want %v %q; diff %q, got %v", r.Pass, r.Invalid, tc.pass, tc.invalid, r.Diff, r.Got)
			}
			for _, want := range tc.diffHas {
				if !strings.Contains(r.Diff, want) {
					t.Errorf("diff %q doesn't say %q", r.Diff, want)
				}
			}
			var tools []string
			for _, c := range r.Got {
				tools = append(tools, c.Tool)
			}
			if got := strings.Join(tools, " "); got != tc.gotTools {
				t.Errorf("got tools %q, want %q", got, tc.gotTools)
			}
			if tc.invalid == "" && (r.LLMCalls == 0 || r.InputTokens == 0 || r.Reply == "") {
				t.Errorf("usage or reply missing: %+v", r)
			}
		})
	}
}
