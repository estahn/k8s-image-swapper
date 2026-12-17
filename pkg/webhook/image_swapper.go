package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alitto/pond"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/estahn/k8s-image-swapper/v2/pkg/registry"
	"github.com/estahn/k8s-image-swapper/v2/pkg/secrets"
	types "github.com/estahn/k8s-image-swapper/v2/pkg/types"
	jmespath "github.com/jmespath/go-jmespath"
	"github.com/rs/zerolog/log"
	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/slok/kubewebhook/v2/pkg/webhook"
	kwhmutating "github.com/slok/kubewebhook/v2/pkg/webhook/mutating"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/transports/alltransports"
	ctypes "go.podman.io/image/v5/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Option represents an option that can be passed when instantiating the image swapper to customize it
type Option func(*ImageSwapper)

// ImagePullSecretsProvider allows to pass a provider reading out Kubernetes secrets
func ImagePullSecretsProvider(provider secrets.ImagePullSecretsProvider) Option {
	return func(swapper *ImageSwapper) {
		swapper.imagePullSecretProvider = provider
	}
}

// Filters allows to pass JMESPathFilter to select the images to be swapped
func Filters(filters []config.JMESPathFilter) Option {
	return func(swapper *ImageSwapper) {
		swapper.filters = filters
	}
}

// ImageSwapPolicy allows to pass the ImageSwapPolicy option
func ImageSwapPolicy(policy types.ImageSwapPolicy) Option {
	return func(swapper *ImageSwapper) {
		swapper.imageSwapPolicy = policy
	}
}

// ImageCopyPolicy allows to pass the ImageCopyPolicy option
func ImageCopyPolicy(policy types.ImageCopyPolicy) Option {
	return func(swapper *ImageSwapper) {
		swapper.imageCopyPolicy = policy
	}
}

// ImageCopyDeadline allows to pass the ImageCopyPolicy option
func ImageCopyDeadline(deadline time.Duration) Option {
	return func(swapper *ImageSwapper) {
		swapper.imageCopyDeadline = deadline
	}
}

// CreateRepository allows to pass the createRepository option
func CreateRepository(createRepository bool) Option {
	return func(swapper *ImageSwapper) {
		swapper.createRepository = createRepository
	}
}

// ImageCopySkipRegistries allows to pass the imageCopySkipRegistries option.
// Images from these source registries are swapped but not copied, for example
// because a pull through cache in the target registry serves them.
func ImageCopySkipRegistries(registries []string) Option {
	return func(swapper *ImageSwapper) {
		swapper.imageCopySkipRegistries = normalizeRegistries(registries)
	}
}

// ImageReplicatedRegistries allows to pass the imageReplicatedRegistries option.
// Images from these source registries are already replicated into the target
// registry under the same repository path, e.g. by ECR cross-region
// replication. They are swapped to the replica and never copied.
func ImageReplicatedRegistries(registries []string) Option {
	return func(swapper *ImageSwapper) {
		swapper.imageReplicatedRegistries = normalizeRegistries(registries)
	}
}

// normalizeRegistries lowercases the registry domains and maps the Docker Hub
// aliases to docker.io, the domain image references are normalized to.
func normalizeRegistries(registries []string) []string {
	normalized := make([]string, 0, len(registries))
	for _, r := range registries {
		r = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r)), "/")
		switch r {
		case "":
			continue
		case "index.docker.io", "registry-1.docker.io":
			r = "docker.io"
		}
		normalized = append(normalized, r)
	}
	return normalized
}

// ImageRefreshInterval allows to pass the imageRefreshInterval option.
// Images given by tag are checked for a newer version in the source registry
// at most once per interval after they have been copied. Zero turns it off.
func ImageRefreshInterval(interval time.Duration) Option {
	return func(swapper *ImageSwapper) {
		swapper.refresh = newRefreshTracker(interval)
	}
}

// ImageCopySignatures allows to pass the imageCopySignatures option. The
// cosign signatures, attestations and SBOMs of an image are copied with it.
func ImageCopySignatures(copySignatures bool) Option {
	return func(swapper *ImageSwapper) {
		swapper.copySignatures = copySignatures
	}
}

