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
}

// NewNative returns a Backend that retries failed operations three times,
// like the skopeo backend.
func NewNative() *Native {
	return &Native{MaxRetry: 3}
}

// acceptAnything is the signature policy for copies. k8s-image-swapper mirrors
// images as they are and does not verify signatures, the same as skopeo with
// its default policy. Setting the policy here means no policy.json is needed.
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

// Copy copies all architectures of the image.
func (n *Native) Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error {
	policyContext, err := signature.NewPolicyContext(acceptAnything)
	if err != nil {
		return fmt.Errorf("creating signature policy context: %w", err)
	}
	defer func() {
		if err := policyContext.Destroy(); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msg("destroying signature policy context")
		}
	}()

	opts := &copy.Options{
		SourceCtx:          n.systemContext(srcCreds),
		DestinationCtx:     n.systemContext(destCreds),
		ImageListSelection: copy.CopyAllImages,
		ReportWriter:       io.Discard,
		// A digest pinned source is often pushed by tag; keep its digest so
		// pods can pull the copy by that digest.
		PreserveDigests: pinnedByDigest(src),
	}

	log.Ctx(ctx).Trace().
		Str("src", src.StringWithinTransport()).
		Str("dest", dest.StringWithinTransport()).
		Msg("copy image")

	err = retry.IfNecessary(ctx, func() error {
		_, err := copy.Image(ctx, policyContext, dest, src, opts)
		return err
	}, n.retryOptions())
	if err != nil {
		return fmt.Errorf("copying %s to %s: %w", src.StringWithinTransport(), dest.StringWithinTransport(), err)
	}

	return nil
}
