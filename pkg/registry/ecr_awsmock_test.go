//go:build awsmock

// Tests in this file run the ECR client against an emulated AWS endpoint
// (moto server) instead of a hand-written fake, so they exercise the real
// AWS SDK request signing, serialization and error handling.
//
// Run them with `make test-awsmock`, or start moto yourself and run:
//
//	AWS_ENDPOINT_URL=http://127.0.0.1:5000 go test -tags awsmock -run AWSMock ./pkg/registry/...
//
// The image copy test runs with each image backend; its skopeo case needs
// skopeo on the PATH and is skipped without it.
package registry

import (
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/transports/alltransports"
)

const (
	// moto's default account ID
	awsMockAccountID = "123456789012"
	awsMockRegion    = "us-east-1"
)

// setupAWSMock points the AWS SDK at the mock endpoint, isolates the test from
// any real AWS configuration on the machine, and resets the mock's state.
func setupAWSMock(t *testing.T) string {
	t.Helper()

	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	if endpoint == "" {
		t.Fatal("AWS_ENDPOINT_URL must point at a moto server, e.g. http://127.0.0.1:5000 (see `make test-awsmock`)")
	}
	u, err := url.Parse(endpoint)
	require.NoError(t, err)
	if strings.HasSuffix(u.Hostname(), "amazonaws.com") {
		t.Fatalf("AWS_ENDPOINT_URL %q points at real AWS; these tests must only run against a mock", endpoint)
	}

	// Static fake credentials and no shared config, so a developer's own
	// profile or SSO session can never be picked up.
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", awsMockRegion)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	resp, err := http.Post(strings.TrimRight(endpoint, "/")+"/moto-api/reset", "application/json", nil)
	require.NoError(t, err, "is the moto server running at %s?", endpoint)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode, "resetting moto state")

	return endpoint
}

// rawECRClient returns a plain SDK client for the mock, used to set up and
// inspect state independently of the code under test.
func rawECRClient(t *testing.T) *ecr.Client {
	t.Helper()
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(awsMockRegion))
	require.NoError(t, err)
	return ecr.NewFromConfig(cfg)
}

func newAWSMockECRClient(t *testing.T, cfg config.AWS) *ECRClient {
	t.Helper()
	if cfg.AccountID == "" {
		cfg.AccountID = awsMockAccountID
	}
	if cfg.Region == "" {
		cfg.Region = awsMockRegion
	}
	// Mirror the defaults applied by config.SetViperDefaults.
	if cfg.ECROptions.EncryptionConfiguration.EncryptionType == "" {
		cfg.ECROptions.EncryptionConfiguration.EncryptionType = "AES256"
	}
	if cfg.ECROptions.ImageTagMutability == "" {
		cfg.ECROptions.ImageTagMutability = "MUTABLE"
	}
	client, err := NewECRClient(cfg, config.Cache{TTL: config.DefaultCacheTTL, Jitter: config.DefaultCacheJitter}, nil)
	require.NoError(t, err)
	t.Cleanup(client.scheduler.Stop)
	return client
}

func TestAWSMockNewECRClient(t *testing.T) {
	setupAWSMock(t)

	client := newAWSMockECRClient(t, config.AWS{})

	assert.Equal(t, "123456789012.dkr.ecr.us-east-1.amazonaws.com", client.Endpoint())
	assert.True(t, strings.HasPrefix(client.Credentials(), "AWS:"), "auth token should decode to AWS:<password>, got %q", client.Credentials())

	dockerConfig, err := GenerateDockerConfig(client)
	require.NoError(t, err)
	assert.Contains(t, string(dockerConfig), client.Endpoint())

	// moto returns a token that expired in 2015. The renewal must still be
	// scheduled at least a minute out instead of looping immediately.
	jobs := client.scheduler.Jobs()
	require.Len(t, jobs, 1)
	assert.WithinDuration(t, time.Now().Add(minTokenRenewalDelay), jobs[0].NextRun(), 10*time.Second)
}

func TestAWSMockNewECRClientAssumeRole(t *testing.T) {
	setupAWSMock(t)

	client := newAWSMockECRClient(t, config.AWS{Role: "arn:aws:iam::123456789012:role/k8s-image-swapper"})
	assert.True(t, strings.HasPrefix(client.Credentials(), "AWS:"))

	// The ECR client must be signing with the temporary credentials returned
	// by STS AssumeRole, not with the static base credentials.
	sdkClient, ok := client.client.(*ecr.Client)
	require.True(t, ok)
	creds, err := sdkClient.Options().Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	assert.NotEqual(t, "test", creds.AccessKeyID)
	assert.NotEmpty(t, creds.SessionToken)
	assert.Contains(t, creds.Source, "AssumeRoleProvider")
}

