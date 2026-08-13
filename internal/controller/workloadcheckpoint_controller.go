// Package controller expands a user's WorkloadCheckpoint into one GPUCheckpoint
// per Pod and rolls the children's results back up.
package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/api/v1alpha1"
)

type WorkloadCheckpointReconciler struct {
	client.Client
}

func (r *WorkloadCheckpointReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.WorkloadCheckpoint{}).
		// Owns already enqueues the parent when a child's status changes, which
		// is the only cross-object signal this controller needs.
		Owns(&v1alpha1.GPUCheckpoint{}).
		Named("workloadcheckpoint").
		Complete(r)
}

func (r *WorkloadCheckpointReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var wc v1alpha1.WorkloadCheckpoint
	if err := r.Get(ctx, req.NamespacedName, &wc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if wc.Spec.Suspend {
		return ctrl.Result{}, nil
	}

	children, err := r.children(ctx, &wc)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Fan out once per run. A run is either the single one-shot run, or the
	// next tick of the schedule.
	due, requeue, err := r.runDue(&wc, len(children) > 0)
	if err != nil {
		return ctrl.Result{}, r.failWorkload(ctx, &wc, err)
	}

	if due {
		pods, err := r.podsFor(ctx, &wc)
		if err != nil {
			return ctrl.Result{}, r.failWorkload(ctx, &wc, err)
		}
		if len(pods) == 0 {
			return ctrl.Result{RequeueAfter: 30 * time.Second},
				r.failWorkload(ctx, &wc, fmt.Errorf(
					"no running Pods matched %s/%s", wc.Spec.WorkloadRef.Kind, wc.Spec.WorkloadRef.Name))
		}
		for i := range pods {
			if err := r.ensureChild(ctx, &wc, &pods[i]); err != nil {
				return ctrl.Result{}, err
			}
		}
		logger.Info("fanned out", "pods", len(pods), "mode", wc.Spec.Mode)

		children, err = r.children(ctx, &wc)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.rollUp(ctx, &wc, children, due); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// runDue answers "should we create children now?" and "when to look again".
//
// Only two schedule forms are supported on purpose: empty (one-shot) and
// "@every <duration>". A full cron parser is a dependency this does not need
// yet — if you want cron syntax, add robfig/cron and replace this function.
func (r *WorkloadCheckpointReconciler) runDue(wc *v1alpha1.WorkloadCheckpoint, hasChildren bool) (bool, time.Duration, error) {
	sched := strings.TrimSpace(wc.Spec.Schedule)

	if sched == "" {
		return !hasChildren, 0, nil
	}
	if !strings.HasPrefix(sched, "@every ") {
		return false, 0, fmt.Errorf(
			"schedule %q is not supported yet; use \"\" for one-shot or \"@every 6h\"", sched)
	}
	every, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(sched, "@every")))
	if err != nil {
		return false, 0, fmt.Errorf("parse schedule %q: %w", sched, err)
	}
	if every <= 0 {
		return false, 0, fmt.Errorf("schedule %q must be positive", sched)
	}

	last := wc.Status.LastScheduleTime
	if last == nil {
		return true, every, nil
	}
	next := last.Add(every)
	if time.Now().After(next) {
		return true, every, nil
	}
	return false, time.Until(next), nil
}

// podsFor resolves workloadRef to the Pods that should be checkpointed.
func (r *WorkloadCheckpointReconciler) podsFor(ctx context.Context, wc *v1alpha1.WorkloadCheckpoint) ([]corev1.Pod, error) {
	ref := wc.Spec.WorkloadRef

	if ref.Kind == "Pod" {
		var p corev1.Pod
		if err := r.Get(ctx, types.NamespacedName{Namespace: wc.Namespace, Name: ref.Name}, &p); err != nil {
			return nil, fmt.Errorf("get pod %s: %w", ref.Name, err)
		}
		return []corev1.Pod{p}, nil
	}

	sel, err := r.selectorFor(ctx, wc.Namespace, ref)
	if err != nil {
		return nil, err
	}

	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(wc.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	running := make([]corev1.Pod, 0, len(list.Items))
	for _, p := range list.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			running = append(running, p)
		}
	}
	// Deterministic order so a given Pod keeps the same child name across runs.
	sort.Slice(running, func(i, j int) bool { return running[i].Name < running[j].Name })
	return running, nil
}

func (r *WorkloadCheckpointReconciler) selectorFor(ctx context.Context, ns string, ref v1alpha1.WorkloadRef) (labels.Selector, error) {
	key := types.NamespacedName{Namespace: ns, Name: ref.Name}

	var ls *metav1.LabelSelector
	switch ref.Kind {
	case "Deployment":
		var o appsv1.Deployment
		if err := r.Get(ctx, key, &o); err != nil {
			return nil, err
		}
		ls = o.Spec.Selector
	case "StatefulSet":
		var o appsv1.StatefulSet
		if err := r.Get(ctx, key, &o); err != nil {
			return nil, err
		}
		ls = o.Spec.Selector
	case "ReplicaSet":
		var o appsv1.ReplicaSet
		if err := r.Get(ctx, key, &o); err != nil {
			return nil, err
		}
		ls = o.Spec.Selector
	case "DaemonSet":
		var o appsv1.DaemonSet
		if err := r.Get(ctx, key, &o); err != nil {
			return nil, err
		}
		ls = o.Spec.Selector
	case "Job":
		var o batchv1.Job
		if err := r.Get(ctx, key, &o); err != nil {
			return nil, err
		}
		ls = o.Spec.Selector
	default:
		return nil, fmt.Errorf("unsupported workloadRef kind %q", ref.Kind)
	}

	sel, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return nil, fmt.Errorf("build selector for %s/%s: %w", ref.Kind, ref.Name, err)
	}
	return sel, nil
}

