package data

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/service"
)

func continuityPod(uid, rv string) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "work", UID: types.UID(uid), ResourceVersion: rv}}
}
func listContinuity(s *informerContinuity, rv string, pods ...corev1.Pod) {
	o := metav1.ListOptions{}
	s.beginList(o)
	s.listResult(o, &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: rv}, Items: pods}, nil, true)
}
func awaitContinuity(t *testing.T, predicate func() bool) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(context.Background(), 5*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) { return predicate(), nil }); err != nil {
		t.Fatal(err)
	}
}
func TestContinuityNeedsCompleteListWatchAndConsumedUIDRV(t *testing.T) {
	s := newInformerContinuity()
	p := continuityPod("old", "10")
	listContinuity(s, "10", p)
	if s.snapshot().ready {
		t.Fatal("LIST alone complete")
	}
	o := metav1.ListOptions{ResourceVersion: "10"}
	if err := s.allowWatch(o, true); err != nil {
		t.Fatal(err)
	}
	upstream := watch.NewRaceFreeFake()
	wrapped, err := s.wrapWatch(context.Background(), o, upstream, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wrapped.Stop()
	before := s.snapshot()
	if !continuityCoverage("pod", "pods", before, []metav1.Object{&p}, s.unchanged(before)).Complete {
		t.Fatal("exact consumer snapshot not complete")
	}
	updated := p.DeepCopy()
	updated.ResourceVersion = "11"
	upstream.Modify(updated)
	awaitContinuity(t, func() bool { return s.snapshot().rv == "11" })
	pending := s.snapshot()
	if continuityCoverage("pod", "pods", pending, []metav1.Object{&p}, s.unchanged(pending)).Complete {
		t.Fatal("queued event declared consumed")
	}
	<-wrapped.ResultChan()
	if !continuityCoverage("pod", "pods", pending, []metav1.Object{updated}, s.unchanged(pending)).Complete {
		t.Fatal("consumed event not recognized")
	}
	upstream.Stop()
	awaitContinuity(t, func() bool { return !s.snapshot().ready })
	if err := s.allowWatch(metav1.ListOptions{ResourceVersion: "11"}, true); !apierrors.IsResourceExpired(err) {
		t.Fatal("closed watch did not demand reflector relist")
	}
	replacement := continuityPod("new", "20")
	listContinuity(s, "20", replacement)
	o.ResourceVersion = "20"
	if err := s.allowWatch(o, true); err != nil {
		t.Fatal(err)
	}
	next, _ := s.wrapWatch(context.Background(), o, watch.NewRaceFreeFake(), nil)
	defer next.Stop()
	recovered := s.snapshot()
	if continuityCoverage("pod", "pods", recovered, []metav1.Object{updated}, s.unchanged(recovered)).Complete {
		t.Fatal("old UID reused on recovery")
	}
	if !continuityCoverage("pod", "pods", recovered, []metav1.Object{&replacement}, s.unchanged(recovered)).Complete {
		t.Fatal("relist and replacement failed to recover")
	}
}
func TestContinuityPaginationFailureAndEmptySnapshot(t *testing.T) {
	s := newInformerContinuity()
	p := continuityPod("a", "3")
	o := metav1.ListOptions{}
	s.beginList(o)
	s.listResult(o, &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "10", Continue: "next"}, Items: []corev1.Pod{p}}, nil, true)
	if err := s.allowWatch(metav1.ListOptions{ResourceVersion: "10"}, true); err == nil {
		t.Fatal("partial LIST allowed watch proof")
	}
	o.Continue = "next"
	s.beginList(o)
	s.listResult(o, &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "10"}}, nil, true)
	if err := s.allowWatch(metav1.ListOptions{ResourceVersion: "10"}, true); err != nil {
		t.Fatal(err)
	}
	s.invalidate("test")
	listContinuity(s, "20")
	w, _ := s.wrapWatch(context.Background(), metav1.ListOptions{ResourceVersion: "20"}, watch.NewRaceFreeFake(), nil)
	defer w.Stop()
	v := s.snapshot()
	c := continuityCoverage("pod", "pods", v, nil, s.unchanged(v))
	if !c.Complete || c.Total == nil || *c.Total != 0 {
		t.Fatal("proven empty snapshot lost zero")
	}
	s.beginList(metav1.ListOptions{})
	s.listResult(metav1.ListOptions{}, nil, errors.New("forbidden"), true)
	if s.snapshot().ready || s.snapshot().reason != "list_failed" {
		t.Fatal("failed relist kept old complete")
	}
}
func TestContinuityWatchErrorAndDeadlineInvalidate(t *testing.T) {
	for _, failure := range []string{"error", "silent"} {
		t.Run(failure, func(t *testing.T) {
			s := newInformerContinuity()
			listContinuity(s, "1")
			upstream := watch.NewRaceFreeFake()
			s.mu.Lock()
			s.ready = true
			s.watchGeneration = 1
			s.mu.Unlock()
			w := &continuityWatch{upstream: upstream, results: make(chan watch.Event), done: make(chan struct{}), state: s, generation: 1}
			go w.run(context.Background(), 30*time.Millisecond)
			defer w.Stop()
			if failure == "error" {
				upstream.Error(&metav1.Status{Reason: metav1.StatusReasonExpired, Code: 410})
				<-w.ResultChan()
			}
			awaitContinuity(t, func() bool { return !s.snapshot().ready })
			if s.snapshot().reason == "" {
				t.Fatal("gap reason missing")
			}
		})
	}
}
func TestTrackedFactoryActuallyRelistsAfterClosedWatch(t *testing.T) {
	p := continuityPod("old", "10")
	client := fake.NewSimpleClientset(&p)
	var lists, watches atomic.Int32
	client.PrependReactor("list", "pods", func(a kt.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		obj, err := client.Tracker().List(corev1.SchemeGroupVersion.WithResource("pods"), corev1.SchemeGroupVersion.WithKind("Pod"), "")
		if err == nil {
			obj.(*corev1.PodList).ResourceVersion = "10"
		}
		return true, obj, err
	})
	streams := make(chan watch.Interface, 5)
	client.PrependWatchReactor("pods", func(a kt.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(corev1.SchemeGroupVersion.WithResource("pods"), "")
		watches.Add(1)
		streams <- w
		return true, w, err
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory, state := newTrackedInformerFactory(ctx, client, 0)
	informer := factory.Core().V1().Pods().Informer()
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	awaitContinuity(t, func() bool { return state.pods.snapshot().ready })
	if lists.Load() != 1 || watches.Load() != 1 {
		t.Fatalf("startup requests list=%d watch=%d", lists.Load(), watches.Load())
	}
	first := <-streams
	// One delivered event makes EOF a normal (nil-error) watch completion.
	// Recovery must therefore exercise our explicit relist requirement.
	p.ResourceVersion = "11"
	if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), &p, p.Namespace); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		obj, exists, _ := informer.GetStore().GetByKey("work/pod")
		return exists && obj.(*corev1.Pod).ResourceVersion == "11"
	})
	first.Stop()
	awaitContinuity(t, func() bool { return !state.pods.snapshot().ready })
	if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), p.Namespace, p.Name); err != nil {
		t.Fatal(err)
	}
	replacement := continuityPod("new", "20")
	if err := client.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), &replacement, p.Namespace); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		obj, exists, _ := informer.GetStore().GetByKey("work/pod")
		return state.pods.snapshot().ready && exists && obj.(*corev1.Pod).UID == "new"
	})
	if lists.Load() != 2 || watches.Load() != 2 {
		t.Fatalf("recovery request budget list=%d watch=%d", lists.Load(), watches.Load())
	}
}

