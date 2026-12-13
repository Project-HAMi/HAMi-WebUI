package prom

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MatchOp identifies a PromQL label matcher operator.
type MatchOp uint8

const (
	matchEq MatchOp = iota + 1
	matchNeq
	matchRe
)

func (op MatchOp) symbol() (string, error) {
	switch op {
	case matchEq:
		return "=", nil
	case matchNeq:
		return "!=", nil
	case matchRe:
		return "=~", nil
	default:
		return "", errors.New("invalid PromQL matcher operator")
	}
}

// Matcher constrains one label on a PromQL vector selector.
type Matcher struct {
	name  string
	op    MatchOp
	value string
}

// Eq matches labels strictly equal to value.
func Eq(name, value string) Matcher { return Matcher{name: name, op: matchEq, value: value} }

// Neq matches labels not equal to value.
func Neq(name, value string) Matcher { return Matcher{name: name, op: matchNeq, value: value} }

// Re matches labels against a PromQL regular expression pattern.
func Re(name, pattern string) Matcher { return Matcher{name: name, op: matchRe, value: pattern} }

// CmpOp identifies a PromQL comparison binary operator.
type CmpOp string

const (
	CmpEq  CmpOp = "=="
	CmpGt  CmpOp = ">"
	CmpGte CmpOp = ">="
	CmpLte CmpOp = "<="
)

// VectorMatch specifies optional on()/ignoring() and group_right modifiers on
// binary PromQL expressions.
type VectorMatch struct {
	hasOn         bool
	hasIgnoring   bool
	labels        []string
	hasGroupRight bool
	groupLabels   []string
}

// On constructs an on(<labels...>) vector-matching modifier (empty labels yields "on ()").
func On(labels ...string) VectorMatch {
	return VectorMatch{hasOn: true, labels: slices.Clone(labels)}
}

// Ignoring constructs an ignoring(<labels...>) vector-matching modifier.
func Ignoring(labels ...string) VectorMatch {
	return VectorMatch{hasIgnoring: true, labels: slices.Clone(labels)}
}

// OnGroupRight constructs an on(<on...>) group_right(<extra...>) modifier.
func OnGroupRight(on []string, extra ...string) VectorMatch {
	return VectorMatch{hasOn: true, labels: slices.Clone(on), hasGroupRight: true, groupLabels: slices.Clone(extra)}
}

func (m VectorMatch) render() (string, error) {
	if m.hasOn && m.hasIgnoring {
		return "", errors.New("vector matching cannot combine on and ignoring")
	}
	if !m.hasOn && !m.hasIgnoring {
		if m.hasGroupRight {
			return "", errors.New("group modifier requires on or ignoring")
		}
		return "", nil
	}
	for _, label := range m.labels {
		if !isValidLabelName(label) {
			return "", fmt.Errorf("invalid vector matching label %q", label)
		}
	}
	for _, label := range m.groupLabels {
		if !isValidLabelName(label) {
			return "", fmt.Errorf("invalid group matching label %q", label)
		}
	}
	var b strings.Builder
	if m.hasOn {
		b.WriteString("on (")
	} else {
		b.WriteString("ignoring (")
	}
	b.WriteString(strings.Join(m.labels, ", "))
	b.WriteByte(')')
	if m.hasGroupRight {
		b.WriteString(" group_right (")
		b.WriteString(strings.Join(m.groupLabels, ", "))
		b.WriteByte(')')
	}
	return b.String(), nil
}

// Expr is a typed, immutable PromQL expression whose leaf vector selectors
// always receive the client's deployment Scope at render time.
// The zero value is invalid and cannot be rendered or executed.
type Expr struct {
	node exprNode
}

type exprNode interface {
	render(scope Scope) (string, error)
}

// IsZero reports whether e is the uninitialized zero Expr.
func (e Expr) IsZero() bool { return e.node == nil }

// Render renders the PromQL expression with scope injected into every vector
// selector leaf.
func (e Expr) Render(scope Scope) (string, error) {
	if e.node == nil {
		return "", errors.New("empty PromQL expression")
	}
	return e.node.render(scope)
}

type seriesExpr struct {
	metric   string
	matchers []Matcher
}

// Series constructs a vector selector leaf for a single metric name.
func Series(metric string, matchers ...Matcher) Expr {
	return Expr{node: seriesExpr{metric: metric, matchers: slices.Clone(matchers)}}
}

func (s seriesExpr) render(scope Scope) (string, error) {
	if !isValidMetricName(s.metric) {
		return "", fmt.Errorf("invalid metric name %q", s.metric)
	}
	rendered, err := renderMatchers(scope, s.matchers, false)
	if err != nil {
		return "", err
	}
	if rendered == "" {
		return s.metric, nil
	}
	return s.metric + "{" + rendered + "}", nil
}

type familiesExpr struct {
	namePattern string
	matchers    []Matcher
}

// Families constructs a vector selector leaf matching multiple metric names via __name__=~.
func Families(namePattern string, matchers ...Matcher) Expr {
	return Expr{node: familiesExpr{namePattern: namePattern, matchers: slices.Clone(matchers)}}
}

