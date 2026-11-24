package eval

import (
	"fmt"
	"strconv"
	"strings"
)

// Result is one case run against one model.
type Result struct {
	Model string
	Case  Case
	Pass  bool
	// Invalid says why the case couldn't be scored, like a text a fast path
	// answered without the LLM; it counts neither way.
	Invalid string
	// Diff says what differs from the wanted calls, when it failed.
	Diff  string
	Got   []Call
	Reply string
	// The LLM calls the case's text made, and their tokens and latency.
	LLMCalls                  int
	InputTokens, OutputTokens int
	LatencyMs                 int
}

// tally is a pass count out of a total.
type tally struct{ pass, total int }

func (t tally) String() string {
	if t.total == 0 {
		return "-"
	}
	return fmt.Sprintf("%d/%d (%d%%)", t.pass, t.total, (t.pass*100+t.total/2)/t.total)
}

// Report renders results as markdown: pass rates by model and area, tokens
// and latency by model, and every failure and invalid case. Models and
// areas appear in the order first seen.
func Report(results []Result) string {
	var models, areas []string
	seen := map[string]bool{}
	for _, r := range results {
		if !seen["m\x00"+r.Model] {
			seen["m\x00"+r.Model] = true
			models = append(models, r.Model)
		}
		if !seen["a\x00"+r.Case.Area] {
			seen["a\x00"+r.Case.Area] = true
			areas = append(areas, r.Case.Area)
		}
	}
	type usage struct{ calls, in, out, latency int }
	byArea := map[string]tally{}
	overall := map[string]tally{}
	used := map[string]usage{}
	for _, r := range results {
		u := used[r.Model]
		u.calls += r.LLMCalls
		u.in += r.InputTokens
		u.out += r.OutputTokens
		u.latency += r.LatencyMs
		used[r.Model] = u
		if r.Invalid != "" {
			continue
		}
		key := r.Model + "\x00" + r.Case.Area
		t, o := byArea[key], overall[r.Model]
		t.total++
		o.total++
		if r.Pass {
			t.pass++
			o.pass++
		}
		byArea[key], overall[r.Model] = t, o
	}

	var b strings.Builder
	b.WriteString("# Tool-call eval\n\n")
	b.WriteString("| Model | " + strings.Join(areas, " | ") + " | Overall |\n")
	b.WriteString("|---" + strings.Repeat("|---", len(areas)) + "|---|\n")
	for _, m := range models {
		row := []string{m}
		for _, a := range areas {
			row = append(row, byArea[m+"\x00"+a].String())
		}
		row = append(row, overall[m].String())
		b.WriteString("| " + strings.Join(row, " | ") + " |\n")
	}

	b.WriteString("\n| Model | LLM calls | Input tokens | Output tokens | Avg latency per call |\n")
	b.WriteString("|---|---:|---:|---:|---:|\n")
	for _, m := range models {
		u := used[m]
		latency := "-"
		if u.calls > 0 {
			latency = strconv.Itoa((u.latency+u.calls/2)/u.calls) + " ms"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", m, thousands(u.calls), thousands(u.in), thousands(u.out), latency)
	}

	var failures, invalid []Result
	for _, r := range results {
		switch {
		case r.Invalid != "":
			invalid = append(invalid, r)
		case !r.Pass:
			failures = append(failures, r)
		}
	}
	if len(failures) > 0 {
		b.WriteString("\n## Failures\n")
		for _, r := range failures {
			fmt.Fprintf(&b, "\n- %s `%s` %q: %s\n", r.Model, r.Case.ID, r.Case.Text, r.Diff)
			fmt.Fprintf(&b, "  - wanted: %s\n", FormatCalls(r.Case.Want))
			for _, alt := range r.Case.Alts {
				fmt.Fprintf(&b, "  - or: %s\n", FormatCalls(alt))
			}
			fmt.Fprintf(&b, "  - got: %s\n", FormatCalls(r.Got))
			fmt.Fprintf(&b, "  - reply: %q\n", r.Reply)
		}
	}
	if len(invalid) > 0 {
		b.WriteString("\n## Invalid cases\n\n")
		for _, r := range invalid {
			fmt.Fprintf(&b, "- %s `%s` %q: %s\n", r.Model, r.Case.ID, r.Case.Text, r.Invalid)
		}
	}
	return b.String()
}

// thousands formats n with commas, like 12,345.
func thousands(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + thousands(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
