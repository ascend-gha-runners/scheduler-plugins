package arcsync

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/klog/v2"
	podresources "k8s.io/kubernetes/pkg/api/v1/resource"
	v1helper "k8s.io/kubernetes/pkg/apis/core/v1/helper"
	"k8s.io/kubernetes/pkg/scheduler/framework"
)

const (
	Name              = "ARCSync"
	RequiredNPUCount  = "ascend-ci.com/required-npu-count"
	ResourceDomain    = "ascend-ci.com/npu-resource-domain"
	ResourceModel     = "ascend-ci.com/npu-resource-model"
	AllocatedNPUCount = "ascend-ci.com/npu-count"
	// SchedulerQueueAnnotation on a Namespace puts that namespace's runner pods into a
	// shared FIFO queue; namespaces carrying the same value queue together. Unset =>
	// the namespace forms its own queue (original per-namespace behavior).
	SchedulerQueueAnnotation = "ascend-ci.com/scheduler-queue"
	stateKey                 = Name + "/state"

	// tentativeClaimMaxAge bounds how long a tentative reservation survives
	// without informer evidence about its runner. With a pod lister the bound is
	// not used: retirement is driven by confirmed deletion, replacement or
	// terminal phase instead (see retireTentativeClaim).
	tentativeClaimMaxAge = 10 * time.Second
)

type reservation struct {
	nodeName     string
	count        int64
	resourceName v1.ResourceName
	timestamp    time.Time
	baseName     string
	namespace    string
	groupKey     string
}

type ARCSync struct {
	handle               framework.Handle
	podLister            corev1listers.PodLister
	nsLister             corev1listers.NamespaceLister
	inFlightReservations map[string]reservation
	mu                   sync.Mutex
	nsOffloadingLister   nsOffloadingLister
	queueLister          queueLister
}

type preFilterState struct {
	requiredCount int64
	resourceName  v1.ResourceName
	nodeFreeNPU   map[string]int64
}

func (s *preFilterState) Clone() framework.StateData {
	return s
}

var _ framework.PreFilterPlugin = &ARCSync{}
var _ framework.FilterPlugin = &ARCSync{}
var _ framework.ScorePlugin = &ARCSync{}
var _ framework.ReservePlugin = &ARCSync{}
var _ framework.PermitPlugin = &ARCSync{}
var _ framework.PostBindPlugin = &ARCSync{}
var _ framework.EnqueueExtensions = &ARCSync{}

func New(ctx context.Context, _ runtime.Object, h framework.Handle) (framework.Plugin, error) {
	pl := &ARCSync{
		handle:               h,
		podLister:            h.SharedInformerFactory().Core().V1().Pods().Lister(),
		nsLister:             h.SharedInformerFactory().Core().V1().Namespaces().Lister(),
		inFlightReservations: make(map[string]reservation),
	}

	// Reconcile confirmed runner-pod deletions by UID as soon as the informer
	// reports them, instead of waiting for a scheduling cycle to notice. The
	// same Delete notification also reaches the scheduler's own event handler,
	// which requeues waiting runners through the events this plugin registers
	// (EventsToRegister), so the successor is woken and admitted promptly.
	h.SharedInformerFactory().Core().V1().Pods().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: pl.forgetDeletedClaim,
	})

	dynamicClient, err := dynamic.NewForConfig(h.KubeConfig())
	if err != nil {
		return pl, nil
	}

	dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 30*time.Second)

	var syncs []cache.InformerSynced

	nsOffloadingInformer := dynamicInformerFactory.ForResource(gvrNamespaceOffloading)
	if crdExists(dynamicClient, ctx, gvrNamespaceOffloading) {
		pl.nsOffloadingLister = &dynamicNSOffloadingLister{lister: nsOffloadingInformer.Lister()}
		go nsOffloadingInformer.Informer().Run(ctx.Done())
		syncs = append(syncs, nsOffloadingInformer.Informer().HasSynced)
	}

	queueInformer := dynamicInformerFactory.ForResource(gvrQueue)
	if crdExists(dynamicClient, ctx, gvrQueue) {
		pl.queueLister = &dynamicQueueLister{lister: queueInformer.Lister()}
		go queueInformer.Informer().Run(ctx.Done())
		syncs = append(syncs, queueInformer.Informer().HasSynced)
	}

	if len(syncs) > 0 {
		go func() {
			cache.WaitForCacheSync(ctx.Done(), syncs...)
		}()
	}

	return pl, nil
}

func crdExists(dc dynamic.Interface, ctx context.Context, gvr schema.GroupVersionResource) bool {
	_, err := dc.Resource(gvr).List(ctx, metav1.ListOptions{Limit: 1})
	if err == nil {
		return true
	}
	if apierrors.IsNotFound(err) {
		return false
	}
	return true
}

func (pl *ARCSync) Name() string {
	return Name
}

func (pl *ARCSync) EventsToRegister(_ context.Context) ([]framework.ClusterEventWithHint, error) {
	return []framework.ClusterEventWithHint{
		{Event: framework.ClusterEvent{Resource: framework.Pod, ActionType: framework.Delete | framework.Update | framework.Add}},
		{Event: framework.ClusterEvent{Resource: framework.Node, ActionType: framework.Add | framework.Update}},
	}, nil
}

