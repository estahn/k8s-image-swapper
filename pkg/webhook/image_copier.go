package webhook

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/opencontainers/go-digest"
	"github.com/rs/zerolog/log"
	"go.podman.io/image/v5/docker/reference"
	ctypes "go.podman.io/image/v5/types"
	corev1 "k8s.io/api/core/v1"
)

// struct representing a job of copying an image with its subcontext
type ImageCopier struct {
	sourcePod      *corev1.Pod
	sourceImageRef ctypes.ImageReference
	targetImageRef ctypes.ImageReference
	// targetTagRef is targetImageRef under the source's tag. It is set when
	// the source is given by tag and digest, e.g. `image:tag@sha256:123...`.
	// The image is then pushed to this tag rather than by digest alone, so it
	// is not left untagged (and removed by untagged image lifecycle rules).
	targetTagRef ctypes.ImageReference

	imagePullPolicy corev1.PullPolicy
	imageSwapper    *ImageSwapper

	// authFile is the path of the auth file for the source registry, once
	// sourceAuthFile has written it.
	authFile string
	// sourceDigest is the digest of the source image, once isUpToDate has read it.
	sourceDigest digest.Digest

	context       context.Context
	cancelContext context.CancelFunc
}

type Task struct {
	function    func() error
	description string
}

var ErrImageAlreadyPresent = errors.New("image already present in target registry")

// replace the default context with a new one with a timeout
func (ic *ImageCopier) withDeadline() *ImageCopier {
	imageCopierContext, imageCopierContextCancel := context.WithTimeout(ic.context, ic.imageSwapper.imageCopyDeadline)
	ic.context = imageCopierContext
	ic.cancelContext = imageCopierContextCancel
	return ic
}

// start the image copy job
func (ic *ImageCopier) start() {
	if _, hasDeadline := ic.context.Deadline(); hasDeadline {
		defer ic.cancelContext()
	}
	defer ic.removeAuthFile()

	// list of actions to execute in order to copy an image
	tasks := []*Task{
		{
			function:    ic.taskCheckImage,
			description: "checking image presence in target registry",
		},
		{
			function:    ic.taskCreateRepository,
			description: "creating a new repository in target registry",
		},
		{
			function:    ic.taskCopyImage,
			description: "copying image data to target repository",
		},
	}

	for _, task := range tasks {
		err := ic.run(task.function)

		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				log.Ctx(ic.context).Err(err).Msg("timeout during image copy")
			} else if errors.Is(err, ErrImageAlreadyPresent) {
				log.Ctx(ic.context).Trace().Msgf("image copy aborted: %s", err.Error())
			} else {
				log.Ctx(ic.context).Err(err).Msgf("image copy error while %s", task.description)
			}
			break
		}
	}
}

// run a task function and check for timeout
func (ic *ImageCopier) run(taskFunc func() error) error {
	if err := ic.context.Err(); err != nil {
		return err
	}

	return taskFunc()
}

func (ic *ImageCopier) taskCheckImage() error {
	registryClient := ic.imageSwapper.registryClient

	imageAlreadyExists := registryClient.ImageExists(ic.context, ic.targetImageRef)
	// An image copied before by digest alone has no tag yet: copy it again to
	// add the tag. The layers are present, so only the manifest is pushed.
	if imageAlreadyExists && ic.targetTagRef != nil {
		imageAlreadyExists = registryClient.ImageExists(ic.context, ic.targetTagRef)
	}

	if err := ic.context.Err(); err != nil {
		return err
	}
	if !imageAlreadyExists {
		return nil
	}

	// The image is in the target registry. An image given by tag may have
	// moved on in its source registry since it was copied, e.g. "latest".
	if !ic.shouldCheckForUpdate() || ic.isUpToDate() {
		return ErrImageAlreadyPresent
	}

	return nil
}

// shouldCheckForUpdate reports whether the copy in the target registry should
// be compared with the source: on every admission of a pod that pulls the
// image always, and once per imageRefreshInterval otherwise. Images pinned
// by digest can't change, so they are never checked.
func (ic *ImageCopier) shouldCheckForUpdate() bool {
	if pinnedByDigest(ic.sourceImageRef) {
		return false
	}
	if ic.imagePullPolicy == corev1.PullAlways {
		return true
	}
	return ic.imageSwapper.refresh.due(ic.destinationKey())
}

