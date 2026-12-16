package webhook

import (
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/opencontainers/go-digest"
	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/transports/alltransports"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/estahn/k8s-image-swapper/v2/pkg/registry"
	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

func TestImageSwapper_CopySignatures(t *testing.T) {
	const (
		sourceSHA = digest.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
		otherSHA  = digest.Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")
		source    = "ghcr.io/team/app"
		target    = "registry.example.com/ghcr.io/team/app"
		sigTag    = ":sha256-1111111111111111111111111111111111111111111111111111111111111111"
	)

	tests := []struct {
		name           string
		image          string
		copySignatures bool
		digests        map[string]digest.Digest
		wantCopies     []string
	}{
		{
			name:           "off: only the image is copied",
			image:          source + ":v1",
			copySignatures: false,
			digests:        map[string]digest.Digest{source + ":v1": sourceSHA, target + ":v1": sourceSHA, source + sigTag + ".sig": otherSHA},
			wantCopies:     []string{target + ":v1"},
		},
		{
			name:           "signature and attestation are copied, a missing SBOM is skipped",
			image:          source + ":v1",
			copySignatures: true,
			digests: map[string]digest.Digest{
				source + ":v1": sourceSHA, target + ":v1": sourceSHA,
				source + sigTag + ".sig": otherSHA, source + sigTag + ".att": otherSHA,
			},
			wantCopies: []string{target + ":v1", target + sigTag + ".sig", target + sigTag + ".att"},
		},
		{
			name:           "image pinned by digest",
			image:          source + "@" + sourceSHA.String(),
			copySignatures: true,
			digests: map[string]digest.Digest{
				target + "@" + sourceSHA.String(): sourceSHA,
				source + sigTag + ".sig":          otherSHA,
			},
			wantCopies: []string{target + "@" + sourceSHA.String(), target + sigTag + ".sig"},
		},
		{
			name:           "a copy with another digest gets no signatures",
			image:          source + ":v1",
			copySignatures: true,
			digests:        map[string]digest.Digest{source + ":v1": sourceSHA, target + ":v1": otherSHA, source + sigTag + ".sig": otherSHA},
			wantCopies:     []string{target + ":v1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeRegistryClient{existing: map[string]bool{}, digests: tt.digests}

			swapper := NewImageSwapperWithOpts(client,
				ImageCopyPolicy(types.ImageCopyPolicyForce),
				ImageSwapPolicy(types.ImageSwapPolicyAlways),
				CreateRepository(false),
				ImageCopyDeadline(time.Minute),
				ImageCopySignatures(tt.copySignatures),
			)

			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: tt.image}}}}
			_, err := swapper.Mutate(context.Background(), &kwhmodel.AdmissionReview{RequestGVK: &metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}}, pod)
			require.NoError(t, err)

			assert.Equal(t, tt.wantCopies, client.copies)
		})
	}
}

// TestImageSwapper_CopySignaturesRegistries copies a signed image between two
// in-memory registries with the native backend, the way cosign stores a
// signature: as an image under the tag sha256-<digest>.sig.
func TestImageSwapper_CopySignaturesRegistries(t *testing.T) {
	certDir := t.TempDir()
	src, srcSrv := startSignatureTestRegistry(t, certDir)
	dst, dstSrv := startSignatureTestRegistry(t, certDir)

	img, err := random.Image(512, 1)
	require.NoError(t, err)
	imgDigest, err := img.Digest()
	require.NoError(t, err)
	sig, err := random.Image(128, 1)
	require.NoError(t, err)
	sigDigest, err := sig.Digest()
	require.NoError(t, err)

	sigTag := "sha256-" + imgDigest.Hex + ".sig"
	for tag, image := range map[string]ggcrv1.Image{"v1": img, sigTag: sig} {
		ref, err := name.NewTag(src + "/team/app:" + tag)
		require.NoError(t, err)
		require.NoError(t, remote.Write(ref, image, remote.WithTransport(srcSrv.Client().Transport)))
	}

	native := backend.NewNative()
	native.CertDir = certDir
	native.MaxRetry = 0
	client, err := registry.NewGenericClient(config.Generic{Domain: dst}, config.Cache{}, native)
	require.NoError(t, err)

	// The source host has a port, which can't be a path component of the
	// target, so the copier is given the target reference directly.
	srcRef, err := alltransports.ParseImageName("docker://" + src + "/team/app:v1")
	require.NoError(t, err)
	targetRef, err := alltransports.ParseImageName("docker://" + dst + "/team/app:v1")
	require.NoError(t, err)

	swapper := NewImageSwapperWithOpts(client, CreateRepository(false), ImageCopySignatures(true)).(*ImageSwapper)
	copier := &ImageCopier{
		sourcePod:      &corev1.Pod{},
		sourceImageRef: srcRef,
		targetImageRef: targetRef,
		imageSwapper:   swapper,
		context:        context.Background(),
	}
	copier.start()

	head := func(tag string) string {
		ref, err := name.NewTag(dst + "/team/app:" + tag)
		require.NoError(t, err)
		desc, err := remote.Head(ref, remote.WithTransport(dstSrv.Client().Transport))
		require.NoError(t, err, tag)
		return desc.Digest.String()
	}
	assert.Equal(t, imgDigest.String(), head("v1"))
	assert.Equal(t, sigDigest.String(), head(sigTag), "the signature is copied unchanged")
}

func startSignatureTestRegistry(t *testing.T, certDir string) (string, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "https://")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(filepath.Join(certDir, strings.ReplaceAll(host, ":", "_")+".crt"), cert, 0o600))
	return host, srv
}