// canScheduleOnNode excludes cordoned nodes (Unschedulable: true) and any node
// carrying NoSchedule/NoExecute taints that the pod does not tolerate. Liqo
// virtual nodes ship with their own taints, which Liqo tolerates on offloaded
// pods, so those nodes remain eligible; a custom taint (e.g. 752t) that the pod
// does not tolerate correctly removes the node from the candidate set.
func canScheduleOnNode(pod *v1.Pod, node *v1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	return podToleratesNodeTaints(pod, node)
}

// podToleratesNodeTaints reports whether pod tolerates all NoSchedule/NoExecute
// taints on node. PreferNoSchedule is intentionally ignored: it is a soft
// preference, not a hard scheduling constraint (matching the built-in
// TaintToleration filter).
func podToleratesNodeTaints(pod *v1.Pod, node *v1.Node) bool {
	_, isUntolerated := corev1helpers.FindMatchingUntoleratedTaint(node.Spec.Taints, pod.Spec.Tolerations, func(t *v1.Taint) bool {
		return t.Effect == v1.TaintEffectNoSchedule || t.Effect == v1.TaintEffectNoExecute
	})
	return !isUntolerated
}

// nodeMatchesPodSelection 判断节点是否同时满足 pod 的两类放置约束：
// spec.nodeSelector（label 精确相等）与
// spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution
// （terms 之间 OR，term 内条件 AND，复用 liqo.go 的 nodeSelectorTermsMatch）。
func nodeMatchesPodSelection(node *v1.Node, pod *v1.Pod) bool {
	for k, v := range pod.Spec.NodeSelector {
		if node.Labels[k] != v {
			return false
		}
	}
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil {
		return true
	}
	required := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil {
		return true
	}
	return nodeSelectorTermsMatch(labels.Set(node.Labels), required.NodeSelectorTerms)
}

// workflowRunner identifies ARC's physical workload within its own namespace.
func workflowRunner(p *v1.Pod) string {
	if runner := p.Labels["runner-pod"]; runner != "" {
		return runner
	}
	if strings.HasSuffix(p.Name, "-workflow") {
		return strings.TrimSuffix(p.Name, "-workflow")
	}
	return ""
}

