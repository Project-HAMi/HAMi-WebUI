package data

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSchedulingExtenderAttributionBeforeAggregation(t *testing.T) {
	repo := schedulingTestRepo(t, fake.NewSimpleClientset())
	local := "1 " + `Post "https://127.0.0.1:443/filter": context deadline exceeded`
	third := "1 " + `Post "https://storage.svc:443/filter": context deadline exceeded`
	for _, clauses := range []string{local + ", " + third, third + ", " + local} {
		p := schedulingTestPod("pending", "uid")
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "0/2 nodes are available: " + clauses}}
		view := repo.schedulingPod(p)
		if view.ReasonSource != "mixed" || len(view.ReasonBreakdown) != 2 {
			t.Fatalf("source=%s breakdown=%+v, want separate HAMi and Kubernetes groups", view.ReasonSource, view.ReasonBreakdown)
		}
	}
	longHost := "hami-scheduler." + strings.Repeat("a", 63) + ".svc." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 35)
	p := schedulingTestPod("pending", "uid")
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "Post \"https://" + longHost + "/filter\": context deadline exceeded"}}
	view := repo.schedulingPod(p)
	if view.ReasonSource != "hami" || len(view.ReasonBreakdown) != 1 || len(view.ReasonBreakdown[0].RawClause) != maxRawClauseBytes {
		t.Fatalf("source=%s breakdown=%+v, want HAMi attribution and bounded display clause", view.ReasonSource, view.ReasonBreakdown)
	}

	// Unrelated hostnames (including services whose prefix starts with "hami-") stay neutral,
	// while official HAMi scheduler service labels remain attributed to HAMi.
	for _, msg := range []string{
		`Post "https://shami-storage.svc/filter": context deadline exceeded`,
		`Post "https://hami-storage.svc/filter": context deadline exceeded`,
		`Post "https://hami-storage-extender.svc/filter": context deadline exceeded`,
		`Post "https://myvgpu-proxy.svc/bind": connection refused`,
		`shami-scheduler extender timeout`,
	} {
		unrelated := schedulingTestPod("pending", "uid-unrelated")
		unrelated.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: msg}}
		got := repo.schedulingPod(unrelated)
		if got.ReasonSource != "kubernetes" || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != "ExtenderUnavailable" {
			t.Fatalf("message %q => source=%s codes=%v, want neutral kubernetes ExtenderUnavailable", msg, got.ReasonSource, got.ReasonCodes)
		}
	}
	for _, msg := range []string{
		`Post "https://hami-scheduler.kube-system.svc:443/filter": context deadline exceeded`,
		`Post "https://prod-hami-vgpu-scheduler.gpu.svc:443/bind": connection refused`,
		`Post "https://vgpu-scheduler.kube-system.svc/filter": context deadline exceeded`,
	} {
		hamiSvc := schedulingTestPod("pending", "uid-hami-svc")
		hamiSvc.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: msg}}
		got := repo.schedulingPod(hamiSvc)
		if got.ReasonSource != "hami" || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != "ExtenderUnavailable" {
			t.Fatalf("message %q => source=%s codes=%v, want hami ExtenderUnavailable", msg, got.ReasonSource, got.ReasonCodes)
		}
	}

	// Native Kubernetes taint clauses containing "extender" and "failed" keep native classification
	// even when no "0/N nodes are available:" header is present.
	for _, msg := range []string{
		"node(s) had untolerated taint {extender: failed}",
		"1 node(s) had untolerated taint {extender: failed}",
		"0/1 nodes are available: 1 node(s) had untolerated taint {extender: failed}.",
	} {
		taintPod := schedulingTestPod("pending", "uid-taint")
		taintPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: msg}}
		got := repo.schedulingPod(taintPod)
		if got.ReasonSource != "kubernetes" || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != "UntoleratedTaint" {
			t.Fatalf("message %q => source=%s codes=%v, want UntoleratedTaint", msg, got.ReasonSource, got.ReasonCodes)
		}
	}
}
