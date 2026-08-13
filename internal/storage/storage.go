// Package storage turns the three StorageRef fields into a checkpoint URI and
// moves artifacts there.
//
// The composition is the whole reason the restore side needs no storage
// descriptor of its own: type + endpoint + path collapse into one URI that
// already carries scheme, host and path.
package storage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/api/v1alpha1"
)

// Backend is what a StorageRef resolves to.
type Backend struct {
	Type     string
	Endpoint string
	Path     string
}

func From(ref v1alpha1.StorageRef) Backend {
	return Backend{
		Type:     strings.ToLower(strings.TrimSpace(ref.Type)),
		Endpoint: strings.TrimSpace(ref.Endpoint),
		Path:     strings.TrimRight(strings.TrimSpace(ref.Path), "/"),
	}
}

func (b Backend) hasEndpoint() bool {
	return b.Endpoint != "" && !strings.EqualFold(b.Endpoint, "none")
}

// URIPrefix renders the scheme+host+root part of every artifact URI.
//
//	nfs   + 10.178.0.14 + /mnt/nfs/gcr            -> nfs://10.178.0.14/mnt/nfs/gcr
//	local + none        + /var/lib/gcr-checkpoint -> hostpath:///var/lib/gcr-checkpoint
func (b Backend) URIPrefix() (string, error) {
	switch b.Type {
	case "local":
		// hostpath:// keeps the triple-slash form the runtime already accepts.
		return "hostpath://" + b.Path, nil
	case "nfs", "s3", "http":
		if !b.hasEndpoint() {
			return "", fmt.Errorf("storage type %q needs an endpoint", b.Type)
		}
		return fmt.Sprintf("%s://%s%s", b.Type, b.Endpoint, b.Path), nil
	default:
		return "", fmt.Errorf("unknown storage type %q", b.Type)
	}
}

// URIFor renders the URI an artifact will have once uploaded.
func (b Backend) URIFor(name string) (string, error) {
	prefix, err := b.URIPrefix()
	if err != nil {
		return "", err
	}
	return prefix + "/" + name, nil
}

// LocalRoot is the filesystem path the backend writes through, for the backends
// that are filesystem-backed. An NFS export is expected to be mounted into the
// agent at the same path — that is what makes nfs a plain copy here.
func (b Backend) LocalRoot() (string, bool) {
	switch b.Type {
	case "local", "nfs":
		return b.Path, true
	default:
		return "", false
	}
}

// Put moves one artifact into the backend and returns its URI. src is consumed:
// on success it no longer exists at the old path.
func (b Backend) Put(src, name string) (string, error) {
	root, ok := b.LocalRoot()
	if !ok {
		// s3/http need a client and credentials; deliberately not faked here so
		// that a misconfiguration fails loudly rather than silently dropping a
		// checkpoint.
		return "", fmt.Errorf("storage type %q is not implemented yet", b.Type)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("create storage root %s: %w", root, err)
	}
	dst := filepath.Join(root, name)
	if err := move(src, dst); err != nil {
		return "", err
	}
	return b.URIFor(name)
}

// move prefers rename and falls back to copy, because the kubelet writes
// checkpoints under /var/lib/kubelet and the destination is usually a different
// filesystem.
func move(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return fmt.Errorf("copy %s -> %s: %w", src, dst, err)
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return fmt.Errorf("close %s: %w", dst, err)
	}
	if err := os.Remove(src); err != nil {
		// The artifact is safely at the destination; leaving the source behind
		// wastes space but is not a failure.
		return nil
	}
	return nil
}

// BlobNameFor derives the blob name from the tar name. This is the convention
// the runtime relies on when staging a system-mode checkpoint, which is why
// the blob location is not a field anywhere in the API.
func BlobNameFor(tarName string) string {
	return strings.TrimSuffix(tarName, ".tar") + ".blob"
}

// Size returns the file size, or 0 if it cannot be determined.
func Size(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
