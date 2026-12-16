/*
Copyright © 2020 Enrico Stahn <enrico.stahn@gmail.com>

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
*/
package config

import (
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/spf13/viper"

	"github.com/estahn/k8s-image-swapper/v2/pkg/types"
)

const DefaultImageCopyDeadline = 8 * time.Second

// DefaultImageBackend is the image backend used when none is configured.
const DefaultImageBackend = "native"

// DefaultImageSwapPolicy is the image swap policy used when none is configured.
const DefaultImageSwapPolicy = "exists"

// DefaultImageCopyPolicy is the image copy policy used when none is configured.
const DefaultImageCopyPolicy = "delayed"

const (
	// DefaultCacheTTL is how long the existence of an image in the target registry is remembered.
	DefaultCacheTTL = 24 * time.Hour
	// DefaultCacheJitter is the maximum random duration added to DefaultCacheTTL.
	DefaultCacheJitter = 3 * time.Hour
)

type Config struct {
	LogLevel  string `yaml:"logLevel" validate:"oneof=trace debug info warn error fatal"`
	LogFormat string `yaml:"logFormat" validate:"oneof=json console"`

	ListenAddress string

	DryRun                  bool          `yaml:"dryRun"`
	ImageSwapPolicy         string        `yaml:"imageSwapPolicy" validate:"oneof=always exists"`
	ImageCopyPolicy         string        `yaml:"imageCopyPolicy" validate:"oneof=delayed immediate force none"`
	ImageCopyDeadline       time.Duration `yaml:"imageCopyDeadline"`
	ImageCopySkipRegistries []string      `yaml:"imageCopySkipRegistries"`
	// ImageReplicatedRegistries lists source registries whose images are
	// already replicated into the target registry under the same repository
	// path, e.g. by ECR cross-region replication. Their images are swapped to
	// the replica and never copied.
	ImageReplicatedRegistries []string `yaml:"imageReplicatedRegistries"`
	// ImageRefreshInterval is how often an image given by tag, e.g. "latest",
	// is checked for a newer version in its source registry once it has been
	// copied. Zero turns the check off. Pods with imagePullPolicy Always are
	// checked on every admission regardless.
	ImageRefreshInterval time.Duration `yaml:"imageRefreshInterval"`

	// ImageCopyArchitectures limits which Linux architectures of a
	// multi-architecture image are copied, e.g. "amd64" or "arm/v7". Empty copies all.
	ImageCopyArchitectures []string `yaml:"imageCopyArchitectures"`

	// ImageCopySignatures also copies the cosign signatures, attestations and
	// SBOMs stored next to an image (the sha256-<digest>.sig, .att and .sbom
	// tags), so policy engines such as Kyverno can verify the copy.
	ImageCopySignatures bool `yaml:"imageCopySignatures"`

	// ImageVerification verifies image signatures before an image is copied.
	ImageVerification ImageVerification `yaml:"imageVerification"`

	Cache Cache `yaml:"cache"`

	// SelfHealing copies images again when pods fail to pull them from the target registry.
	SelfHealing SelfHealing `yaml:"selfHealing"`

	// ImageBackend selects how images are inspected and copied: "skopeo" runs
	// the skopeo binary, "native" uses the go.podman.io/image library in-process.
	ImageBackend string `yaml:"imageBackend" validate:"oneof=native skopeo"`

	Source Source   `yaml:"source"`
	Target Registry `yaml:"target"`

	TLSCertFile string
	TLSKeyFile  string
}

// ImageVerification configures signature verification of source images.
// An image that fails verification is not copied to the target registry.
type ImageVerification struct {
	// PolicyFile is the path of a containers-policy.json(5) file that decides
	// which source images may be copied, e.g. only images signed with a given
	// cosign key. Empty accepts every image.
	PolicyFile string `yaml:"policyFile"`
	// RegistriesDir is the path of a containers-registries.d(5) directory
	// that says where signatures are stored, e.g. that a registry keeps cosign
	// signatures as sigstore attachments. Empty uses /etc/containers/registries.d.
	RegistriesDir string `yaml:"registriesDir"`
}

