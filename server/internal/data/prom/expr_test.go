package prom

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestNewScopeValidationAndNormalization(t *testing.T) {
	empty, err := NewScope(nil)
	if err != nil {
		t.Fatalf("NewScope(nil) unexpected error: %v", err)
	}
	if !empty.IsZero() {
		t.Fatalf("empty scope unexpected state: %+v", empty)
	}

	input := map[string]string{
		"k8s_cluster": "sh-01",
		"env":         `prod|staging"quoted`,
	}
	scope, err := NewScope(input)
	if err != nil {
		t.Fatalf("NewScope valid map failed: %v", err)
	}
	if scope.IsZero() {
		t.Fatalf("expected non-zero scope: %+v", scope)
	}

	// Mutating the caller map must not alter the normalized Scope.
	input["env"] = "mutated"
	got, err := Series("up").Render(scope)
	if err != nil {
		t.Fatalf("Render(scope) failed: %v", err)
	}
	want := `up{env="prod|staging\"quoted",k8s_cluster="sh-01"}`
	if got != want {
		t.Fatalf("Series(up).Render(scope) = %q, want %q", got, want)
	}

	other, err := NewScope(map[string]string{"env": `prod|staging"quoted`, "k8s_cluster": "sh-01"})
	if err != nil {
		t.Fatalf("NewScope second valid map failed: %v", err)
	}
	gotOther, err := Series("up").Render(other)
	if err != nil || gotOther != want {
		t.Fatalf("normalized order mismatch: got=%q err=%v want=%q", gotOther, err, want)
	}

	invalidCases := []struct {
		name string
		in   map[string]string
	}{
		{name: "empty key", in: map[string]string{"": "prod"}},
		{name: "reserved double underscore", in: map[string]string{"__name__": "up"}},
		{name: "reserved meta label", in: map[string]string{"__meta_cluster": "a"}},
		{name: "digit prefix", in: map[string]string{"1cluster": "a"}},
		{name: "hyphen in label", in: map[string]string{"k8s-cluster": "a"}},
		{name: "empty value", in: map[string]string{"cluster": ""}},
		{name: "nul byte value", in: map[string]string{"cluster": "a\x00b"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewScope(tc.in); err == nil {
				t.Fatalf("NewScope(%v) unexpectedly succeeded", tc.in)
			}
		})
	}
}