// runnerDemand uses ARC's workload annotation, falling back to the older label
// triplet for installations which have not enabled the annotation.
func runnerDemand(p *v1.Pod) (v1.ResourceName, int64, error) {
	raw, annotated := p.Annotations["actions.github.com/job-npu"]
	count, labeled := p.Labels[RequiredNPUCount]
	if !annotated && !labeled {
		return "", 0, nil
	}
	name := p.Labels[ResourceDomain] + "/" + p.Labels[ResourceModel]
	if annotated {
		var ok bool
		name, count, ok = strings.Cut(raw, ":")
		if !ok {
			return "", 0, fmt.Errorf("invalid job-npu %q", raw)
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(count), 10, 32)
	resource := v1.ResourceName(strings.TrimSpace(name))
	if err != nil || n <= 0 || !v1helper.IsExtendedResourceName(resource) {
		return "", 0, fmt.Errorf("invalid NPU demand %q:%q", name, count)
	}
	return resource, n, nil
}

// canEverFit reports whether pod's demand could ever be admitted on an empty
// eligible pool. FIFO protects an older runner during a temporary capacity
// shortage; an older runner whose demand cannot fit even on the empty pool
// cannot consume those slots. A LeaderWorkerSet group competes for its whole
// footprint — per-member demand times the declared group size — and its
// members may spread across eligible nodes or sit on CPU nodes as
// placeholders, so the group is bounded by the eligible-pool total rather
// than by any single node.
func canEverFit(nodes []*framework.NodeInfo, pod *v1.Pod, resource v1.ResourceName, count int64, offloaded bool) bool {
	need := count
	if _, ok := gangKey(pod); ok && gangSize(pod) > 1 {
		need = count * int64(gangSize(pod))
	}
	var localTotal, poolTotal int64
	cpuTarget := false
	for _, info := range nodes {
		n := info.Node()
		if n == nil || !canScheduleOnNode(pod, n) {
			continue
		}
		capacity := n.Status.Allocatable[resource]
		virtual := isVirtualNode(n)
		if virtual && !offloaded {
			continue
		}
		if !virtual {
			localTotal += capacity.Value()
		}
		poolTotal += capacity.Value()
		if !nodeMatchesPodSelection(n, pod) {
			continue
		}
		if capacity.Value() >= need {
			return true
		}
		if capacity.IsZero() && !virtual && !podRequestsNPU(pod, resource) {
			cpuTarget = true
		}
	}
	if need > count {
		// A gang may spread its members across the eligible pool and its
		// placeholders may sit on CPU nodes, so the whole group is bounded by
		// the empty-pool total of the eligible nodes.
		return poolTotal >= need
	}
	return cpuTarget && localTotal >= count
}

// isOldestPendingRunner returns true if no older unbound runner pod (same NPU type,
// same FIFO queue, same scheduling pool) exists. The FIFO queue is the namespace's
// scheduler-queue annotation (or the namespace name when unset), so several
// namespaces can be merged into one queue — see schedulerQueue.
// This enforces strict FIFO within a scheduling pool: a runner pod only proceeds
// when it is the oldest waiting one in its pool. Using CreationTimestamp avoids the
// backoff side-effect where older (more-retried) pods accumulate longer backoff
// delays and get jumped by newer pods.
//
// Only unbound pods (Spec.NodeName == "") are compared — pods already assigned to
// a node are past the scheduling decision and must not block new pods. Queue
// scoping (shared scheduler-queue annotation) controls which namespaces block each
// other; by default each namespace is its own queue. Pool-based grouping (via
// npuFIFOPool when NamespaceOffloading is active, or nodeSelector comparison
// otherwise) ensures that runners targeting different scheduling pools do not
// block each other.
func (pl *ARCSync) isOldestPendingRunner(pod *v1.Pod, resource v1.ResourceName, nodes []*framework.NodeInfo, nsHasOffloading bool) bool {
	if pl.podLister == nil {
		return true
	}

	allPods, err := pl.podLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "ARCSync: failed to list pods for FIFO check, failing open")
		return true
	}

	myPool := npuFIFOPool(pod)

	// FIFO queue scoping: namespaces sharing the same scheduler-queue annotation form
	// one queue (cross-namespace ordering); unannotated namespaces keep their own.
	queueCache := make(map[string]string)
	qOf := func(ns string) string {
		if q, ok := queueCache[ns]; ok {
			return q
		}
		q := pl.schedulerQueue(ns)
		queueCache[ns] = q
		return q
	}
	myQueue := qOf(pod.Namespace)

	// Build gang -> earliest (leader) creation time. Every member of a LeaderWorkerSet
	// group shares this single timestamp as its FIFO position; otherwise a late-created
	// worker would sort AFTER a PR that arrived between leader and worker creation,
	// letting the PR wedge into the middle of the gang.
	gangEarliest := make(map[string]time.Time)
	for _, p := range allPods {
		if k, ok := gangKey(p); ok {
			t := p.CreationTimestamp.Time
			if cur, seen := gangEarliest[k]; !seen || t.Before(cur) {
				gangEarliest[k] = t
			}
		}
	}
	effTime := func(p *v1.Pod) time.Time {
		if k, ok := gangKey(p); ok {
			if t, seen := gangEarliest[k]; seen {
				return t
			}
		}
		return p.CreationTimestamp.Time
	}

	// fifoTiebreak returns a stable identity used to break ties when two pods
	// share the same effective FIFO time. For gang members it uses the group-key,
	// so every member of a gang presents one consistent ordering relative to other
	// gangs — preventing circular blocks between gangs created in the same second
	// (where per-member UIDs would let gang-A's worker block gang-B's leader while
	// gang-B's worker blocks gang-A's leader). For non-gang pods it falls back to
	// the pod UID (original behavior).
	fifoTiebreak := func(p *v1.Pod) string {
		if k, ok := gangKey(p); ok {
			return "gang:" + k
		}
		return "pod:" + string(p.UID)
	}

	myTime := effTime(pod)
	myTiebreak := fifoTiebreak(pod)

	for _, p := range allPods {
		if p.UID == pod.UID {
			continue
		}
		// Members of the same gang never block each other — the group advances as a unit.
		if sameGang(pod, p) {
			continue
		}
		if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		if p.Spec.NodeName != "" {
			continue
		}
		// Same FIFO queue (not necessarily same namespace) — see schedulerQueue.
		if qOf(p.Namespace) != myQueue {
			continue
		}
		otherResource, count, err := runnerDemand(p)
		if err != nil || otherResource != resource || p.DeletionTimestamp != nil || p.Spec.SchedulerName != pod.Spec.SchedulerName {
			continue
		}
		if nsHasOffloading {
			if npuFIFOPool(p) != myPool {
				continue
			}
		} else {
			hasUnsharedConstraint := false
			for k, v := range p.Spec.NodeSelector {
				if pod.Spec.NodeSelector[k] != v {
					hasUnsharedConstraint = true
					break
				}
			}
			if hasUnsharedConstraint {
				continue
			}
		}
		pTime := effTime(p)
		if pTime.Before(myTime) || (pTime.Equal(myTime) && fifoTiebreak(p) < myTiebreak) {
			if !canEverFit(nodes, p, resource, count, nsHasOffloading) {
				continue
			}
			klog.V(4).InfoS("ARCSync: FIFO block — older runner exists",
				"pod", pod.Name, "olderPod", p.Name,
				"podCreated", myTime, "olderCreated", pTime)
			return false
		}
	}
	return true
}

func npuFIFOPool(pod *v1.Pod) string {
	if v, ok := pod.Spec.NodeSelector["liqo.io/remote-cluster-id"]; ok {
		return v
	}
	return "local"
}

