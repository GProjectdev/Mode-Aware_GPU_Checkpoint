package agent

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/internal/ctrlapi"
)

// AnnotationCtrlPort overrides the in-pod FluidCR control port per workload.
const AnnotationCtrlPort = "gpu-cr.io/fluidcr-ctrl-port"

// FluidCRQuiescer drives application-mode checkpoints.
//
// There is no endpoint field anywhere in the API because there does not need to
// be one: the address is <podIP>:8298, both of which are already known from
// podRef. That single derivable value was the only thing separating what would
// have been an AppCheckpoint kind from GPUCheckpoint.
//
// POST /checkpoint blocks server-side until the workers have written their
// state_dict and the checkpoint locks are ready, so no lock-file polling is
// needed here — the call returning is the signal.
type FluidCRQuiescer struct {
	Client      *ctrlapi.Client
	DefaultPort int
	Timeout     time.Duration
}

func NewFluidCRQuiescer() *FluidCRQuiescer {
	return &FluidCRQuiescer{
		Client:      ctrlapi.NewClient(),
		DefaultPort: ctrlapi.DefaultCtrlPort,
		Timeout:     10 * time.Minute,
	}
}

func (q *FluidCRQuiescer) Name() string { return "fluidcrQuiescer" }

func (q *FluidCRQuiescer) port(pod *corev1.Pod) int {
	if v, ok := pod.Annotations[AnnotationCtrlPort]; ok {
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			return p
		}
	}
	return q.DefaultPort
}

// Prepare triggers the in-process checkpoint. FluidCR tears the GPU down before
// the CRIU dump, so unlike system mode this produces no side artifact — the tar
// is the whole checkpoint, and is roughly 63% smaller as a result.
func (q *FluidCRQuiescer) Prepare(ctx context.Context, pod *corev1.Pod, container string) ([]Artifact, error) {
	logger := log.FromContext(ctx).WithValues("quiescer", q.Name(), "pod", pod.Name)

	if pod.Status.PodIP == "" {
		return nil, fmt.Errorf("pod %s/%s has no IP yet", pod.Namespace, pod.Name)
	}

	results, err := q.Client.Checkpoint(ctx, pod.Status.PodIP, q.port(pod), q.Timeout)
	if err != nil {
		return nil, fmt.Errorf("fluidcr checkpoint: %w", err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("fluidcr reported no workers in %s/%s — "+
			"is the process started via fluidcr-launcher?", pod.Namespace, pod.Name)
	}

	logger.Info("fluidcr checkpoint ready", "workers", ctrlapi.SummarizeResults(results))
	return nil, nil
}

// Resume releases the checkpoint locks so the launcher respawns the worker.
//
// Note the asymmetry with system mode: GCR resumes the *same* process, FluidCR
// starts a new one from the saved state_dict. Both look like "the workload kept
// running" from outside, which is why one interface covers both.
func (q *FluidCRQuiescer) Resume(ctx context.Context, pod *corev1.Pod, container string) error {
	if pod.Status.PodIP == "" {
		return nil // nothing to release; the Pod is already gone
	}
	results, err := q.Client.Resume(ctx, pod.Status.PodIP, q.port(pod), 2*time.Minute)
	if err != nil {
		return fmt.Errorf("fluidcr resume: %w", err)
	}
	log.FromContext(ctx).Info("fluidcr resumed", "pod", pod.Name,
		"workers", ctrlapi.SummarizeResults(results))
	return nil
}
