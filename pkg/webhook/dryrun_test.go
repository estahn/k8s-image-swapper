package webhook

import (
	"context"
	"testing"
	"time"

	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

// TestImageSwapper_DryRun checks that dry-run mode copies nothing and leaves
// the pod unchanged, for every swap and copy policy.
func TestImageSwapper_DryRun(t *testing.T) {
	const (
		source = "ghcr.io/team/app:v1"
		target = "registry.example.com/ghcr.io/team/app:v1"
	)

	for _, swapPolicy := range []types.ImageSwapPolicy{types.ImageSwapPolicyAlways, types.ImageSwapPolicyExists} {
		for _, copyPolicy := range []types.ImageCopyPolicy{types.ImageCopyPolicyDelayed, types.ImageCopyPolicyImmediate, types.ImageCopyPolicyForce} {
			for _, dryRun := range []bool{true, false} {
				t.Run(swapPolicy.String()+"/"+copyPolicy.String()+"/dryRun="+map[bool]string{true: "true", false: "false"}[dryRun], func(t *testing.T) {
					client := &fakeRegistryClient{existing: map[string]bool{target: true}}

					swapper := NewImageSwapperWithOpts(client,
						ImageSwapPolicy(swapPolicy),
						ImageCopyPolicy(copyPolicy),
						ImageCopyDeadline(time.Minute),
						CreateRepository(false),
						DryRun(dryRun),
					).(*ImageSwapper)

					pod := &corev1.Pod{Spec: corev1.PodSpec{
						Containers:     []corev1.Container{{Name: "app", Image: source}},
						InitContainers: []corev1.Container{{Name: "init", Image: source}},
					}}
					_, err := swapper.Mutate(context.Background(), &kwhmodel.AdmissionReview{RequestGVK: &metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}}, pod)
					require.NoError(t, err)
					swapper.copier.StopAndWait()

					if dryRun {
						assert.Empty(t, client.copies)
						assert.Equal(t, source, pod.Spec.Containers[0].Image)
						assert.Equal(t, source, pod.Spec.InitContainers[0].Image)
					} else {
						assert.Equal(t, target, pod.Spec.Containers[0].Image)
						assert.Equal(t, target, pod.Spec.InitContainers[0].Image)
					}
				})
			}
		}
	}
}
