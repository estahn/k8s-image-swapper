package webhook

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctypes "go.podman.io/image/v5/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

// fakeRegistryClient is a target registry that holds the images in existing
// and records the destinations of copies.
type fakeRegistryClient struct {
	existing  map[string]bool
	copies    []string
	forgotten []string

	// digests holds the digest of each image by reference. ImageDigest fails
	// for images without one and records every lookup in digestLookups.
	digests       map[string]digest.Digest
	digestLookups []string
}

func (f *fakeRegistryClient) ImageDigest(_ context.Context, ref ctypes.ImageReference, _ string) (digest.Digest, error) {
	name := ref.DockerReference().String()
	f.digestLookups = append(f.digestLookups, name)
	if d, ok := f.digests[name]; ok {
		return d, nil
	}
	return "", errors.New("no digest for " + name)
}

func (f *fakeRegistryClient) CreateRepository(context.Context, string) error { return nil }
func (f *fakeRegistryClient) RepositoryExists() bool                         { return true }
func (f *fakeRegistryClient) PullImage() error                               { return nil }
func (f *fakeRegistryClient) PutImage() error                                { return nil }
func (f *fakeRegistryClient) Endpoint() string                               { return "registry.example.com" }
func (f *fakeRegistryClient) Credentials() string                            { return "" }
func (f *fakeRegistryClient) IsOrigin(ref ctypes.ImageReference) bool        { return false }

func (f *fakeRegistryClient) ForgetImage(ref ctypes.ImageReference) {
	f.forgotten = append(f.forgotten, ref.DockerReference().String())
}

func (f *fakeRegistryClient) ImageExists(_ context.Context, ref ctypes.ImageReference) bool {
	return f.existing[ref.DockerReference().String()]
}

func (f *fakeRegistryClient) CopyImage(_ context.Context, _ ctypes.ImageReference, _ string, dest ctypes.ImageReference, _ string) error {
	f.copies = append(f.copies, dest.DockerReference().String())
	return nil
}

func TestImageSwapper_TagAndDigest(t *testing.T) {
	const (
		digest     = "sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909"
		target     = "registry.example.com/quay.io/argoproj/argocd"
		pinned     = target + "@" + digest
		tagged     = target + ":v2.13.0"
		tagAndPin  = target + ":v2.13.0@" + digest
		sourceBoth = "quay.io/argoproj/argocd:v2.13.0@" + digest
	)

	tests := []struct {
		name      string
		image     string
		existing  []string
		wantCopy  []string
		wantImage string
	}{
		{
			name:      "tag and digest are copied to the tag",
			image:     sourceBoth,
			wantCopy:  []string{tagged},
			wantImage: tagAndPin,
		},
		{
			name:      "an untagged copy from before gets its tag",
			image:     sourceBoth,
			existing:  []string{pinned},
			wantCopy:  []string{tagged},
			wantImage: tagAndPin,
		},
		{
			name:      "nothing is copied once digest and tag exist",
			image:     sourceBoth,
			existing:  []string{pinned, tagged},
			wantImage: tagAndPin,
		},
		{
			name:      "digest only is copied by digest",
			image:     "quay.io/argoproj/argocd@" + digest,
			wantCopy:  []string{pinned},
			wantImage: pinned,
		},
		{
			name:      "tag only is copied to the tag",
			image:     "quay.io/argoproj/argocd:v2.13.0",
			wantCopy:  []string{tagged},
			wantImage: tagged,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeRegistryClient{existing: map[string]bool{}}
			for _, ref := range tt.existing {
				client.existing[ref] = true
			}

			swapper := NewImageSwapperWithOpts(client,
				ImageCopyPolicy(types.ImageCopyPolicyForce),
				ImageSwapPolicy(types.ImageSwapPolicyAlways),
				CreateRepository(false),
				ImageCopyDeadline(time.Minute),
			)

			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: tt.image}}}}
			_, err := swapper.Mutate(context.Background(), &kwhmodel.AdmissionReview{RequestGVK: &metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}}, pod)
			require.NoError(t, err)

			assert.Equal(t, tt.wantCopy, client.copies)
			assert.Equal(t, tt.wantImage, pod.Spec.Containers[0].Image)
		})
	}
}

func TestImageNamesWithDigestOrTag(t *testing.T) {
	const digest = "sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909"

	tests := []struct {
		image    string
		wantName string
		wantTag  string
	}{
		{image: "nginx", wantName: "nginx"},
		{image: "nginx:1.27", wantName: "nginx:1.27"},
		{image: "nginx@" + digest, wantName: "nginx@" + digest},
		{image: "nginx:1.27@" + digest, wantName: "docker.io/library/nginx@" + digest, wantTag: "1.27"},
	}

	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			name, tag, err := imageNamesWithDigestOrTag(tt.image)
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantTag, tag)
		})
	}

	_, _, err := imageNamesWithDigestOrTag("Invalid:Image")
	require.Error(t, err)
}
