package eval

import (
	"strings"
	"time"
)

// Reads are the tools that change nothing. An extra one is always allowed,
// since looking something up first is never wrong; one a case lists must
// still match.
var Reads = map[string]bool{"get_day": true, "get_stats": true, "get_plan": true}

// Match reports whether got, the calls the agent made, satisfies want or
// one of alts, and if not, what differs from want. Calls match as an
// unordered multiset; a wanted call's arguments are a subset of the actual
// ones (see argMatch); any actual call left over must be a read, so an
// empty want accepts lookups and nothing else. Tokens in
// the wanted arguments are resolved from now.
func Match(want []Call, alts [][]Call, got []Call, now time.Time) (bool, string) {
	diff := ""
	for i, set := range append([][]Call{want}, alts...) {
		missing, extra := compare(ResolveCalls(set, now), got)
		if len(missing) == 0 && len(extra) == 0 {
			return true, ""
		}
		if i == 0 {
			diff = describe(missing, extra)
		}
	}
	if len(alts) > 0 {
		diff += " (no alternative matched either)"
	}
	return false, diff
}

// compare pairs each wanted call with a distinct actual one, as many as
// possible, and returns the wanted calls left unpaired and the actual
// writes left unpaired.
func compare(want, got []Call) (missing, extra []Call) {
	pair := matching(len(want), len(got), func(w, g int) bool { return callMatch(want[w], got[g]) })
	used := make([]bool, len(got))
	for w, g := range pair {
		if g < 0 {
			missing = append(missing, want[w])
		} else {
			used[g] = true
		}
	}
	for g, c := range got {
		if !used[g] && !Reads[c.Tool] {
			extra = append(extra, c)
		}
	}
	return missing, extra
}

func describe(missing, extra []Call) string {
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "missing "+callList(missing))
	}
	if len(extra) > 0 {
		parts = append(parts, "unexpected "+callList(extra))
	}
	return strings.Join(parts, "; ")
}

func callList(calls []Call) string {
	s := make([]string, len(calls))
	for i, c := range calls {
		s[i] = c.String()
	}
	return strings.Join(s, ", ")
}

// FormatCalls shows calls one after another, or "(none)".
func FormatCalls(calls []Call) string {
	if len(calls) == 0 {
		return "(none)"
	}
	return callList(calls)
}

// matching pairs left items with right items where ok allows, as many as
// possible (Kuhn's augmenting paths), and returns each left item's right
// item, or -1.
func matching(left, right int, ok func(l, r int) bool) []int {
	pairL := make([]int, left)
	pairR := make([]int, right)
	for i := range pairL {
		pairL[i] = -1
	}
	for i := range pairR {
		pairR[i] = -1
	}
	var try func(l int, seen []bool) bool
	try = func(l int, seen []bool) bool {
		for r := range right {
			if seen[r] || !ok(l, r) {
				continue
			}
			seen[r] = true
			if pairR[r] < 0 || try(pairR[r], seen) {
				pairL[l], pairR[r] = r, l
				return true
			}
		}
		return false
	}
	for l := range left {
		try(l, make([]bool, right))
	}
	return pairL
}

func callMatch(want, got Call) bool {
	if want.Tool != got.Tool {
		return false
	}
	return objectMatch(want.Args, got.Args)
}

// argMatch reports whether an actual argument value satisfies a wanted one:
// null matches null (or a missing key, see objectMatch); numbers compare as
// float64; strings ignore case; objects match as subsets; arrays need the
// same length and match their elements in any order. A wanted {"$in": [...]}
// matches any one of its values, for arguments with more than one right
// answer, like a date of null or today's.
func argMatch(want, got any) bool {
	if alts, ok := oneOf(want); ok {
		for _, a := range alts {
			if argMatch(a, got) {
				return true
			}
		}
		return false
	}
	switch w := want.(type) {
	case nil:
		return got == nil
	case float64:
		g, ok := got.(float64)
		return ok && g == w
	case string:
		g, ok := got.(string)
		return ok && strings.EqualFold(g, w)
	case bool:
		g, ok := got.(bool)
		return ok && g == w
	case map[string]any:
		g, ok := got.(map[string]any)
		return ok && objectMatch(w, g)
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for _, r := range matching(len(w), len(g), func(l, r int) bool { return argMatch(w[l], g[r]) }) {
			if r < 0 {
				return false
			}
		}
		return true
	}
	return false
}

// objectMatch checks each key the wanted object lists; keys it leaves out
// can be anything. A wanted null also matches a missing key.
func objectMatch(want, got map[string]any) bool {
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			if allowsNull(w) {
				continue
			}
			return false
		}
		if !argMatch(w, g) {
			return false
		}
	}
	return true
}

// oneOf returns the values of a wanted {"$in": [...]}.
func oneOf(want any) ([]any, bool) {
	m, ok := want.(map[string]any)
	if !ok || len(m) != 1 {
		return nil, false
	}
	alts, ok := m["$in"].([]any)
	return alts, ok
}

// allowsNull reports whether a wanted value matches null.
func allowsNull(want any) bool {
	if want == nil {
		return true
	}
	alts, _ := oneOf(want)
	for _, a := range alts {
		if a == nil {
			return true
		}
	}
	return false
}
