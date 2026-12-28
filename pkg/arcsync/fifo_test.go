package arcsync

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
)

func TestPreFilterFIFO(t *testing.T) {
	const ns = "arc-fedsched-a2"
	const chip = "node.kubernetes.io/npu.chip.name"
	b4 := makeNodeWithNPU("b4", 8, map[string]string{chip: "910B4"})
	b3 := makeNodeWithNPU("b3", 8, map[string]string{chip: "910B3"})
	b2 := makeNodeWithNPU("b2", 4, map[string]string{chip: "910B2"})
	b1 := makeNodeWithNPU("b1", 8, map[string]string{chip: "910B1"})
	b1.Spec.Taints = []v1.Taint{{Key: "dedicated", Effect: v1.TaintEffectNoSchedule}}
	cpu := makeNodeWithNPU("cpu", 0, map[string]string{"role": "cpu"})
	remote := makeNodeWithNPU("remote", 16, map[string]string{virtNodeLabelKey: "remote"})
	// Only one card is free on B4. An older 8-card runner must keep its place there.
	busy := makeWorkloadPod("busy", ns, b4.Name, 7)
	fwk, _ := setupTestFramework(t, []*v1.Pod{busy}, []*v1.Node{b1, b2, b3, b4, cpu, remote})

	chips := func(values ...string) v1.NodeSelectorTerm {
		return v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{
			Key: chip, Operator: v1.NodeSelectorOpIn, Values: values,
		}}}
	}
	b4Only := chips("910B4", "910B4-1")
	b123 := chips("910B1", "910B2", "910B3")
	gang := func(older, newer *v1.Pod) {
		older.Labels = map[string]string{LWSGroupKeyLabel: "gang"}
		older.Annotations[LWSSizeAnnotation] = "2"
	}
	tests := []struct {
		name       string
		older      []v1.NodeSelectorTerm
		newer      []v1.NodeSelectorTerm
		configure  func(older, newer *v1.Pod)
		offloading bool
		wantHold   bool
		wantNodes  []string
	}{
		{
			name:      "disjoint B4 and B1-B3 affinities",
			older:     []v1.NodeSelectorTerm{b4Only},
			newer:     []v1.NodeSelectorTerm{b123},
			wantNodes: []string{"b2", "b3"},
		},
		{
			name:  "same B4 pool with temporary shortage",
			older: []v1.NodeSelectorTerm{b4Only}, newer: []v1.NodeSelectorTerm{b4Only},
			wantHold: true,
		},
		{
			name:  "partial overlap in second affinity term",
			older: []v1.NodeSelectorTerm{b4Only, chips("910B3")}, newer: []v1.NodeSelectorTerm{b123},
			wantHold: true,
		},
		{
			name:  "older selector overlaps broader newer affinity",
			newer: []v1.NodeSelectorTerm{b123},
			configure: func(older, newer *v1.Pod) {
				older.Spec.NodeSelector = map[string]string{chip: "910B3"}
			},
			wantHold: true,
		},
		{
			name:  "only shared node is too small for older runner",
			older: []v1.NodeSelectorTerm{chips("910B2", "910B4")}, newer: []v1.NodeSelectorTerm{b123},
		},
		{
			name:  "only shared node is too small for newer runner",
			older: []v1.NodeSelectorTerm{chips("910B2", "910B4")}, newer: []v1.NodeSelectorTerm{b123},
			configure: func(older, newer *v1.Pod) {
				older.Annotations["actions.github.com/job-npu"] = string(testFullResName) + ":1"
				newer.Labels[RequiredNPUCount] = "8"
			},
		},
		{
			name:  "only newer runner tolerates shared node",
			older: []v1.NodeSelectorTerm{chips("910B1", "910B4")}, newer: []v1.NodeSelectorTerm{b123},
			configure: func(older, newer *v1.Pod) {
				newer.Spec.Tolerations = []v1.Toleration{{Key: "dedicated", Operator: v1.TolerationOpExists}}
			},
		},
		{
			name:      "gang cannot count B4 outside the intersection",
			older:     []v1.NodeSelectorTerm{chips("910B3", "910B4")},
			newer:     []v1.NodeSelectorTerm{b123},
			configure: gang,
		},
		{
			name:      "gang fits on two shared nodes",
			older:     []v1.NodeSelectorTerm{chips("910B3", "910B4")},
			newer:     []v1.NodeSelectorTerm{chips("910B3", "910B4")},
			configure: gang, wantHold: true,
		},
		{
			name: "shared CPU placement preserves FIFO for placeholders",
			configure: func(older, newer *v1.Pod) {
				older.Spec.NodeSelector = map[string]string{"role": "cpu"}
				newer.Spec.NodeSelector = map[string]string{"role": "cpu"}
			},
			wantHold: true,
		},
		{
			name:  "CPU placeholder cannot bypass disjoint node selection",
			newer: []v1.NodeSelectorTerm{b123},
			configure: func(older, newer *v1.Pod) {
				older.Spec.NodeSelector = map[string]string{"role": "cpu"}
			},
		},
		{
			name: "younger runner does not block",
			configure: func(older, newer *v1.Pod) {
				older.CreationTimestamp, newer.CreationTimestamp = newer.CreationTimestamp, older.CreationTimestamp
			},
		},
		{
			name:      "different scheduler",
			configure: func(older, newer *v1.Pod) { older.Spec.SchedulerName = "another-scheduler" },
		},
		{
			name:      "deleting runner",
			configure: func(older, newer *v1.Pod) { older.DeletionTimestamp = &newer.CreationTimestamp },
		},
		{
			name:      "bound pending runner",
			configure: func(older, newer *v1.Pod) { older.Spec.NodeName = b4.Name },
		},
		{
			name:  "offloading still isolates local chip pools",
			older: []v1.NodeSelectorTerm{b4Only}, newer: []v1.NodeSelectorTerm{b123},
			offloading: true,
		},
		{
			name: "virtual node excluded without offloading",
			configure: func(older, newer *v1.Pod) {
				older.Spec.NodeSelector = map[string]string{virtNodeLabelKey: "remote"}
			},
		},
		{
			name:  "shared queue across namespaces preserves FIFO on common local node",
			older: []v1.NodeSelectorTerm{b4Only}, newer: []v1.NodeSelectorTerm{b4Only},
			configure: func(older, newer *v1.Pod) { older.Namespace = "peer" },
			wantHold:  true,
		},
		{
			name: "shared queue cannot access another namespace's virtual node",
			configure: func(older, newer *v1.Pod) {
				older.Namespace = "peer"
				newer.Spec.NodeSelector = map[string]string{virtNodeLabelKey: "remote"}
			},
			offloading: true,
		},
		{
			name: "shared virtual node selected by affinity and selector",
			older: []v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{{
				Key: virtNodeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{"remote"},
			}}}},
			configure: func(older, newer *v1.Pod) {
				newer.Spec.NodeSelector = map[string]string{virtNodeLabelKey: "remote"}
			},
			offloading: true, wantHold: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			older := annotationRunner("older", ns, "", 8)
			newer := makeRunnerPodWithLabels("newer", ns, 1)
			older.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			newer.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			older.Status.Phase, newer.Status.Phase = v1.PodPending, v1.PodPending
			if tt.older != nil {
				withRequiredNodeAffinity(older, tt.older...)
			}
			if tt.newer != nil {
				withRequiredNodeAffinity(newer, tt.newer...)
			}
			if tt.configure != nil {
				tt.configure(older, newer)
			}

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			if err := indexer.Add(older); err != nil {
				t.Fatal(err)
			}
			pl := &ARCSync{handle: fwk, podLister: corev1listers.NewPodLister(indexer)}
			if older.Namespace != newer.Namespace {
				namespaces := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
				for _, name := range []string{older.Namespace, newer.Namespace} {
					if err := namespaces.Add(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{
						Name: name, Annotations: map[string]string{SchedulerQueueAnnotation: "shared"},
					}}); err != nil {
						t.Fatal(err)
					}
				}
				pl.nsLister = corev1listers.NewNamespaceLister(namespaces)
			}
			if tt.offloading {
				pl.nsOffloadingLister = &fakeNSOffloadingLister{objects: map[string]*unstructured.Unstructured{
					ns: makeNamespaceOffloading(ns, virtNodeLabelKey, "remote"),
				}}
			}
			state := framework.NewCycleState()
			_, status := pl.PreFilter(t.Context(), state, newer)
			if tt.wantHold {
				if status.Code() != framework.Unschedulable || !strings.HasPrefix(status.Message(), "FIFO:") {
					t.Fatalf("expected FIFO hold, got %v: %s", status.Code(), status.Message())
				}
				return
			}
			if !status.IsSuccess() {
				t.Fatalf("expected success, got %v: %s", status.Code(), status.Message())
			}
			infos, err := fwk.SnapshotSharedLister().NodeInfos().List()
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, info := range infos {
				if pl.Filter(t.Context(), state, newer, info).IsSuccess() {
					got = append(got, info.Node().Name)
				}
			}
			slices.Sort(got)
			if len(got) == 0 || (tt.wantNodes != nil && !slices.Equal(got, tt.wantNodes)) {
				t.Fatalf("unexpected eligible nodes after Filter: %v", got)
			}
		})
	}
}