// DryRun makes the webhook only log the copies and swaps it would make: no
// repository is created, no image is copied and the pod is left unchanged.
func DryRun(dryRun bool) Option {
	return func(swapper *ImageSwapper) {
		swapper.dryRun = dryRun
	}
}

// Copier allows to pass the copier option
func Copier(pool *pond.WorkerPool) Option {
	return func(swapper *ImageSwapper) {
		swapper.copier = pool
	}
}

// ImageSwapper is a mutator that will download images and change the image name.
type ImageSwapper struct {
	registryClient          registry.Client
	imagePullSecretProvider secrets.ImagePullSecretsProvider

	// filters defines a list of expressions to remove objects that should not be processed,
	// by default all objects will be processed
	filters []config.JMESPathFilter

	// copier manages the jobs copying the images to the target registry
	copier            *pond.WorkerPool
	imageCopyDeadline time.Duration

	imageSwapPolicy  types.ImageSwapPolicy
	imageCopyPolicy  types.ImageCopyPolicy
	createRepository bool

	imageCopySkipRegistries []string
	// imageReplicatedRegistries are source registries whose images the target
	// registry already holds under the same repository path.
	imageReplicatedRegistries []string

	// copySignatures copies the cosign signatures, attestations and SBOMs of
	// an image along with it.
	copySignatures bool

	// dryRun logs the copies and swaps without making them.
	dryRun bool

	// refresh decides when a copied image given by tag is checked for a newer
	// version in its source registry.
	refresh *refreshTracker
	// copiedDigests maps each image copied after a digest comparison to the
	// digest its source had, as a digest.Digest.
	copiedDigests sync.Map
}

// NewImageSwapper returns a new ImageSwapper initialized.
func NewImageSwapper(registryClient registry.Client, imagePullSecretProvider secrets.ImagePullSecretsProvider, filters []config.JMESPathFilter, imageSwapPolicy types.ImageSwapPolicy, imageCopyPolicy types.ImageCopyPolicy, imageCopyDeadline time.Duration, createRepository bool) kwhmutating.Mutator {
	return &ImageSwapper{
		registryClient:          registryClient,
		imagePullSecretProvider: imagePullSecretProvider,
		filters:                 filters,
		copier:                  pond.New(100, 1000),
		imageSwapPolicy:         imageSwapPolicy,
		imageCopyPolicy:         imageCopyPolicy,
		imageCopyDeadline:       imageCopyDeadline,
		createRepository:        createRepository,
	}
}

// NewImageSwapperWithOpts returns a configured ImageSwapper instance
func NewImageSwapperWithOpts(registryClient registry.Client, opts ...Option) kwhmutating.Mutator {
	return NewImageSwapperFromOpts(registryClient, opts...)
}

// NewImageSwapperFromOpts returns a configured ImageSwapper.
func NewImageSwapperFromOpts(registryClient registry.Client, opts ...Option) *ImageSwapper {
	swapper := &ImageSwapper{
		registryClient:            registryClient,
		imagePullSecretProvider:   secrets.NewDummyImagePullSecretsProvider(),
		filters:                   []config.JMESPathFilter{},
		imageSwapPolicy:           types.ImageSwapPolicyExists,
		imageCopyPolicy:           types.ImageCopyPolicyDelayed,
		createRepository:          true,
		imageCopySkipRegistries:   []string{},
		imageReplicatedRegistries: []string{},
	}

	for _, opt := range opts {
		opt(swapper)
	}

	// Initialise worker pool if not configured
	if swapper.copier == nil {
		swapper.copier = pond.New(100, 1000)
	}

	return swapper
}

func NewImageSwapperWebhookWithOpts(registryClient registry.Client, opts ...Option) (webhook.Webhook, error) {
	return NewWebhook(NewImageSwapperFromOpts(registryClient, opts...))
}

// NewWebhook returns the mutating webhook that runs imageSwapper on pods.
func NewWebhook(imageSwapper *ImageSwapper) (webhook.Webhook, error) {
	mt := kwhmutating.MutatorFunc(imageSwapper.Mutate)
	mcfg := kwhmutating.WebhookConfig{
		ID:      "k8s-image-swapper",
		Obj:     &corev1.Pod{},
		Mutator: mt,
	}

	return kwhmutating.NewWebhook(mcfg)
}

