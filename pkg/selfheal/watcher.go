// Package selfheal watches pods for images that can't be pulled from the
// target registry and has them copied again (issue #843).
package selfheal

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// DefaultCooldown is the minimum time between two attempts to heal the same image.
const DefaultCooldown = 5 * time.Minute

// Healer copies an image that a pod failed to pull to the target registry again.
// It returns false if the image is not one it can heal.
type Healer interface {
	Heal(ctx context.Context, pod *corev1.Pod, image string) bool
}

// Watcher watches all pods and hands images that fail to pull to a Healer.
type Watcher struct {
	client   kubernetes.Interface
	healer   Healer
	cooldown time.Duration
	now      func() time.Time

	mu       sync.Mutex
	attempts map[string]time.Time
}

// NewWatcher returns a Watcher. A cooldown of zero or less uses DefaultCooldown.
func NewWatcher(client kubernetes.Interface, healer Healer, cooldown time.Duration) *Watcher {
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	return &Watcher{
		client:   client,
		healer:   healer,
		cooldown: cooldown,
		now:      time.Now,
		attempts: map[string]time.Time{},
	}
}

// Run watches pods until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) error {
	factory := informers.NewSharedInformerFactory(w.client, 0)
	informer := factory.Core().V1().Pods().Informer()

	// Keep only the fields needed to find failing images and read the pod's
	// image pull secrets, so watching every pod costs little memory.
	if err := informer.SetTransform(trimPod); err != nil {
		return err
	}

	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { w.onPod(ctx, obj) },
		UpdateFunc: func(_, obj interface{}) { w.onPod(ctx, obj) },
	}); err != nil {
		return err
	}

	factory.Start(ctx.Done())
	defer factory.Shutdown()

	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("self-healing: pod informer did not sync")
	}
	log.Info().Dur("cooldown", w.cooldown).Msg("self-healing: watching pods for images that fail to pull")

	<-ctx.Done()
	return nil
}

func (w *Watcher) onPod(ctx context.Context, obj interface{}) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}

	for _, image := range failingImages(pod) {
		if !w.claim(image) {
			continue
		}

		logger := log.With().Str("namespace", pod.Namespace).Str("pod", pod.Name).Str("image", image).Logger()
		if !w.healer.Heal(logger.WithContext(ctx), pod, image) {
			// Not an image we manage: let it go so the map stays small.
			w.release(image)
		}
	}
}

// claim records an attempt to heal image and returns false if the last
// attempt was less than the cooldown ago.
func (w *Watcher) claim(image string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	now := w.now()
	if last, ok := w.attempts[image]; ok && now.Sub(last) < w.cooldown {
		return false
	}

	for img, last := range w.attempts {
		if now.Sub(last) >= w.cooldown {
			delete(w.attempts, img)
		}
	}
	w.attempts[image] = now

	return true
}

func (w *Watcher) release(image string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.attempts, image)
}

// failingImages returns the images of the pod's containers that are waiting
// because they could not be pulled.
func failingImages(pod *corev1.Pod) []string {
	var images []string
	seen := map[string]bool{}

	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, status := range statuses {
		if status.State.Waiting == nil {
			continue
		}
		switch status.State.Waiting.Reason {
		case "ErrImagePull", "ImagePullBackOff":
		default:
			continue
		}
		image := imageOf(pod, status)
		if image != "" && !seen[image] {
			seen[image] = true
			images = append(images, image)
		}
	}

	return images
}

// imageOf returns the image of the container as written in the pod spec.
// The status image is the fallback, since the runtime may report it resolved.
func imageOf(pod *corev1.Pod, status corev1.ContainerStatus) string {
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, c := range containers {
			if c.Name == status.Name {
				return c.Image
			}
		}
	}
	return status.Image
}

// trimPod drops the parts of a pod the watcher doesn't need.
func trimPod(obj interface{}) (interface{}, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pod.Name,
			Namespace:       pod.Namespace,
			UID:             pod.UID,
			ResourceVersion: pod.ResourceVersion,
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: pod.Spec.ServiceAccountName,
			ImagePullSecrets:   pod.Spec.ImagePullSecrets,
			InitContainers:     trimContainers(pod.Spec.InitContainers),
			Containers:         trimContainers(pod.Spec.Containers),
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: trimStatuses(pod.Status.InitContainerStatuses),
			ContainerStatuses:     trimStatuses(pod.Status.ContainerStatuses),
		},
	}, nil
}

func trimContainers(containers []corev1.Container) []corev1.Container {
	trimmed := make([]corev1.Container, 0, len(containers))
	for _, c := range containers {
		trimmed = append(trimmed, corev1.Container{Name: c.Name, Image: c.Image})
	}
	return trimmed
}

func trimStatuses(statuses []corev1.ContainerStatus) []corev1.ContainerStatus {
	trimmed := make([]corev1.ContainerStatus, 0, len(statuses))
	for _, s := range statuses {
		trimmed = append(trimmed, corev1.ContainerStatus{Name: s.Name, Image: s.Image, State: s.State})
	}
	return trimmed
}
