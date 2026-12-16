package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	"github.com/dgraph-io/ristretto"
	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/go-co-op/gocron"
	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
	ctypes "go.podman.io/image/v5/types"
	"google.golang.org/api/option"
	"google.golang.org/api/transport"

	"github.com/rs/zerolog/log"
)

type GARAPI interface{}

type GARClient struct {
	client      GARAPI
	garDomain   string
	cache       *ristretto.Cache
	scheduler   *gocron.Scheduler
	authToken   []byte
	cacheConfig config.Cache
	backend     backend.Backend
}

// NewGARClient returns a client for the Artifact Registry in clientConfig. Images
// are inspected and copied with imageBackend, or the default backend if nil.
func NewGARClient(clientConfig config.GCP, cacheConfig config.Cache, imageBackend backend.Backend) (*GARClient, error) {
	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e7,     // number of keys to track frequency of (10M).
		MaxCost:     1 << 30, // maximum cost of cache (1GB).
		BufferItems: 64,      // number of keys per Get buffer.
	})
	if err != nil {
		panic(err)
	}

	scheduler := gocron.NewScheduler(time.UTC)
	scheduler.StartAsync()

	client := &GARClient{
		client:      nil,
		garDomain:   clientConfig.GarDomain(),
		cache:       cache,
		scheduler:   scheduler,
		cacheConfig: cacheConfig,
		backend:     backendOrDefault(imageBackend),
	}

	if err := client.scheduleTokenRenewal(); err != nil {
		return nil, err
	}

	return client, nil
}

// CreateRepository is empty since repositories are not created for artifact registry
func (e *GARClient) CreateRepository(ctx context.Context, name string) error {
	return nil
}

func (e *GARClient) RepositoryExists() bool {
	panic("implement me")
}

func (e *GARClient) CopyImage(ctx context.Context, srcRef ctypes.ImageReference, srcCreds string, destRef ctypes.ImageReference, destCreds string) error {
	src := backend.Credentials{AuthFile: srcCreds}

	// use client credentials for any source GAR repositories
	if strings.HasSuffix(reference.Domain(srcRef.DockerReference()), "-docker.pkg.dev") {
		src = backend.Credentials{Creds: e.Credentials()}
	}

	return e.backend.Copy(ctx, srcRef, src, destRef, backend.Credentials{Creds: destCreds})
}

// ImageDigest returns the digest of the image, using the client's credentials
// for Artifact Registry images and the auth file srcCreds for others.
func (e *GARClient) ImageDigest(ctx context.Context, imageRef ctypes.ImageReference, srcCreds string) (digest.Digest, error) {
	creds := backend.Credentials{AuthFile: srcCreds}
	if strings.HasSuffix(reference.Domain(imageRef.DockerReference()), "-docker.pkg.dev") {
		creds = backend.Credentials{Creds: e.Credentials()}
	}
	return e.backend.Digest(ctx, imageRef, creds)
}

func (e *GARClient) PullImage() error {
	panic("implement me")
}

func (e *GARClient) PutImage() error {
	panic("implement me")
}

// ForgetImage drops imageRef from the image existence cache.
func (e *GARClient) ForgetImage(imageRef ctypes.ImageReference) {
	e.cache.Del(imageRef.DockerReference().String())
}

func (e *GARClient) ImageExists(ctx context.Context, imageRef ctypes.ImageReference) bool {
	ref := imageRef.DockerReference().String()
	if e.cacheConfig.Enabled() {
		if _, found := e.cache.Get(ref); found {
			log.Ctx(ctx).Trace().Str("ref", ref).Msg("found in cache")
			return true
		}
	}

	exists, err := e.backend.Exists(ctx, imageRef, backend.Credentials{Creds: e.Credentials()})
	if err != nil {
		log.Ctx(ctx).Err(err).Str("ref", ref).Msg("unable to check if the image exists")
		return false
	}
	if !exists {
		log.Ctx(ctx).Trace().Str("ref", ref).Msg("not found in target repository")
		return false
	}

	log.Ctx(ctx).Trace().Str("ref", ref).Msg("found in target repository")

	if e.cacheConfig.Enabled() {
		e.cache.SetWithTTL(ref, "", 1, e.cacheConfig.EntryTTL())
	}

	return true
}

func (e *GARClient) Endpoint() string {
	return e.garDomain
}

// IsOrigin returns true if the references origin is from this registry
func (e *GARClient) IsOrigin(imageRef ctypes.ImageReference) bool {
	return strings.HasPrefix(imageRef.DockerReference().String(), e.Endpoint())
}

// requestAuthToken requests and returns an authentication token from GAR with its expiration date
func (e *GARClient) requestAuthToken() ([]byte, time.Time, error) {
	ctx := context.Background()
	creds, err := transport.Creds(ctx, option.WithScopes(artifactregistry.DefaultAuthScopes()...))
	if err != nil {
		log.Err(err).Msg("generating gcp creds")
		return []byte(""), time.Time{}, err
	}
	token, err := creds.TokenSource.Token()
	if err != nil {
		log.Err(err).Msg("generating token")
		return []byte(""), time.Time{}, err
	}

	return []byte(fmt.Sprintf("oauth2accesstoken:%v", token.AccessToken)), token.Expiry, nil
}

// scheduleTokenRenewal sets a scheduler to execute token renewal before the token expires
func (e *GARClient) scheduleTokenRenewal() error {
	token, expiryAt, err := e.requestAuthToken()
	if err != nil {
		return err
	}

	renewalAt := expiryAt.Add(-2 * time.Minute)
	e.authToken = token

	log.Debug().Time("expiryAt", expiryAt).Time("renewalAt", renewalAt).Msg("auth token set, schedule next token renewal")

	j, _ := e.scheduler.Every(1).StartAt(renewalAt).Do(e.scheduleTokenRenewal)
	j.LimitRunsTo(1)

	return nil
}

func (e *GARClient) Credentials() string {
	return string(e.authToken)
}

func (e *GARClient) DockerConfig() ([]byte, error) {
	dockerConfig := DockerConfig{
		AuthConfigs: map[string]AuthConfig{
			e.garDomain: {
				Auth: base64.StdEncoding.EncodeToString(e.authToken),
			},
		},
	}

	dockerConfigJson, err := json.Marshal(dockerConfig)
	if err != nil {
		return []byte{}, err
	}

	return dockerConfigJson, nil
}

func NewMockGARClient(garClient GARAPI, garDomain string) (*GARClient, error) {
	client := &GARClient{
		client:    garClient,
		garDomain: garDomain,
		cache:     nil,
		scheduler: nil,
		authToken: []byte("oauth2accesstoken:mock-gar-client-fake-auth-token"),
		backend:   offlineBackend{},
	}

	return client, nil
}
