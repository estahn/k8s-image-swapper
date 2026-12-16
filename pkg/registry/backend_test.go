package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/transports/alltransports"
	ctypes "go.podman.io/image/v5/types"

	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
)

// fakeBackend records the calls it receives and answers with fixed results.
type fakeBackend struct {
	mu        sync.Mutex
	exists    bool
	existsErr error
	copyErr   error

	existsCalls []backend.Credentials
	copyCalls   [][2]backend.Credentials
	digestCalls []backend.Credentials
}

func (f *fakeBackend) Digest(_ context.Context, _ ctypes.ImageReference, creds backend.Credentials) (digest.Digest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digestCalls = append(f.digestCalls, creds)
	return "sha256:0000000000000000000000000000000000000000000000000000000000000000", nil
}

func (f *fakeBackend) Exists(_ context.Context, _ ctypes.ImageReference, creds backend.Credentials) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existsCalls = append(f.existsCalls, creds)
	return f.exists, f.existsErr
}

func (f *fakeBackend) Copy(_ context.Context, _ ctypes.ImageReference, srcCreds backend.Credentials, _ ctypes.ImageReference, destCreds backend.Credentials) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copyCalls = append(f.copyCalls, [2]backend.Credentials{srcCreds, destCreds})
	return f.copyErr
}

func mustRef(t *testing.T, name string) ctypes.ImageReference {
	t.Helper()
	ref, err := alltransports.ParseImageName("docker://" + name)
	require.NoError(t, err)
	return ref
}

// TestClientsPassCredentialsToBackend checks which credentials the registry
// clients hand to the backend for inspecting and copying images.
func TestClientsPassCredentialsToBackend(t *testing.T) {
	src := mustRef(t, "docker.io/library/nginx:latest")
	garSrc := mustRef(t, "us-central1-docker.pkg.dev/project/repo/nginx:latest")
	dest := mustRef(t, "12345678912.dkr.ecr.us-east-1.amazonaws.com/docker.io/library/nginx:latest")

	t.Run("ecr", func(t *testing.T) {
		fb := &fakeBackend{exists: true}
		client := &ECRClient{authToken: []byte("AWS:token"), backend: fb}

		assert.True(t, client.ImageExists(context.Background(), dest))
		require.NoError(t, client.CopyImage(context.Background(), src, "/tmp/auth.json", dest, "AWS:token"))

		assert.Equal(t, []backend.Credentials{{Creds: "AWS:token"}}, fb.existsCalls)
		assert.Equal(t, [][2]backend.Credentials{{{AuthFile: "/tmp/auth.json"}, {Creds: "AWS:token"}}}, fb.copyCalls)
	})

	t.Run("gar uses its own token for GAR sources", func(t *testing.T) {
		fb := &fakeBackend{exists: false}
		client := &GARClient{authToken: []byte("oauth2accesstoken:tok"), backend: fb}

		assert.False(t, client.ImageExists(context.Background(), dest))
		require.NoError(t, client.CopyImage(context.Background(), src, "/tmp/auth.json", dest, "u:p"))
		require.NoError(t, client.CopyImage(context.Background(), garSrc, "/tmp/auth.json", dest, "u:p"))

		assert.Equal(t, []backend.Credentials{{Creds: "oauth2accesstoken:tok"}}, fb.existsCalls)
		assert.Equal(t, [][2]backend.Credentials{
			{{AuthFile: "/tmp/auth.json"}, {Creds: "u:p"}},
			{{Creds: "oauth2accesstoken:tok"}, {Creds: "u:p"}},
		}, fb.copyCalls)
	})
}

// TestImageExistsBackendError checks that a backend error is reported as a missing image.
func TestImageExistsBackendError(t *testing.T) {
	dest := mustRef(t, "12345678912.dkr.ecr.us-east-1.amazonaws.com/docker.io/library/nginx:latest")
	fb := &fakeBackend{exists: true, existsErr: assert.AnError}

	assert.False(t, (&ECRClient{backend: fb}).ImageExists(context.Background(), dest))
	assert.False(t, (&GARClient{backend: fb}).ImageExists(context.Background(), dest))
}

// TestClientsImageDigestCredentials checks that digests of source images are
// read with the pod's auth file and digests of the registry's own images with
// the registry's credentials.
func TestClientsImageDigestCredentials(t *testing.T) {
	ctx := context.Background()
	src := mustRef(t, "docker.io/library/nginx:latest")

	t.Run("ecr", func(t *testing.T) {
		fb := &fakeBackend{}
		client := &ECRClient{authToken: []byte("AWS:token"), backend: fb, ecrDomain: "12345678912.dkr.ecr.us-east-1.amazonaws.com"}
		_, err := client.ImageDigest(ctx, src, "/tmp/auth.json")
		require.NoError(t, err)
		_, err = client.ImageDigest(ctx, mustRef(t, "12345678912.dkr.ecr.us-east-1.amazonaws.com/docker.io/library/nginx:latest"), "")
		require.NoError(t, err)
		assert.Equal(t, []backend.Credentials{{AuthFile: "/tmp/auth.json"}, {Creds: "AWS:token"}}, fb.digestCalls)
	})

	t.Run("gar", func(t *testing.T) {
		fb := &fakeBackend{}
		client := &GARClient{authToken: []byte("oauth2accesstoken:tok"), backend: fb}
		_, err := client.ImageDigest(ctx, src, "/tmp/auth.json")
		require.NoError(t, err)
		_, err = client.ImageDigest(ctx, mustRef(t, "us-central1-docker.pkg.dev/project/repo/nginx:latest"), "")
		require.NoError(t, err)
		assert.Equal(t, []backend.Credentials{{AuthFile: "/tmp/auth.json"}, {Creds: "oauth2accesstoken:tok"}}, fb.digestCalls)
	})

	t.Run("generic", func(t *testing.T) {
		fb := &fakeBackend{}
		client := &GenericClient{domain: "registry.example.com", credentials: "u:p", skipTLS: true, backend: fb}
		_, err := client.ImageDigest(ctx, src, "/tmp/auth.json")
		require.NoError(t, err)
		_, err = client.ImageDigest(ctx, mustRef(t, "registry.example.com/nginx:latest"), "")
		require.NoError(t, err)
		assert.Equal(t, []backend.Credentials{{AuthFile: "/tmp/auth.json"}, {Creds: "u:p", InsecureSkipTLSVerify: true}}, fb.digestCalls)
	})
}
