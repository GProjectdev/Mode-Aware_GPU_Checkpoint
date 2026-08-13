package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/api/v1alpha1"
	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/internal/kubelet"
	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/internal/storage"
)

func errUnknownMode(m v1alpha1.Mode) error {
	return fmt.Errorf("unknown mode %q (want system or application)", m)
}

// Reconciler executes GPUCheckpoints assigned to this node.
//
// The whole point of the design lives in Execute below: two quiescers, then one
// shared path. Splitting the modes into separate components would have
// duplicated everything from the kubelet call downwards.
type Reconciler struct {
	client.Client
	NodeName string

	GCR     Quiescer
	FluidCR Quiescer
	Kubelet *kubelet.Client

	CheckpointTimeout time.Duration
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.GPUCheckpoint{}).
		Named("gpucheckpoint-agent").
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var gc v1alpha1.GPUCheckpoint
	if err := r.Get(ctx, req.NamespacedName, &gc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Each agent handles only its own node. Cheaper and clearer than a field
	// selector on the informer, and it keeps the CR readable by anyone.
	if gc.Spec.PodRef.NodeName != r.NodeName {
		return ctrl.Result{}, nil
	}
	if gc.Status.Terminal() {
		return ctrl.Result{}, nil
	}
	if gc.Status.Phase != "" && gc.Status.Phase != v1alpha1.PhasePending {
		// Someone (probably a previous process) left this mid-flight. Do not
		// silently re-run a checkpoint; make it visible.
		logger.Info("found a checkpoint left in a non-terminal phase, failing it",
			"phase", gc.Status.Phase)
		return ctrl.Result{}, r.fail(ctx, &gc, fmt.Errorf(
			"interrupted while %s; delete the CR to retry", gc.Status.Phase))
	}

	var pod corev1.Pod
	podKey := types.NamespacedName{Namespace: gc.Namespace, Name: gc.Spec.PodRef.Name}
	if err := r.Get(ctx, podKey, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.fail(ctx, &gc, fmt.Errorf("pod %s is gone", podKey))
		}
		return ctrl.Result{}, err
	}
	if pod.Status.Phase != corev1.PodRunning {
		logger.Info("pod not running yet, retrying", "phase", pod.Status.Phase)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if err := r.Execute(ctx, &gc, &pod); err != nil {
		logger.Error(err, "checkpoint failed")
		return ctrl.Result{}, r.fail(ctx, &gc, err)
	}
	return ctrl.Result{}, nil
}