// ensureChild creates the per-Pod GPUCheckpoint, stamping mode, storageRef and
// schedule down so the node agent never has to read this parent.
func (r *WorkloadCheckpointReconciler) ensureChild(ctx context.Context, wc *v1alpha1.WorkloadCheckpoint, pod *corev1.Pod) error {
	name := childName(wc, pod)

	gc := &v1alpha1.GPUCheckpoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: wc.Namespace},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, gc, func() error {
		if gc.Labels == nil {
			gc.Labels = map[string]string{}
		}
		gc.Labels[v1alpha1.LabelWorkloadCheckpoint] = wc.Name
		gc.Labels[v1alpha1.LabelNode] = pod.Spec.NodeName

		// Spec is immutable once the agent has started work; only fill it in on
		// create, so a schedule change never rewrites a running checkpoint.
		if gc.CreationTimestamp.IsZero() {
			gc.Spec = v1alpha1.GPUCheckpointSpec{
				WorkloadCheckpointRef: v1alpha1.LocalRef{Name: wc.Name},
				PodRef: v1alpha1.PodRef{
					Name:      pod.Name,
					UID:       string(pod.UID),
					NodeName:  pod.Spec.NodeName,
					Container: wc.Spec.Container,
				},
				Mode:       wc.Spec.Mode,
				StorageRef: wc.Spec.StorageRef,
				Schedule:   wc.Spec.Schedule,
			}
		}
		return controllerutil.SetControllerReference(wc, gc, r.Scheme())
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("ensure GPUCheckpoint %s: %w", name, err)
	}
	return nil
}

// childName is derived from the Pod so re-running is idempotent, and truncated
// because Kubernetes object names stop at 253 characters.
func childName(wc *v1alpha1.WorkloadCheckpoint, pod *corev1.Pod) string {
	name := fmt.Sprintf("%s-%s", wc.Name, pod.Name)
	if len(name) > 253 {
		name = name[:253]
	}
	return strings.TrimRight(name, "-")
}

func (r *WorkloadCheckpointReconciler) children(ctx context.Context, wc *v1alpha1.WorkloadCheckpoint) ([]v1alpha1.GPUCheckpoint, error) {
	var list v1alpha1.GPUCheckpointList
	if err := r.List(ctx, &list,
		client.InNamespace(wc.Namespace),
		client.MatchingLabels{v1alpha1.LabelWorkloadCheckpoint: wc.Name}); err != nil {
		return nil, fmt.Errorf("list GPUCheckpoints: %w", err)
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	return list.Items, nil
}

func (r *WorkloadCheckpointReconciler) rollUp(ctx context.Context, wc *v1alpha1.WorkloadCheckpoint,
	children []v1alpha1.GPUCheckpoint, ranNow bool) error {

	instances := make([]v1alpha1.InstanceStatus, 0, len(children))
	var completed, failed int
	for i := range children {
		c := &children[i]
		instances = append(instances, v1alpha1.InstanceStatus{
			PodName:          c.Spec.PodRef.Name,
			GPUCheckpointRef: c.Name,
			Phase:            c.Status.Phase,
			Message:          c.Status.Message,
		})
		switch c.Status.Phase {
		case v1alpha1.PhaseCompleted:
			completed++
		case v1alpha1.PhaseFailed:
			failed++
		}
	}

	phase := v1alpha1.PhaseRunning
	msg := ""
	switch {
	case len(children) == 0:
		phase = v1alpha1.PhasePending
	case completed == len(children):
		phase = v1alpha1.PhaseCompleted
	case completed+failed == len(children):
		phase = v1alpha1.PhaseFailed
		msg = fmt.Sprintf("%d of %d Pods failed", failed, len(children))
	}

	patch := client.MergeFrom(wc.DeepCopy())
	wc.Status.Phase = phase
	wc.Status.Instances = instances
	wc.Status.Message = msg
	wc.Status.ObservedGeneration = wc.Generation
	if ranNow {
		now := metav1.Now()
		wc.Status.LastScheduleTime = &now
	}
	if err := r.Status().Patch(ctx, wc, patch); err != nil {
		return fmt.Errorf("patch WorkloadCheckpoint status: %w", err)
	}
	return nil
}

func (r *WorkloadCheckpointReconciler) failWorkload(ctx context.Context, wc *v1alpha1.WorkloadCheckpoint, cause error) error {
	patch := client.MergeFrom(wc.DeepCopy())
	wc.Status.Phase = v1alpha1.PhaseFailed
	wc.Status.Message = cause.Error()
	wc.Status.ObservedGeneration = wc.Generation
	if err := r.Status().Patch(ctx, wc, patch); err != nil {
		return fmt.Errorf("patch WorkloadCheckpoint status: %w", err)
	}
	return nil
}
