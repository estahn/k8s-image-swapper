package registry

import (
	"context"
	"io"
	stdlog "log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
)

func TestNewGenericClientCredentials(t *testing.T) {
	passwordFile := filepath.Join(t.TempDir(), "password")
	require.NoError(t, os.WriteFile(passwordFile, []byte("from-file\n"), 0o600))

	tests := []struct {
		name string
		cfg  config.Generic
		want string
	}{
		{name: "anonymous", cfg: config.Generic{Domain: "registry.example.com"}, want: ""},
		{name: "password", cfg: config.Generic{Domain: "registry.example.com", Username: "user", Password: "pass"}, want: "user:pass"},
		{name: "password file", cfg: config.Generic{Domain: "registry.example.com", Username: "user", PasswordFile: passwordFile}, want: "user:from-file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewGenericClient(tt.cfg, config.Cache{}, &fakeBackend{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, client.Credentials())
			assert.Equal(t, "registry.example.com", client.Endpoint())
		})
	}

	_, err := NewGenericClient(config.Generic{Domain: "registry.example.com", Username: "user", PasswordFile: "/does/not/exist"}, config.Cache{}, &fakeBackend{})
	require.Error(t, err)
}

func TestGenericClientBackendCalls(t *testing.T) {
	fb := &fakeBackend{exists: true}
	client, err := NewGenericClient(config.Generic{
		Domain:                "registry.example.com:5000",
		Username:              "user",
		Password:              "pass",
		InsecureSkipTLSVerify: true,
	}, config.Cache{TTL: time.Hour}, fb)
	require.NoError(t, err)
	ctx := context.Background()

	dest := mustRef(t, "registry.example.com:5000/docker.io/library/nginx:latest")
	src := mustRef(t, "docker.io/library/nginx:latest")
	ownSrc := mustRef(t, "registry.example.com:5000/team/app:1.0")

	assert.True(t, client.IsOrigin(dest))
	assert.False(t, client.IsOrigin(src))
	assert.False(t, client.IsOrigin(mustRef(t, "registry.example.com/team/app:1.0")), "the port is part of the domain")

	assert.True(t, client.ImageExists(ctx, dest))
	client.cache.Wait()
	assert.True(t, client.ImageExists(ctx, dest), "second lookup is served from the cache")
	assert.Equal(t, []backend.Credentials{{Creds: "user:pass", InsecureSkipTLSVerify: true}}, fb.existsCalls)

	require.NoError(t, client.CreateRepository(ctx, "docker.io/library/nginx"))

	require.NoError(t, client.CopyImage(ctx, src, "/tmp/auth.json", dest, client.Credentials()))
	require.NoError(t, client.CopyImage(ctx, ownSrc, "/tmp/auth.json", dest, client.Credentials()))
	assert.Equal(t, [][2]backend.Credentials{
		{{AuthFile: "/tmp/auth.json"}, {Creds: "user:pass", InsecureSkipTLSVerify: true}},
		{{Creds: "user:pass", InsecureSkipTLSVerify: true}, {Creds: "user:pass", InsecureSkipTLSVerify: true}},
	}, fb.copyCalls)
}

func TestNewClientGeneric(t *testing.T) {
	client, err := NewClient(config.Registry{Type: "generic", Generic: config.Generic{Domain: "registry.example.com"}}, config.Cache{}, &fakeBackend{})
	require.NoError(t, err)
	assert.IsType(t, &GenericClient{}, client)

	dockerConfig, err := GenerateDockerConfig(&GenericClient{domain: "registry.example.com", credentials: "user:pass"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"auths":{"registry.example.com":{"auth":"dXNlcjpwYXNz"}}}`, string(dockerConfig))
}

// TestGenericClientNativeInsecureSkipTLSVerify copies an image within a
// registry whose certificate is not trusted, which only works because the
// client disables TLS verification for it.
func TestGenericClientNativeInsecureSkipTLSVerify(t *testing.T) {
	host, srv := startTestRegistry(t)
	img, err := random.Image(512, 1)
	require.NoError(t, err)
	tag, err := name.NewTag(host + "/team/app:1.0")
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, img, remote.WithTransport(srv.Client().Transport)))

	src := mustRef(t, host+"/team/app:1.0")
	dest := mustRef(t, host+"/docker.io/team/app:1.0")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	native := &backend.Native{MaxRetry: 0}

	verifying, err := NewGenericClient(config.Generic{Domain: host}, config.Cache{}, native)
	require.NoError(t, err)
	require.Error(t, verifying.CopyImage(ctx, src, "", dest, verifying.Credentials()), "an untrusted certificate must be rejected")

	insecure, err := NewGenericClient(config.Generic{Domain: host, InsecureSkipTLSVerify: true}, config.Cache{}, native)
	require.NoError(t, err)
	assert.False(t, insecure.ImageExists(ctx, dest))
	require.NoError(t, insecure.CopyImage(ctx, src, "", dest, insecure.Credentials()))
	assert.True(t, insecure.ImageExists(ctx, dest))
}

// startTestRegistry runs an in-memory OCI registry over TLS with a
// self-signed certificate and returns its host:port.
func startTestRegistry(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(ggcrregistry.New(ggcrregistry.Logger(stdlog.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "https://"), srv
}
