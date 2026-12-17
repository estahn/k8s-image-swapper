package webhook

import (
	"context"
	"strings"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
	"github.com/rs/zerolog/log"
	"go.podman.io/image/v5/transports/alltransports"
	ctypes "go.podman.io/image/v5/types"
	corev1 "k8s.io/api/core/v1"
)

// Heal copies an image to the target registry again after a pod failed to
// pull it from there, for example because a registry cleanup policy deleted
// it while k8s-image-swapper still had it cached as present (issue #843).
//
// image is the image of the failing container as the pod has it, i.e. after
// it was swapped. Heal drops the image from the image existence cache and
// submits a copy from the original source. The copy checks the target
// registry first, so an image that is present after all is not copied again.
//
// Heal returns false, and does nothing, if image does not point at the
// target registry or k8s-image-swapper would not copy it (imageCopyPolicy
// none, or a source registry in imageCopySkipRegistries).
func (p *ImageSwapper) Heal(ctx context.Context, pod *corev1.Pod, image string) bool {
	if p.imageCopyPolicy == types.ImageCopyPolicyNone {
		return false
	}

	source, ok := strings.CutPrefix(image, p.registryClient.Endpoint()+"/")
	if !ok {
		return false
	}

	normalizedName, tag, err := imageNamesWithDigestOrTag(source)
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Str("image", image).Msg("self-healing: unable to derive source image")
		return false
	}

	srcRef, err := alltransports.ParseImageName("docker://" + normalizedName)
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Str("image", image).Msg("self-healing: invalid source image")
		return false
	}

	if p.skipCopy(srcRef) {
		return false
	}

	targetRef := p.targetRef(srcRef)
	if targetRef == nil {
		return false
	}

	var targetTagRef ctypes.ImageReference
	if tag != "" {
		targetTagRef, _, err = withTag(targetRef, tag)
		if err != nil {
			log.Ctx(ctx).Debug().Err(err).Str("image", image).Msg("self-healing: invalid target tag")
			return false
		}
	}

	if p.dryRun {
		log.Ctx(ctx).Info().
			Str("source-image", srcRef.DockerReference().String()).
			Str("target-image", targetRef.DockerReference().String()).
			Msg("dry-run: self-healing would copy the image again")
		return false
	}

	p.registryClient.ForgetImage(targetRef)
	if targetTagRef != nil {
		p.registryClient.ForgetImage(targetTagRef)
	}

	logger := log.Ctx(ctx).With().
		Str("source-image", srcRef.DockerReference().String()).
		Str("target-image", targetRef.DockerReference().String()).
		Logger()
	logger.Info().Msg("self-healing: image could not be pulled from target registry, copying it again")

	imageCopier := ImageCopier{
		sourcePod:       pod,
		sourceImageRef:  srcRef,
		targetImageRef:  targetRef,
		targetTagRef:    targetTagRef,
		imagePullPolicy: corev1.PullIfNotPresent,
		imageSwapper:    p,
		context:         logger.WithContext(context.Background()),
	}
	// The copy that was deleted no longer matches the source digest
	// remembered for it, so let the next refresh compare digests afresh.
	p.copiedDigests.Delete(imageCopier.destinationKey())

	p.copier.Submit(imageCopier.start)

	return true
}
