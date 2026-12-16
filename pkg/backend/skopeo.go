package backend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"

	"github.com/opencontainers/go-digest"
	"github.com/rs/zerolog/log"
	"go.podman.io/image/v5/docker/reference"
	ctypes "go.podman.io/image/v5/types"
)

// Skopeo is a Backend that runs the skopeo binary.
//
// Credentials given as "USERNAME:PASSWORD" are written to a temporary auth
// file that only this process can read, so they never appear on the skopeo
// command line where other processes could see them.
type Skopeo struct {
	// Binary is the skopeo executable; "skopeo" looks it up on PATH.
	Binary string
	// PolicyFile is a containers-policy.json(5) file passed with --policy.
	// Empty uses skopeo's default policy.
	PolicyFile string
	// RegistriesDir is a containers-registries.d(5) directory passed with
	// --registries.d. Empty uses skopeo's default.
	RegistriesDir string
}

// NewSkopeo returns a Backend that runs skopeo from PATH.
func NewSkopeo() *Skopeo {
	return &Skopeo{Binary: "skopeo"}
}

// writeAuthFile writes creds for host to a new temporary auth file in the
// docker config.json format and returns its path.
func writeAuthFile(host, creds string) (string, error) {
	content, err := json.Marshal(map[string]map[string]map[string]string{
		"auths": {host: {"auth": base64.StdEncoding.EncodeToString([]byte(creds))}},
	})
	if err != nil {
		return "", err
	}

	// os.CreateTemp creates the file with mode 0600.
	f, err := os.CreateTemp("", "k8s-image-swapper-auth-*.json")
	if err != nil {
		return "", fmt.Errorf("creating auth file: %w", err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("writing auth file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("writing auth file: %w", err)
	}
	return f.Name(), nil
}

// credArgs returns the skopeo flags that authenticate against the registry of
// ref. prefix is "", "src-" or "dest-". cleanup removes any temporary auth
// file and must be called once skopeo has finished.
func credArgs(creds Credentials, ref ctypes.ImageReference, prefix string) (args []string, cleanup func(), err error) {
	cleanup = func() {}

	switch {
	case creds.Creds != "":
		host := reference.Domain(ref.DockerReference())
		path, err := writeAuthFile(host, creds.Creds)
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() {
			if err := os.Remove(path); err != nil {
				log.Warn().Err(err).Str("path", path).Msg("removing temporary auth file")
			}
		}
		args = []string{"--" + prefix + "authfile", path}
	case creds.AuthFile != "":
		args = []string{"--" + prefix + "authfile", creds.AuthFile}
	default:
		args = []string{"--" + prefix + "no-creds"}
	}

	if creds.InsecureSkipTLSVerify {
		args = append(args, "--"+prefix+"tls-verify=false")
	}

	return args, cleanup, nil
}

// Exists runs skopeo inspect. skopeo does not tell a missing image apart from
// other failures, so every failure is reported as a missing image.
func (s *Skopeo) Exists(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (bool, error) {
	image := ref.DockerReference().String()

	authArgs, cleanup, err := credArgs(creds, ref, "")
	defer cleanup()
	if err != nil {
		return false, err
	}

	args := append([]string{
		"inspect",
		"--retry-times", "3",
		"docker://" + image,
	}, authArgs...)

	log.Ctx(ctx).Trace().Str("app", s.Binary).Strs("args", args).Msg("executing command to inspect image")
	if err := exec.CommandContext(ctx, s.Binary, args...).Run(); err != nil {
		log.Ctx(ctx).Trace().Err(err).Str("ref", image).Msg("not found in target repository")
		return false, nil
	}

	log.Ctx(ctx).Trace().Str("ref", image).Msg("found in target repository")
	return true, nil
}

// Digest asks the registry for the digest of the image with a HEAD request.
// skopeo has no command for that (skopeo inspect fetches the whole manifest,
// which Docker Hub counts as a pull), so the lookup runs in-process with the
// library skopeo is built on.
func (s *Skopeo) Digest(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (digest.Digest, error) {
	return NewNative().Digest(ctx, ref, creds)
}

// Copy runs skopeo copy for all architectures of the image.
func (s *Skopeo) Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error {
	srcArgs, srcCleanup, err := credArgs(srcCreds, src, "src-")
	defer srcCleanup()
	if err != nil {
		return err
	}
	destArgs, destCleanup, err := credArgs(destCreds, dest, "dest-")
	defer destCleanup()
	if err != nil {
		return err
	}

	args := []string{"--override-os", "linux"}
	if s.PolicyFile != "" {
		args = append(args, "--policy", s.PolicyFile)
	}
	if s.RegistriesDir != "" {
		args = append(args, "--registries.d", s.RegistriesDir)
	}
	args = append(args,
		"copy",
		"--multi-arch", "all",
		"--retry-times", "3",
	)
	if s.PolicyFile != "" || s.RegistriesDir != "" {
		// Signatures are only read to verify the source, as in the native backend.
		args = append(args, "--remove-signatures")
	}
	if pinnedByDigest(src) {
		args = append(args, "--preserve-digests")
	}
	args = append(args,
		"docker://"+src.DockerReference().String(),
		"docker://"+dest.DockerReference().String(),
	)
	args = append(args, srcArgs...)
	args = append(args, destArgs...)

	log.Ctx(ctx).Trace().Str("app", s.Binary).Strs("args", args).Msg("execute command to copy image")

	output, cmdErr := exec.CommandContext(ctx, s.Binary, args...).CombinedOutput()

	// check if the command timed out during execution for proper logging
	if err := ctx.Err(); err != nil {
		return err
	}

	// enrich error with output from the command which may contain the actual reason
	if cmdErr != nil {
		return fmt.Errorf("command error, stderr: %s, stdout: %s", cmdErr.Error(), string(output))
	}

	return nil
}