// isUpToDate compares the digests of the source image and its copy, asking
// both registries with HEAD requests, which Docker Hub doesn't count as
// pulls. If either digest can't be read, the image is copied again, as
// before digests were compared.
func (ic *ImageCopier) isUpToDate() bool {
	ctx := ic.context
	registryClient := ic.imageSwapper.registryClient

	authFile, err := ic.sourceAuthFile()
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Msg("unable to compare image digests, copying the image")
		return false
	}

	sourceDigest, err := registryClient.ImageDigest(ctx, ic.sourceImageRef, authFile)
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Msg("unable to get the digest of the source image, copying the image")
		return false
	}
	ic.sourceDigest = sourceDigest

	// A copy limited by imageCopyArchitectures has a digest of its own, so
	// the source digest of the last copy is remembered and compared instead.
	if copied, ok := ic.imageSwapper.copiedDigests.Load(ic.destinationKey()); ok && copied == sourceDigest {
		log.Ctx(ctx).Trace().Str("digest", sourceDigest.String()).Msg("target image is up to date")
		return true
	}

	targetDigest, err := registryClient.ImageDigest(ctx, ic.destination(), "")
	if err != nil {
		log.Ctx(ctx).Debug().Err(err).Msg("unable to get the digest of the target image, copying the image")
		return false
	}

	if sourceDigest != targetDigest {
		log.Ctx(ctx).Info().
			Str("source-digest", sourceDigest.String()).
			Str("target-digest", targetDigest.String()).
			Msg("source image changed, copying it again")
		return false
	}

	log.Ctx(ctx).Trace().Str("digest", sourceDigest.String()).Msg("target image is up to date")
	return true
}

// pinnedByDigest reports whether ref names its image by digest.
func pinnedByDigest(ref ctypes.ImageReference) bool {
	_, ok := ref.DockerReference().(reference.Canonical)
	return ok
}

func (ic *ImageCopier) taskCreateRepository() error {
	if !ic.imageSwapper.createRepository {
		return nil
	}

	createRepoName := reference.TrimNamed(ic.sourceImageRef.DockerReference()).String()

	return ic.imageSwapper.registryClient.CreateRepository(ic.context, createRepoName)
}

func (ic *ImageCopier) taskCopyImage() error {
	ctx := ic.context

	authFile, err := ic.sourceAuthFile()
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// Copy image
	// TODO: refactor to use structure instead of passing file name / string
	//
	//	or transform registryClient creds into auth compatible form, e.g.
	//	{"auths":{"aws_account_id.dkr.ecr.region.amazonaws.com":{"username":"AWS","password":"..."	}}}
	if err := ic.imageSwapper.registryClient.CopyImage(ctx, ic.sourceImageRef, authFile, ic.destination(), ic.imageSwapper.registryClient.Credentials()); err != nil {
		return err
	}

	if ic.sourceDigest != "" {
		ic.imageSwapper.copiedDigests.Store(ic.destinationKey(), ic.sourceDigest)
	}
	return nil
}

// sourceAuthFile returns the path of an auth file with the pull secrets of the
// pod, for reading the source image. It is written on first use and removed
// by removeAuthFile.
func (ic *ImageCopier) sourceAuthFile() (string, error) {
	if ic.authFile != "" {
		return ic.authFile, nil
	}

	// Retrieve secrets and auth credentials
	imagePullSecrets, err := ic.imageSwapper.imagePullSecretProvider.GetImagePullSecrets(ic.context, ic.sourcePod)
	// not possible at the moment
	if err != nil {
		return "", err
	}

	authFile, err := imagePullSecrets.AuthFile()
	if err != nil {
		// Without an auth file there is nothing to hand to the copy backend, and
		// continuing would dereference a nil *os.File (issue #135).
		return "", fmt.Errorf("generating auth file: %w", err)
	}

	ic.authFile = authFile.Name()
	return ic.authFile, nil
}

// removeAuthFile removes the auth file written by sourceAuthFile, if any.
func (ic *ImageCopier) removeAuthFile() {
	if ic.authFile == "" {
		return
	}
	if err := os.RemoveAll(ic.authFile); err != nil {
		log.Ctx(ic.context).Err(err).Str("file", ic.authFile).Msg("failed removing auth file")
	}
	ic.authFile = ""
}

// destinationKey identifies the destination in the refresh bookkeeping.
func (ic *ImageCopier) destinationKey() string {
	return ic.destination().DockerReference().String()
}

// destination is where the image is pushed: the tag when the source has one
// besides its digest, otherwise the target image itself.
func (ic *ImageCopier) destination() ctypes.ImageReference {
	if ic.targetTagRef != nil {
		return ic.targetTagRef
	}
	return ic.targetImageRef
}