func TestExprRenderInjectsScopeIntoEveryLeaf(t *testing.T) {
	scope, err := NewScope(map[string]string{
		"env":         "prod",
		"k8s_cluster": "sh-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("series without and with scope", func(t *testing.T) {
		expr := Series("hami_build_info")
		gotEmpty, err := expr.Render(Scope{})
		if err != nil || gotEmpty != "hami_build_info" {
			t.Fatalf("empty scope render = %q, %v", gotEmpty, err)
		}
		gotScoped, err := expr.Render(scope)
		if err != nil {
			t.Fatal(err)
		}
		want := `hami_build_info{env="prod",k8s_cluster="sh-01"}`
		if gotScoped != want {
			t.Fatalf("scoped render = %q, want %q", gotScoped, want)
		}
	})

	t.Run("avg_over_time container metric", func(t *testing.T) {
		expr := Avg(AvgOverTime(
			Series("hami_container_device_utilization_ratio",
				Eq("namespace", "train"),
				Eq("pod", "worker-0"),
				Eq("container", "worker"),
				Eq("device_uuid", "GPU-A"),
			),
			time.Minute,
		))
		got, err := expr.Render(scope)
		if err != nil {
			t.Fatal(err)
		}
		want := `avg(avg_over_time(hami_container_device_utilization_ratio{env="prod",k8s_cluster="sh-01",namespace="train",pod="worker-0",container="worker",device_uuid="GPU-A"}[1m]))`
		if got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})

	t.Run("families mig selector", func(t *testing.T) {
		expr := Families(`DCGM_FI_DEV_FB_(USED|FREE)(_BYTES)?`,
			Eq("UUID", "GPU-1"),
			Neq("GPU_I_ID", ""),
			Eq("GPU_CI_ID", ""),
		)
		got, err := expr.Render(scope)
		if err != nil {
			t.Fatal(err)
		}
		want := `{env="prod",k8s_cluster="sh-01",__name__=~"DCGM_FI_DEV_FB_(USED|FREE)(_BYTES)?",UUID="GPU-1",GPU_I_ID!="",GPU_CI_ID=""}`
		if got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})

	t.Run("or and join and label_replace inject scope on every branch", func(t *testing.T) {
		left := Series("mx_sgpu_usage", Eq("Hostname", "n1"), Eq("exported_pod", "p1"))
		right := Series("mx_gpu_state", Eq("Hostname", "n1"), Eq("uuid", "u1"))
		join := Avg(And(left, right, On("Hostname", "deviceId")))

		valBranch := LabelReplace(Series("DCGM_FI_DEV_GPU_UTIL", Re("UUID", "GPU-1|GPU-2")), "hami_role", "val", "", "")
		tsBranch := LabelReplace(Timestamp(Series("DCGM_FI_DEV_GPU_UTIL", Re("UUID", "GPU-1|GPU-2"))), "hami_role", "ts", "", "")
		combined := Or(join, valBranch, tsBranch)

		got, err := combined.Render(scope)
		if err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(got, `env="prod",k8s_cluster="sh-01"`); count != 4 {
			t.Fatalf("expected 4 scoped leaves, got %d in %s", count, got)
		}
	})

	t.Run("conflicting business matcher intersects rather than overriding scope", func(t *testing.T) {
		expr := Series("up", Eq("env", "staging"), Eq("k8s_cluster", "sh-01"))
		got, err := expr.Render(scope)
		if err != nil {
			t.Fatal(err)
		}
		want := `up{env="prod",k8s_cluster="sh-01",env="staging"}`
		if got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})

	t.Run("historical operators and empty on()", func(t *testing.T) {
		m := Series("hami_webui_device_utilization_ratio", Eq("device_kind", "physical"))
		uniq := And(m, Cmp(CmpEq, Count(m, "provider", "node_uid", "device_id"), Scalar(1)), On("provider", "node_uid", "device_id"))
		ratio := Mul(Scalar(100), Avg(uniq))
		gated := And(ratio, Cmp(CmpGt, Count(Series("up")), Scalar(0)), On())
		withFallback := Or(Count(Series("up")), Vector(0))
		mluJoin := Avg(Mul(Series("mlu_utilization"), Series("mlu_container", Eq("pod", "p1")), OnGroupRight([]string{"uuid"})))
		divExpr := Div(Sum(m), Max(m, "node"))
		ignExpr := And(m, Series("hami_webui_device_info", Eq("configured", "true")), Ignoring("configured", "mode"))

		for name, e := range map[string]Expr{
			"gated":        gated,
			"withFallback": withFallback,
			"mluJoin":      mluJoin,
			"divExpr":      divExpr,
			"ignExpr":      ignExpr,
		} {
			got, err := e.Render(scope)
			if err != nil {
				t.Fatalf("%s render failed: %v", name, err)
			}
			if !strings.Contains(got, `env="prod",k8s_cluster="sh-01"`) {
				t.Fatalf("%s missing scope in %s", name, got)
			}
		}
		gotGated, _ := gated.Render(scope)
		if !strings.Contains(gotGated, "and on ()") {
			t.Fatalf("expected explicit empty on () in %s", gotGated)
		}
		gotMluJoin, _ := mluJoin.Render(scope)
		if !strings.Contains(gotMluJoin, "on (uuid) group_right () (mlu_container{") {
			t.Fatalf("expected explicit empty group_right () before right operand in %s", gotMluJoin)
		}
		gotMluJoinExtra, err := Mul(Series("mlu_utilization"), Series("mlu_container"), OnGroupRight([]string{"uuid"}, "pod")).Render(scope)
		if err != nil || !strings.Contains(gotMluJoinExtra, "on (uuid) group_right (pod) (mlu_container{") {
			t.Fatalf("expected group_right (pod) in %s (err=%v)", gotMluJoinExtra, err)
		}
	})

	t.Run("literal special characters in scope value are escaped", func(t *testing.T) {
		specialScope, err := NewScope(map[string]string{"cluster": "a|b\\c\"d\ne"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Series("up").Render(specialScope)
		if err != nil {
			t.Fatal(err)
		}
		want := `up{cluster="a|b\\c\"d\ne"}`
		if got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})
}

func TestExprRenderRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name string
		expr Expr
	}{
		{name: "zero value", expr: Expr{}},
		{name: "invalid metric name", expr: Series("bad-metric")},
		{name: "metric name matcher on Series", expr: Series("up", Eq("__name__", "other"))},
		{name: "invalid matcher label", expr: Series("up", Eq("bad-label", "x"))},
		{name: "nul byte matcher value", expr: Series("up", Eq("node", "a\x00b"))},
		{name: "empty families regex", expr: Families("")},
		{name: "avg_over_time on non-leaf", expr: AvgOverTime(Avg(Series("up")), time.Minute)},
		{name: "avg_over_time zero window", expr: AvgOverTime(Series("up"), 0)},
		{name: "avg_over_time sub-ms window", expr: AvgOverTime(Series("up"), 500*time.Microsecond)},
		{name: "invalid label_replace dst", expr: LabelReplace(Series("up"), "__bad", "v", "", "")},
		{name: "invalid agg by label", expr: Sum(Series("up"), "bad-label")},
		{name: "empty or", expr: Or()},
		{name: "multiple vector matches", expr: And(Series("up"), Series("up"), On("a"), On("b"))},
		{name: "invalid vector match label", expr: And(Series("up"), Series("up"), On("bad-label"))},
		{name: "non-finite scalar", expr: Scalar(math.NaN())},
		{name: "non-finite vector", expr: Vector(math.Inf(1))},
		{name: "invalid comparison op", expr: Cmp(CmpOp("=~"), Series("up"), Scalar(1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.expr.Render(Scope{}); err == nil {
				t.Fatalf("expected error, got %q", got)
			}
		})
	}
}
