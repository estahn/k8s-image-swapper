package backend

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/distribution/registry/api/errcode"
	v2 "github.com/docker/distribution/registry/api/v2"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/docker"
	ctypes "go.podman.io/image/v5/types"
)

// testRegistry is an in-memory OCI registry served over TLS.
type testRegistry struct {
	host string
	srv  *httptest.Server
}

func startRegistry(t *testing.T, certDir string) testRegistry {
	t.Helper()
	srv := httptest.NewTLSServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)

	// DockerCertPath trusts every *.crt file in the directory as a CA.
	host := strings.TrimPrefix(srv.URL, "https://")
	certFile := filepath.Join(certDir, strings.ReplaceAll(host, ":", "_")+".crt")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(certFile, cert, 0o600))

	return testRegistry{host: host, srv: srv}
}

// pushIndex writes a two-platform image index to repo:tag and returns its digest.
func (r testRegistry) pushIndex(t *testing.T, repoTag string) ggcrv1.Hash {
	t.Helper()
	idx := mutate.IndexMediaType(empty.Index, ggcrtypes.OCIImageIndex)
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(512, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:        img,
			Descriptor: ggcrv1.Descriptor{Platform: &ggcrv1.Platform{OS: "linux", Architecture: arch}},
		})
	}
	tag, err := name.NewTag(r.host + "/" + repoTag)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(tag, idx, remote.WithTransport(r.srv.Client().Transport)))
	digest, err := idx.Digest()
	require.NoError(t, err)
	return digest
}

func (r testRegistry) digest(t *testing.T, repoTag string) ggcrv1.Hash {
	t.Helper()
	tag, err := name.NewTag(r.host + "/" + repoTag)
	require.NoError(t, err)
	desc, err := remote.Head(tag, remote.WithTransport(r.srv.Client().Transport))
	require.NoError(t, err)
	return desc.Digest
}

func newTestNative(certDir string) *Native {
	return &Native{CertDir: certDir, MaxRetry: 1, RetryDelay: time.Millisecond}
}

