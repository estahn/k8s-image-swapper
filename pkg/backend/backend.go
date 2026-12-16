// Package backend copies container images between registries and checks
// whether an image exists in a registry.
package backend

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
	ctypes "go.podman.io/image/v5/types"
)

// Credentials selects how a backend authenticates against a registry.
// When AuthFile and Creds are empty the registry is accessed anonymously.
type Credentials struct {
	// AuthFile is the path of a containers auth file (the docker config.json format).
	AuthFile string
	// Creds is "USERNAME[:PASSWORD]" for the registry.
	Creds string
	// InsecureSkipTLSVerify disables TLS certificate verification for the registry.
	InsecureSkipTLSVerify bool
}

// Backend inspects and copies images.
type Backend interface {
	// Exists reports whether the image exists in its registry. A missing image
	// or repository is not an error.
	Exists(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (bool, error)
	// Digest returns the digest of the image's manifest, or of its manifest
	// list for a multi-architecture image. It asks the registry with a HEAD
	// request, which Docker Hub does not count as a pull.
	Digest(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (digest.Digest, error)
	// Copy copies the image from src to dest, by default with all its architectures.
	// When src is pinned by digest the copy keeps that digest, or fails, so
	// dest can be pushed by tag and still be pulled by the same digest.
	Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error
}

// Names of the backends accepted by New.
const (
	NameSkopeo = "skopeo"
	NameNative = "native"
)

// pinnedByDigest reports whether ref names its image by digest.
func pinnedByDigest(ref ctypes.ImageReference) bool {
	_, ok := ref.DockerReference().(reference.Canonical)
	return ok
}

// Options configures a backend created by New.
type Options struct {
	// Architectures limits which Linux images of a multi-architecture image
	// are copied. Empty copies all of them. Only the native backend supports it.
	Architectures []string
}

// New returns the backend with the given name.
func New(name string, opts Options) (Backend, error) {
	switch name {
	case NameSkopeo:
		if len(opts.Architectures) > 0 {
			return nil, fmt.Errorf("image backend %q can't limit the copied architectures, use %q", name, NameNative)
		}
		s := NewSkopeo()
		if _, err := exec.LookPath(s.Binary); err != nil {
			return nil, fmt.Errorf("image backend %q needs the skopeo binary: %w", name, err)
		}
		return s, nil
	case NameNative:
		n := NewNative()
		n.Architectures = opts.Architectures
		return n, nil
	default:
		return nil, fmt.Errorf("unknown image backend %q, valid backends: %s, %s", name, NameNative, NameSkopeo)
	}
}