func TestContinuityRejectsWrongObjectType(t *testing.T) {
	s := newInformerContinuity("pods")
	listContinuity(s, "10")
	s.mu.Lock()
	s.ready = true
	s.watchGeneration = 1
	s.mu.Unlock()
	if s.watchEvent(1, watch.Event{Type: watch.Added, Object: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "uid", ResourceVersion: "11"}}}) || s.snapshot().ready {
		t.Fatal("wrong source type retained completeness")
	}
}

func TestContinuityAccessFailureKeepsExplicitReason(t *testing.T) {
	s := newInformerContinuity("pods")
	s.beginList(metav1.ListOptions{})
	s.listResult(metav1.ListOptions{}, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", errors.New("denied")), true)
	if s.snapshot().ready || s.snapshot().reason != "list_forbidden" {
		t.Fatal("authorization failure lost its category")
	}
	if c := continuityCoverage("pod", "shared_pod_informer", s.snapshot(), nil, false); c.Sources[0].Reason != "no_permission" {
		t.Fatal("permission evidence hidden in internal parameters")
	}
}

func TestContinuityBookmarkAdvancesRVWithoutBreakingSnapshotUnchanged(t *testing.T) {
	s := newInformerContinuity("pods")
	p := continuityPod("pod-1", "10")
	listContinuity(s, "10", p)
	o := metav1.ListOptions{ResourceVersion: "10"}
	if err := s.allowWatch(o, true); err != nil {
		t.Fatal(err)
	}
	upstream := watch.NewRaceFreeFake()
	wrapped, err := s.wrapWatch(context.Background(), o, upstream, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wrapped.Stop()

	before := s.snapshot()
	upstream.Action(watch.Bookmark, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "200"}})
	<-wrapped.ResultChan()

	after := s.snapshot()
	if !after.ready || after.rv != "200" {
		t.Fatalf("bookmark did not advance rv while staying ready: %+v", after)
	}
	if !s.unchanged(before) {
		t.Fatal("watch.Bookmark unexpectedly bumped sequence and invalidated unchanged()")
	}
	if healthy, reason := s.watchHealthy(before); !healthy || reason != "" {
		t.Fatalf("watchHealthy after bookmark = (%t, %q), want (true, \"\")", healthy, reason)
	}
	if cov := continuityCoverage("pod", "shared_pod_informer", before, []metav1.Object{&p}, s.unchanged(before)); !cov.Complete {
		t.Fatalf("coverage degraded after bookmark: %+v", cov)
	}
}

