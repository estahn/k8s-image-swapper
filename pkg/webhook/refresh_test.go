package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

func TestRefreshTracker(t *testing.T) {
	assert.Nil(t, newRefreshTracker(0), "zero turns the refresh off")
	var off *refreshTracker
	assert.False(t, off.due("img"))

	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	r := newRefreshTracker(time.Hour)
	r.now = func() time.Time { return now }

	assert.True(t, r.due("img"), "an image is checked the first time it is seen")
	assert.False(t, r.due("img"), "and not again within the interval")
	assert.True(t, r.due("other"), "images have their own interval")

	now = now.Add(59 * time.Minute)
	assert.False(t, r.due("img"))
	now = now.Add(time.Minute)
	assert.True(t, r.due("img"), "after the interval the image is checked again")
	assert.False(t, r.due("img"))

	now = now.Add(11 * time.Hour)
	assert.True(t, r.due("img"))
	assert.NotContains(t, r.checked, "other", "images not seen for ten intervals are forgotten")
}

func TestImageSwapper_RefreshMutableTags(t *testing.T) {
	const (
		source = "docker.io/library/nginx:latest"
		target = "registry.example.com/docker.io/library/nginx:latest"
		oldSHA = digest.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
		newSHA = digest.Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")
	)

	tests := []struct {
		name            string
		image           string
		pullPolicy      corev1.PullPolicy
		refreshInterval time.Duration
		digests         map[string]digest.Digest
		admissions      int
		wantCopies      int
		wantLookups     int
	}{
		{
			name:        "always: unchanged image is not copied again",
			image:       "nginx:latest",
			pullPolicy:  corev1.PullAlways,
			digests:     map[string]digest.Digest{source: oldSHA, target: oldSHA},
			admissions:  2,
			wantLookups: 4,
		},
		{
			name:        "always: changed image is copied",
			image:       "nginx:latest",
			pullPolicy:  corev1.PullAlways,
			digests:     map[string]digest.Digest{source: newSHA, target: oldSHA},
			admissions:  1,
			wantCopies:  1,
			wantLookups: 2,
		},
		{
			name:        "always: image is copied when the source digest can't be read",
			image:       "nginx:latest",
			pullPolicy:  corev1.PullAlways,
			digests:     map[string]digest.Digest{target: oldSHA},
			admissions:  1,
			wantCopies:  1,
			wantLookups: 1,
		},
		{
			name:        "always: a copy with its own digest (imageCopyArchitectures) is copied once",
			image:       "nginx:latest",
			pullPolicy:  corev1.PullAlways,
			digests:     map[string]digest.Digest{source: newSHA, target: oldSHA},
			admissions:  3,
			wantCopies:  1,
			wantLookups: 4,
		},
		{
			name:        "always: images pinned by digest are never compared",
			image:       "nginx@" + oldSHA.String(),
			pullPolicy:  corev1.PullAlways,
			admissions:  1,
			wantLookups: 0,
		},
		{
			name:       "if not present without refresh: never compared",
			image:      "nginx:latest",
			pullPolicy: corev1.PullIfNotPresent,
			digests:    map[string]digest.Digest{source: newSHA, target: oldSHA},
			admissions: 2,
		},
		{
			name:            "if not present with refresh: compared once per interval",
			image:           "nginx:latest",
			pullPolicy:      corev1.PullIfNotPresent,
			refreshInterval: time.Hour,
			digests:         map[string]digest.Digest{source: newSHA, target: oldSHA},
			admissions:      3,
			wantCopies:      1,
			wantLookups:     2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeRegistryClient{
				existing: map[string]bool{target: true, "registry.example.com/docker.io/library/nginx@" + oldSHA.String(): true},
				digests:  tt.digests,
			}

			swapper := NewImageSwapperWithOpts(client,
				ImageCopyPolicy(types.ImageCopyPolicyForce),
				ImageSwapPolicy(types.ImageSwapPolicyAlways),
				CreateRepository(false),
				ImageCopyDeadline(time.Minute),
				ImageRefreshInterval(tt.refreshInterval),
			)

			for range tt.admissions {
				pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: tt.image, ImagePullPolicy: tt.pullPolicy}}}}
				_, err := swapper.Mutate(context.Background(), &kwhmodel.AdmissionReview{RequestGVK: &metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}}, pod)
				require.NoError(t, err)
			}

			assert.Len(t, client.copies, tt.wantCopies)
			assert.Len(t, client.digestLookups, tt.wantLookups)
		})
	}
}