func TestAWSMockCreateRepository(t *testing.T) {
	setupAWSMock(t)

	accessPolicy := `{"Version":"2012-10-17","Statement":[{"Sid":"AllowPull","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::123456789012:root"},"Action":["ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"]}]}`
	lifecyclePolicy := `{"rules":[{"rulePriority":1,"description":"expire untagged","selection":{"tagStatus":"untagged","countType":"imageCountMoreThan","countNumber":5},"action":{"type":"expire"}}]}`

	client := newAWSMockECRClient(t, config.AWS{ECROptions: config.ECROptions{
		AccessPolicy:               accessPolicy,
		LifecyclePolicy:            lifecyclePolicy,
		ImageTagMutability:         "IMMUTABLE",
		ImageScanningConfiguration: config.ImageScanningConfiguration{ImageScanOnPush: true},
		EncryptionConfiguration:    config.EncryptionConfiguration{EncryptionType: "AES256"},
		Tags:                       []config.Tag{{Key: "CreatedBy", Value: "k8s-image-swapper"}},
	}})

	ctx := context.Background()
	const repo = "docker.io/library/nginx"
	require.NoError(t, client.CreateRepository(ctx, repo))

	api := rawECRClient(t)
	described, err := api.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{repo}})
	require.NoError(t, err)
	require.Len(t, described.Repositories, 1)
	r := described.Repositories[0]
	assert.Equal(t, awsMockAccountID, aws.ToString(r.RegistryId))
	assert.Equal(t, ecrtypes.ImageTagMutabilityImmutable, r.ImageTagMutability)
	require.NotNil(t, r.ImageScanningConfiguration)
	assert.True(t, r.ImageScanningConfiguration.ScanOnPush)
	require.NotNil(t, r.EncryptionConfiguration)
	assert.Equal(t, ecrtypes.EncryptionTypeAes256, r.EncryptionConfiguration.EncryptionType)

	tags, err := api.ListTagsForResource(ctx, &ecr.ListTagsForResourceInput{ResourceArn: r.RepositoryArn})
	require.NoError(t, err)
	assert.Equal(t, []ecrtypes.Tag{{Key: aws.String("CreatedBy"), Value: aws.String("k8s-image-swapper")}}, tags.Tags)

	policy, err := api.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{RepositoryName: aws.String(repo)})
	require.NoError(t, err)
	assert.JSONEq(t, accessPolicy, aws.ToString(policy.PolicyText))

	lifecycle, err := api.GetLifecyclePolicy(ctx, &ecr.GetLifecyclePolicyInput{RepositoryName: aws.String(repo)})
	require.NoError(t, err)
	assert.JSONEq(t, lifecyclePolicy, aws.ToString(lifecycle.LifecyclePolicyText))
}

func TestAWSMockCreateRepositoryKMS(t *testing.T) {
	setupAWSMock(t)

	client := newAWSMockECRClient(t, config.AWS{ECROptions: config.ECROptions{
		ImageTagMutability:      "MUTABLE",
		EncryptionConfiguration: config.EncryptionConfiguration{EncryptionType: "KMS", KmsKey: "arn:aws:kms:us-east-1:123456789012:key/test"},
	}})

	ctx := context.Background()
	require.NoError(t, client.CreateRepository(ctx, "quay.io/org/app"))

	described, err := rawECRClient(t).DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{"quay.io/org/app"}})
	require.NoError(t, err)
	enc := described.Repositories[0].EncryptionConfiguration
	require.NotNil(t, enc)
	assert.Equal(t, ecrtypes.EncryptionTypeKms, enc.EncryptionType)
	assert.Equal(t, "arn:aws:kms:us-east-1:123456789012:key/test", aws.ToString(enc.KmsKey))
}

