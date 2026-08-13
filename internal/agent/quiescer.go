// Package agent is the node-local half of the system: one DaemonSet, two
// quiescers.
//
// The two checkpoint modes differ only in what happens immediately before the
// CRIU dump. Everything after — the kubelet Checkpoint API call, artifact
// retrieval, upload, status — is one code path. That is why this is one
// component with a driver interface rather than two components.
package agent

import (
	"context"

	corev1 "k8s.io/api/core/v1"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/api/v1alpha1"
)

// ArtifactKind names the extra files a mode produces beyond the CRIU tar.
type ArtifactKind string

const (
	// ArtifactBlob is the GPU data buffer that the GCR interceptor pulls out of
	// the process before the dump. system mode only.
	ArtifactBlob ArtifactKind = "blob"
)

// Artifact is an extra file produced by a quiescer, sitting on the node's
// filesystem and waiting to be uploaded alongside the tar.
type Artifact struct {
	Kind      ArtifactKind
	LocalPath string
}

// Quiescer is the only thing that differs between the two modes.
//
// Prepare runs before the CRIU dump and brings the workload to a state where a
// dump is meaningful. Resume runs after and puts the original workload back to
// work — it must be called even when the dump failed, which is why the
// reconciler defers it.
type Quiescer interface {
	Name() string
	Prepare(ctx context.Context, pod *corev1.Pod, container string) ([]Artifact, error)
	Resume(ctx context.Context, pod *corev1.Pod, container string) error
}

// For picks the driver. Adding a third mode is one case here plus one file.
func (r *Reconciler) For(mode v1alpha1.Mode) (Quiescer, error) {
	switch mode {
	case v1alpha1.ModeSystem:
		return r.GCR, nil
	case v1alpha1.ModeApplication:
		return r.FluidCR, nil
	default:
		return nil, errUnknownMode(mode)
	}
}
