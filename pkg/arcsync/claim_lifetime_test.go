package arcsync

import (
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
)

// A tentative claim covers the Reserve→snapshot-visibility window of a runner
// that requests zero devices. These cases pin the claim-lifetime contract for
// short-lived runners: a successor must be admitted as soon as the original
// claim is retired by confirmed evidence (deletion, replacement or terminal
// phase), while an outstanding bind stays charged until the snapshot owns it.
func TestShortRunnerClaimLifetime(t *testing.T) {
	stageRunner := func(t *testing.T, pl *ARCSync, state *framework.CycleState, name string) *v1.Pod {
		t.Helper()
		first := annotationRunner(name, "ns", "", 4)
		if _, st := pl.PreFilter(t.Context(), state, first); !st.IsSuccess() {
			t.Fatal(st.Message())
		}
		if st := pl.Reserve(t.Context(), state, first, "n"); !st.IsSuccess() {
			t.Fatal(st.Message())
		}
		pl.PostBind(t.Context(), state, first, "n")
		return first
	}

	boundRunner := func(name, uid string, phase v1.PodPhase) *v1.Pod {
		p := annotationRunner(name, "ns", "n", 4)
		p.UID = types.UID(uid)
		p.Status.Phase = phase
		return p
	}

	listerOf := func(pods ...*v1.Pod) corelisters.PodLister {
		index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		for _, p := range pods {
			if err := index.Add(p); err != nil {
				panic(err)
			}
		}
		return corelisters.NewPodLister(index)
	}

	nodes := []*v1.Node{makeNodeWithNPU("n", 4, nil)}
	next := annotationRunner("next", "ns", "", 4)

	t.Run("outstanding-bind-stays-charged-until-snapshot-owns-it", func(t *testing.T) {
		// The runner bound and PostBind completed, but the snapshot has not
		// observed it yet. The claim must keep blocking the successor.
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, podLister: listerOf(boundRunner("first", "first", v1.PodRunning)), inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); st.Code() != framework.Unschedulable {
			t.Fatalf("outstanding bind must stay charged: %v", st)
		}
		// Once the snapshot owns the charge, the successor is still blocked by
		// the reconstructed runner claim (no over-admission), and the claim
		// map no longer carries the tentative entry.
		bound := boundRunner("first", "first", v1.PodRunning)
		handle, state = setupTestFramework(t, []*v1.Pod{bound}, nodes)
		pl.handle = handle
		if _, st := pl.PreFilter(t.Context(), state, next); st.Code() != framework.Unschedulable {
			t.Fatalf("snapshot-owned charge must still block: %v", st)
		}
		if _, pending := pl.inFlightReservations["first"]; pending {
			t.Fatal("snapshot observation must retire the tentative claim")
		}
	})

	t.Run("deletion-before-next-snapshot-admits-successor", func(t *testing.T) {
		// The runner was deleted before any scheduling cycle observed it. On a
		// quiet member the successor must be admitted at its next cycle,
		// without a restart or another submission.
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, podLister: listerOf(), inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("confirmed deletion must retire the claim: %v", st)
		}
	})

	t.Run("terminal-phase-retires-claim", func(t *testing.T) {
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, podLister: listerOf(boundRunner("first", "first", v1.PodSucceeded)), inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("terminal runner must retire the claim: %v", st)
		}
	})

	t.Run("same-name-replacement-retires-claim", func(t *testing.T) {
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, podLister: listerOf(boundRunner("first", "replacement-uid", v1.PodRunning)), inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("replaced runner must retire the original claim: %v", st)
		}
	})

	t.Run("deletion-event-forges-claim-by-uid", func(t *testing.T) {
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, podLister: listerOf(), inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		pl.forgetDeletedClaim(boundRunner("first", "first", v1.PodRunning))
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("delete event must remove the claim: %v", st)
		}
		// Tombstones from informer restarts follow the same path.
		stageRunner(t, pl, state, "second")
		pl.forgetDeletedClaim(cache.DeletedFinalStateUnknown{Key: "ns/second", Obj: boundRunner("second", "second", v1.PodRunning)})
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("tombstone delete must remove the claim: %v", st)
		}
	})

	t.Run("no-lister-fallback-keeps-age-bound", func(t *testing.T) {
		// Without informer evidence the original age bound applies: a fresh
		// claim blocks, an aged claim expires on the next cycle.
		handle, state := setupTestFramework(t, nil, nodes)
		pl := &ARCSync{handle: handle, inFlightReservations: make(map[string]reservation)}
		stageRunner(t, pl, state, "first")
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); st.Code() != framework.Unschedulable {
			t.Fatalf("fresh claim without evidence must still block: %v", st)
		}
		for uid, claim := range pl.inFlightReservations {
			claim.timestamp = time.Now().Add(-11 * time.Second)
			pl.inFlightReservations[uid] = claim
		}
		if _, st := pl.PreFilter(t.Context(), framework.NewCycleState(), next); !st.IsSuccess() {
			t.Fatalf("aged claim must expire: %v", st)
		}
	})
}
