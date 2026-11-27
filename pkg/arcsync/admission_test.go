package arcsync

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	tf "k8s.io/kubernetes/pkg/scheduler/testing/framework"
)

func annotationRunner(name, namespace, node string, units int) *v1.Pod {
	p := makeRunnerPod(name, namespace, node, units)
	p.Annotations = map[string]string{"actions.github.com/job-npu": string(testFullResName) + ":" + p.Labels[RequiredNPUCount]}
	p.Labels = nil
	return p
}

func TestRebuildBoundRunnerDemand(t *testing.T) {
	for _, tc := range []struct {
		name              string
		workflowNamespace string
		workflowUnits     int64
		stageReservation  bool
		wantFree          int64
	}{
		{"annotation survives restart", "", 0, false, 12},
		{"observed pod replaces tentative charge", "", 0, true, 12},
		{"physical workflow replaces claim", "ns", 4, false, 12},
		{"foreign workflow cannot consume claim", "other", 4, false, 8},
		{"zero request workflow cannot consume claim", "ns", 0, false, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := annotationRunner("r", "ns", "n", 4)
			pods := []*v1.Pod{old}
			if tc.workflowNamespace != "" {
				pods = append(pods, makeWorkloadPod("r-workflow", tc.workflowNamespace, "n", tc.workflowUnits))
			}
			fwk, state := setupTestFramework(t, pods, []*v1.Node{makeNodeWithNPU("n", 16, nil)})
			pl := &ARCSync{handle: fwk, inFlightReservations: make(map[string]reservation)}
			if tc.stageReservation {
				pl.inFlightReservations[string(old.UID)] = reservation{nodeName: "n", namespace: "ns", baseName: "r", resourceName: testFullResName, count: 4, timestamp: time.Now()}
			}
			next := annotationRunner("next", "ns", "", 4)
			if _, st := pl.PreFilter(context.Background(), state, next); !st.IsSuccess() {
				t.Fatal(st.Message())
			}
			raw, err := state.Read(stateKey)
			if err != nil {
				t.Fatal(err)
			}
			got := raw.(*preFilterState).nodeFreeNPU["n"]
			if got != tc.wantFree {
				t.Fatalf("free=%d want %d", got, tc.wantFree)
			}
		})
	}
}

func TestFilterProtectsSelectedNPUNode(t *testing.T) {
	nodes := []*v1.Node{makeNodeWithNPU("a", 8, nil), makeNodeWithNPU("b", 8, nil)}
	fwk, state := setupTestFramework(t, []*v1.Pod{annotationRunner("r", "ns", "a", 8)}, nodes)
	pl := &ARCSync{handle: fwk}
	next := annotationRunner("next", "ns", "", 4)
	if _, st := pl.PreFilter(context.Background(), state, next); !st.IsSuccess() {
		t.Fatal(st.Message())
	}
	for _, n := range nodes {
		ni, _ := fwk.SnapshotSharedLister().NodeInfos().Get(n.Name)
		if got := pl.Filter(context.Background(), state, next, ni).IsSuccess(); got != (n.Name == "b") {
			t.Fatalf("Filter(%s) = %t", n.Name, got)
		}
	}
}

func TestFIFOPreservesAttainableHead(t *testing.T) {
	for _, tc := range []struct {
		units   int
		blocked bool
	}{{8, true}, {32, false}} {
		head := annotationRunner("head", "ns", "", tc.units)
		head.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
		next := annotationRunner("next", "ns", "", 4)
		next.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
		index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		if err := index.Add(head); err != nil {
			t.Fatal(err)
		}
		fwk, state := setupTestFramework(t, []*v1.Pod{annotationRunner("active", "ns", "n", 12)}, []*v1.Node{makeNodeWithNPU("n", 16, nil)})
		pl := &ARCSync{handle: fwk, podLister: corelisters.NewPodLister(index)}
		_, st := pl.PreFilter(context.Background(), state, next)
		if tc.blocked && (st.Code() != framework.Unschedulable || !strings.Contains(st.Message(), "FIFO")) {
			t.Fatalf("feasible head: %v", st)
		}
		if !tc.blocked && !st.IsSuccess() {
			t.Fatalf("impossible head: %v", st)
		}
	}
}

// setupPermitFramework builds a framework whose waiting-pods map is usable,
// unlike setupTestFramework, so Permit's peer iteration can run in unit tests.
func setupPermitFramework(t *testing.T, pods []*v1.Pod, nodes []*v1.Node) (framework.Handle, *framework.CycleState) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	registeredPlugins := []tf.RegisterPluginFunc{
		tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
	}
	fwk, err := tf.NewFramework(ctx, registeredPlugins, "",
		frameworkruntime.WithSnapshotSharedLister(newFakeSharedLister(pods, nodes)),
		frameworkruntime.WithWaitingPods(frameworkruntime.NewWaitingPodsMap()),
	)
	if err != nil {
		t.Fatal(err)
	}
	return fwk, framework.NewCycleState()
}

func TestGangPermitHoldsAnnotationOnlyLeader(t *testing.T) {
	managed := func(p *v1.Pod, gang string, size int) *v1.Pod {
		if p.Labels == nil {
			p.Labels = make(map[string]string)
		}
		p.Labels[LWSGroupKeyLabel] = gang
		if p.Annotations == nil {
			p.Annotations = make(map[string]string)
		}
		p.Annotations[LWSSizeAnnotation] = strconv.Itoa(size)
		return p
	}
	for _, tc := range []struct {
		name     string
		leader   *v1.Pod
		wantWait bool
	}{
		{"annotation-only demand waits for peer", managed(annotationRunner("leader", "ns", "", 8), "gang-a", 2), true},
		{"labeled demand waits for peer", managed(makeRunnerPod("leader", "ns", "", 8), "gang-b", 2), true},
		{"unmanaged pod passes through", managed(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "ns"}}, "gang-c", 2), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fwk, state := setupPermitFramework(t, nil, []*v1.Node{makeNodeWithNPU("n", 16, nil)})
			pl := &ARCSync{handle: fwk, inFlightReservations: make(map[string]reservation)}
			if _, st := pl.PreFilter(context.Background(), state, tc.leader); !st.IsSuccess() {
				t.Fatal(st.Message())
			}
			if st := pl.Reserve(context.Background(), state, tc.leader, "n"); !st.IsSuccess() {
				t.Fatal(st.Message())
			}
			st, wait := pl.Permit(context.Background(), state, tc.leader, "n")
			if tc.wantWait {
				if st.Code() != framework.Wait || wait <= 0 {
					t.Fatalf("gang leader must wait at the peer barrier: %v", st)
				}
				return
			}
			if !st.IsSuccess() || wait != 0 {
				t.Fatalf("unmanaged pod must pass Permit: %v", st)
			}
		})
	}
}
