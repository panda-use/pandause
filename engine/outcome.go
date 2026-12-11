package engine

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/panda-use/pandause/driver"
	"github.com/panda-use/pandause/graph"
)

var failureText = regexp.MustCompile(`(?i)^(error\b|failed\b|unable to\b|could not\b|something went wrong\b)|\b(save|saving|submit|submission|request|payment|update) failed\b`)
var numbers = regexp.MustCompile(`[0-9]+`)

func (a actionEffect) rowOutcome(after driver.Screen) string {
	before, row, frame := a.before, a.target.Context, graph.Frame(a.target.Locator)
	if row == "" || row == a.target.Label || before.URL == "" || before.URL != after.URL {
		return ""
	}
	unchanged := slices.ContainsFunc(after.Elements, func(el driver.Element) bool {
		return el.Context == row && el.Label == a.target.Label && el.Role == a.target.Role && graph.Frame(el.Locator) == frame
	})
	capped := func(s string) bool { return len(s) >= 240 && len(utf16.Encode([]rune(s))) == 240 }
	truncated := capped(row)
	canReplace := a.target.Label != "" && strings.Count(row, a.target.Label) == 1
	for _, el := range after.Elements {
		if el.Role != "button" || el.Label == "" || el.Context == "" || (unchanged && el.Context != row) || graph.Frame(el.Locator) != frame {
			continue
		}
		i := 0
		for i < len(row) && i < len(el.Context) && el.Context[i] == row[i] {
			i++
		}
		added, ok := strings.CutSuffix(el.Context[i:], row[i:])
		identity := row
		if !ok && canReplace {
			replaced := strings.Replace(row, a.target.Label, el.Label, 1)
			ok = replaced == el.Context || (truncated && strings.HasPrefix(el.Context, replaced))
			added = "label"
		}
		if !ok && capped(el.Context) {
			for j := 1; j <= len(el.Context)/2; j++ {
				if strings.HasPrefix(row, el.Context[j:]) {
					added, identity, ok = el.Context[:j], el.Context[j:], true
					break
				}
			}
		}
		if !ok || slices.ContainsFunc(before.Elements, func(old driver.Element) bool {
			if old.Role != el.Role || graph.Frame(old.Locator) != frame {
				return false
			}
			if old.Context == row {
				if old.Locator == a.target.Locator && el.Locator == old.Locator && el.Context != row {
					return false
				}
				return old.Label == el.Label || (old.Label == a.target.Label && old.Locator != a.target.Locator)
			}
			return old.Context == el.Context || (identity != row && strings.HasPrefix(old.Context, identity))
		}) {
			continue
		}
		return "row:" + graph.Digest(added+"\x00"+el.Label)
	}
	return ""
}

func failedScreen(s driver.Screen) bool {
	return s.Status >= 400 || s.MutStatus < 0 || s.MutStatus >= 400 || slices.ContainsFunc(s.Text, func(t string) bool { return failureText.MatchString(strings.TrimSpace(t)) })
}

type actionEffect struct {
	before driver.Screen
	target driver.Element
}

func commitAction(action string) bool {
	return action != "scroll" && action != "type" && action != "open" && action != "wait"
}

func captureEffect(screen driver.Screen, act driver.Action) actionEffect {
	if screen.URL == "" || !commitAction(act.Kind) {
		return actionEffect{}
	}
	screen.ImagePNG = nil
	effect := actionEffect{before: screen}
	for _, el := range screen.Elements {
		if act.Locator != "" && el.Locator == act.Locator {
			effect.target = el
			break
		}
	}
	return effect
}

func (s *session) networkOutcome() string {
	after := s.screen
	if after.MutSeq == s.effect.before.MutSeq || after.MutStatus/100 != 2 {
		return ""
	}
	endpoint := graph.MutationEndpoint(after.MutEndpoint, s.params)
	if endpoint == "" {
		return ""
	}
	return "net:" + graph.Digest(after.MutOrigin+"\x00"+endpoint)
}

func (a actionEffect) element(after driver.Screen) string {
	el := a.target
	if el.Locator == "" || after.URL != a.before.URL {
		return ""
	}
	frame := graph.Frame(el.Locator)
	buttons := make(map[string]int)
	for _, old := range a.before.Elements {
		if old.Role == "button" && graph.Frame(old.Locator) == frame {
			buttons[old.Label]++
		}
	}
	remaining := buttons[el.Label]
	found, sameRow := false, false
	delta := ""
	var added []string
	for _, cur := range after.Elements {
		if graph.Frame(cur.Locator) != frame {
			continue
		}
		if cur.Role == el.Role && cur.Locator == el.Locator {
			found = true
			if el.Value != cur.Value {
				delta = "el:" + graph.Digest(el.Role+"\x00"+el.Value+"\x00"+cur.Value)
			}
		}
		if cur.Role == el.Role && cur.Label == el.Label {
			sameRow = sameRow || cur.Context == el.Context
			remaining--
		}
		if cur.Role == "button" && cur.Label != "" && buttons[cur.Label] == 0 {
			added = append(added, cur.Label+"\x00"+cur.Value)
		}
	}
	if len(added) == 1 {
		return "el:" + graph.Digest("added:button\x00"+added[0])
	}
	if !sameRow && el.Role == "button" && el.Context != "" && remaining == 1 {
		return "el:" + graph.Digest("removed:row")
	}
	if !found && !sameRow && len(added) == 0 {
		return "el:" + graph.Digest("removed:"+el.Role)
	}
	return delta
}

func (s *session) textChanges(yield func(string) bool) {
	seen := make(map[string]bool, len(s.effect.before.Text))
	for _, line := range s.effect.before.Text {
		seen[line] = true
	}
	for _, line := range s.screen.Text {
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		hash := graph.Digest(numbers.ReplaceAllString(graph.Goal(line, s.params), "#"))
		if !yield(hash) {
			return
		}
	}
}

func (s *session) learnOutcome(step graph.RecipeStep) string {
	a := s.effect
	if !commitAction(step.Action) || a.before.URL == "" || s.screen.Overlay || graph.Origin(s.screen.URL) != step.Origin {
		return ""
	}
	if net := s.networkOutcome(); net != "" {
		return net
	}
	if step.MatchBy == "param_row" {
		if delta := a.rowOutcome(s.screen); delta != "" {
			return "el:" + delta
		}
	}
	if el := a.element(s.screen); el != "" {
		return el
	}
	if step.StateID == step.NextStateID {
		var changed []string
		for hash := range s.textChanges {
			if !slices.Contains(changed, hash) {
				changed = append(changed, hash)
				if len(changed) == 4 {
					break
				}
			}
		}
		if len(changed) > 0 {
			return "txt:" + strings.Join(changed, ",")
		}
	}
	return ""
}

func (s *session) matchesOutcome(expected string) bool {
	a := s.effect
	if a.before.URL == "" || graph.Origin(s.screen.URL) != graph.Origin(a.before.URL) {
		return false
	}
	switch {
	case strings.HasPrefix(expected, "net:"):
		return s.networkOutcome() == expected
	case strings.HasPrefix(expected, "row:"), strings.HasPrefix(expected, "el:row:"):
		return a.rowOutcome(s.screen) == strings.TrimPrefix(expected, "el:")
	case strings.HasPrefix(expected, "el:"):
		return a.element(s.screen) == expected
	default:
		templates := strings.Split(strings.TrimPrefix(expected, "txt:"), ",")
		for hash := range s.textChanges {
			if slices.Contains(templates, hash) {
				return true
			}
		}
		return false
	}
}