func NewImageSwapperWebhook(registryClient registry.Client, imagePullSecretProvider secrets.ImagePullSecretsProvider, filters []config.JMESPathFilter, imageSwapPolicy types.ImageSwapPolicy, imageCopyPolicy types.ImageCopyPolicy, imageCopyDeadline time.Duration, createRepository bool) (webhook.Webhook, error) {
	imageSwapper := NewImageSwapper(registryClient, imagePullSecretProvider, filters, imageSwapPolicy, imageCopyPolicy, imageCopyDeadline, createRepository)
	mt := kwhmutating.MutatorFunc(imageSwapper.Mutate)
	mcfg := kwhmutating.WebhookConfig{
		ID:      "k8s-image-swapper",
		Obj:     &corev1.Pod{},
		Mutator: mt,
	}

	return kwhmutating.NewWebhook(mcfg)
}

// imageNamesWithDigestOrTag strips the tag from ambiguous image references that have a digest as well (e.g. `image:tag@sha256:123...`)
// and returns the stripped tag, or "" when nothing was stripped.
// Such image references are supported by docker but, due to their ambiguity,
// explicitly not by containers/image.
func imageNamesWithDigestOrTag(imageName string) (string, string, error) {
	ref, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		return "", "", err
	}
	nameAndTag, isTagged := ref.(reference.NamedTagged)
	canonical, isDigested := ref.(reference.Canonical)
	tag := ""
	if isTagged && isDigested {
		tag = nameAndTag.Tag()
		canonical, err = reference.WithDigest(reference.TrimNamed(ref), canonical.Digest())
		if err != nil {
			return "", "", err
		}
		imageName = canonical.String()
	}
	return imageName, tag, nil
}

// Mutate replaces the image ref. Satisfies mutating.Mutator interface.
func (p *ImageSwapper) Mutate(ctx context.Context, ar *kwhmodel.AdmissionReview, obj metav1.Object) (*kwhmutating.MutatorResult, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return &kwhmutating.MutatorResult{}, nil
	}

	logger := log.With().
		Str("uid", string(ar.ID)).
		Str("kind", ar.RequestGVK.String()).
		Str("namespace", ar.Namespace).
		Str("name", pod.Name).
		Logger()

	lctx := logger.WithContext(context.Background())

	// One line per admission request, so "is the webhook being called at all?"
	// can be answered from the logs.
	log.Ctx(lctx).Debug().Msg("received admission request")

	containerSets := []*[]corev1.Container{&pod.Spec.Containers, &pod.Spec.InitContainers}
	for _, containerSet := range containerSets {
		containers := *containerSet
		for i, container := range containers {
			normalizedName, tag, err := imageNamesWithDigestOrTag(container.Image)
			if err != nil {
				log.Ctx(lctx).Warn().Msgf("unable to normalize source name %s: %v", container.Image, err)
				continue
			}

			srcRef, err := alltransports.ParseImageName("docker://" + normalizedName)
			if err != nil {
				log.Ctx(lctx).Warn().Msgf("invalid source name %s: %v", normalizedName, err)
				continue
			}

			// skip if the source originates from the target registry
			if p.registryClient.IsOrigin(srcRef) {
				log.Ctx(lctx).Debug().Str("registry", srcRef.DockerReference().String()).Msg("skip due to source and target being the same registry")
				continue
			}

			filterCtx := NewFilterContext(*ar, pod, container)
			if filterMatch(filterCtx, p.filters) {
				log.Ctx(lctx).Debug().Msg("skip due to filter condition")
				continue
			}

			replicated := matchesRegistry(srcRef, p.imageReplicatedRegistries)
			var targetRef ctypes.ImageReference
			if replicated {
				targetRef = p.replicaRef(srcRef)
			} else {
				targetRef = p.targetRef(srcRef)
			}
			if targetRef == nil {
				continue
			}
			targetImage := targetRef.DockerReference().String()

			// An image given by tag and digest is copied to the tag, so it is
			// not left untagged in the target registry, and keeps its tag in the pod.
			var targetTagRef ctypes.ImageReference
			if tag != "" {
				targetTagRef, targetImage, err = withTag(targetRef, tag)
				if err != nil {
					log.Ctx(lctx).Warn().Msgf("invalid target tag %s for %s: %v", tag, targetImage, err)
					continue
				}
			}

			if replicated {
				log.Ctx(lctx).Debug().Str("registry", reference.Domain(srcRef.DockerReference())).Msg("skip copy due to source registry being in imageReplicatedRegistries")
			} else if p.skipCopy(srcRef) {
				log.Ctx(lctx).Debug().Str("registry", reference.Domain(srcRef.DockerReference())).Msg("skip copy due to source registry being in imageCopySkipRegistries")
			} else if p.dryRun {
				log.Ctx(lctx).Info().
					Str("source-image", srcRef.DockerReference().String()).
					Str("target-image", targetRef.DockerReference().String()).
					Str("imageCopyPolicy", p.imageCopyPolicy.String()).
					Msg("dry-run: would copy image")
			} else {
				p.copyImage(lctx, pod, container, srcRef, targetRef, targetTagRef)
			}

			// imageSwapPolicy
			switch p.imageSwapPolicy {
			case types.ImageSwapPolicyAlways:
				p.swapImage(lctx, &containers[i], targetImage)
			case types.ImageSwapPolicyExists:
				if p.registryClient.ImageExists(lctx, targetRef) {
					p.swapImage(lctx, &containers[i], targetImage)
				} else {
					log.Ctx(lctx).Debug().Str("image", targetImage).Msg("container image not found in target registry, not swapping")
				}
			default:
				panic("unknown imageSwapPolicy")
			}
		}
	}

	return &kwhmutating.MutatorResult{MutatedObject: pod}, nil
}