func TestNativeExists(t *testing.T) {
	certDir := t.TempDir()
	reg := startRegistry(t, certDir)
	reg.pushIndex(t, "library/app:1.0")
	n := newTestNative(certDir)
	ctx := context.Background()

	tests := []struct {
		name string
		ref  string
		want bool
	}{
		{name: "existing image", ref: "library/app:1.0", want: true},
		{name: "missing tag", ref: "library/app:2.0", want: false},
		{name: "missing repository", ref: "library/missing:1.0", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := n.Exists(ctx, mustRef(t, reg.host+"/"+tt.ref), Credentials{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNativeExistsUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	host := strings.TrimPrefix(srv.URL, "https://")
	srv.Close()

	exists, err := newTestNative(t.TempDir()).Exists(context.Background(), mustRef(t, host+"/library/app:1.0"), Credentials{})
	require.Error(t, err, "a registry that can't be reached is an error, not a missing image")
	assert.False(t, exists)
}

func TestNativeExistsUntrustedCertificate(t *testing.T) {
	reg := startRegistry(t, t.TempDir())
	reg.pushIndex(t, "library/app:1.0")

	// A backend without the registry's CA must not trust it.
	_, err := newTestNative(t.TempDir()).Exists(context.Background(), mustRef(t, reg.host+"/library/app:1.0"), Credentials{})
	require.Error(t, err)
}

func TestNativeCopy(t *testing.T) {
	certDir := t.TempDir()
	src := startRegistry(t, certDir)
	dst := startRegistry(t, certDir)
	want := src.pushIndex(t, "library/app:1.0")
	n := newTestNative(certDir)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	srcRef := mustRef(t, src.host+"/library/app:1.0")
	dstRef := mustRef(t, dst.host+"/docker.io/library/app:1.0")

	require.NoError(t, n.Copy(ctx, srcRef, Credentials{}, dstRef, Credentials{}))

	// All platforms are copied unchanged, so the index digest is the same.
	assert.Equal(t, want, dst.digest(t, "docker.io/library/app:1.0"))

	exists, err := n.Exists(ctx, dstRef, Credentials{})
	require.NoError(t, err)
	assert.True(t, exists)

	err = n.Copy(ctx, mustRef(t, src.host+"/library/missing:1.0"), Credentials{}, dstRef, Credentials{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "library/missing:1.0")
}

func TestNativeSystemContext(t *testing.T) {
	n := &Native{CertDir: "/certs"}

	sc := n.systemContext(Credentials{Creds: "AWS:pass:with:colons", AuthFile: "/ignored"})
	assert.Equal(t, &ctypes.DockerAuthConfig{Username: "AWS", Password: "pass:with:colons"}, sc.DockerAuthConfig)
	assert.Empty(t, sc.AuthFilePath)
	assert.Equal(t, "/certs", sc.DockerCertPath)
	assert.Equal(t, "linux", sc.OSChoice)

	sc = n.systemContext(Credentials{AuthFile: "/auth.json"})
	assert.Nil(t, sc.DockerAuthConfig)
	assert.Equal(t, "/auth.json", sc.AuthFilePath)

	sc = n.systemContext(Credentials{})
	assert.Equal(t, &ctypes.DockerAuthConfig{}, sc.DockerAuthConfig, "no credentials means anonymous access")
	assert.Equal(t, ctypes.OptionalBoolUndefined, sc.DockerInsecureSkipTLSVerify)

	sc = n.systemContext(Credentials{InsecureSkipTLSVerify: true})
	assert.Equal(t, ctypes.OptionalBoolTrue, sc.DockerInsecureSkipTLSVerify)
}

func TestIsNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "manifest unknown", err: fmt.Errorf("reading manifest: %w", v2.ErrorCodeManifestUnknown.WithMessage("manifest unknown")), want: true},
		{name: "name unknown", err: fmt.Errorf("reading manifest: %w", v2.ErrorCodeNameUnknown.WithMessage("repository does not exist")), want: true},
		{name: "unknown code with not found message", err: errcode.ErrorCodeUnknown.WithMessage("Not Found"), want: true},
		{name: "plain 404", err: fmt.Errorf("ping: %w", docker.UnexpectedHTTPStatusError{StatusCode: http.StatusNotFound}), want: true},
		{name: "unauthorized", err: errcode.ErrorCodeUnauthorized.WithMessage("denied"), want: false},
		{name: "server error", err: docker.UnexpectedHTTPStatusError{StatusCode: http.StatusInternalServerError}, want: false},
		{name: "other error", err: errors.New("connection refused"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNotFound(tt.err))
		})
	}
}

func TestNew(t *testing.T) {
	b, err := New(NameNative)
	require.NoError(t, err)
	assert.IsType(t, &Native{}, b)

	t.Setenv("PATH", t.TempDir())
	_, err = New(NameSkopeo)
	require.Error(t, err, "skopeo must be on PATH")

	bin, _ := fakeSkopeo(t, "0")
	t.Setenv("PATH", filepath.Dir(bin))
	b, err = New(NameSkopeo)
	require.NoError(t, err)
	assert.IsType(t, &Skopeo{}, b)

	_, err = New("docker")
	require.Error(t, err)
}

// TestNativeCopyDigestToTag copies an image pinned by digest to a tag, which
// is how an image given as `image:tag@digest` is copied, and checks that the
// tag is set and the digest kept.
func TestNativeCopyDigestToTag(t *testing.T) {
	certDir := t.TempDir()
	src := startRegistry(t, certDir)
	dst := startRegistry(t, certDir)
	want := src.pushIndex(t, "library/app:1.0")
	n := newTestNative(certDir)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	srcRef := mustRef(t, src.host+"/library/app@"+want.String())
	dstRef := mustRef(t, dst.host+"/docker.io/library/app:1.0")

	require.NoError(t, n.Copy(ctx, srcRef, Credentials{}, dstRef, Credentials{}))
	assert.Equal(t, want, dst.digest(t, "docker.io/library/app:1.0"))
}

// TestNativeDigest checks that Digest finds a changed source image with HEAD
// requests only: Docker Hub counts manifest GETs as pulls, but not HEADs.
func TestNativeDigest(t *testing.T) {
	certDir := t.TempDir()
	src := startRegistry(t, certDir)
	dst := startRegistry(t, certDir)

	// Count the manifest requests the source registry receives, by method.
	var mu sync.Mutex
	manifestRequests := map[string]int{}
	countRequests := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		counted := maps.Clone(manifestRequests)
		clear(manifestRequests)
		return counted
	}
	handler := src.srv.Config.Handler
	src.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			mu.Lock()
			manifestRequests[r.Method]++
			mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	})

	n := newTestNative(certDir)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	srcRef := mustRef(t, src.host+"/library/app:latest")
	dstRef := mustRef(t, dst.host+"/docker.io/library/app:latest")

	first := src.pushIndex(t, "library/app:latest")
	require.NoError(t, n.Copy(ctx, srcRef, Credentials{}, dstRef, Credentials{}))
	countRequests()

	srcDigest, err := n.Digest(ctx, srcRef, Credentials{})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{http.MethodHead: 1}, countRequests(), "the digest is read without downloading the manifest")
	assert.Equal(t, first.String(), srcDigest.String())

	dstDigest, err := n.Digest(ctx, dstRef, Credentials{})
	require.NoError(t, err)
	assert.Equal(t, srcDigest, dstDigest, "a copied image has the digest of its source")

	second := src.pushIndex(t, "library/app:latest")
	countRequests()
	srcDigest, err = n.Digest(ctx, srcRef, Credentials{})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{http.MethodHead: 1}, countRequests())
	assert.Equal(t, second.String(), srcDigest.String())
	assert.NotEqual(t, srcDigest, dstDigest, "a new push to the tag changes the digest")

	_, err = n.Digest(ctx, mustRef(t, src.host+"/library/missing:latest"), Credentials{})
	require.Error(t, err)
}
