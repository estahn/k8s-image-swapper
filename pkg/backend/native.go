package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/docker/distribution/registry/api/errcode"
	v2 "github.com/docker/distribution/registry/api/v2"
	"github.com/opencontainers/go-digest"
	"github.com/rs/zerolog/log"
	"go.podman.io/common/pkg/retry"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/signature"
	ctypes "go.podman.io/image/v5/types"
)

// Native is a Backend that inspects and copies images in-process with the
// go.podman.io/image library, the library skopeo is built on. Registry
// credentials stay in memory and never appear on a command line.
type Native struct {
	// CertDir is a directory of extra CA certificates (*.crt) to trust for
	// every registry, in addition to the system pool. Empty adds none.
	CertDir string
	// MaxRetry is how often a failed registry operation is retried.
	MaxRetry int
	// RetryDelay is the delay between retries. Zero backs off exponentially.
	RetryDelay time.Duration
	// Architectures limits which Linux images of a multi-architecture image
	// are copied, e.g. "amd64" or "arm64". Empty copies all of them.
	Architectures []string
	// Policy decides which source images may be copied. Nil accepts every image.
	Policy *signature.Policy
	// RegistriesDir is a containers-registries.d(5) directory that says where
	// the signatures of an image are stored. Empty uses the library default.
	RegistriesDir string
}

// NewNative returns a Backend that retries failed operations three times,
// like the skopeo backend.
func NewNative() *Native {
	return &Native{MaxRetry: 3}
}

// acceptAnything is the signature policy for copies when none is configured.
// k8s-image-swapper then mirrors images as they are and does not verify
// signatures, the same as skopeo with its default policy. Setting the policy
// here means no policy.json is needed.
var acceptAnything = &signature.Policy{
	Default: signature.PolicyRequirements{signature.NewPRInsecureAcceptAnything()},
}

func (n *Native) systemContext(creds Credentials) *ctypes.SystemContext {
	sc := &ctypes.SystemContext{
		DockerCertPath:          n.CertDir,
		DockerRegistryUserAgent: "k8s-image-swapper",
		// Images run on Linux nodes, so pick the Linux image from a manifest list.
		OSChoice: "linux",
		// Spool large blobs to TMPDIR (default /tmp, writable in the Helm chart)
		// rather than /var/tmp, which may sit on a read-only root filesystem.
		BigFilesTemporaryDir: os.TempDir(),
		RegistriesDirPath:    n.RegistriesDir,
	}

	if creds.InsecureSkipTLSVerify {
		sc.DockerInsecureSkipTLSVerify = ctypes.NewOptionalBool(true)
	}

	switch {
	case creds.Creds != "":
		username, password, _ := strings.Cut(creds.Creds, ":")
		sc.DockerAuthConfig = &ctypes.DockerAuthConfig{Username: username, Password: password}
	case creds.AuthFile != "":
		sc.AuthFilePath = creds.AuthFile
	default:
		// An empty auth config means anonymous access, the same as skopeo's
		// --no-creds. A nil one would read credentials from the home directory.
		sc.DockerAuthConfig = &ctypes.DockerAuthConfig{}
	}

	return sc
}

// verifies reports whether a signature policy or registries.d directory is configured.
func (n *Native) verifies() bool {
	return n.Policy != nil || n.RegistriesDir != ""
}

func (n *Native) retryOptions() *retry.Options {
	return &retry.Options{
		MaxRetry: n.MaxRetry,
		Delay:    n.RetryDelay,
		IsErrorRetryable: func(err error) bool {
			return !isNotFound(err) && retry.IsErrorRetryable(err)
		},
	}
}

// isNotFound reports whether err says that the image or its repository does not exist.
func isNotFound(err error) bool {
	var coder errcode.ErrorCoder
	if errors.As(err, &coder) {
		switch coder.ErrorCode() {
		case v2.ErrorCodeManifestUnknown, v2.ErrorCodeNameUnknown:
			return true
		}
	}

	// Some registries answer with an unknown error code and a "not found" message.
	var e errcode.Error
	if errors.As(err, &e) && e.ErrorCode() == errcode.ErrorCodeUnknown && strings.Contains(strings.ToLower(e.Message), "not found") {
		return true
	}

	var status docker.UnexpectedHTTPStatusError
	return errors.As(err, &status) && status.StatusCode == http.StatusNotFound
}