func TestAWSMockCreateRepositoryAlreadyExists(t *testing.T) {
	setupAWSMock(t)

	ctx := context.Background()
	const repo = "docker.io/library/redis"
	api := rawECRClient(t)
	_, err := api.CreateRepository(ctx, &ecr.CreateRepositoryInput{RepositoryName: aws.String(repo)})
	require.NoError(t, err)

	accessPolicy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"ecr:BatchGetImage"}]}`
	client := newAWSMockECRClient(t, config.AWS{ECROptions: config.ECROptions{
		AccessPolicy:       accessPolicy,
		ImageTagMutability: "MUTABLE",
	}})

	// The real SDK returns a typed RepositoryAlreadyExistsException, which
	// must be treated as success, and the policy still has to be applied.
	require.NoError(t, client.CreateRepository(ctx, repo))

	policy, err := api.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{RepositoryName: aws.String(repo)})
	require.NoError(t, err)
	assert.JSONEq(t, accessPolicy, aws.ToString(policy.PolicyText))
}

func TestAWSMockCreateRepositoryCached(t *testing.T) {
	setupAWSMock(t)

	ctx := context.Background()
	client := newAWSMockECRClient(t, config.AWS{ECROptions: config.ECROptions{ImageTagMutability: "MUTABLE"}})
	require.NoError(t, client.CreateRepository(ctx, "docker.io/library/alpine"))
	client.cache.Wait()

	// Delete the repository behind the client's back. Today a cached
	// repository name is not re-created until its 24h cache entry expires;
	// this pins that behaviour so a change to the repository cache shows up
	// here. (Issue 843 is about the separate image-existence cache.)
	_, err := rawECRClient(t).DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String("docker.io/library/alpine"), Force: true})
	require.NoError(t, err)

	require.NoError(t, client.CreateRepository(ctx, "docker.io/library/alpine"))
	_, err = rawECRClient(t).DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{"docker.io/library/alpine"}})
	var notFound *ecrtypes.RepositoryNotFoundException
	assert.ErrorAs(t, err, &notFound)
}

func TestAWSMockCreateRepositoryError(t *testing.T) {
	setupAWSMock(t)

	client := newAWSMockECRClient(t, config.AWS{ECROptions: config.ECROptions{
		ImageTagMutability: "MUTABLE",
		LifecyclePolicy:    `not json`,
	}})

	// An error from a follow-up call must be returned to the caller and must
	// not mark the repository as created in the cache.
	err := client.CreateRepository(context.Background(), "docker.io/library/busybox")
	var invalid *ecrtypes.InvalidParameterException
	require.ErrorAs(t, err, &invalid)
	client.cache.Wait()
	_, found := client.cache.Get("docker.io/library/busybox")
	assert.False(t, found)
}

// startRegistry runs an in-memory OCI registry over TLS and returns its
// host:port and the PEM encoded certificate it serves.
func startRegistry(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "https://"), srv
}

func TestAWSMockCopyImage(t *testing.T) {
	setupAWSMock(t)

	src, srcSrv := startRegistry(t)
	dst, dstSrv := startRegistry(t)

	// The backends must trust the registries' self-signed certificates.
	// skopeo runs as a separate process and reads SSL_CERT_FILE for its
	// system pool; the native backend reads the CA files in its CertDir.
	certDir := t.TempDir()
	caBundle := filepath.Join(certDir, "ca.crt")
	var pemCerts []byte
	for _, srv := range []*httptest.Server{srcSrv, dstSrv} {
		pemCerts = append(pemCerts, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})...)
	}
	require.NoError(t, os.WriteFile(caBundle, pemCerts, 0o600))
	t.Setenv("SSL_CERT_FILE", caBundle)

	img, err := random.Image(1024, 2)
	require.NoError(t, err)
	srcTag, err := name.NewTag(src + "/library/app:1.0")
	require.NoError(t, err)
	require.NoError(t, remote.Write(srcTag, img, remote.WithTransport(srcSrv.Client().Transport)))
	wantDigest, err := img.Digest()
	require.NoError(t, err)

	srcRef, err := alltransports.ParseImageName("docker://" + src + "/library/app:1.0")
	require.NoError(t, err)
	missingRef, err := alltransports.ParseImageName("docker://" + src + "/library/missing:1.0")
	require.NoError(t, err)

	tests := []struct {
		name     string
		backend  backend.Backend
		needs    string
		errMatch string
	}{
		// A failing copy surfaces skopeo's output in the error.
		{name: "skopeo", backend: backend.NewSkopeo(), needs: "skopeo", errMatch: "stderr"},
		{name: "native", backend: &backend.Native{CertDir: certDir, MaxRetry: 1, RetryDelay: time.Millisecond}, errMatch: "library/missing:1.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.needs != "" {
				if _, err := exec.LookPath(tt.needs); err != nil {
					t.Skipf("%s not found on PATH", tt.needs)
				}
			}

			repo := "/" + tt.name + "/docker.io/library/app:1.0"
			dstRef, err := alltransports.ParseImageName("docker://" + dst + repo)
			require.NoError(t, err)

			client := newAWSMockECRClient(t, config.AWS{})
			client.backend = tt.backend
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			assert.False(t, client.ImageExists(ctx, dstRef), "image should not exist before the copy")

			require.NoError(t, client.CopyImage(ctx, srcRef, "", dstRef, client.Credentials()))

			assert.True(t, client.ImageExists(ctx, dstRef), "image should exist after the copy")

			dstTag, err := name.NewTag(dst + repo)
			require.NoError(t, err)
			desc, err := remote.Head(dstTag, remote.WithTransport(dstSrv.Client().Transport))
			require.NoError(t, err)
			assert.Equal(t, wantDigest, desc.Digest)

			err = client.CopyImage(ctx, missingRef, "", dstRef, "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errMatch)
		})
	}
}
