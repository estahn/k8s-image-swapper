package backend

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/transports/alltransports"
	ctypes "go.podman.io/image/v5/types"
)

func mustRef(t *testing.T, name string) ctypes.ImageReference {
	t.Helper()
	ref, err := alltransports.ParseImageName("docker://" + name)
	require.NoError(t, err)
	return ref
}

// fakeSkopeo writes a script that records its arguments, one per line, copies
// every auth file it is given to auth-1, auth-2, ... and exits with exitCode.
// It returns the script and the directory it records to.
func fakeSkopeo(t *testing.T, exitCode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "skopeo")
	script := `#!/bin/sh
printf '%s\n' "$@" > '` + dir + `/args'
prev=""; n=0
for a in "$@"; do
  case "$prev" in *authfile) n=$((n+1)); cp "$a" '` + dir + `'/auth-$n ;; esac
  prev="$a"
done
echo fake-output
exit ` + exitCode + "\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	return bin, dir
}

func readArgs(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "args"))
	require.NoError(t, err)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

// tempAuthFiles lists the temporary auth files left in TMPDIR.
func tempAuthFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.TempDir(), "k8s-image-swapper-auth-*.json"))
	require.NoError(t, err)
	return files
}

func TestCredArgs(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ref := mustRef(t, "registry.example.com:5000/library/app:1.0")

	args, cleanup, err := credArgs(Credentials{Creds: "u:secret", AuthFile: "/ignored"}, ref, "src-")
	require.NoError(t, err)
	require.Len(t, args, 2)
	assert.Equal(t, "--src-authfile", args[0])
	assert.NotContains(t, strings.Join(args, " "), "secret", "credentials must not appear on the command line")
	info, err := os.Stat(args[1])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.JSONEq(t, `{"auths":{"registry.example.com:5000":{"auth":"dTpzZWNyZXQ="}}}`, readFile(t, args[1]))
	cleanup()
	assert.NoFileExists(t, args[1])

	args, cleanup, err = credArgs(Credentials{AuthFile: "/a"}, ref, "dest-")
	require.NoError(t, err)
	assert.Equal(t, []string{"--dest-authfile", "/a"}, args)
	cleanup()
	assert.Empty(t, tempAuthFiles(t))

	args, cleanup, err = credArgs(Credentials{}, ref, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"--no-creds"}, args)
	cleanup()

	args, cleanup, err = credArgs(Credentials{InsecureSkipTLSVerify: true}, ref, "dest-")
	require.NoError(t, err)
	assert.Equal(t, []string{"--dest-no-creds", "--dest-tls-verify=false"}, args)
	cleanup()
}

func TestSkopeoExists(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ref := mustRef(t, "registry.example.com/library/app:1.0")

	bin, dir := fakeSkopeo(t, "0")
	exists, err := (&Skopeo{Binary: bin}).Exists(context.Background(), ref, Credentials{Creds: "u:p"})
	require.NoError(t, err)
	assert.True(t, exists)
	args := readArgs(t, dir)
	assert.Equal(t, []string{"inspect", "--retry-times", "3", "docker://registry.example.com/library/app:1.0", "--authfile"}, args[:5])
	assert.JSONEq(t, `{"auths":{"registry.example.com":{"auth":"dTpw"}}}`, readFile(t, filepath.Join(dir, "auth-1")))
	assert.Empty(t, tempAuthFiles(t), "the temporary auth file is removed")

	bin, _ = fakeSkopeo(t, "1")
	exists, err = (&Skopeo{Binary: bin}).Exists(context.Background(), ref, Credentials{})
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestSkopeoCopy(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	src := mustRef(t, "docker.io/library/nginx:latest")
	dest := mustRef(t, "registry.example.com/docker.io/library/nginx:latest")

	bin, dir := fakeSkopeo(t, "0")
	require.NoError(t, (&Skopeo{Binary: bin}).Copy(context.Background(), src, Credentials{}, dest, Credentials{Creds: "AWS:token"}))
	args := readArgs(t, dir)
	assert.Equal(t, []string{
		"--override-os", "linux", "copy", "--multi-arch", "all", "--retry-times", "3",
		"docker://docker.io/library/nginx:latest", "docker://registry.example.com/docker.io/library/nginx:latest",
		"--src-no-creds", "--dest-authfile",
	}, args[:len(args)-1])
	assert.JSONEq(t, `{"auths":{"registry.example.com":{"auth":"QVdTOnRva2Vu"}}}`, readFile(t, filepath.Join(dir, "auth-1")))
	assert.Empty(t, tempAuthFiles(t), "the temporary auth file is removed")

	// A source pinned by digest keeps its digest when pushed to a tag.
	digest := "sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909"
	bin, dir = fakeSkopeo(t, "0")
	require.NoError(t, (&Skopeo{Binary: bin}).Copy(context.Background(), mustRef(t, "docker.io/library/nginx@"+digest), Credentials{}, dest, Credentials{}))
	assert.Equal(t, []string{
		"--override-os", "linux", "copy", "--multi-arch", "all", "--retry-times", "3", "--preserve-digests",
		"docker://docker.io/library/nginx@" + digest, "docker://registry.example.com/docker.io/library/nginx:latest",
		"--src-no-creds", "--dest-no-creds",
	}, readArgs(t, dir))

	bin, _ = fakeSkopeo(t, "1")
	err := (&Skopeo{Binary: bin}).Copy(context.Background(), src, Credentials{AuthFile: "/a"}, dest, Credentials{Creds: "AWS:token"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fake-output")
	assert.Empty(t, tempAuthFiles(t), "the temporary auth file is removed after a failure")
}

func TestSkopeoCopyVerification(t *testing.T) {
	src := mustRef(t, "docker.io/library/nginx:latest")
	dest := mustRef(t, "registry.example.com/docker.io/library/nginx:latest")

	bin, dir := fakeSkopeo(t, "0")
	s := &Skopeo{Binary: bin, PolicyFile: "/etc/policy.json", RegistriesDir: "/etc/registries.d"}
	require.NoError(t, s.Copy(context.Background(), src, Credentials{}, dest, Credentials{}))
	assert.Equal(t, []string{
		"--override-os", "linux", "--policy", "/etc/policy.json", "--registries.d", "/etc/registries.d",
		"copy", "--multi-arch", "all", "--retry-times", "3", "--remove-signatures",
		"docker://docker.io/library/nginx:latest", "docker://registry.example.com/docker.io/library/nginx:latest",
		"--src-no-creds", "--dest-no-creds",
	}, readArgs(t, dir))
}
