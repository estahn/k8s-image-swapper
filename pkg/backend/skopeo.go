package backend

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/rs/zerolog/log"
	ctypes "go.podman.io/image/v5/types"
)

// Skopeo is a Backend that runs the skopeo binary.
type Skopeo struct {
	// Binary is the skopeo executable; "skopeo" looks it up on PATH.
	Binary string
}

// NewSkopeo returns a Backend that runs skopeo from PATH.
func NewSkopeo() *Skopeo {
	return &Skopeo{Binary: "skopeo"}
}

// credArgs returns the skopeo flags for creds. prefix is "", "src-" or "dest-".
func credArgs(creds Credentials, prefix string) []string {
	switch {
	case creds.Creds != "":
		return []string{"--" + prefix + "creds", creds.Creds}
	case creds.AuthFile != "":
		return []string{"--" + prefix + "authfile", creds.AuthFile}
	default:
		return []string{"--" + prefix + "no-creds"}
	}
}

// redact returns args with the value of every --*creds flag replaced, so the
// arguments can be logged without leaking registry tokens.
func redact(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out)-1; i++ {
		switch out[i] {
		case "--creds", "--src-creds", "--dest-creds":
			out[i+1] = "<redacted>"
		}
	}
	return out
}

// Exists runs skopeo inspect. skopeo does not tell a missing image apart from
// other failures, so every failure is reported as a missing image.
func (s *Skopeo) Exists(ctx context.Context, ref ctypes.ImageReference, creds Credentials) (bool, error) {
	image := ref.DockerReference().String()
	args := []string{
		"inspect",
		"--retry-times", "3",
		"docker://" + image,
	}
	args = append(args, credArgs(creds, "")...)

	log.Ctx(ctx).Trace().Str("app", s.Binary).Strs("args", redact(args)).Msg("executing command to inspect image")
	if err := exec.CommandContext(ctx, s.Binary, args...).Run(); err != nil {
		log.Ctx(ctx).Trace().Err(err).Str("ref", image).Msg("not found in target repository")
		return false, nil
	}

	log.Ctx(ctx).Trace().Str("ref", image).Msg("found in target repository")
	return true, nil
}

// Copy runs skopeo copy for all architectures of the image.
func (s *Skopeo) Copy(ctx context.Context, src ctypes.ImageReference, srcCreds Credentials, dest ctypes.ImageReference, destCreds Credentials) error {
	args := []string{
		"--override-os", "linux",
		"copy",
		"--multi-arch", "all",
		"--retry-times", "3",
		"docker://" + src.DockerReference().String(),
		"docker://" + dest.DockerReference().String(),
	}
	args = append(args, credArgs(srcCreds, "src-")...)
	args = append(args, credArgs(destCreds, "dest-")...)

	log.Ctx(ctx).Trace().Str("app", s.Binary).Strs("args", redact(args)).Msg("execute command to copy image")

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