// Cache configures how long k8s-image-swapper remembers that an image exists in the target registry.
type Cache struct {
	// TTL is how long a positive lookup is cached. Zero or a negative value disables the cache.
	TTL time.Duration `yaml:"ttl"`
	// Jitter is the maximum random duration added to TTL, so entries don't all expire at once.
	Jitter time.Duration `yaml:"jitter"`
}

// SelfHealing configures the pod watcher that copies an image to the target
// registry again when a pod fails to pull it from there.
type SelfHealing struct {
	// Enabled turns the pod watcher on. It needs permission to list and watch pods.
	Enabled bool `yaml:"enabled"`
	// Cooldown is the minimum time between two copies of the same image.
	// Zero uses the default of 5 minutes.
	Cooldown time.Duration `yaml:"cooldown"`
}

// Enabled reports whether image existence lookups should be cached.
func (c Cache) Enabled() bool {
	return c.TTL > 0
}

// EntryTTL returns the lifetime of a new cache entry: TTL plus a random duration in [0, Jitter).
// It returns 0 when the cache is disabled.
func (c Cache) EntryTTL() time.Duration {
	if !c.Enabled() {
		return 0
	}
	if c.Jitter <= 0 {
		return c.TTL
	}
	return c.TTL + time.Duration(rand.Int63n(int64(c.Jitter)))
}

type JMESPathFilter struct {
	JMESPath string `yaml:"jmespath"`
}

type Source struct {
	Registries []Registry       `yaml:"registries"`
	Filters    []JMESPathFilter `yaml:"filters"`
}

type Registry struct {
	Type             string  `yaml:"type"`
	CreateRepository bool    `yaml:"createRepository"`
	AWS              AWS     `yaml:"aws"`
	GCP              GCP     `yaml:"gcp"`
	Generic          Generic `yaml:"generic"`
}

type AWS struct {
	AccountID  string     `yaml:"accountId"`
	Region     string     `yaml:"region"`
	Role       string     `yaml:"role"`
	Prefix     string     `yaml:"prefix"`
	ECROptions ECROptions `yaml:"ecrOptions"`
}

type GCP struct {
	Location     string `yaml:"location"`
	ProjectID    string `yaml:"projectId"`
	RepositoryID string `yaml:"repositoryId"`
}

// Generic describes a registry that implements the OCI distribution API and
// authenticates with a username and password.
type Generic struct {
	// Domain is the registry host, with a port if needed, e.g. "registry.example.com:5000".
	Domain string `yaml:"domain"`
	// Username and Password authenticate against the registry. Without a
	// username the registry is accessed anonymously.
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// PasswordFile is read instead of Password, e.g. a mounted Kubernetes secret.
	PasswordFile string `yaml:"passwordFile"`
	// InsecureSkipTLSVerify disables TLS certificate verification for the registry.
	InsecureSkipTLSVerify bool `yaml:"insecureSkipTLSVerify"`
}

type ECROptions struct {
	AccessPolicy               string                     `yaml:"accessPolicy"`
	LifecyclePolicy            string                     `yaml:"lifecyclePolicy"`
	Tags                       []Tag                      `yaml:"tags"`
	ImageTagMutability         string                     `yaml:"imageTagMutability"  validate:"oneof=MUTABLE IMMUTABLE"`
	ImageScanningConfiguration ImageScanningConfiguration `yaml:"imageScanningConfiguration"`
	EncryptionConfiguration    EncryptionConfiguration    `yaml:"encryptionConfiguration"`
}

type Tag struct {
	Key   string `yaml:"key"`
	Value string `yaml:"value"`
}

type ImageScanningConfiguration struct {
	ImageScanOnPush bool `yaml:"imageScanOnPush"`
}

