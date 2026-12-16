package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/signature/signer"
	"go.podman.io/image/v5/signature/sigstore"
)

// sigstoreRegistriesDir writes a registries.d directory that stores and reads
// signatures as sigstore attachments, the tags cosign uses, on every registry.
func sigstoreRegistriesDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "default.yaml"),
		[]byte("default-docker:\n  use-sigstore-attachments: true\n"), 0o600))
	return dir
}

// sigstoreKey generates a signing key pair and returns a signer for it and
// the path of its public key.
func sigstoreKey(t *testing.T) (*signer.Signer, string) {
	t.Helper()
	dir := t.TempDir()
	keys, err := sigstore.GenerateKeyPair([]byte("pass"))
	require.NoError(t, err)
	privPath := filepath.Join(dir, "cosign.key")
	pubPath := filepath.Join(dir, "cosign.pub")
	require.NoError(t, os.WriteFile(privPath, keys.PrivateKey, 0o600))
	require.NoError(t, os.WriteFile(pubPath, keys.PublicKey, 0o600))

	s, err := sigstore.NewSigner(sigstore.WithPrivateKeyFile(privPath, []byte("pass")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, pubPath
}

// pushImage writes a single-platform image to repo:tag.
func (r testRegistry) pushImage(t *testing.T, repoTag string) {
	t.Helper()
	img, err := random.Image(512, 1)
	require.NoError(t, err)
	tag, err := name.NewTag(r.host + "/" + repoTag)
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, img, remote.WithTransport(r.srv.Client().Transport)))
}

// sign copies repoTag onto itself and adds a sigstore signature, the same
// signature format cosign writes.
func (r testRegistry) sign(t *testing.T, certDir, registriesDir, repoTag string, s *signer.Signer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	n := newTestNative(certDir)
	n.RegistriesDir = registriesDir
	policyContext, err := signature.NewPolicyContext(acceptAnything)
	require.NoError(t, err)
	defer func() { _ = policyContext.Destroy() }()

	ref := mustRef(t, r.host+"/"+repoTag)
	_, err = copy.Image(ctx, policyContext, ref, ref, &copy.Options{
		SourceCtx:      n.systemContext(Credentials{}),
		DestinationCtx: n.systemContext(Credentials{}),
		Signers:        []*signer.Signer{s},
	})
	require.NoError(t, err)
}

// writePolicy writes a containers-policy.json that only accepts images on
// host signed with the key in pubKeyPath.
func writePolicy(t *testing.T, host, pubKeyPath string) string {
	t.Helper()
	policy := map[string]any{
		"default": []any{map[string]any{"type": "reject"}},
		"transports": map[string]any{
			"docker": map[string]any{
				host: []any{map[string]any{
					"type":    "sigstoreSigned",
					"keyPath": pubKeyPath,
					"signedIdentity": map[string]any{
						"type": "matchRepository",
					},
				}},
			},
		},
	}
	b, err := json.Marshal(policy)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func TestNativeCopyVerifiesSignatures(t *testing.T) {
	certDir := t.TempDir()
	src := startRegistry(t, certDir)
	dst := startRegistry(t, certDir)
	registriesDir := sigstoreRegistriesDir(t)
	trusted, trustedPub := sigstoreKey(t)
	other, _ := sigstoreKey(t)

	src.pushImage(t, "library/signed:1.0")
	src.sign(t, certDir, registriesDir, "library/signed:1.0", trusted)
	src.pushImage(t, "library/unsigned:1.0")
	src.pushImage(t, "library/other:1.0")
	src.sign(t, certDir, registriesDir, "library/other:1.0", other)

	b, err := New(NameNative, Options{
		PolicyFile:    writePolicy(t, src.host, trustedPub),
		RegistriesDir: registriesDir,
	})
	require.NoError(t, err)
	n := b.(*Native)
	n.CertDir = certDir
	n.MaxRetry = 1
	n.RetryDelay = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	tests := []struct {
		name    string
		repoTag string
		wantErr bool
	}{
		{name: "signed with the trusted key", repoTag: "library/signed:1.0"},
		{name: "not signed", repoTag: "library/unsigned:1.0", wantErr: true},
		{name: "signed with another key", repoTag: "library/other:1.0", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dstRef := mustRef(t, dst.host+"/"+tt.repoTag)
			err := n.Copy(ctx, mustRef(t, src.host+"/"+tt.repoTag), Credentials{}, dstRef, Credentials{})
			exists, existsErr := n.Exists(ctx, dstRef, Credentials{})
			require.NoError(t, existsErr)
			if tt.wantErr {
				require.ErrorContains(t, err, "Source image rejected")
				assert.False(t, exists, "a rejected image is not copied")
				return
			}
			require.NoError(t, err)
			assert.True(t, exists)
		})
	}
}

func TestNewVerificationOptions(t *testing.T) {
	_, err := New(NameNative, Options{PolicyFile: filepath.Join(t.TempDir(), "missing.json")})
	require.ErrorContains(t, err, "signature policy")

	broken := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(broken, []byte(`{"default": [{"type": "nope"}]}`), 0o600))
	_, err = New(NameNative, Options{PolicyFile: broken})
	require.ErrorContains(t, err, "signature policy")

	_, err = New(NameNative, Options{RegistriesDir: filepath.Join(t.TempDir(), "missing")})
	require.ErrorContains(t, err, "registries.d")

	_, err = New(NameNative, Options{RegistriesDir: broken})
	require.ErrorContains(t, err, "not a directory")

	_, pub := sigstoreKey(t)
	policy := writePolicy(t, "registry.example.com", pub)
	registriesDir := sigstoreRegistriesDir(t)
	b, err := New(NameNative, Options{PolicyFile: policy, RegistriesDir: registriesDir})
	require.NoError(t, err)
	assert.NotNil(t, b.(*Native).Policy)
	assert.Equal(t, registriesDir, b.(*Native).RegistriesDir)

	bin, _ := fakeSkopeo(t, "0")
	t.Setenv("PATH", filepath.Dir(bin))
	b, err = New(NameSkopeo, Options{PolicyFile: policy, RegistriesDir: registriesDir})
	require.NoError(t, err)
	assert.Equal(t, policy, b.(*Skopeo).PolicyFile)
	assert.Equal(t, registriesDir, b.(*Skopeo).RegistriesDir)
}
