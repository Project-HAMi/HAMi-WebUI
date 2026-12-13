package prom

import (
	"fmt"
	"slices"
	"strings"
)

// LabelMatcher represents one exact-equality label constraint attached to a query scope.
type LabelMatcher struct {
	Name  string
	Value string
}

// Scope holds the immutable cluster-level external label matchers enforced on
// every typed PromQL vector selector executed by a Client.
type Scope struct {
	matchers []LabelMatcher
}

// NewScope validates and normalizes exact-equality external label matchers.
func NewScope(externalLabelMatchers map[string]string) (Scope, error) {
	if len(externalLabelMatchers) == 0 {
		return Scope{}, nil
	}
	names := make([]string, 0, len(externalLabelMatchers))
	for name := range externalLabelMatchers {
		names = append(names, name)
	}
	slices.Sort(names)

	matchers := make([]LabelMatcher, 0, len(names))
	for _, name := range names {
		if !isValidExternalLabelName(name) {
			return Scope{}, fmt.Errorf("invalid external label matcher name %q", name)
		}
		value := externalLabelMatchers[name]
		if value == "" {
			return Scope{}, fmt.Errorf("external label matcher %q value must not be empty", name)
		}
		if strings.ContainsRune(value, 0) {
			return Scope{}, fmt.Errorf("external label matcher %q value contains NUL byte", name)
		}
		matchers = append(matchers, LabelMatcher{Name: name, Value: value})
	}
	return Scope{matchers: matchers}, nil
}

// IsZero reports whether no external label matchers are configured.
func (s Scope) IsZero() bool {
	return len(s.matchers) == 0
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isValidLabelName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if !isASCIILetter(c) && c != '_' {
				return false
			}
		} else {
			if !isASCIILetter(c) && !isASCIIDigit(c) && c != '_' {
				return false
			}
		}
	}
	return true
}

func isValidExternalLabelName(name string) bool {
	return isValidLabelName(name) && !strings.HasPrefix(name, "__")
}

func isValidMetricName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if !isASCIILetter(c) && c != '_' && c != ':' {
				return false
			}
		} else {
			if !isASCIILetter(c) && !isASCIIDigit(c) && c != '_' && c != ':' {
				return false
			}
		}
	}
	return true
}

func quotePromString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}
