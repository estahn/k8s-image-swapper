package utils

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeKeyPair writes a fresh self-signed key pair named cn into dir and
// returns the DER bytes of its certificate.
func writeKeyPair(t *testing.T, dir, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return der
}

// secretVolume lays out dir like a Kubernetes Secret volume: tls.crt and
// tls.key are symlinks through "..data", which points at a timestamped
// directory. It returns a function that rotates to a new key pair the same way
// the kubelet does, by atomically swapping the "..data" symlink.
func secretVolume(t *testing.T, dir string) (certFile, keyFile string, first []byte, rotate func(cn string) []byte) {
	t.Helper()
	n := 0
	publish := func(cn string) []byte {
		n++
		ts := filepath.Join(dir, "..2026_"+string(rune('a'+n)))
		der := writeKeyPair(t, ts, cn)
		tmp := filepath.Join(dir, "..data_tmp")
		require.NoError(t, os.Symlink(filepath.Base(ts), tmp))
		require.NoError(t, os.Rename(tmp, filepath.Join(dir, "..data")))
		return der
	}
	first = publish("first.example")
	for _, f := range []string{"tls.crt", "tls.key"} {
		require.NoError(t, os.Symlink(filepath.Join("..data", f), filepath.Join(dir, f)))
	}
	return filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), first, publish
}

func served(t *testing.T, kpr *KeypairReloader) []byte {
	t.Helper()
	cert, err := kpr.GetCertificateFunc()(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	return cert.Certificate[0]
}

func TestKeypairReloaderInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := NewKeypairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	assert.Error(t, err)
}

func TestKeypairReloaderSetsExpiryMetric(t *testing.T) {
	dir := t.TempDir()
	writeKeyPair(t, dir, "metric.example")
	kpr, err := NewKeypairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)

	leaf, err := x509.ParseCertificate(served(t, kpr))
	require.NoError(t, err)
	assert.Equal(t, float64(leaf.NotAfter.Unix()), testutil.ToFloat64(tlsCertExpiry))
}

func TestKeypairReloaderPicksUpSecretVolumeRotation(t *testing.T) {
	certFile, keyFile, first, rotate := secretVolume(t, t.TempDir())
	kpr, err := NewKeypairReloader(certFile, keyFile)
	require.NoError(t, err)
	assert.Equal(t, first, served(t, kpr))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	// A long poll interval, so only the file system event can trigger the reload.
	go func() { done <- kpr.Watch(ctx, time.Hour) }()
	time.Sleep(100 * time.Millisecond) // let the watcher register

	second := rotate("second.example")
	assert.Eventually(t, func() bool {
		return string(served(t, kpr)) == string(second)
	}, 5*time.Second, 20*time.Millisecond)

	cancel()
	assert.NoError(t, <-done)
}

func TestKeypairReloaderPollFallback(t *testing.T) {
	dir := t.TempDir()
	first := writeKeyPair(t, dir, "first.example")
	kpr, err := NewKeypairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)
	assert.Equal(t, first, served(t, kpr))

	// Without Watch running, a poll-driven reload alone must pick up the change.
	second := writeKeyPair(t, dir, "second.example")
	kpr.tryReload()
	assert.Equal(t, second, served(t, kpr))
}

func TestKeypairReloaderKeepsCertificateOnBrokenUpdate(t *testing.T) {
	dir := t.TempDir()
	first := writeKeyPair(t, dir, "first.example")
	kpr, err := NewKeypairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)

	before := testutil.ToFloat64(tlsCertReloads.WithLabelValues("error"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), []byte("not a certificate"), 0o600))
	kpr.tryReload()

	assert.Equal(t, first, served(t, kpr))
	assert.Equal(t, before+1, testutil.ToFloat64(tlsCertReloads.WithLabelValues("error")))
}

func TestTLSErrorLogWriterCountsHandshakeErrors(t *testing.T) {
	before := testutil.ToFloat64(tlsHandshakeErrors)
	w := TLSErrorLogWriter{}
	_, _ = w.Write([]byte("http: TLS handshake error from 10.0.0.1:1234: remote error: tls: bad certificate\n"))
	_, _ = w.Write([]byte("http: some other server error\n"))
	assert.Equal(t, before+1, testutil.ToFloat64(tlsHandshakeErrors))
}