// swapImage points the container at targetImage, or only logs it in dry-run mode.
func (p *ImageSwapper) swapImage(lctx context.Context, container *corev1.Container, targetImage string) {
	if p.dryRun {
		log.Ctx(lctx).Info().Str("container", container.Name).Str("image", container.Image).Str("target-image", targetImage).Msg("dry-run: would set new container image")
		return
	}
	log.Ctx(lctx).Debug().Str("image", targetImage).Msg("set new container image")
	container.Image = targetImage
}

// skipCopy returns true if the source registry of the image is listed in imageCopySkipRegistries
func (p *ImageSwapper) skipCopy(srcRef ctypes.ImageReference) bool {
	return matchesRegistry(srcRef, p.imageCopySkipRegistries)
}

// matchesRegistry returns true if the registry domain of the image is one of registries
func matchesRegistry(srcRef ctypes.ImageReference, registries []string) bool {
	domain := reference.Domain(srcRef.DockerReference())
	for _, registry := range registries {
		if strings.EqualFold(domain, registry) {
			return true
		}
	}
	return false
}

// copyImage copies the image to the target registry according to imageCopyPolicy
// targetTagRef is nil unless the image is given by tag and digest.
func (p *ImageSwapper) copyImage(lctx context.Context, pod *corev1.Pod, container corev1.Container, srcRef, targetRef, targetTagRef ctypes.ImageReference) {
	imageCopierLogger := log.Ctx(lctx).With().
		Str("source-image", srcRef.DockerReference().String()).
		Str("target-image", targetRef.DockerReference().String()).
		Logger()

	imageCopierContext := imageCopierLogger.WithContext(lctx)
	// create an object responsible for the image copy
	imageCopier := ImageCopier{
		sourcePod:       pod,
		sourceImageRef:  srcRef,
		targetImageRef:  targetRef,
		targetTagRef:    targetTagRef,
		imagePullPolicy: container.ImagePullPolicy,
		imageSwapper:    p,
		context:         imageCopierContext,
	}

	// imageCopyPolicy
	switch p.imageCopyPolicy {
	case types.ImageCopyPolicyDelayed:
		p.copier.Submit(imageCopier.start)
	case types.ImageCopyPolicyImmediate:
		p.copier.SubmitAndWait(imageCopier.withDeadline().start)
	case types.ImageCopyPolicyForce:
		imageCopier.withDeadline().start()
	case types.ImageCopyPolicyNone:
		// do not copy image
	default:
		panic("unknown imageCopyPolicy")
	}
}

