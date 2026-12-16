package utils

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog/log"
)

var (
	tlsCertExpiry = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "k8s_image_swapper_tls_cert_expiry_timestamp_seconds",
		Help: "Expiry (NotAfter) of the serving TLS certificate, as a Unix timestamp.",
	})
	tlsCertReloads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_image_swapper_tls_cert_reloads_total",
		Help: "Serving TLS certificate reloads, by result (success or error).",
	}, []string{"result"})
	tlsHandshakeErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "k8s_image_swapper_tls_handshake_errors_total",
		Help: "TLS handshake errors reported by the webhook server.",
	})
)

// DefaultCertPollInterval is how often the key pair is re-read from disk, as a
// fallback for file system events that are missed.
const DefaultCertPollInterval = time.Minute

// KeypairReloader serves a TLS key pair from disk and reloads it when the
// files change, so a certificate rotated by e.g. cert-manager is picked up
// without restarting the process.
type KeypairReloader struct {
	certMu      sync.RWMutex
	cert        *tls.Certificate
	tlsCertFile string
	tlsKeyFile  string
}

// NewKeypairReloader loads the key pair once and returns an error if it is invalid.
// Call Watch to keep it up to date.
func NewKeypairReloader(tlsCertFile, tlsKeyFile string) (*KeypairReloader, error) {
	kpr := &KeypairReloader{
		tlsCertFile: tlsCertFile,
		tlsKeyFile:  tlsKeyFile,
	}
	if _, err := kpr.reload(); err != nil {
		return nil, err
	}
	return kpr, nil
}

// Watch reloads the key pair on any file system event in the directories that
// hold the certificate and key, and additionally every pollInterval. It blocks
// until ctx is cancelled.
//
// Kubernetes updates a mounted Secret by atomically swapping a hidden "..data"
// symlink, so the certificate file itself never reports an event. That is why
// any event in the directory triggers a reload, and why polling backs it up.
func (kpr *KeypairReloader) Watch(ctx context.Context, pollInterval time.Duration) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer func() { _ = watcher.Close() }()

	dirs := map[string]struct{}{
		filepath.Dir(kpr.tlsCertFile): {},
		filepath.Dir(kpr.tlsKeyFile):  {},
	}
	for dir := range dirs {
		if err := watcher.Add(dir); err != nil {
			return fmt.Errorf("watching %s: %w", dir, err)
		}
	}

	if pollInterval <= 0 {
		pollInterval = DefaultCertPollInterval
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			log.Debug().Str("file", event.Name).Str("op", event.Op.String()).Msg("TLS certificate directory changed")
			kpr.tryReload()
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			log.Err(err).Msg("TLS certificate watcher error")
		case <-ticker.C:
			kpr.tryReload()
		}
	}
}

// tryReload reloads the key pair and logs the outcome. A failed reload keeps
// serving the previous certificate, since files can be briefly inconsistent
// while they are being replaced.
func (kpr *KeypairReloader) tryReload() {
	changed, err := kpr.reload()
	if err != nil {
		tlsCertReloads.WithLabelValues("error").Inc()
		log.Err(err).Msg("could not reload TLS certificate, keeping the current one")
		return
	}
	if changed {
		tlsCertReloads.WithLabelValues("success").Inc()
	}
}

// reload reads the key pair from disk and swaps it in if it differs from the
// one being served. It reports whether the certificate changed.
func (kpr *KeypairReloader) reload() (bool, error) {
	newCert, err := tls.LoadX509KeyPair(kpr.tlsCertFile, kpr.tlsKeyFile)
	if err != nil {
		return false, err
	}

	kpr.certMu.Lock()
	defer kpr.certMu.Unlock()
	if kpr.cert != nil && sameChain(kpr.cert, &newCert) {
		return false, nil
	}
	kpr.cert = &newCert

	if leaf := newCert.Leaf; leaf != nil {
		tlsCertExpiry.Set(float64(leaf.NotAfter.Unix()))
		logCertificate(leaf)
	}
	return true, nil
}

// GetCertificateFunc returns a function for tls.Config.GetCertificate. It runs
// on every TLS handshake and only returns the cached certificate.
func (kpr *KeypairReloader) GetCertificateFunc() func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		kpr.certMu.RLock()
		defer kpr.certMu.RUnlock()
		return kpr.cert, nil
	}
}

func sameChain(a, b *tls.Certificate) bool {
	if len(a.Certificate) != len(b.Certificate) {
		return false
	}
	for i := range a.Certificate {
		if !bytes.Equal(a.Certificate[i], b.Certificate[i]) {
			return false
		}
	}
	return true
}

func logCertificate(leaf *x509.Certificate) {
	evt := log.Info()
	if time.Now().After(leaf.NotAfter) {
		evt = log.Warn()
	}
	evt.Strs("dnsNames", leaf.DNSNames).
		Str("subject", leaf.Subject.String()).
		Time("notBefore", leaf.NotBefore).
		Time("notAfter", leaf.NotAfter).
		Msg("loaded TLS certificate")
}

// TLSErrorLogWriter receives the http.Server error log. It counts TLS
// handshake errors and logs them through zerolog with a troubleshooting hint.
type TLSErrorLogWriter struct{}

func (TLSErrorLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		tlsHandshakeErrors.Inc()
		evt := log.Warn().Str("error", msg)
		if strings.Contains(msg, "bad certificate") || strings.Contains(msg, "unknown certificate authority") {
			evt = evt.Str("hint", "the API server rejected the webhook certificate: check that it has not expired, that its DNS names match the webhook service, and that the webhook caBundle matches its CA")
		}
		evt.Msg("TLS handshake error")
		return len(p), nil
	}
	log.Error().Msg(msg)
	return len(p), nil
}
