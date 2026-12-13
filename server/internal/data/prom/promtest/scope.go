package promtest

import (
	"fmt"
	"strings"
	"testing"
)

var promQLNonLeafIdentifiers = map[string]struct{}{
	"and":         {},
	"or":          {},
	"unless":      {},
	"by":          {},
	"without":     {},
	"on":          {},
	"ignoring":    {},
	"group_left":  {},
	"group_right": {},
	"bool":        {},
	"offset":      {},
	"sum":         {},
	"avg":         {},
	"max":         {},
	"min":         {},
	"count":       {},
	"inf":         {},
	"nan":         {},
}

var promQLLabelListModifiers = map[string]struct{}{
	"by":          {},
	"without":     {},
	"on":          {},
	"ignoring":    {},
	"group_left":  {},
	"group_right": {},
}

// ExtractVectorLeaves parses a rendered PromQL query and returns every vector
// selector leaf's matcher block (empty string for a bare unbraced metric leaf
// such as "up" in "scoped{cluster=\"a\"} or up").
func ExtractVectorLeaves(query string) ([]string, error) {
	var leaves []string
	n := len(query)
	i := 0
	for i < n {
		c := query[i]
		switch {
		case isSpace(c):
			i++
		case c == '"':
			end, err := skipQuoted(query, i)
			if err != nil {
				return nil, err
			}
			i = end
		case c == '[':
			// Skip matrix range duration "[5m]".
			end := strings.IndexByte(query[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("unterminated range selector in %q", query)
			}
			i += end + 1
		case c == '{':
			end, err := skipBraced(query, i)
			if err != nil {
				return nil, err
			}
			leaves = append(leaves, query[i:end])
			i = end
		case isMetricStart(c):
			start := i
			for i < n && isMetricContinue(query[i]) {
				i++
			}
			ident := query[start:i]
			lower := strings.ToLower(ident)
			next := skipSpaces(query, i)

			// Label list modifier such as "by (node, uuid)" or "on ()": skip its "(...)".
			if _, isMod := promQLLabelListModifiers[lower]; isMod && next < n && query[next] == '(' {
				closeIdx := strings.IndexByte(query[next:], ')')
				if closeIdx < 0 {
					return nil, fmt.Errorf("unterminated modifier list after %q in %q", ident, query)
				}
				i = next + closeIdx + 1
				continue
			}
			if _, nonLeaf := promQLNonLeafIdentifiers[lower]; nonLeaf {
				continue
			}
			// Function call such as "count(...)", "label_replace(...)": not a leaf.
			if next < n && query[next] == '(' {
				continue
			}
			// Vector selector leaf: either braced "metric{...}" or bare "metric".
			if next < n && query[next] == '{' {
				end, err := skipBraced(query, next)
				if err != nil {
					return nil, err
				}
				leaves = append(leaves, query[next:end])
				i = end
				continue
			}
			leaves = append(leaves, "")
		default:
			i++
		}
	}
	return leaves, nil
}

// AssertEveryLeafScoped verifies that query contains at least minLeaves vector
// selector leaves and that every leaf (including bare metric names) carries all
// required scope matchers.
func AssertEveryLeafScoped(t *testing.T, label, query string, minLeaves int, required ...string) {
	t.Helper()
	leaves, err := ExtractVectorLeaves(query)
	if err != nil {
		t.Fatalf("%s: parse query failed (%v):\n%s", label, err, query)
	}
	if len(leaves) < minLeaves {
		t.Fatalf("%s: found %d vector leaves (want >= %d) in:\n%s", label, len(leaves), minLeaves, query)
	}
	for i, sel := range leaves {
		if sel == "" {
			t.Fatalf("%s: leaf[%d] is a bare unscoped selector in:\n%s", label, i, query)
		}
		for _, want := range required {
			if !selectorHasMatcher(sel, want) {
				t.Fatalf("%s: leaf[%d] %s missing %s in:\n%s", label, i, sel, want, query)
			}
		}
	}
}

func selectorHasMatcher(sel, want string) bool {
	if len(sel) < 2 || sel[0] != '{' || sel[len(sel)-1] != '}' {
		return false
	}
	inner := sel[1 : len(sel)-1]
	want = strings.TrimSpace(want)
	start := 0
	inQuote := byte(0)
	for i := 0; i <= len(inner); i++ {
		if i < len(inner) {
			c := inner[i]
			if inQuote != 0 {
				if c == '\\' && inQuote == '"' && i+1 < len(inner) {
					i++
				} else if c == inQuote {
					inQuote = 0
				}
				continue
			}
			if c == '"' || c == '\'' || c == '`' {
				inQuote = c
				continue
			}
			if c != ',' {
				continue
			}
		}
		if strings.TrimSpace(inner[start:i]) == want {
			return true
		}
		start = i + 1
	}
	return false
}

func skipSpaces(s string, i int) int {
	for i < len(s) && isSpace(s[i]) {
		i++
	}
	return i
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isMetricStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == ':'
}

func isMetricContinue(c byte) bool {
	return isMetricStart(c) || (c >= '0' && c <= '9')
}

func skipQuoted(s string, start int) (int, error) {
	escaped := false
	for i := start + 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("unterminated string literal in %q", s)
}

func skipBraced(s string, start int) (int, error) {
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			end, err := skipQuoted(s, i)
			if err != nil {
				return 0, err
			}
			i = end - 1
		case '}':
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("unterminated selector braces in %q", s)
}
