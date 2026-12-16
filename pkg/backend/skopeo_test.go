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

// fakeSkopeo writes a script that records its arguments, one per line, and
// exits with exitCode. It returns the script and the file it records to.
func fakeSkopeo(t *testing.T, exitCode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "skopeo")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho fake-output\nexit " + exitCode + "\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	return bin, argsFile
}

func readArgs(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestCredArgs(t *testing.T) {
	assert.Equal(t, []string{"--src-creds", "u:p"}, credArgs(Credentials{Creds: "u:p", AuthFile: "/a"}, "src-"))
	assert.Equal(t, []string{"--dest-authfile", "/a"}, credArgs(Credentials{AuthFile: "/a"}, "dest-"))
	assert.Equal(t, []string{"--no-creds"}, credArgs(Credentials{}, ""))
}

func TestRedact(t *testing.T) {
	args := []string{"copy", "--src-creds", "u:secret", "--dest-creds", "AWS:token", "--creds", "x:y", "--src-authfile", "/a"}
	assert.Equal(t,
		[]string{"copy", "--src-creds", "<redacted>", "--dest-creds", "<redacted>", "--creds", "<redacted>", "--src-authfile", "/a"},
		redact(args))
	assert.Equal(t, "u:secret", args[2], "redact must not change its input")
}

func TestSkopeoExists(t *testing.T) {
	ref := mustRef(t, "registry.example.com/library/app:1.0")

	bin, argsFile := fakeSkopeo(t, "0")
	exists, err := (&Skopeo{Binary: bin}).Exists(context.Background(), ref, Credentials{Creds: "u:p"})
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, []string{"inspect", "--retry-times", "3", "docker://registry.example.com/library/app:1.0", "--creds", "u:p"}, readArgs(t, argsFile))

	bin, _ = fakeSkopeo(t, "1")
	exists, err = (&Skopeo{Binary: bin}).Exists(context.Background(), ref, Credentials{})
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestSkopeoCopy(t *testing.T) {
	src := mustRef(t, "docker.io/library/nginx:latest")
	dest := mustRef(t, "registry.example.com/docker.io/library/nginx:latest")

	bin, argsFile := fakeSkopeo(t, "0")
	require.NoError(t, (&Skopeo{Binary: bin}).Copy(context.Background(), src, Credentials{}, dest, Credentials{Creds: "AWS:token"}))
	assert.Equal(t, []string{
		"--override-os", "linux", "copy", "--multi-arch", "all", "--retry-times", "3",
		"docker://docker.io/library/nginx:latest", "docker://registry.example.com/docker.io/library/nginx:latest",
		"--src-no-creds", "--dest-creds", "AWS:token",
	}, readArgs(t, argsFile))

	bin, _ = fakeSkopeo(t, "1")
	err := (&Skopeo{Binary: bin}).Copy(context.Background(), src, Credentials{AuthFile: "/a"}, dest, Credentials{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fake-output")
}