// Execute is the pipeline. Only step 1 depends on the mode.
func (r *Reconciler) Execute(ctx context.Context, gc *v1alpha1.GPUCheckpoint, pod *corev1.Pod) error {
	logger := log.FromContext(ctx)
	container := gc.Spec.PodRef.Container

	q, err := r.For(gc.Spec.Mode)
	if err != nil {
		return err
	}

	started := metav1.Now()
	if err := r.patchStatus(ctx, gc, func(s *v1alpha1.GPUCheckpointStatus) {
		s.Phase = v1alpha1.PhaseQuiescing
		s.StartedAt = &started
		s.Mode = gc.Spec.Mode
	}); err != nil {
		return err
	}

	// ---- 1. mode-specific: quiesce -------------------------------------
	artifacts, err := q.Prepare(ctx, pod, container)
	if err != nil {
		return fmt.Errorf("%s prepare: %w", q.Name(), err)
	}
	// Resume must run even if everything below fails, or the workload is left
	// frozen. This deferral is the reason Resume is on the interface at all.
	defer func() {
		if rerr := q.Resume(ctx, pod, container); rerr != nil {
			logger.Error(rerr, "resume failed — the workload may be left quiesced",
				"quiescer", q.Name())
		}
	}()

	// ---- 2. shared: kubelet Checkpoint API ------------------------------
	if err := r.patchStatus(ctx, gc, func(s *v1alpha1.GPUCheckpointStatus) {
		s.Phase = v1alpha1.PhaseSnapshotting
	}); err != nil {
		return err
	}

	hostIP := pod.Status.HostIP
	if hostIP == "" {
		return fmt.Errorf("pod %s/%s has no host IP", pod.Namespace, pod.Name)
	}
	tarPath, err := r.Kubelet.Checkpoint(ctx, hostIP, pod.Namespace, pod.Name, container, r.checkpointTimeout())
	if err != nil {
		return fmt.Errorf("kubelet checkpoint: %w", err)
	}
	logger.Info("kubelet produced a checkpoint", "path", tarPath)

	// ---- 3. shared: upload ---------------------------------------------
	if err := r.patchStatus(ctx, gc, func(s *v1alpha1.GPUCheckpointStatus) {
		s.Phase = v1alpha1.PhaseUploading
	}); err != nil {
		return err
	}

	backend := storage.From(gc.Spec.StorageRef)
	tarName := fmt.Sprintf("%s-%d.tar", pod.Name, started.Unix())
	tarSize := storage.Size(tarPath)

	uri, err := backend.Put(tarPath, tarName)
	if err != nil {
		return fmt.Errorf("upload tar: %w", err)
	}

	var blobSize int64
	for _, a := range artifacts {
		if a.Kind != ArtifactBlob {
			continue
		}
		blobSize = storage.Size(a.LocalPath)
		// The blob name is derived from the tar name, not stored anywhere. The
		// runtime rebuilds it the same way when staging a restore.
		if _, err := backend.Put(a.LocalPath, storage.BlobNameFor(tarName)); err != nil {
			return fmt.Errorf("upload blob (a system checkpoint is incomplete without it): %w", err)
		}
		logger.Info("uploaded data.blob", "from", filepath.Base(a.LocalPath))
	}

	// ---- 4. shared: publish the restore contract ------------------------
	done := metav1.Now()
	return r.patchStatus(ctx, gc, func(s *v1alpha1.GPUCheckpointStatus) {
		s.Phase = v1alpha1.PhaseCompleted
		s.Mode = gc.Spec.Mode
		s.CheckpointURI = uri
		s.SourcePodUID = string(pod.UID)
		s.Identity = identityOf(pod)
		s.SizeBytes = &v1alpha1.SizeBytes{Tar: tarSize, Blob: blobSize}
		s.CompletedAt = &done
		s.Message = ""
	})
}

// identityOf records what a later restore could match this Pod on.
//
// For a Deployment or ReplicaSet the honest answer is None: every Pod comes
// from one template and, at admission time, a new Pod does not even have a name
// yet. Writing None here keeps that fact in the data instead of leaving the
// restore side to guess.
func identityOf(pod *corev1.Pod) *v1alpha1.Identity {
	if v, ok := pod.Labels["gpu-cr.io/lineage"]; ok && v != "" {
		return &v1alpha1.Identity{Kind: v1alpha1.IdentityLineage, Value: v}
	}
	if v, ok := pod.Labels["apps.kubernetes.io/pod-index"]; ok && v != "" {
		return &v1alpha1.Identity{Kind: v1alpha1.IdentityStatefulSetOrdinal, Value: v}
	}
	if v, ok := pod.Labels["batch.kubernetes.io/job-completion-index"]; ok && v != "" {
		return &v1alpha1.Identity{Kind: v1alpha1.IdentityJobIndex, Value: v}
	}
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			switch o.Kind {
			case "ReplicaSet", "Deployment", "DaemonSet":
				return &v1alpha1.Identity{Kind: v1alpha1.IdentityNone}
			}
		}
	}
	// A bare Pod keeps its name for as long as it exists.
	return &v1alpha1.Identity{Kind: v1alpha1.IdentityPodName, Value: pod.Name}
}

func (r *Reconciler) checkpointTimeout() time.Duration {
	if r.CheckpointTimeout > 0 {
		return r.CheckpointTimeout
	}
	return 10 * time.Minute
}

func (r *Reconciler) fail(ctx context.Context, gc *v1alpha1.GPUCheckpoint, cause error) error {
	now := metav1.Now()
	return r.patchStatus(ctx, gc, func(s *v1alpha1.GPUCheckpointStatus) {
		s.Phase = v1alpha1.PhaseFailed
		s.Message = cause.Error()
		s.CompletedAt = &now
	})
}

func (r *Reconciler) patchStatus(ctx context.Context, gc *v1alpha1.GPUCheckpoint,
	mutate func(*v1alpha1.GPUCheckpointStatus)) error {

	patch := client.MergeFrom(gc.DeepCopy())
	mutate(&gc.Status)
	gc.Status.ObservedGeneration = gc.Generation
	if err := r.Status().Patch(ctx, gc, patch); err != nil {
		return fmt.Errorf("patch GPUCheckpoint status: %w", err)
	}
	return nil
}