// forgetDeletedClaim drops the tentative reservation of a runner pod the
// informer reports as deleted. It is the by-UID counterpart of the deletion
// reconciliation in PreFilter and tolerates tombstones from informer restarts.
func (pl *ARCSync) forgetDeletedClaim(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		pod, ok = tombstone.Obj.(*v1.Pod)
		if !ok {
			return
		}
	}
	pl.mu.Lock()
	delete(pl.inFlightReservations, string(pod.UID))
	pl.mu.Unlock()
}

// retireTentativeClaim reports whether an in-flight reservation must be
// dropped before it can block admission, together with the reason.
//
// The claim is kept only while its runner may still be about to consume, or is
// consuming, the reserved capacity: the informer still knows the pod under the
// same UID and the pod has not reached a terminal phase. The runner being
// bound-but-absent-from-the-snapshot is an outstanding bind and stays charged
// until the snapshot owns the charge. When no informer evidence is available
// (unit tests without a pod lister), the original age bound applies.
func (pl *ARCSync) retireTentativeClaim(uid string, res reservation, now time.Time) (string, bool) {
	if pl.podLister == nil {
		if now.Sub(res.timestamp) > tentativeClaimMaxAge {
			return "expired without informer evidence", true
		}
		return "", false
	}
	p, err := pl.podLister.Pods(res.namespace).Get(res.baseName)
	if err != nil {
		return "runner pod is gone", true
	}
	if string(p.UID) != uid {
		return "runner pod was replaced with a different UID", true
	}
	if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
		return "runner pod reached a terminal phase", true
	}
	return "", false
}

// schedulerQueue returns the FIFO queue a namespace belongs to: the value of the
// SchedulerQueueAnnotation on the Namespace, or the namespace name itself when unset.
// Namespaces sharing the same queue value have their runner pods ordered in one FIFO
// queue (an older pod in ns-A can block a newer pod in ns-B); unannotated namespaces
// keep an independent queue, preserving the original per-namespace behavior.
func (pl *ARCSync) schedulerQueue(namespace string) string {
	if pl.nsLister != nil {
		if ns, err := pl.nsLister.Get(namespace); err == nil {
			if q, ok := ns.Annotations[SchedulerQueueAnnotation]; ok && q != "" {
				return q
			}
		}
	}
	return namespace
}

// --- LeaderWorkerSet (LWS) gang scheduling ---
//
// A multi-node test is a LeaderWorkerSet group: 1 leader + (size-1) workers, each
// pod requesting a whole NPU node. The group must be scheduled all-or-nothing and
// must occupy a single FIFO position (its leader's creation time) so a later PR pod
// cannot wedge between leader and worker creation.
// NOTE: confirm these label/annotation keys against your LWS version.
const (
	LWSGroupKeyLabel  = "leaderworkerset.sigs.k8s.io/group-key"
	LWSSizeAnnotation = "leaderworkerset.sigs.k8s.io/size"
	gangPermitTimeout = 10 * time.Minute
)

