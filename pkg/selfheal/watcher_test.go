package selfheal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeHealer struct {
	mu     sync.Mutex
	owned  string
	called []string
}

func (f *fakeHealer) Heal(_ context.Context, _ *corev1.Pod, image string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = append(f.called, image)
	return image == f.owned
}

func (f *fakeHealer) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.called...)
}

func waiting(name, image, reason string) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name:  name,
		Image: image,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
	}
}

func TestFailingImages(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "target/init:1"}},
			Containers: []corev1.Container{
				{Name: "app", Image: "target/app:1"},
				{Name: "sidecar", Image: "target/app:1"},
				{Name: "ok", Image: "target/ok:1"},
				{Name: "crash", Image: "target/crash:1"},
			},
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{waiting("init", "target/init:1", "ErrImagePull")},
			ContainerStatuses: []corev1.ContainerStatus{
				waiting("app", "resolved/app:1", "ImagePullBackOff"),
				waiting("sidecar", "target/app:1", "ImagePullBackOff"),
				{Name: "ok", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				waiting("crash", "target/crash:1", "CrashLoopBackOff"),
			},
		},
	}

	assert.Equal(t, []string{"target/init:1", "target/app:1"}, failingImages(pod))
}

func TestWatcherClaimCooldown(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	w := NewWatcher(nil, &fakeHealer{}, time.Minute)
	w.now = func() time.Time { return now }

	assert.True(t, w.claim("a"))
	assert.False(t, w.claim("a"), "second attempt within the cooldown")
	assert.True(t, w.claim("b"), "other images are independent")

	now = now.Add(time.Minute)
	assert.True(t, w.claim("a"), "attempt after the cooldown")

	w.release("a")
	assert.True(t, w.claim("a"), "released images can be claimed again")
}

func TestWatcherHealsFailingPods(t *testing.T) {
	failing := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "target/app:1"},
				{Name: "other", Image: "elsewhere/other:1"},
			},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			waiting("app", "target/app:1", "ImagePullBackOff"),
			waiting("other", "elsewhere/other:1", "ErrImagePull"),
		}},
	}

	client := fake.NewClientset(failing)
	healer := &fakeHealer{owned: "target/app:1"}
	w := NewWatcher(client, healer, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	require.Eventually(t, func() bool { return len(healer.calls()) == 2 }, 10*time.Second, 10*time.Millisecond)
	assert.ElementsMatch(t, []string{"target/app:1", "elsewhere/other:1"}, healer.calls())

	// A later update of the same pod is within the cooldown for the healed
	// image, but the image it doesn't own was released and is offered again.
	failing.Labels = map[string]string{"touched": "true"}
	_, err := client.CoreV1().Pods("default").Update(ctx, failing, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(healer.calls()) == 3 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, "elsewhere/other:1", healer.calls()[2])

	cancel()
	require.NoError(t, <-done)
}

func TestTrimPodKeepsWhatHealingNeeds(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", Annotations: map[string]string{"big": "value"}},
		Spec: corev1.PodSpec{
			ServiceAccountName: "sa",
			ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "pull"}},
			Containers:         []corev1.Container{{Name: "app", Image: "target/app:1", Command: []string{"run"}}},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{waiting("app", "target/app:1", "ImagePullBackOff")}},
	}

	obj, err := trimPod(pod)
	require.NoError(t, err)
	trimmed := obj.(*corev1.Pod)

	assert.Empty(t, trimmed.Annotations)
	assert.Equal(t, "sa", trimmed.Spec.ServiceAccountName)
	assert.Equal(t, pod.Spec.ImagePullSecrets, trimmed.Spec.ImagePullSecrets)
	assert.Equal(t, []corev1.Container{{Name: "app", Image: "target/app:1"}}, trimmed.Spec.Containers)
	assert.Equal(t, []string{"target/app:1"}, failingImages(trimmed))
}