func TestContinuityWatchHealthyDistinguishesOrdinaryEventsFromBreakOrRotation(t *testing.T) {
	s := newInformerContinuity("pods")
	p := continuityPod("pod-1", "10")
	listContinuity(s, "10", p)
	o := metav1.ListOptions{ResourceVersion: "10"}
	if err := s.allowWatch(o, true); err != nil {
		t.Fatal(err)
	}
	firstUpstream := watch.NewRaceFreeFake()
	firstWrapped, err := s.wrapWatch(context.Background(), o, firstUpstream, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer firstWrapped.Stop()

	before := s.snapshot()

	// An ordinary object update on the same active watch generation changes
	// sequence (breaking unchanged) while keeping watchHealthy true.
	updated := p.DeepCopy()
	updated.ResourceVersion = "11"
	firstUpstream.Modify(updated)
	<-firstWrapped.ResultChan()
	if s.unchanged(before) {
		t.Fatal("ordinary object update must increment sequence")
	}
	if healthy, reason := s.watchHealthy(before); !healthy || reason != "" {
		t.Fatalf("ordinary update broke watchHealthy: (%t, %q)", healthy, reason)
	}

	// Closing the watch stream breaks watchHealthy and preserves exact reason.
	firstUpstream.Stop()
	awaitContinuity(t, func() bool { return !s.snapshot().ready })
	if healthy, reason := s.watchHealthy(before); healthy || reason != "watch_closed" {
		t.Fatalf("closed watch watchHealthy = (%t, %q), want (false, \"watch_closed\")", healthy, reason)
	}

	// Reconnecting on a new watch generation still fails watchHealthy against the older proof.
	listContinuity(s, "20", *updated)
	nextOpts := metav1.ListOptions{ResourceVersion: "20"}
	if err := s.allowWatch(nextOpts, true); err != nil {
		t.Fatal(err)
	}
	secondWrapped, err := s.wrapWatch(context.Background(), nextOpts, watch.NewRaceFreeFake(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer secondWrapped.Stop()
	if healthy, reason := s.watchHealthy(before); healthy || reason != "source_changed_during_snapshot" {
		t.Fatalf("rotated watch generation watchHealthy = (%t, %q), want (false, \"source_changed_during_snapshot\")", healthy, reason)
	}
}

func TestContinuitySourceFailureLatchesExplicitErrorsAndExcludesNormalRelists(t *testing.T) {
	t.Run("normal_relist_errors_and_eof_do_not_latch", func(t *testing.T) {
		s := newInformerContinuity("pods")
		p := continuityPod("pod-1", "10")
		listContinuity(s, "10", p)
		opts := metav1.ListOptions{ResourceVersion: "10"}
		if err := s.allowWatch(opts, true); err != nil {
			t.Fatal(err)
		}
		// 410 Expired on initial watch open does not latch sourceFailed.
		if _, err := s.wrapWatch(context.Background(), opts, nil, apierrors.NewResourceExpired("too old")); err == nil {
			t.Fatal("expected watch error")
		}
		if failed, reason := s.isSourceFailed(); failed {
			t.Fatalf("wrapWatch 410 Expired latched sourceFailed=%t (%q)", failed, reason)
		}
		// 410 Gone on watch open does not latch sourceFailed.
		if _, err := s.wrapWatch(context.Background(), opts, nil, apierrors.NewGone("gone")); err == nil {
			t.Fatal("expected watch error")
		}
		if failed, reason := s.isSourceFailed(); failed {
			t.Fatalf("wrapWatch 410 Gone latched sourceFailed=%t (%q)", failed, reason)
		}
		// Paginated LIST 410 Expired and head-page historical-RV LIST 410 (Expired, Gone, bare 410)
		// do not latch sourceFailed; client-go clears RV and retries immediately.
		for _, tc := range []struct {
			opts metav1.ListOptions
			err  error
		}{
			{opts: metav1.ListOptions{Continue: "token-1"}, err: apierrors.NewResourceExpired("continue expired")},
			{opts: metav1.ListOptions{ResourceVersion: "10", Limit: 500}, err: apierrors.NewResourceExpired("rv expired")},
			{opts: metav1.ListOptions{ResourceVersion: "10", Limit: 500}, err: apierrors.NewGone("rv gone")},
			{opts: metav1.ListOptions{ResourceVersion: "10", Limit: 500}, err: &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusGone, Message: "too old resource version"}}},
		} {
			s.beginList(tc.opts)
			s.listResult(tc.opts, nil, tc.err, true)
			if failed, reason := s.isSourceFailed(); failed {
				t.Fatalf("normal relist 410 (%+v, %v) latched sourceFailed=%t (%q)", tc.opts, tc.err, failed, reason)
			}
		}

		// watch.Error with 410 Expired, 410 Gone, or bare Code 410 does not latch sourceFailed.
		for _, status := range []*metav1.Status{
			{Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: http.StatusGone},
			{Status: metav1.StatusFailure, Reason: metav1.StatusReasonGone, Code: http.StatusGone},
			{Status: metav1.StatusFailure, Code: http.StatusGone, Message: "too old resource version"},
		} {
			listContinuity(s, "10", p)
			upstream := watch.NewRaceFreeFake()
			wrapped, err := s.wrapWatch(context.Background(), opts, upstream, nil)
			if err != nil {
				t.Fatal(err)
			}
			upstream.Error(status)
			<-wrapped.ResultChan()
			wrapped.Stop()
			awaitContinuity(t, func() bool { return !s.snapshot().ready })
			if failed, reason := s.isSourceFailed(); failed {
				t.Fatalf("watch.Error status %+v latched sourceFailed (%q)", status, reason)
			}
		}

		// Ordinary watch EOF (watch_closed) does not latch sourceFailed.
		listContinuity(s, "10", p)
		upstream := watch.NewRaceFreeFake()
		wrapped, err := s.wrapWatch(context.Background(), opts, upstream, nil)
		if err != nil {
			t.Fatal(err)
		}
		upstream.Stop()
		awaitContinuity(t, func() bool { return !s.snapshot().ready })
		wrapped.Stop()
		if failed, reason := s.isSourceFailed(); failed {
			t.Fatalf("normal watch_closed latched sourceFailed (%q)", reason)
		}
	})

	t.Run("explicit_list_and_watch_failures_latch_until_full_recovery", func(t *testing.T) {
		listErrs := []struct {
			name       string
			err        error
			wantReason string
		}{
			{name: "list_timeout", err: apierrors.NewTimeoutError("apiserver timeout", 1), wantReason: "list_timeout"},
			{name: "list_500", err: apierrors.NewInternalError(errors.New("boom")), wantReason: "list_failed"},
			{name: "list_403", err: apierrors.NewForbidden(corev1.Resource("pods"), "", errors.New("denied")), wantReason: "list_forbidden"},
		}
		for _, tc := range listErrs {
			t.Run(tc.name, func(t *testing.T) {
				s := newInformerContinuity("pods")
				p := continuityPod("pod-1", "10")
				s.beginList(metav1.ListOptions{})
				s.listResult(metav1.ListOptions{}, nil, tc.err, true)

				failed, reason := s.isSourceFailed()
				if !failed || reason != tc.wantReason {
					t.Fatalf("after %s: isSourceFailed() = (%t, %q), want (true, %q)", tc.name, failed, reason, tc.wantReason)
				}
				// A completed LIST alone must not clear sourceFailed until WATCH is re-established.
				listContinuity(s, "20", p)
				if stillFailed, _ := s.isSourceFailed(); !stillFailed {
					t.Fatal("sourceFailed cleared on LIST before WATCH re-established")
				}
				opts := metav1.ListOptions{ResourceVersion: "20"}
				if err := s.allowWatch(opts, true); err != nil {
					t.Fatal(err)
				}
				wrapped, err := s.wrapWatch(context.Background(), opts, watch.NewRaceFreeFake(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer wrapped.Stop()
				if stillFailed, reason := s.isSourceFailed(); stillFailed || reason != "" {
					t.Fatalf("after LIST+WATCH recovery: isSourceFailed() = (%t, %q), want (false, \"\")", stillFailed, reason)
				}
			})
		}

		// WATCH 500 error and watch.Error 500 event both latch sourceFailed.
		s := newInformerContinuity("pods")
		p := continuityPod("pod-1", "10")
		listContinuity(s, "10", p)
		opts := metav1.ListOptions{ResourceVersion: "10"}
		if _, err := s.wrapWatch(context.Background(), opts, nil, apierrors.NewInternalError(errors.New("watch 500"))); err == nil {
			t.Fatal("expected watch error")
		}
		if failed, reason := s.isSourceFailed(); !failed || reason != "watch_failed" {
			t.Fatalf("wrapWatch 500: isSourceFailed() = (%t, %q), want (true, \"watch_failed\")", failed, reason)
		}

		listContinuity(s, "20", p)
		opts.ResourceVersion = "20"
		upstream := watch.NewRaceFreeFake()
		wrapped, err := s.wrapWatch(context.Background(), opts, upstream, nil)
		if err != nil {
			t.Fatal(err)
		}
		if failed, _ := s.isSourceFailed(); failed {
			t.Fatal("sourceFailed should clear after LIST+WATCH recovery")
		}
		upstream.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonInternalError, Code: http.StatusInternalServerError})
		<-wrapped.ResultChan()
		wrapped.Stop()
		awaitContinuity(t, func() bool { return !s.snapshot().ready })
		if failed, reason := s.isSourceFailed(); !failed || reason != "watch_failed" {
			t.Fatalf("watch.Error 500: isSourceFailed() = (%t, %q), want (true, \"watch_failed\")", failed, reason)
		}

		// A fresh unversioned/RV=0 LIST returning 410 is not a normal historical-RV relist and must latch.
		for _, rv := range []string{"", "0"} {
			s2 := newInformerContinuity("pods")
			s2.beginList(metav1.ListOptions{ResourceVersion: rv})
			s2.listResult(metav1.ListOptions{ResourceVersion: rv}, nil, apierrors.NewResourceExpired("unexpected 410"), true)
			if failed, reason := s2.isSourceFailed(); !failed || reason != "list_expired" {
				t.Fatalf("unversioned LIST (rv=%q) 410: isSourceFailed() = (%t, %q), want (true, \"list_expired\")", rv, failed, reason)
			}
		}

		// Local watch_deadline_exceeded on the active watch generation latches sourceFailed,
		// both when idle and when the deadline fires while forwarding an event to an unread results channel.
		s3 := newInformerContinuity("pods")
		listContinuity(s3, "30", p)
		w3 := watch.NewRaceFreeFake()
		wrapped3, err := s3.wrapWatch(context.Background(), metav1.ListOptions{ResourceVersion: "30"}, w3, nil)
		if err != nil {
			t.Fatal(err)
		}
		s3.ended(s3.snapshot().watchGeneration, "watch_deadline_exceeded")
		wrapped3.Stop()
		if failed, reason := s3.isSourceFailed(); !failed || reason != "watch_deadline_exceeded" {
			t.Fatalf("watch_deadline_exceeded: isSourceFailed() = (%t, %q), want (true, \"watch_deadline_exceeded\")", failed, reason)
		}

		// Deadline expiring while blocked forwarding a DELETE event must still latch watch_deadline_exceeded.
		s4 := newInformerContinuity("pods")
		listContinuity(s4, "40", p)
		s4.mu.Lock()
		s4.watchGeneration++
		gen4 := s4.watchGeneration
		s4.ready = true
		s4.listReady = false
		s4.mu.Unlock()
		upstream4 := watch.NewRaceFreeFake()
		cw4 := &continuityWatch{
			upstream:   upstream4,
			results:    make(chan watch.Event),
			done:       make(chan struct{}),
			state:      s4,
			generation: gen4,
		}
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			cw4.run(context.Background(), 20*time.Millisecond)
		}()
		deletedPod := continuityPod("pod-1", "41")
		upstream4.Delete(&deletedPod)
		<-runDone
		if failed, reason := s4.isSourceFailed(); !failed || reason != "watch_deadline_exceeded" {
			t.Fatalf("watch_deadline_exceeded while forwarding delete: isSourceFailed() = (%t, %q), want (true, \"watch_deadline_exceeded\")", failed, reason)
		}
	})

	t.Run("recovery_fence_rejects_stale_indexer_snapshots_even_after_concurrent_reader_catches_up", func(t *testing.T) {
		s := newInformerContinuity("pods")
		oldPod := continuityPod("pod-1", "10")
		listContinuity(s, "10", oldPod)
		w1, err := s.wrapWatch(context.Background(), metav1.ListOptions{ResourceVersion: "10"}, watch.NewRaceFreeFake(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer w1.Stop()

		// Steady-state normal read succeeds without requiring full object matching.
		steadyEpoch, err := s.beginPodRead()
		if err != nil {
			t.Fatalf("steady beginPodRead: %v", err)
		}
		if err := s.confirmPodRead(steadyEpoch, []*corev1.Pod{&oldPod}); err != nil {
			t.Fatalf("steady confirmPodRead: %v", err)
		}

		// Trigger outage, then relist with updated pod set and reopen watch (simulating DeltaFIFO backlog).
		s.beginList(metav1.ListOptions{})
		s.listResult(metav1.ListOptions{}, nil, apierrors.NewInternalError(errors.New("apiserver 500")), true)
		if _, err := s.beginPodRead(); kratoserrors.FromError(err).GetCode() != http.StatusServiceUnavailable {
			t.Fatalf("during outage beginPodRead err = %v, want 503", err)
		}

		recreatedPod := continuityPod("pod-1", "20")
		recreatedPod.UID = "uid-pod-1-new"
		listContinuity(s, "20", recreatedPod)
		w2, err := s.wrapWatch(context.Background(), metav1.ListOptions{ResourceVersion: "20"}, watch.NewRaceFreeFake(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer w2.Stop()

		// Slow reader starts before Indexer catches up, reading pre-outage snapshot.
		slowEpoch, err := s.beginPodRead()
		if err != nil {
			t.Fatalf("slow reader beginPodRead after watch reopen: %v", err)
		}
		// Stale deleted/old-UID/old-RV snapshots must fail closed with 503 consumer_pending.
		staleSameUIDOldRV := continuityPod("pod-1", "10")
		staleSameUIDOldRV.UID = recreatedPod.UID
		for _, stale := range [][]*corev1.Pod{
			{&oldPod},
			{&staleSameUIDOldRV},
			{},
		} {
			if err := s.confirmPodRead(slowEpoch, stale); kratoserrors.FromError(err).GetCode() != http.StatusServiceUnavailable {
				t.Fatalf("stale snapshot %+v confirmPodRead err = %v, want 503", stale, err)
			}
		}

		// A fast concurrent reader catches up and confirms recovery for the new epoch.
		fastEpoch, err := s.beginPodRead()
		if err != nil {
			t.Fatalf("fast reader beginPodRead: %v", err)
		}
		if err := s.confirmPodRead(fastEpoch, []*corev1.Pod{&recreatedPod}); err != nil {
			t.Fatalf("fast reader caught-up confirmPodRead: %v", err)
		}

		// The earlier slow reader must STILL reject its stale snapshot rather than borrowing fastEpoch's confirmation.
		if err := s.confirmPodRead(slowEpoch, []*corev1.Pod{&oldPod}); kratoserrors.FromError(err).GetCode() != http.StatusServiceUnavailable {
			t.Fatalf("slow reader after concurrent catch-up err = %v, want 503", err)
		}

		// Subsequent readers enter at the confirmed epoch and fast-path cleanly.
		nextEpoch, err := s.beginPodRead()
		if err != nil {
			t.Fatalf("post-recovery beginPodRead: %v", err)
		}
		if err := s.confirmPodRead(nextEpoch, []*corev1.Pod{&recreatedPod}); err != nil {
			t.Fatalf("post-recovery confirmPodRead: %v", err)
		}
	})
}

func TestWorkloadGroupsFailClosedOnPodInformerOutageAndStay200OnNormalRelist(t *testing.T) {
	ctx := context.Background()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "node-a",
			UID:             "node-uid-a",
			ResourceVersion: "1",
			Annotations:     map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"},
		},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("10")}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "work",
			Name:            "train-0",
			UID:             "pod-uid-1",
			ResourceVersion: "10",
			Annotations: map[string]string{
				"hami.io/vgpu-node":              "node-a",
				"hami.io/vgpu-devices-allocated": "GPU-a,NVIDIA,4096,50:;",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{{
				Name:      "trainer",
				Image:     "busybox:1.36",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "trainer",
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}

	client := newResourceTestClient(node, pod)
	var failList atomic.Pointer[error]
	var rvCounter atomic.Int64
	rvCounter.Store(10)
	var listAttempts atomic.Int32
	listPaused := make(chan struct{})
	listResume := make(chan struct{})
	var pauseNextList atomic.Bool

	client.PrependReactor("list", "pods", func(a kt.Action) (bool, runtime.Object, error) {
		listAttempts.Add(1)
		if pauseNextList.CompareAndSwap(true, false) {
			close(listPaused)
			<-listResume
		}
		if errPtr := failList.Load(); errPtr != nil && *errPtr != nil {
			return true, nil, *errPtr
		}
		obj, err := client.Tracker().List(corev1.SchemeGroupVersion.WithResource("pods"), corev1.SchemeGroupVersion.WithKind("Pod"), "")
		if err == nil {
			obj.(*corev1.PodList).ResourceVersion = strconv.FormatInt(rvCounter.Add(1), 10)
		}
		return true, obj, err
	})
	streams := make(chan watch.Interface, 16)
	var watchAttempts atomic.Int32
	client.PrependWatchReactor("pods", func(a kt.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err == nil {
			watchAttempts.Add(1)
			streams <- w
		}
		return true, w, err
	})

	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	repo, _ := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
	awaitContinuity(t, func() bool {
		_, ok := repo.facts.Get(pod.UID)
		repo.mutex.RLock()
		defer repo.mutex.RUnlock()
		return ok && repo.pods[pod.UID] != nil && repo.data.continuity.pods.snapshot().ready && repo.data.continuity.nodes.snapshot().ready
	})

	dev := &biz.DeviceInfo{Id: "GPU-a", AliasId: "GPU-a", NodeName: node.Name, NodeUid: string(node.UID), Provider: biz.NvidiaGPUDevice, Devmem: 16384, Type: "T4"}
	logger := log.NewStdLogger(io.Discard)
	nodeUC := biz.NewNodeUsecase(&nodeRepo{nodes: map[types.UID]*biz.Node{node.UID: {Name: node.Name, Uid: string(node.UID), Devices: []*biz.DeviceInfo{dev}}}}, logger)
	podUC := biz.NewPodUseCase(repo, logger)
	workloads := service.NewWorkloadService(service.NewContainerService(nodeUC, podUC), biz.NewSchedulingUsecase(repo), nil, nil)

	// Baseline: healthy informer returns 1 group and detail.
	listReply, err := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || len(listReply.Items) != 1 || listReply.Items[0].Allocated.GetMemoryMib() != 4096 {
		t.Fatalf("baseline ListWorkloadGroups = (%+v, %v), want 1 item with 4096 MiB", listReply, err)
	}
	if _, err := workloads.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)}); err != nil {
		t.Fatalf("baseline GetWorkloadGroup: %v", err)
	}

	// Normal reconnect (watch EOF) must stay 200 without flashing 503.
	firstStream := <-streams
	beforeWatches := watchAttempts.Load()
	firstStream.Stop()
	// Even immediately during reconnect, ListWorkloadGroups stays 200.
	if _, err := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{}); err != nil {
		t.Fatalf("normal watch EOF caused error: %v", err)
	}
	awaitContinuity(t, func() bool { return watchAttempts.Load() > beforeWatches && repo.data.continuity.pods.snapshot().ready })
	secondStream := <-streams

	// Watch outage + deleted Pod + failing LIST must fail closed with 503 on workload list & detail
	// while keeping podRepo.ListAll available (blast-radius isolation).
	outageErr := error(apierrors.NewInternalError(errors.New("apiserver unavailable")))
	failList.Store(&outageErr)
	beforeLists := listAttempts.Load()
	secondStream.Stop()
	awaitContinuity(t, func() bool {
		failed, _ := repo.data.continuity.pods.isSourceFailed()
		return listAttempts.Load() > beforeLists && failed
	})
	if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), pod.Namespace, pod.Name); err != nil {
		t.Fatal(err)
	}

	_, listErr := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if ke := kratoserrors.FromError(listErr); ke == nil || ke.Code != http.StatusServiceUnavailable || ke.Reason != "POD_SOURCE_UNAVAILABLE" {
		t.Fatalf("outage ListWorkloadGroups err = %v, want 503 POD_SOURCE_UNAVAILABLE", listErr)
	}
	_, detailErr := workloads.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)})
	if ke := kratoserrors.FromError(detailErr); ke == nil || ke.Code != http.StatusServiceUnavailable || ke.Reason != "POD_SOURCE_UNAVAILABLE" {
		t.Fatalf("outage GetWorkloadGroup err = %v, want 503 POD_SOURCE_UNAVAILABLE", detailErr)
	}
	if ctrs, listAllErr := repo.ListAll(ctx); listAllErr != nil || len(ctrs) != 1 {
		t.Fatalf("podRepo.ListAll during outage = (%d items, %v), want unaffected non-error read", len(ctrs), listAllErr)
	}

	// Pause the recovery LIST mid-flight to verify outage latch remains active while relisting.
	pauseNextList.Store(true)
	failList.Store(nil)
	<-listPaused
	if _, midErr := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{}); kratoserrors.FromError(midErr).GetCode() != http.StatusServiceUnavailable {
		t.Fatalf("in-flight relist err = %v, want 503", midErr)
	}
	close(listResume)

	// Once full LIST+WATCH recovers and Indexer catches up, list returns empty 200 and deleted detail returns 404.
	// While DeltaFIFO drains into Indexer, any intermediate call must return 503 rather than stale 200 data.
	awaitContinuity(t, func() bool {
		reply, err := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
		if err != nil {
			if ke := kratoserrors.FromError(err); ke == nil || ke.Code != http.StatusServiceUnavailable {
				t.Fatalf("unexpected recovery ListWorkloadGroups err = %v, want 503 or nil", err)
			}
			return false
		}
		if len(reply.Items) != 0 {
			t.Fatalf("recovered ListWorkloadGroups returned stale items = %+v, want 0", reply.Items)
		}
		return true
	})
	_, goneErr := workloads.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)})
	if ke := kratoserrors.FromError(goneErr); ke == nil || ke.Code != http.StatusNotFound {
		t.Fatalf("recovered GetWorkloadGroup for deleted pod err = %v, want 404", goneErr)
	}
}