func (f familiesExpr) render(scope Scope) (string, error) {
	if f.namePattern == "" {
		return "", errors.New("families metric regex must not be empty")
	}
	if strings.ContainsRune(f.namePattern, 0) {
		return "", errors.New("families metric regex contains NUL byte")
	}
	all := make([]Matcher, 0, len(f.matchers)+1)
	all = append(all, Re("__name__", f.namePattern))
	all = append(all, f.matchers...)
	rendered, err := renderMatchers(scope, all, true)
	if err != nil {
		return "", err
	}
	return "{" + rendered + "}", nil
}

func renderMatchers(scope Scope, business []Matcher, allowMetricName bool) (string, error) {
	parts := make([]string, 0, len(scope.matchers)+len(business))
	scopeIndex := make(map[string]string, len(scope.matchers))
	for _, sm := range scope.matchers {
		if !isValidExternalLabelName(sm.Name) || sm.Value == "" || strings.ContainsRune(sm.Value, 0) {
			return "", fmt.Errorf("invalid scope label matcher %q", sm.Name)
		}
		scopeIndex[sm.Name] = sm.Value
		parts = append(parts, fmt.Sprintf("%s=%s", sm.Name, quotePromString(sm.Value)))
	}
	for _, m := range business {
		if !isValidLabelName(m.name) {
			return "", fmt.Errorf("invalid matcher label name %q", m.name)
		}
		if m.name == "__name__" && !allowMetricName {
			return "", errors.New("__name__ matcher is only allowed via Families")
		}
		if strings.ContainsRune(m.value, 0) {
			return "", fmt.Errorf("matcher %q value contains NUL byte", m.name)
		}
		sym, err := m.op.symbol()
		if err != nil {
			return "", err
		}
		// Keep exact-equality intersection: skip only an identical duplicate of a scope matcher;
		// any differing matcher on a scope label is preserved so PromQL enforces the intersection.
		if sv, exists := scopeIndex[m.name]; exists && m.op == matchEq && m.value == sv {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s%s%s", m.name, sym, quotePromString(m.value)))
	}
	return strings.Join(parts, ","), nil
}

type scalarExpr struct {
	value  float64
	vector bool
}

// Scalar constructs a numeric literal PromQL expression.
func Scalar(value float64) Expr { return Expr{node: scalarExpr{value: value}} }

// Vector constructs a vector(<value>) PromQL expression.
func Vector(value float64) Expr { return Expr{node: scalarExpr{value: value, vector: true}} }

func (s scalarExpr) render(Scope) (string, error) {
	if math.IsNaN(s.value) || math.IsInf(s.value, 0) {
		return "", errors.New("non-finite numeric literal")
	}
	formatted := strconv.FormatFloat(s.value, 'f', -1, 64)
	if s.vector {
		return "vector(" + formatted + ")", nil
	}
	return formatted, nil
}

type unaryFuncExpr struct {
	name string
	arg  Expr
}

// Timestamp wraps an expression in timestamp(...).
func Timestamp(x Expr) Expr { return Expr{node: unaryFuncExpr{name: "timestamp", arg: x}} }

func (u unaryFuncExpr) render(scope Scope) (string, error) {
	inner, err := u.arg.Render(scope)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s(%s)", u.name, inner), nil
}

type rangeFuncExpr struct {
	name   string
	arg    Expr
	window time.Duration
}

// AvgOverTime wraps a vector selector leaf in avg_over_time(<selector>[<window>]).
func AvgOverTime(selector Expr, window time.Duration) Expr {
	return Expr{node: rangeFuncExpr{name: "avg_over_time", arg: selector, window: window}}
}

func (r rangeFuncExpr) render(scope Scope) (string, error) {
	switch r.arg.node.(type) {
	case seriesExpr, familiesExpr:
	default:
		return "", errors.New("range selector requires a Series or Families leaf")
	}
	inner, err := r.arg.Render(scope)
	if err != nil {
		return "", err
	}
	win, err := formatPromDuration(r.window)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s(%s[%s])", r.name, inner, win), nil
}

func formatPromDuration(d time.Duration) (string, error) {
	if d <= 0 {
		return "", errors.New("duration must be positive")
	}
	if d%time.Millisecond != 0 {
		return "", errors.New("duration must be a whole number of milliseconds")
	}
	ms := d.Milliseconds()
	switch {
	case ms%(24*3600*1000) == 0:
		return strconv.FormatInt(ms/(24*3600*1000), 10) + "d", nil
	case ms%(3600*1000) == 0:
		return strconv.FormatInt(ms/(3600*1000), 10) + "h", nil
	case ms%(60*1000) == 0:
		return strconv.FormatInt(ms/(60*1000), 10) + "m", nil
	case ms%1000 == 0:
		return strconv.FormatInt(ms/1000, 10) + "s", nil
	default:
		return strconv.FormatInt(ms, 10) + "ms", nil
	}
}

type labelReplaceExpr struct {
	arg         Expr
	dst         string
	replacement string
	src         string
	regex       string
}

// LabelReplace constructs a label_replace(...) expression.
func LabelReplace(x Expr, dst, replacement, src, regex string) Expr {
	return Expr{node: labelReplaceExpr{arg: x, dst: dst, replacement: replacement, src: src, regex: regex}}
}

func (l labelReplaceExpr) render(scope Scope) (string, error) {
	if !isValidExternalLabelName(l.dst) {
		return "", fmt.Errorf("invalid label_replace destination label %q", l.dst)
	}
	if l.src != "" && !isValidLabelName(l.src) {
		return "", fmt.Errorf("invalid label_replace source label %q", l.src)
	}
	for _, s := range []string{l.replacement, l.regex} {
		if strings.ContainsRune(s, 0) {
			return "", errors.New("label_replace argument contains NUL byte")
		}
	}
	inner, err := l.arg.Render(scope)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("label_replace(%s, %s, %s, %s, %s)",
		inner,
		quotePromString(l.dst),
		quotePromString(l.replacement),
		quotePromString(l.src),
		quotePromString(l.regex),
	), nil
}

type aggExpr struct {
	op  string
	arg Expr
	by  []string
}

// Sum aggregates with sum(...) or sum by (...) (...).
func Sum(x Expr, by ...string) Expr {
	return Expr{node: aggExpr{op: "sum", arg: x, by: slices.Clone(by)}}
}

// Avg aggregates with avg(...) or avg by (...) (...).
func Avg(x Expr, by ...string) Expr {
	return Expr{node: aggExpr{op: "avg", arg: x, by: slices.Clone(by)}}
}

// Max aggregates with max(...) or max by (...) (...).
func Max(x Expr, by ...string) Expr {
	return Expr{node: aggExpr{op: "max", arg: x, by: slices.Clone(by)}}
}

// Count aggregates with count(...) or count by (...) (...).
func Count(x Expr, by ...string) Expr {
	return Expr{node: aggExpr{op: "count", arg: x, by: slices.Clone(by)}}
}

func (a aggExpr) render(scope Scope) (string, error) {
	inner, err := a.arg.Render(scope)
	if err != nil {
		return "", err
	}
	if len(a.by) == 0 {
		return fmt.Sprintf("%s(%s)", a.op, inner), nil
	}
	for _, label := range a.by {
		if !isValidLabelName(label) {
			return "", fmt.Errorf("invalid aggregation label %q", label)
		}
	}
	return fmt.Sprintf("%s by (%s) (%s)", a.op, strings.Join(a.by, ", "), inner), nil
}

type orExpr struct {
	branches []Expr
}

// Or joins one or more expressions with the PromQL "or" set operator.
func Or(exprs ...Expr) Expr {
	return Expr{node: orExpr{branches: slices.Clone(exprs)}}
}

func (o orExpr) render(scope Scope) (string, error) {
	if len(o.branches) == 0 {
		return "", errors.New("or expression requires at least one branch")
	}
	if len(o.branches) == 1 {
		return o.branches[0].Render(scope)
	}
	parts := make([]string, len(o.branches))
	for i, branch := range o.branches {
		rendered, err := branch.Render(scope)
		if err != nil {
			return "", err
		}
		parts[i] = "(" + rendered + ")"
	}
	return strings.Join(parts, " or "), nil
}

type binaryExpr struct {
	op    string
	left  Expr
	right Expr
	match VectorMatch
}

func binaryOp(op string, left, right Expr, match ...VectorMatch) Expr {
	var vm VectorMatch
	if len(match) == 1 {
		vm = match[0]
	} else if len(match) > 1 {
		return Expr{node: invalidExpr{err: errors.New("at most one VectorMatch modifier may be specified")}}
	}
	return Expr{node: binaryExpr{op: op, left: left, right: right, match: vm}}
}

type invalidExpr struct {
	err error
}

func (i invalidExpr) render(Scope) (string, error) { return "", i.err }

// And combines left and right with the PromQL "and" operator.
func And(left, right Expr, match ...VectorMatch) Expr { return binaryOp("and", left, right, match...) }

// Mul multiplies left and right with the PromQL "*" operator.
func Mul(left, right Expr, match ...VectorMatch) Expr { return binaryOp("*", left, right, match...) }

// Div divides left by right with the PromQL "/" operator.
func Div(left, right Expr, match ...VectorMatch) Expr { return binaryOp("/", left, right, match...) }

// Cmp compares left and right with a PromQL comparison operator.
func Cmp(op CmpOp, left, right Expr, match ...VectorMatch) Expr {
	switch op {
	case CmpEq, CmpGt, CmpGte, CmpLte:
		return binaryOp(string(op), left, right, match...)
	default:
		return Expr{node: invalidExpr{err: fmt.Errorf("invalid comparison operator %q", op)}}
	}
}

func (b binaryExpr) render(scope Scope) (string, error) {
	left, err := b.left.Render(scope)
	if err != nil {
		return "", err
	}
	right, err := b.right.Render(scope)
	if err != nil {
		return "", err
	}
	mod, err := b.match.render()
	if err != nil {
		return "", err
	}
	if mod == "" {
		return fmt.Sprintf("(%s) %s (%s)", left, b.op, right), nil
	}
	return fmt.Sprintf("(%s) %s %s (%s)", left, b.op, mod, right), nil
}
