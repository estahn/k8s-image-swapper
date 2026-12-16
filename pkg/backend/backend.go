// Package backend copies container images between registries and checks
// whether an image exists in a registry.
package backend

import (
	"context"

	ctypes "go.podman.io/image/v5/types"
)

// Credentials selects how a backend authenticates against a registry.
// When both fields are empty the registry is accessed anonymously.
type Credentials struct {
	// AuthFile is the path of a containers auth file (the docker config.json format).
	AuthFile string
	// Creds is "USERNAME[:PASSWORD]" for the registry.
	Creds string
}

// Backend inspects and copies images.
type Backend interface {
	// Exists reports whether the image exists in its registry. A missing image
	// or repository is not an error.
	Exists(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (bool, error)
	// Copy copies the image, all architectures included, from src to dest.
	Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error
}