// Exists fetches the manifest of the image.
func (n *Native) Exists(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (bool, error) {
	sc := n.systemContext(creds)

	err := retry.IfNecessary(ctx, func() error {
		src, err := ref.NewImageSource(ctx, sc)
		if err != nil {
			return err
		}
		defer func() {
			if err := src.Close(); err != nil {
				log.Ctx(ctx).Debug().Err(err).Msg("closing image source")
			}
		}()

		_, _, err = src.GetManifest(ctx, nil)
		return err
	}, n.retryOptions())

	switch {
	case err == nil:
		log.Ctx(ctx).Trace().Str("ref", ref.StringWithinTransport()).Msg("found in target repository")
		return true, nil
	case isNotFound(err):
		log.Ctx(ctx).Trace().Str("ref", ref.StringWithinTransport()).Msg("not found in target repository")
		return false, nil
	default:
		return false, fmt.Errorf("inspecting %s: %w", ref.StringWithinTransport(), err)
	}
}

// Digest asks the registry for the digest of the image with a HEAD request.
func (n *Native) Digest(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (digest.Digest, error) {
	sc := n.systemContext(creds)

	var d digest.Digest
	err := retry.IfNecessary(ctx, func() error {
		var err error
		d, err = docker.GetDigest(ctx, sc, ref)
		return err
	}, n.retryOptions())
	if err != nil {
		return "", fmt.Errorf("getting digest of %s: %w", ref.StringWithinTransport(), err)
	}

	return d, nil
}

// Copy copies the image. When Architectures is set and the source is a
// multi-architecture image, only the Linux images for those architectures are
// copied and the others are removed from the copied index.
func (n *Native) Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error {
	policy := acceptAnything
	if n.Policy != nil {
		policy = n.Policy
	}
	policyContext, err := signature.NewPolicyContext(policy)
	if err != nil {
		return fmt.Errorf("creating signature policy context: %w", err)
	}
	defer func() {
		if err := policyContext.Destroy(); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msg("destroying signature policy context")
		}
	}()

	log.Ctx(ctx).Trace().
		Str("src", src.StringWithinTransport()).
		Str("dest", dest.StringWithinTransport()).
		Msg("copy image")

	err = retry.IfNecessary(ctx, func() error {
		opts := &copy.Options{
			SourceCtx:          n.systemContext(srcCreds),
			DestinationCtx:     n.systemContext(destCreds),
			ImageListSelection: copy.CopyAllImages,
			ReportWriter:       io.Discard,
			// A digest pinned source is often pushed by tag; keep its digest so
			// pods can pull the copy by that digest.
			PreserveDigests: pinnedByDigest(src),
			// Signatures are only read to verify the source. Copying them
			// would fail for a target registry that has no signature storage
			// configured in RegistriesDir; imageCopySignatures copies cosign
			// signatures instead.
			RemoveSignatures: n.verifies(),
		}

		copySrc := src
		if len(n.Architectures) > 0 {
			opened, err := n.selectArchitectures(ctx, src, opts)
			if err != nil {
				return err
			}
			copySrc = opened
		}

		_, err := copy.Image(ctx, policyContext, dest, copySrc, opts)
		return err
	}, n.retryOptions())
	if err != nil {
		return fmt.Errorf("copying %s to %s: %w", src.StringWithinTransport(), dest.StringWithinTransport(), err)
	}

	return nil
}

// selectArchitectures reads the manifest of src and, if it is a
// multi-architecture image, sets opts to copy only the Linux images for
// n.Architectures. It returns a reference that hands the already opened
// source to copy.Image, so the manifest is fetched from the source once.
func (n *Native) selectArchitectures(ctx context.Context, src ctypes.ImageReference, opts *copy.Options) (ctypes.ImageReference, error) {
	imgSrc, err := src.NewImageSource(ctx, opts.SourceCtx)
	if err != nil {
		return nil, err
	}
	ref := &openedReference{ImageReference: src, src: imgSrc}

	blob, mimeType, err := imgSrc.GetManifest(ctx, nil)
	if err != nil {
		ref.close(ctx)
		return nil, err
	}
	if !manifest.MIMETypeIsMultiImage(mimeType) {
		return ref, nil
	}

	if opts.PreserveDigests {
		// Removing images from the index changes its digest.
		log.Ctx(ctx).Debug().Str("src", src.StringWithinTransport()).
			Msg("image is pinned by digest, copying all architectures")
		return ref, nil
	}

	list, err := manifest.ListFromBlob(blob, mimeType)
	if err != nil {
		ref.close(ctx)
		return nil, fmt.Errorf("parsing manifest list of %s: %w", src.StringWithinTransport(), err)
	}

	instances, err := matchArchitectures(list, n.Architectures)
	if err != nil {
		ref.close(ctx)
		return nil, fmt.Errorf("reading manifest list of %s: %w", src.StringWithinTransport(), err)
	}
	if len(instances) == 0 {
		log.Ctx(ctx).Warn().Str("src", src.StringWithinTransport()).Strs("architectures", n.Architectures).
			Msg("image has none of the configured architectures, copying all architectures")
		return ref, nil
	}

	opts.ImageListSelection = copy.CopySpecificImages
	opts.Instances = instances
	opts.SparseManifestListAction = copy.StripSparseManifestList
	return ref, nil
}

// matchArchitectures returns the images in list that run on Linux on one of
// the architectures. An architecture without a variant matches all variants.
func matchArchitectures(list manifest.List, architectures []string) ([]digest.Digest, error) {
	var matched []digest.Digest
	for _, d := range list.Instances() {
		instance, err := list.Instance(d)
		if err != nil {
			return nil, err
		}
		p := instance.ReadOnly.Platform
		if p == nil || p.OS != "linux" {
			continue
		}
		for _, arch := range architectures {
			name, variant, _ := strings.Cut(arch, "/")
			if p.Architecture == name && (variant == "" || p.Variant == variant) {
				matched = append(matched, d)
				break
			}
		}
	}
	return matched, nil
}

// openedReference is an ImageReference whose first NewImageSource returns an
// image source that is already open. copy.Image closes it.
type openedReference struct {
	ctypes.ImageReference
	src ctypes.ImageSource
}

func (r *openedReference) NewImageSource(ctx context.Context, sys *ctypes.SystemContext) (ctypes.ImageSource, error) {
	if r.src != nil {
		src := r.src
		r.src = nil
		return src, nil
	}
	return r.ImageReference.NewImageSource(ctx, sys)
}

// close closes the source if copy.Image never took it.
func (r *openedReference) close(ctx context.Context) {
	if r.src == nil {
		return
	}
	if err := r.src.Close(); err != nil {
		log.Ctx(ctx).Debug().Err(err).Msg("closing image source")
	}
	r.src = nil
}
