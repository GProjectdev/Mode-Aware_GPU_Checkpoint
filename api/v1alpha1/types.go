// Package v1alpha1 holds the checkpoint-side API.
//
// The shape follows one rule: mode is a value, so it is a field. A separate
// AppCheckpoint kind would differ from GPUCheckpoint by exactly one derivable
// value (the FluidCR endpoint, which is <podIP>:8298), and that is not worth a
// second CRD, controller, RBAC set and webhook match.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

const (
	GroupName = "gpu-cr.io"
	Version   = "v1alpha1"

	// LabelWorkloadCheckpoint ties a GPUCheckpoint back to its parent so the
	// controller can list children without a field selector.
	LabelWorkloadCheckpoint = "gpu-cr.io/workload-checkpoint"
	// LabelNode lets each agent watch only its own node's work.
	LabelNode = "gpu-cr.io/node"
)

var (
	GroupVersion  = schema.GroupVersion{Group: GroupName, Version: Version}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

func init() {
	SchemeBuilder.Register(
		&WorkloadCheckpoint{}, &WorkloadCheckpointList{},
		&GPUCheckpoint{}, &GPUCheckpointList{},
	)
}

// Mode selects which quiescer runs before the CRIU dump. Everything after the
// dump is identical for both.
type Mode string

const (
	// ModeSystem is GCR interceptor + CRIUgpu. Produces tar AND data.blob.
	ModeSystem Mode = "system"
	// ModeApplication is FluidCR. The GPU is torn down before the dump, so the
	// tar is the whole checkpoint.
	ModeApplication Mode = "application"
)

type Phase string

const (
	PhasePending      Phase = "Pending"
	PhaseRunning      Phase = "Running"
	PhaseQuiescing    Phase = "Quiescing"
	PhaseSnapshotting Phase = "Snapshotting"
	PhaseUploading    Phase = "Uploading"
	PhaseCompleted    Phase = "Completed"
	PhaseFailed       Phase = "Failed"
)

// StorageRef is where checkpoints go. Three fields, inline — they compose into
// Status.CheckpointURI, which is why the restore side needs no second copy of
// this information.
type StorageRef struct {
	// +kubebuilder:validation:Enum=local;nfs;s3;http
	Type string `json:"type"`
	// Endpoint is "none" when there is no external server (always so for local).
	Endpoint string `json:"endpoint,omitempty"`
	Path     string `json:"path"`
}

type WorkloadRef struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

type PodRef struct {
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
	NodeName  string `json:"nodeName"`
	Container string `json:"container"`
}

// IdentityKind records what a later restore could match this checkpoint on.
// Deployment and ReplicaSet Pods have no stable identifier, so it is None
// there — the field exists so that fact is recorded rather than assumed away.
type IdentityKind string

const (
	IdentityNone               IdentityKind = "None"
	IdentityPodName            IdentityKind = "PodName"
	IdentityStatefulSetOrdinal IdentityKind = "StatefulSetOrdinal"
	IdentityJobIndex           IdentityKind = "JobIndex"
	IdentityLineage            IdentityKind = "Lineage"
)

type Identity struct {
	Kind  IdentityKind `json:"kind,omitempty"`
	Value string       `json:"value,omitempty"`
}

// ---------------------------------------------------------------- Workload

type WorkloadCheckpointSpec struct {
	WorkloadRef WorkloadRef `json:"workloadRef"`
	Container   string      `json:"container"`
	// +kubebuilder:validation:Enum=system;application
	Mode       Mode       `json:"mode"`
	StorageRef StorageRef `json:"storageRef"`
	// Schedule is a cron expression. Empty means run once, immediately.
	Schedule string `json:"schedule,omitempty"`
	Suspend  bool   `json:"suspend,omitempty"`
}

type InstanceStatus struct {
	PodName          string `json:"podName,omitempty"`
	GPUCheckpointRef string `json:"gpuCheckpointRef,omitempty"`
	Phase            Phase  `json:"phase,omitempty"`
	Message          string `json:"message,omitempty"`
}

type WorkloadCheckpointStatus struct {
	Phase              Phase              `json:"phase,omitempty"`
	LastScheduleTime   *metav1.Time       `json:"lastScheduleTime,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Message            string             `json:"message,omitempty"`
	Instances          []InstanceStatus   `json:"instances,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type WorkloadCheckpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkloadCheckpointSpec   `json:"spec,omitempty"`
	Status WorkloadCheckpointStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type WorkloadCheckpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkloadCheckpoint `json:"items"`
}

// --------------------------------------------------------------------- GPU

type GPUCheckpointSpec struct {
	WorkloadCheckpointRef LocalRef `json:"workloadCheckpointRef"`
	PodRef                PodRef   `json:"podRef"`
	// +kubebuilder:validation:Enum=system;application
	Mode Mode `json:"mode"`

	// StorageRef and Schedule are stamped down from the parent so the node
	// agent can act on this object alone. No cross-object read means less RBAC
	// and a simpler reconcile.
	StorageRef StorageRef `json:"storageRef"`
	Schedule   string     `json:"schedule,omitempty"`
}

type LocalRef struct {
	Name string `json:"name"`
}

type SizeBytes struct {
	Tar  int64 `json:"tar,omitempty"`
	Blob int64 `json:"blob,omitempty"`
}

type GPUCheckpointStatus struct {
	Phase Phase `json:"phase,omitempty"`

	// The restore contract. These three, and nothing else, become Pod
	// annotations on the restore side.
	Mode          Mode   `json:"mode,omitempty"`
	CheckpointURI string `json:"checkpointURI,omitempty"`
	SourcePodUID  string `json:"sourcePodUID,omitempty"`
	// data.blob is deliberately absent: same stem, .blob suffix, derived.

	Identity  *Identity  `json:"identity,omitempty"`
	SizeBytes *SizeBytes `json:"sizeBytes,omitempty"`

	StartedAt          *metav1.Time       `json:"startedAt,omitempty"`
	CompletedAt        *metav1.Time       `json:"completedAt,omitempty"`
	Message            string             `json:"message,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type GPUCheckpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUCheckpointSpec   `json:"spec,omitempty"`
	Status GPUCheckpointStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GPUCheckpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUCheckpoint `json:"items"`
}

// Terminal reports whether no further work will happen on this object.
func (s GPUCheckpointStatus) Terminal() bool {
	return s.Phase == PhaseCompleted || s.Phase == PhaseFailed
}

var (
	_ runtime.Object = &WorkloadCheckpoint{}
	_ runtime.Object = &WorkloadCheckpointList{}
	_ runtime.Object = &GPUCheckpoint{}
	_ runtime.Object = &GPUCheckpointList{}
)