type EncryptionConfiguration struct {
	EncryptionType string `yaml:"encryptionType" validate:"oneof=KMS AES256"`
	KmsKey         string `yaml:"kmsKey"`
}

func (a *AWS) EcrDomain() string {
	domain := "amazonaws.com"
	if strings.HasPrefix(a.Region, "cn-") {
		domain = "amazonaws.com.cn"
	}
	return fmt.Sprintf("%s.dkr.ecr.%s.%s%s", a.AccountID, a.Region, domain, a.Prefix)
}

func (g *GCP) GarDomain() string {
	return fmt.Sprintf("%s-docker.pkg.dev/%s/%s", g.Location, g.ProjectID, g.RepositoryID)
}

func (r Registry) Domain() string {
	registry, _ := types.ParseRegistry(r.Type)
	switch registry {
	case types.RegistryAWS:
		return r.AWS.EcrDomain()
	case types.RegistryGCP:
		return r.GCP.GarDomain()
	default:
		return ""
	}
}

// provides detailed information about wrongly provided configuration
func CheckRegistryConfiguration(r Registry) error {
	if r.Type == "" {
		return fmt.Errorf("a registry requires a type")
	}

	errorWithType := func(info string) error {
		return fmt.Errorf(`registry of type "%s" %s`, r.Type, info)
	}

	registry, _ := types.ParseRegistry(r.Type)
	switch registry {
	case types.RegistryAWS:
		if r.AWS.Region == "" {
			return errorWithType(`requires a field "region"`)
		}
		if r.AWS.AccountID == "" {
			return errorWithType(`requires a field "accountdId"`)
		}
		if r.AWS.ECROptions.EncryptionConfiguration.EncryptionType == "KMS" && r.AWS.ECROptions.EncryptionConfiguration.KmsKey == "" {
			return errorWithType(`requires a field "kmsKey" if encryptionType is set to "KMS"`)
		}
	case types.RegistryGCP:
		if r.GCP.Location == "" {
			return errorWithType(`requires a field "location"`)
		}
		if r.GCP.ProjectID == "" {
			return errorWithType(`requires a field "projectId"`)
		}
		if r.GCP.RepositoryID == "" {
			return errorWithType(`requires a field "repositoryId"`)
		}
	case types.RegistryGeneric:
		if r.Generic.Domain == "" {
			return errorWithType(`requires a field "domain"`)
		}
		if strings.Contains(r.Generic.Domain, "/") {
			return errorWithType(`requires "domain" to be a host name with an optional port, without a scheme or path`)
		}
		if r.Generic.Password != "" && r.Generic.PasswordFile != "" {
			return errorWithType(`accepts only one of "password" and "passwordFile"`)
		}
		if r.Generic.Username == "" && (r.Generic.Password != "" || r.Generic.PasswordFile != "") {
			return errorWithType(`requires a field "username" when a password is set`)
		}
	}

	return nil
}

// SetViperDefaults configures default values for config items that are not set.
func SetViperDefaults(v *viper.Viper) {
	v.SetDefault("Target.Type", "aws")
	v.SetDefault("Target.CreateRepository", true)
	v.SetDefault("Target.AWS.ECROptions.ImageScanningConfiguration.ImageScanOnPush", true)
	v.SetDefault("Target.AWS.ECROptions.ImageTagMutability", "MUTABLE")
	v.SetDefault("Target.AWS.ECROptions.EncryptionConfiguration.EncryptionType", "AES256")
	v.SetDefault("Cache.TTL", DefaultCacheTTL)
	v.SetDefault("Cache.Jitter", DefaultCacheJitter)
	v.SetDefault("ImageBackend", DefaultImageBackend)
	v.SetDefault("ImageSwapPolicy", DefaultImageSwapPolicy)
	v.SetDefault("ImageCopyPolicy", DefaultImageCopyPolicy)
}
