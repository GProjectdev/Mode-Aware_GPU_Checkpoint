package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Default node paths. These are hostPath mounts on both the workload Pod and
// this agent — which is also why CRIU needs an ext-mount-map entry for each of
// them at restore time.
const (
	DefaultRunDir  = "/var/lib/gpu-cr/run"  // signal files to/from the interceptor
	DefaultDataDir = "/var/lib/gcr-data"    // where data.blob lands, per source Pod UID
	blobFileName   = "data.blob"
)

// GCRQuiescer drives the GCR interceptor for system mode.
//
// The interceptor owns cudaMalloc through the CUDA VMM API. On a freeze signal
// it copies GPU buffers to the host, writes them to data.blob and munmaps the
// mapping so CRIU never walks that VMA — which is the entire reason a system
// checkpoint is tar + blob rather than one big tar.
//
// Signalling is file-based on purpose: the interceptor lives inside the
// workload container and the agent is a different Pod, so a shared hostPath is
// the one channel both can reach without extra privileges.
type GCRQuiescer struct {
	RunDir  string
	DataDir string

	// PollInterval and Timeout bound the wait for data.blob.
	PollInterval time.Duration
	Timeout      time.Duration
}

func NewGCRQuiescer() *GCRQuiescer {
	return &GCRQuiescer{
		RunDir:       envOr("GPU_CR_RUN_DIR", DefaultRunDir),
		DataDir:      envOr("GPU_CR_DATA_DIR", DefaultDataDir),
		PollInterval: 500 * time.Millisecond,
		Timeout:      10 * time.Minute,
	}
}

func (q *GCRQuiescer) Name() string { return "gcrQuiescer" }

// BlobPath is where the interceptor writes the buffer for a given Pod. The
// restore side reconstructs this same path from gpu-cr.io/source-pod-uid.
func (q *GCRQuiescer) BlobPath(podUID string) string {
	return filepath.Join(q.DataDir, podUID, blobFileName)
}

func (q *GCRQuiescer) signalPath(podUID, verb string) string {
	return filepath.Join(q.RunDir, fmt.Sprintf("%s.%s", podUID, verb))
}

// Prepare asks the interceptor to freeze and waits for data.blob to appear.
//
// Waiting for the file rather than for an acknowledgement is deliberate: the
// file existing is the property the rest of the pipeline actually depends on.
func (q *GCRQuiescer) Prepare(ctx context.Context, pod *corev1.Pod, container string) ([]Artifact, error) {
	uid := string(pod.UID)
	logger := log.FromContext(ctx).WithValues("quiescer", q.Name(), "pod", pod.Name)

	if err := os.MkdirAll(q.RunDir, 0o755); err != nil {
		return nil, fmt.Errorf("create run dir %s: %w", q.RunDir, err)
	}
	// A stale remap request from a previous attempt would be read as an ack for
	// this one, so clear it first.
	_ = os.Remove(q.signalPath(uid, "remap"))

	blob := q.BlobPath(uid)
	_ = os.Remove(blob)

	if err := os.WriteFile(q.signalPath(uid, "freeze"), []byte(container+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("signal interceptor to freeze: %w", err)
	}
	logger.Info("freeze signalled, waiting for data.blob", "path", blob)

	if err := waitForFile(ctx, blob, q.PollInterval, q.Timeout); err != nil {
		return nil, fmt.Errorf("data.blob did not appear at %s: %w "+
			"(check LD_PRELOAD and that %s is mounted into the workload)", blob, err, q.RunDir)
	}

	// Size stops changing once the interceptor is done writing.
	if err := waitForQuiet(ctx, blob, q.PollInterval, 30*time.Second); err != nil {
		return nil, fmt.Errorf("data.blob still growing at %s: %w", blob, err)
	}

	logger.Info("data.blob ready", "bytes", fileSize(blob))
	return []Artifact{{Kind: ArtifactBlob, LocalPath: blob}}, nil
}

// Resume tells the interceptor to map the buffers back onto the device so the
// original workload keeps running. Without it the Pod survives the checkpoint
// with GPU memory that is allocated but empty.
func (q *GCRQuiescer) Resume(ctx context.Context, pod *corev1.Pod, container string) error {
	uid := string(pod.UID)
	_ = os.Remove(q.signalPath(uid, "freeze"))
	if err := os.WriteFile(q.signalPath(uid, "remap"), []byte(container+"\n"), 0o644); err != nil {
		return fmt.Errorf("signal interceptor to remap: %w", err)
	}
	log.FromContext(ctx).Info("remap signalled", "pod", pod.Name)
	return nil
}

func waitForFile(ctx context.Context, path string, interval, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// waitForQuiet returns once the file size has stopped changing for two
// consecutive polls.
func waitForQuiet(ctx context.Context, path string, interval, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := int64(-1)
	stable := 0
	for {
		size := fileSize(path)
		if size == last && size > 0 {
			stable++
			if stable >= 2 {
				return nil
			}
		} else {
			stable = 0
		}
		last = size
		if time.Now().After(deadline) {
			return fmt.Errorf("size still changing after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
