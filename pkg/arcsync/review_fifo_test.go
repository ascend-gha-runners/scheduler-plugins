package arcsync

import (
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
)

// An older gang whose whole footprint cannot fit on the empty eligible pool
// must not consume FIFO slots; a gang that can fit keeps its position. The
// group may also spread across eligible nodes, so a gang that only fits when
// spread still keeps its place.
func TestReviewGangHeadDoesNotBlockFeasibleRunner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gangSize string
		nodes    []*v1.Node
		wantFIFO bool
	}{
		{"three-by-eight-cannot-fit-sixteen", "3", []*v1.Node{makeNodeWithNPU("n", 16, nil)}, false},
		{"two-by-eight-must-keep-its-place", "2", []*v1.Node{makeNodeWithNPU("n", 16, nil)}, true},
		{"three-by-eight-cannot-fit-two-eights", "3", []*v1.Node{makeNodeWithNPU("a", 8, nil), makeNodeWithNPU("b", 8, nil)}, false},
		{"two-by-eight-spread-keeps-its-place", "2", []*v1.Node{makeNodeWithNPU("a", 8, nil), makeNodeWithNPU("b", 8, nil)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := annotationRunner("leader", "ns", "", 8)
			head.Labels = map[string]string{LWSGroupKeyLabel: "older-gang"}
			head.Annotations[LWSSizeAnnotation] = tc.gangSize
			head.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			next := annotationRunner("next", "ns", "", 4)
			next.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			if err := idx.Add(head); err != nil {
				t.Fatal(err)
			}
			h, state := setupTestFramework(t, nil, tc.nodes)
			pl := &ARCSync{handle: h, podLister: corelisters.NewPodLister(idx)}
			_, st := pl.PreFilter(t.Context(), state, next)
			if tc.wantFIFO {
				if st.Code() != framework.Unschedulable || !strings.Contains(st.Message(), "FIFO") {
					t.Fatalf("attainable older gang must retain FIFO position: %v", st)
				}
			} else if !st.IsSuccess() {
				t.Fatalf("four-unit successor must pass on the idle pool: %v", st)
			}
		})
	}
}
