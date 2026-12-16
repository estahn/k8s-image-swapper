package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/estahn/k8s-image-swapper/v2/pkg/types"

	"github.com/opencontainers/go-digest"
	ctypes "go.podman.io/image/v5/types"
)

// Client provides methods required to be implemented by the various target registry clients, e.g. ECR, Docker, Quay.
type Client interface {
	CreateRepository(ctx context.Context, name string) error
	RepositoryExists() bool
	CopyImage(ctx context.Context, src ctypes.ImageReference, srcCreds string, dest ctypes.ImageReference, destCreds string) error
	PullImage() error
	PutImage() error
	ImageExists(ctx context.Context, ref ctypes.ImageReference) bool
	// ForgetImage drops ref from the image existence cache, so the next
	// ImageExists call asks the registry again.
	ForgetImage(ref ctypes.ImageReference)
	// ImageDigest returns the digest of the image, uncached. Images in this
	// registry are read with its own credentials, others with the auth file
	// at srcCreds, the same as the source of CopyImage.
	ImageDigest(ctx context.Context, ref ctypes.ImageReference, srcCreds string) (digest.Digest, error)

	// Endpoint returns the domain of the registry
	Endpoint() string
	Credentials() string

	// IsOrigin returns true if the imageRef originates from this registry
	IsOrigin(imageRef ctypes.ImageReference) bool
}

type DockerConfig struct {
	AuthConfigs map[string]AuthConfig `json:"auths"`
}

type AuthConfig struct {
	Auth string `json:"auth,omitempty"`
}

// NewClient returns a registry client ready for use without the need to specify an implementation.
// cache controls how long the existence of an image in the registry is remembered.
// imageBackend inspects and copies images; nil selects the default backend.
func NewClient(r config.Registry, cache config.Cache, imageBackend backend.Backend) (Client, error) {
	if err := config.CheckRegistryConfiguration(r); err != nil {
		return nil, err
	}

	registry, err := types.ParseRegistry(r.Type)
	if err != nil {
		return nil, err
	}

	switch registry {
	case types.RegistryAWS:
		return NewECRClient(r.AWS, cache, imageBackend)
	case types.RegistryGCP:
		return NewGARClient(r.GCP, cache, imageBackend)
	case types.RegistryGeneric:
		return NewGenericClient(r.Generic, cache, imageBackend)
	default:
		return nil, fmt.Errorf(`registry of type "%s" is not supported`, r.Type)
	}
}

func GenerateDockerConfig(c Client) ([]byte, error) {
	dockerConfig := DockerConfig{
		AuthConfigs: map[string]AuthConfig{
			c.Endpoint(): {
				Auth: base64.StdEncoding.EncodeToString([]byte(c.Credentials())),
			},
		},
	}

	dockerConfigJson, err := json.Marshal(dockerConfig)
	if err != nil {
		return []byte{}, err
	}

	return dockerConfigJson, nil
}

// offlineBackend is the backend of the mock and dummy clients. It reports
// every image as missing and fails every copy, without network access.
type offlineBackend struct{}

func (offlineBackend) Exists(context.Context, ctypes.ImageReference, backend.Credentials) (bool, error) {
	return false, nil
}

func (offlineBackend) Digest(context.Context, ctypes.ImageReference, backend.Credentials) (digest.Digest, error) {
	return "", errors.New("image lookups are not available in mock registry clients")
}

func (offlineBackend) Copy(context.Context, ctypes.ImageReference, backend.Credentials, ctypes.ImageReference, backend.Credentials) error {
	return errors.New("image copy is not available in mock registry clients")
}

// backendOrDefault returns b, or the default backend if b is nil.
func backendOrDefault(b backend.Backend) backend.Backend {
	if b == nil {
		return backend.NewNative()
	}
	return b
}