// filterMatch returns true if one of the filters matches the context
func filterMatch(ctx FilterContext, filters []config.JMESPathFilter) bool {
	// Simplify FilterContext to be easier searchable by marshaling it to JSON and back to an interface
	var filterContext interface{}
	jsonBlob, err := json.Marshal(ctx)
	if err != nil {
		log.Err(err).Msg("could not marshal filter context")
		return false
	}

	err = json.Unmarshal(jsonBlob, &filterContext)
	if err != nil {
		log.Err(err).Msg("could not unmarshal json blob")
		return false
	}

	log.Debug().Interface("object", filterContext).Msg("generated filter context")

	for idx, filter := range filters {
		results, err := jmespath.Search(filter.JMESPath, filterContext)
		log.Debug().Str("filter", filter.JMESPath).Interface("results", results).Msg("jmespath search results")

		if err != nil {
			log.Err(err).Str("filter", filter.JMESPath).Msgf("Filter (idx %v) could not be evaluated.", idx)
			return false
		}

		switch results.(type) {
		case bool:
			if results == true {
				return true
			}
		default:
			log.Warn().Str("filter", filter.JMESPath).Msg("filter does not return a bool value")
		}
	}

	return false
}

// targetName returns the reference in the target repository
func (p *ImageSwapper) targetRef(srcRef ctypes.ImageReference) ctypes.ImageReference {
	targetImage := fmt.Sprintf("%s/%s", p.registryClient.Endpoint(), srcRef.DockerReference().String())

	ref, err := alltransports.ParseImageName("docker://" + targetImage)
	if err != nil {
		log.Warn().Msgf("invalid target name %s: %v", targetImage, err)
	}

	return ref
}

// replicaRef returns the image in the target registry that a registry in
// imageReplicatedRegistries replicates srcRef to: the same repository path,
// tag and digest under the target registry instead of the source domain.
func (p *ImageSwapper) replicaRef(srcRef ctypes.ImageReference) ctypes.ImageReference {
	named := srcRef.DockerReference()
	path := reference.Path(named)
	if tagged, ok := named.(reference.Tagged); ok {
		path += ":" + tagged.Tag()
	}
	if digested, ok := named.(reference.Digested); ok {
		path += "@" + digested.Digest().String()
	}
	replicaImage := fmt.Sprintf("%s/%s", p.registryClient.Endpoint(), path)

	ref, err := alltransports.ParseImageName("docker://" + replicaImage)
	if err != nil {
		log.Warn().Msgf("invalid replica name %s: %v", replicaImage, err)
		return nil
	}

	return ref
}

// withTag returns the digest pinned ref under tag, for pushing, and the image
// name with both tag and digest, e.g. `image:tag@sha256:123...`, for the pod.
func withTag(digestRef ctypes.ImageReference, tag string) (ctypes.ImageReference, string, error) {
	canonical, ok := digestRef.DockerReference().(reference.Canonical)
	if !ok {
		return nil, "", fmt.Errorf("%s is not pinned by digest", digestRef.StringWithinTransport())
	}

	tagged, err := reference.WithTag(reference.TrimNamed(canonical), tag)
	if err != nil {
		return nil, "", err
	}

	tagRef, err := docker.NewReference(tagged)
	if err != nil {
		return nil, "", err
	}

	image, err := reference.WithDigest(tagged, canonical.Digest())
	if err != nil {
		return nil, "", err
	}

	return tagRef, image.String(), nil
}

// FilterContext is being used by JMESPath to search and match
type FilterContext struct {
	// Obj contains the object submitted to the webhook (currently only pods)
	Obj metav1.Object `json:"obj,omitempty"`

	// Container contains the currently processed container
	Container corev1.Container `json:"container,omitempty"`
}

func NewFilterContext(request kwhmodel.AdmissionReview, obj metav1.Object, container corev1.Container) FilterContext {
	if obj.GetNamespace() == "" {
		obj.SetNamespace(request.Namespace)
	}

	return FilterContext{Obj: obj, Container: container}
}
