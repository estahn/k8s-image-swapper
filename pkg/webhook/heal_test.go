package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/alitto/pond"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

func TestImageSwapper_Heal(t *testing.T) {
	const digest = "sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909"

	tests := []struct {
		name          string
		image         string
		opts          []Option
		existing      []string
		wantHealed    bool
		wantForgotten []string
		wantCopy      []string
	}{
		{
			name:          "swapped image is forgotten and copied again",
			image:         "registry.example.com/docker.io/library/nginx:1.27",
			wantHealed:    true,
			wantForgotten: []string{"registry.example.com/docker.io/library/nginx:1.27"},
			wantCopy:      []string{"registry.example.com/docker.io/library/nginx:1.27"},
		},
		{
			name:          "image present after all is not copied",
			image:         "registry.example.com/docker.io/library/nginx:1.27",
			existing:      []string{"registry.example.com/docker.io/library/nginx:1.27"},
			wantHealed:    true,
			wantForgotten: []string{"registry.example.com/docker.io/library/nginx:1.27"},
		},
		{
			name:       "tag and digest are forgotten and copied to the tag",
			image:      "registry.example.com/quay.io/argoproj/argocd:v2.13.0@" + digest,
			wantHealed: true,
			wantForgotten: []string{
				"registry.example.com/quay.io/argoproj/argocd@" + digest,
				"registry.example.com/quay.io/argoproj/argocd:v2.13.0",
			},
			wantCopy: []string{"registry.example.com/quay.io/argoproj/argocd:v2.13.0"},
		},
		{
			name:  "image from another registry is left alone",
			image: "docker.io/library/nginx:1.27",
		},
		{
			name:  "nothing is healed with imageCopyPolicy none",
			image: "registry.example.com/docker.io/library/nginx:1.27",
			opts:  []Option{ImageCopyPolicy(types.ImageCopyPolicyNone)},
		},
		{
			name:  "nothing is healed in dry-run mode",
			image: "registry.example.com/docker.io/library/nginx:1.27",
			opts:  []Option{DryRun(true)},
		},
		{
			name:  "nothing is healed for a source registry that is not copied",
			image: "registry.example.com/docker.io/library/nginx:1.27",
			opts:  []Option{ImageCopySkipRegistries([]string{"docker.io"})},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeRegistryClient{existing: map[string]bool{}}
			for _, ref := range tt.existing {
				client.existing[ref] = true
			}

			copier := pond.New(1, 10)
			opts := append([]Option{CreateRepository(false), Copier(copier)}, tt.opts...)
			swapper := NewImageSwapperFromOpts(client, opts...)

			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			for _, ref := range tt.wantForgotten {
				swapper.copiedDigests.Store(ref, "sha256:stale")
			}

			healed := swapper.Heal(ctx, pod, tt.image)
			copier.StopAndWait()

			assert.Equal(t, tt.wantHealed, healed)
			assert.Equal(t, tt.wantForgotten, client.forgotten)
			assert.Equal(t, tt.wantCopy, client.copies)
			if tt.wantHealed {
				_, remembered := swapper.copiedDigests.Load(tt.wantForgotten[len(tt.wantForgotten)-1])
				assert.False(t, remembered, "remembered source digest is dropped")
			}
		})
	}
}
