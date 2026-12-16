package registry

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/dgraph-io/ristretto"
	"github.com/opencontainers/go-digest"
	"github.com/rs/zerolog/log"
	"go.podman.io/image/v5/docker/reference"
	ctypes "go.podman.io/image/v5/types"

	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
)

// GenericClient is a registry client for any registry that implements the
// OCI distribution API and accepts a username and password, e.g. Harbor,
// Azure Container Registry, Quay or a self-hosted registry. Repositories are
// expected to be created on push, so CreateRepository does nothing.
type GenericClient struct {
	domain      string
	credentials string
	skipTLS     bool
	backend     backend.Backend
	cache       *ristretto.Cache
	cacheConfig config.Cache
}

// NewGenericClient returns a client for the registry in clientConfig. Images
// are inspected and copied with imageBackend, or the default backend if nil.
func NewGenericClient(clientConfig config.Generic, cacheConfig config.Cache, imageBackend backend.Backend) (*GenericClient, error) {
	password := clientConfig.Password
	if clientConfig.PasswordFile != "" {
		b, err := os.ReadFile(clientConfig.PasswordFile)
		if err != nil {
			return nil, fmt.Errorf("reading password file of registry %s: %w", clientConfig.Domain, err)
		}
		password = strings.TrimRight(string(b), "\r\n")
	}

	credentials := ""
	if clientConfig.Username != "" {
		credentials = clientConfig.Username + ":" + password
	}

	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e7,     // number of keys to track frequency of (10M).
		MaxCost:     1 << 30, // maximum cost of cache (1GB).
		BufferItems: 64,      // number of keys per Get buffer.
	})
	if err != nil {
		return nil, err
	}

	if clientConfig.InsecureSkipTLSVerify {
		log.Warn().Str("registry", clientConfig.Domain).Msg("TLS certificate verification is disabled for this registry")
	}

	return &GenericClient{
		domain:      clientConfig.Domain,
		credentials: credentials,
		skipTLS:     clientConfig.InsecureSkipTLSVerify,
		backend:     backendOrDefault(imageBackend),
		cache:       cache,
		cacheConfig: cacheConfig,
	}, nil
}

func (g *GenericClient) creds() backend.Credentials {
	return backend.Credentials{Creds: g.credentials, InsecureSkipTLSVerify: g.skipTLS}
}

// CreateRepository does nothing: generic registries create repositories on push.
func (g *GenericClient) CreateRepository(ctx context.Context, name string) error {
	return nil
}

func (g *GenericClient) RepositoryExists() bool {
	panic("implement me")
}

func (g *GenericClient) CopyImage(ctx context.Context, srcRef ctypes.ImageReference, srcCreds string, destRef ctypes.ImageReference, destCreds string) error {
	src := backend.Credentials{AuthFile: srcCreds}
	// Images from this registry itself are read with its own credentials.
	if g.IsOrigin(srcRef) {
		src = g.creds()
	}

	dest := backend.Credentials{Creds: destCreds}
	if g.IsOrigin(destRef) {
		dest.InsecureSkipTLSVerify = g.skipTLS
	}

	return g.backend.Copy(ctx, srcRef, src, destRef, dest)
}

// ImageDigest returns the digest of the image, using the client's credentials
// for images in this registry and the auth file srcCreds for others.
func (g *GenericClient) ImageDigest(ctx context.Context, imageRef ctypes.ImageReference, srcCreds string) (digest.Digest, error) {
	creds := backend.Credentials{AuthFile: srcCreds}
	if g.IsOrigin(imageRef) {
		creds = g.creds()
	}
	return g.backend.Digest(ctx, imageRef, creds)
}

func (g *GenericClient) PullImage() error {
	panic("implement me")
}

func (g *GenericClient) PutImage() error {
	panic("implement me")
}

// ForgetImage drops imageRef from the image existence cache.
func (g *GenericClient) ForgetImage(imageRef ctypes.ImageReference) {
	g.cache.Del(imageRef.DockerReference().String())
}

func (g *GenericClient) ImageExists(ctx context.Context, imageRef ctypes.ImageReference) bool {
	ref := imageRef.DockerReference().String()
	if g.cacheConfig.Enabled() {
		if _, found := g.cache.Get(ref); found {
			log.Ctx(ctx).Trace().Str("ref", ref).Msg("found in cache")
			return true
		}
	}

	exists, err := g.backend.Exists(ctx, imageRef, g.creds())
	if err != nil {
		log.Ctx(ctx).Err(err).Str("ref", ref).Msg("unable to check if the image exists")
		return false
	}
	if !exists {
		return false
	}

	if g.cacheConfig.Enabled() {
		g.cache.SetWithTTL(ref, "", 1, g.cacheConfig.EntryTTL())
	}

	return true
}

// Endpoint returns the registry domain, e.g. "registry.example.com:5000".
func (g *GenericClient) Endpoint() string {
	return g.domain
}

// Credentials returns "username:password", or "" for anonymous access.
func (g *GenericClient) Credentials() string {
	return g.credentials
}

// IsOrigin returns true if the reference points to this registry.
func (g *GenericClient) IsOrigin(imageRef ctypes.ImageReference) bool {
	return reference.Domain(imageRef.DockerReference()) == g.domain
}