// gangKey returns the LWS group key of pod, if it belongs to a group.
func gangKey(pod *v1.Pod) (string, bool) {
	v, ok := pod.Labels[LWSGroupKeyLabel]
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// gangSize returns the LWS group size (gang minMember). Defaults to 1 (solo pod).
func gangSize(pod *v1.Pod) int {
	if v, ok := pod.Annotations[LWSSizeAnnotation]; ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 1
}

// sameGang reports whether a and b belong to the same LWS group.
func sameGang(a, b *v1.Pod) bool {
	ka, oka := gangKey(a)
	kb, okb := gangKey(b)
	return oka && okb && ka == kb
}

func (pl *ARCSync) PreFilter(ctx context.Context, state *framework.CycleState, pod *v1.Pod) (*framework.PreFilterResult, *framework.Status) {
	fullResourceName, reqCount, err := runnerDemand(pod)
	if err != nil {
		return nil, framework.NewStatus(framework.UnschedulableAndUnresolvable, err.Error())
	}
	if reqCount == 0 {
		return nil, nil
	}
	resDomain, resModel, _ := strings.Cut(string(fullResourceName), "/")

	// Gang (LeaderWorkerSet) awareness. The group's own current footprint must be
	// added back when checking whether the whole group fits, so a member is not
	// blocked by its own earlier members. That footprint has two sources depending
	// on pod type:
	//   - groupSnapshotUsage: same-group pods already assumed/bound (counted via their
	//     container NPU request in the snapshot) — this is the LWS case.
	//   - groupReserved: same-group placeholder runner pods (no container request),
	//     tracked only via inFlightReservations.
	// A pod is counted in exactly one of these (see Reserve), so there is no overlap.
	myGangKey, isGang := gangKey(pod)
	var groupReserved int64
	var groupSnapshotUsage int64

	nodeInfos, err := pl.handle.SnapshotSharedLister().NodeInfos().List()
	if err != nil {
		return nil, framework.NewStatus(framework.Error, "failed to get node snapshots: "+err.Error())
	}

	pl.mu.Lock()

	activeWorkflows := make(map[string]bool)
	observed := make([]reservation, 0)
	nodePhysicalUsage := make(map[string]int64)
	nsLocalPhysicalUsage := make(map[string]int64)
	virtualNodes := make(map[string]bool)

	for _, nodeInfo := range nodeInfos {
		node := nodeInfo.Node()
		if node == nil {
			continue
		}
		nodeName := node.Name
		var physUsage int64
		var nsUsage int64
		virt := isVirtualNode(node)
		if virt {
			virtualNodes[nodeName] = true
		}
		for _, podInfo := range nodeInfo.Pods {
			p := podInfo.Pod
			delete(pl.inFlightReservations, string(p.UID)) // the scheduler snapshot now owns this charge
			if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed || p.UID == pod.UID {
				continue
			}
			if virt {
				continue
			}
			requests := podresources.PodRequests(p, podresources.PodResourcesOptions{})
			q := requests[fullResourceName]
			podUsage := q.Value()
			if val, exists := p.Labels[AllocatedNPUCount]; exists {
				if p.Labels[ResourceDomain] == resDomain && p.Labels[ResourceModel] == resModel {
					count, _ := strconv.ParseInt(val, 10, 64)
					if count > podUsage {
						podUsage = count
					}
				}
			}
			if podUsage > 0 {
				runner := workflowRunner(p)
				if runner != "" {
					activeWorkflows[p.Namespace+"/"+runner] = true
				}
			}
			if res, declared, _ := runnerDemand(p); res == fullResourceName && declared > podUsage {
				gKey, _ := gangKey(p)
				observed = append(observed, reservation{nodeName: nodeName, namespace: p.Namespace, baseName: p.Name, groupKey: gKey, count: declared - podUsage})
			}
			physUsage += podUsage
			if isGang && sameGang(pod, p) {
				groupSnapshotUsage += podUsage
			}
			if p.Namespace == pod.Namespace {
				nsUsage += podUsage
			}
		}
		if virt {
			physUsage = calcVirtualNodeOccupied(nodeInfo, resDomain, resModel)
		}
		nodePhysicalUsage[nodeName] = physUsage
		nsLocalPhysicalUsage[nodeName] = nsUsage
	}

	nodeTotalOccupied := make(map[string]int64)
	for nodeName, usage := range nodePhysicalUsage {
		nodeTotalOccupied[nodeName] = usage
	}

	// Tentative claims cover the Reserve→snapshot-visibility window of a runner
	// that requests zero devices. A claim is retired by confirmed evidence — the
	// informer no longer knows the runner, the name now belongs to a different
	// UID, or the runner reached a terminal phase — or, when the informer cannot
	// be consulted, by the age bound. Retirement itself never requests a
	// scheduling cycle: waiters are woken by the pod and node events registered
	// in EventsToRegister, and every cycle re-derives the claim set from live
	// evidence, so a successor woken after any of those events observes the
	// retired state. An outstanding bind stays charged until the snapshot owns
	// the charge (the walk above) or positive evidence says the runner is gone.
	now := time.Now()
	nsLocalReservated := make(map[string]int64)
	for uid, res := range pl.inFlightReservations {
		if reason, retired := pl.retireTentativeClaim(uid, res, now); retired {
			delete(pl.inFlightReservations, uid)
			klog.V(2).InfoS("ARCSync: retired tentative reservation",
				"runner", res.baseName, "namespace", res.namespace, "node", res.nodeName, "reason", reason)
			continue
		}
		if res.resourceName == fullResourceName {
			observed = append(observed, res)
		}
	}
	// The first physical scheduling cycle for a workflow consumes its own
	// runner's earmark. This uses the same association as a bound workflow.
	if podRequestsNPU(pod, fullResourceName) {
		runner := workflowRunner(pod)
		if runner != "" {
			activeWorkflows[pod.Namespace+"/"+runner] = true
		}
	}
	for _, res := range observed {
		if activeWorkflows[res.namespace+"/"+res.baseName] {
			continue
		}
		if virtualNodes[res.nodeName] {
			continue
		}
		nodeTotalOccupied[res.nodeName] += res.count
		if isGang && res.groupKey == myGangKey {
			groupReserved += res.count
		}
		if res.namespace == pod.Namespace {
			nsLocalReservated[res.nodeName] += res.count
		}
	}

	pl.mu.Unlock()

	nodeFreeNPU := make(map[string]int64)
	for _, nodeInfo := range nodeInfos {
		node := nodeInfo.Node()
		if node == nil || !canScheduleOnNode(pod, node) {
			continue
		}
		if !nodeMatchesPodSelection(node, pod) {
			continue
		}
		allocatable := node.Status.Allocatable[fullResourceName]
		free := allocatable.Value() - nodeTotalOccupied[node.Name]
		nodeFreeNPU[node.Name] = free
	}

	var nsOffloading *unstructured.Unstructured
	nsHasOffloading := false
	if pl.nsOffloadingLister != nil {
		nsOffloading, nsHasOffloading, _ = pl.nsOffloadingLister.Get(pod.Namespace)
	}

	if nsHasOffloading && nsOffloading != nil {
		nsLocalOccupied := make(map[string]int64)
		for nodeName, usage := range nsLocalPhysicalUsage {
			nsLocalOccupied[nodeName] = usage + nsLocalReservated[nodeName]
		}
		pl.applyLiqoComparison(nodeInfos, pod, resDomain, resModel, fullResourceName, nsLocalOccupied, nodeFreeNPU, nsOffloading, reqCount, virtualNodes)

		if queueLimit, qFound := getQueueNpuLimit(pod, pl.queueLister, fullResourceName); qFound {
			var nsOccupied int64
			for _, usage := range nsLocalPhysicalUsage {
				nsOccupied += usage
			}
			for _, res := range nsLocalReservated {
				nsOccupied += res
			}
			if nsOccupied+reqCount > queueLimit {
				for nodeName := range nodeFreeNPU {
					if !virtualNodes[nodeName] {
						delete(nodeFreeNPU, nodeName)
					}
				}
				klog.InfoS("ARCSync: queue limit exceeded, removing local nodes",
					"pod", pod.Name, "queueLimit", queueLimit, "nsOccupied", nsOccupied, "required", reqCount)
			}
		}
	} else {
		for _, ni := range nodeInfos {
			node := ni.Node()
			if node != nil && isVirtualNode(node) {
				delete(nodeFreeNPU, node.Name)
			}
		}
	}

	// hasCandidate checks total NPU capacity across all local nodes
	// (regardless of the pod's nodeSelector) plus eligible virtual nodes.
	// Runner pods carry required-npu-count for reservation but may be bound
	// to CPU nodes by the default scheduler — the Reserve plugin stores the
	// reservation on the bound (CPU) node, not the NPU node. By summing
	// (allocatable - nodeTotalOccupied) across ALL nodes, reservations on
	// CPU nodes appear as negative values (0 − reservation) and correctly
	// reduce the cluster-wide total, preventing over-commitment.
	var totalNPUFree int64
	for _, nodeInfo := range nodeInfos {
		node := nodeInfo.Node()
		if node == nil || !canScheduleOnNode(pod, node) {
			continue
		}
		if isVirtualNode(node) {
			if _, exists := nodeFreeNPU[node.Name]; !exists {
				continue
			}
		}
		allocatable := node.Status.Allocatable[fullResourceName]
		totalNPUFree += allocatable.Value() - nodeTotalOccupied[node.Name]
	}
	// For a gang (LeaderWorkerSet group) member, admit only if the WHOLE group can
	// fit: cluster-wide free NPU, with this group's own in-flight reservations added
	// back, must cover size × per-pod. This stops member-1 from grabbing (and holding)
	// a whole node when the group as a whole can never be placed.
	need := int64(reqCount)
	if isGang {
		need = int64(reqCount) * int64(gangSize(pod))
	}
	// Add back the group's own footprint (assumed/bound members in the snapshot plus
	// any runner-placeholder reservations) so a member is not blocked by its own peers.
	// Both sources count each member exactly once: a placeholder runner carries no
	// container request, so it appears only in groupReserved, while a pod that
	// requests the resource appears only in groupSnapshotUsage.
	groupOwn := groupReserved + groupSnapshotUsage
	hasCandidate := totalNPUFree+groupOwn >= need

	if !hasCandidate {
		klog.InfoS("ARCSync: PreFilter rejected pod (whole gang cannot fit)",
			"pod", pod.Name, "perPod", reqCount, "need", need, "free", totalNPUFree,
			"groupOwn", groupOwn, "isGang", isGang)
		return nil, framework.NewStatus(framework.Unschedulable, "No node has enough available NPU slots to place the whole gang")
	}

	if workflowRunner(pod) == "" && !pl.isOldestPendingRunner(pod, fullResourceName, nodeInfos, nsHasOffloading) {
		klog.InfoS("ARCSync: FIFO hold — waiting for older runner pods",
			"pod", pod.Name)
		return nil, framework.NewStatus(framework.Unschedulable, "FIFO: waiting for older runner pods to be scheduled first")
	}

	state.Write(stateKey, &preFilterState{
		requiredCount: reqCount,
		resourceName:  fullResourceName,
		nodeFreeNPU:   nodeFreeNPU,
	})
	return nil, framework.NewStatus(framework.Success, "")
}

func (pl *ARCSync) PreFilterExtensions() framework.PreFilterExtensions {
	return nil
}

func hasPendingRunnerOnNode(nodeInfos []*framework.NodeInfo, nodeName, resDomain, resModel string) bool {
	for _, ni := range nodeInfos {
		if ni.Node() == nil || ni.Node().Name != nodeName {
			continue
		}
		for _, podInfo := range ni.Pods {
			p := podInfo.Pod
			if p == nil {
				continue
			}
			res, _, _ := runnerDemand(p)
			if res != v1.ResourceName(resDomain+"/"+resModel) {
				continue
			}
			if p.Status.Phase == v1.PodPending {
				return true
			}
		}
		return false
	}
	return false
}

func (pl *ARCSync) applyLiqoComparison(
	nodeInfos []*framework.NodeInfo,
	pod *v1.Pod,
	resDomain, resModel string,
	fullResourceName v1.ResourceName,
	nsLocalOccupied map[string]int64,
	nodeFreeNPU map[string]int64,
	nsOffloading *unstructured.Unstructured,
	reqCount int64,
	virtualNodes map[string]bool,
) {
	eligibleVirtuals := getEligibleVirtualNodes(nodeInfos, nsOffloading)

	// Remove virtual nodes that are not targeted by the NamespaceOffloading
	// clusterSelector. These must never receive pods from this namespace,
	// regardless of the local-vs-remote comparison outcome. Without this,
	// non-eligible virtual nodes would leak into the candidate set when local
	// wins the comparison or when eligibleVirtuals is empty.
	for nodeName := range nodeFreeNPU {
		if virtualNodes[nodeName] && !eligibleVirtuals[nodeName] {
			delete(nodeFreeNPU, nodeName)
		}
	}

	if len(eligibleVirtuals) == 0 {
		return
	}

	// localRemaining 表示本地物理节点还能容纳的 NPU 数：累加所有本地节点的
	// nodeFreeNPU（其值已经是 allocatable - 全量占用，口径正确）。此前用
	// nsLocalOccupied（仅当前 namespace 的占用）做减数，会在本地被其他 namespace
	// 占满时高估 localRemaining，从而误判"本地赢"并删除虚拟节点，导致 pod 无处可调。
	var localRemaining int64
	for nodeName, free := range nodeFreeNPU {
		if !virtualNodes[nodeName] {
			localRemaining += free
		}
	}

	// 若存在 Volcano Queue 配额，本地剩余还需受 namespace 配额剩余约束。
	if queueLimit, qFound := getQueueNpuLimit(pod, pl.queueLister, fullResourceName); qFound {
		var nsOccupied int64
		for _, usage := range nsLocalOccupied {
			nsOccupied += usage
		}
		quotaRemaining := queueLimit - nsOccupied
		if quotaRemaining < 0 {
			quotaRemaining = 0
		}
		if quotaRemaining < localRemaining {
			localRemaining = quotaRemaining
		}
	}
	if localRemaining < 0 {
		localRemaining = 0
	}

	var bestVirtNode string
	var bestVirtRemaining int64

	localHasCandidate := false
	for nodeName, free := range nodeFreeNPU {
		if !virtualNodes[nodeName] && free >= reqCount {
			localHasCandidate = true
			break
		}
	}

	for nodeName := range eligibleVirtuals {
		if free, exists := nodeFreeNPU[nodeName]; exists && free > bestVirtRemaining {
			if localHasCandidate && hasPendingRunnerOnNode(nodeInfos, nodeName, resDomain, resModel) {
				continue
			}
			bestVirtRemaining = free
			bestVirtNode = nodeName
		}
	}

	if localRemaining >= bestVirtRemaining {
		for nodeName := range eligibleVirtuals {
			delete(nodeFreeNPU, nodeName)
		}
		klog.InfoS("ARCSync: local wins liqo comparison",
			"pod", pod.Name, "localRemaining", localRemaining, "bestVirtRemaining", bestVirtRemaining)
	} else {
		for nodeName := range nodeFreeNPU {
			if nodeName != bestVirtNode {
				delete(nodeFreeNPU, nodeName)
			}
		}
		klog.InfoS("ARCSync: virtual node wins liqo comparison",
			"pod", pod.Name, "bestVirtNode", bestVirtNode, "bestVirtRemaining", bestVirtRemaining,
			"localRemaining", localRemaining)
	}
}

func (pl *ARCSync) Filter(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeInfo *framework.NodeInfo) *framework.Status {
	s, err := state.Read(stateKey)
	if err != nil {
		return framework.NewStatus(framework.Success, "")
	}
	data := s.(*preFilterState)

	nodeName := nodeInfo.Node().Name
	free, exists := data.nodeFreeNPU[nodeName]
	if !exists {
		return framework.NewStatus(framework.Unschedulable, "node not eligible for NPU scheduling")
	}
	// An NPU node must fit its own logical and physical load. A CPU-only
	// runner can still land on a CPU node after PreFilter charged the shared
	// pool for its future workflow.
	capacity := nodeInfo.Node().Status.Allocatable[data.resourceName]
	if capacity.IsZero() && !podRequestsNPU(pod, data.resourceName) {
		return framework.NewStatus(framework.Success, "")
	}
	if free < data.requiredCount {
		return framework.NewStatus(framework.Unschedulable, "insufficient NPU on node")
	}
	return framework.NewStatus(framework.Success, "")
}

func podRequestsNPU(pod *v1.Pod, resourceName v1.ResourceName) bool {
	requests := podresources.PodRequests(pod, podresources.PodResourcesOptions{})
	q := requests[resourceName]
	return q.Sign() > 0
}

func (pl *ARCSync) Score(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) (int64, *framework.Status) {
	s, err := state.Read(stateKey)
	if err != nil {
		return 0, framework.NewStatus(framework.Success, "")
	}
	data := s.(*preFilterState)
	free := data.nodeFreeNPU[nodeName]
	score := free
	if score > framework.MaxNodeScore {
		score = framework.MaxNodeScore
	}
	if score < 0 {
		score = 0
	}
	return score, framework.NewStatus(framework.Success, "")
}

func (pl *ARCSync) ScoreExtensions() framework.ScoreExtensions {
	return nil
}

func (pl *ARCSync) Reserve(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) *framework.Status {
	s, err := state.Read(stateKey)
	if err != nil {
		return framework.NewStatus(framework.Success, "")
	}
	data := s.(*preFilterState)

	podKey := string(pod.UID)
	if podKey == "" {
		podKey = pod.Namespace + "/" + pod.Name
	}

	// Pods that request NPU directly (e.g. LWS leader/worker) are already accounted
	// for by the scheduler's assume() in the snapshot once reserved; recording an
	// extra in-flight reservation would double-count them for the whole
	// assume→PostBind window — which, for a gang member, is the entire Permit wait.
	// Only placeholder runner pods (no container NPU request) need the reservation.
	if podRequestsNPU(pod, data.resourceName) {
		return framework.NewStatus(framework.Success, "")
	}

	gKey, _ := gangKey(pod)
	pl.mu.Lock()
	defer pl.mu.Unlock()
	pl.inFlightReservations[podKey] = reservation{
		nodeName:     nodeName,
		count:        data.requiredCount,
		resourceName: data.resourceName,
		timestamp:    time.Now(),
		baseName:     pod.Name,
		namespace:    pod.Namespace,
		groupKey:     gKey,
	}
	klog.InfoS("ARCSync: Reserved NPU slots", "pod", pod.Name, "node", nodeName, "count", data.requiredCount)
	return framework.NewStatus(framework.Success, "")
}

func (pl *ARCSync) Unreserve(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) {
	podKey := string(pod.UID)
	if podKey == "" {
		podKey = pod.Namespace + "/" + pod.Name
	}
	pl.mu.Lock()
	defer pl.mu.Unlock()
	delete(pl.inFlightReservations, podKey)
	klog.InfoS("ARCSync: Unreserved NPU slots", "pod", pod.Name, "node", nodeName)
}

func (pl *ARCSync) PostBind(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) {
	s, err := state.Read(stateKey)
	if err != nil {
		return
	}
	data := s.(*preFilterState)

	// Only clear reservation if the pod itself requests NPU (i.e. it's a workflow pod).
	// Runner pods don't request NPU — their reservation must persist until the
	// workflow pod starts and physical usage takes over.
	for _, container := range pod.Spec.Containers {
		if _, exists := container.Resources.Requests[data.resourceName]; exists {
			podKey := string(pod.UID)
			if podKey == "" {
				podKey = pod.Namespace + "/" + pod.Name
			}
			pl.mu.Lock()
			defer pl.mu.Unlock()
			delete(pl.inFlightReservations, podKey)
			klog.InfoS("ARCSync: PostBind cleared reservation (pod has NPU request)", "pod", pod.Name, "node", nodeName)
			return
		}
	}
	klog.V(4).InfoS("ARCSync: PostBind keeping reservation (runner pod)", "pod", pod.Name, "node", nodeName)
}

// Permit implements gang (all-or-nothing) admission for LeaderWorkerSet groups.
//
// Each managed gang member, after Reserve, waits here until `size` members of the
// same group-key are simultaneously waiting; the member that completes the group
// releases all of them together. If the group fails to assemble within the timeout,
// the framework rejects the waiting members, which triggers Unreserve and frees the
// NPU their Reserve was holding — so a group that can never complete does not
// deadlock the pool. While waiting, each member's Reserve keeps holding its node, so
// freed NPU accumulates for the group instead of being backfilled by PR pods.
func (pl *ARCSync) Permit(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) (*framework.Status, time.Duration) {
	// Only govern pods whose demand PreFilter resolved in this cycle — from the
	// workload annotation or the legacy label triplet. Reading the state
	// PreFilter wrote keeps admission and the peer barrier on the same demand
	// source, so an annotation-only runner can no longer be charged for NPU
	// while skipping the gang barrier.
	if _, err := state.Read(stateKey); err != nil {
		return framework.NewStatus(framework.Success, ""), 0
	}
	key, ok := gangKey(pod)
	if !ok {
		return framework.NewStatus(framework.Success, ""), 0
	}
	size := gangSize(pod)
	if size <= 1 {
		return framework.NewStatus(framework.Success, ""), 0
	}

	// Count peers of the same gang already waiting in Permit, plus this pod itself.
	waiting := 1
	pl.handle.IterateOverWaitingPods(func(wp framework.WaitingPod) {
		p := wp.GetPod()
		if p.UID == pod.UID {
			return
		}
		if k, okk := gangKey(p); okk && k == key {
			waiting++
		}
	})

	if waiting >= size {
		// This pod completes the gang: release every waiting member of the group.
		pl.handle.IterateOverWaitingPods(func(wp framework.WaitingPod) {
			if k, okk := gangKey(wp.GetPod()); okk && k == key {
				wp.Allow(Name)
			}
		})
		klog.InfoS("ARCSync: gang complete — admitting all members", "gangKey", key, "size", size)
		return framework.NewStatus(framework.Success, ""), 0
	}

	klog.InfoS("ARCSync: gang member waiting for peers", "pod", pod.Name, "gangKey", key, "have", waiting, "need", size)
	return framework.NewStatus(framework.Wait, "waiting for gang peers to be reserved"), gangPermitTimeout
}
