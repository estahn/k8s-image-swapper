package registry

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.podman.io/image/v5/docker/reference"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/dgraph-io/ristretto"
	"github.com/estahn/k8s-image-swapper/v2/pkg/backend"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/go-co-op/gocron"
	"github.com/opencontainers/go-digest"
	"github.com/rs/zerolog/log"
	ctypes "go.podman.io/image/v5/types"
)

// ECRAPI is the subset of the ECR API used by ECRClient. It allows the
// client to be replaced with a mock in tests.
type ECRAPI interface {
	CreateRepository(ctx context.Context, params *ecr.CreateRepositoryInput, optFns ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error)
	SetRepositoryPolicy(ctx context.Context, params *ecr.SetRepositoryPolicyInput, optFns ...func(*ecr.Options)) (*ecr.SetRepositoryPolicyOutput, error)
	PutLifecyclePolicy(ctx context.Context, params *ecr.PutLifecyclePolicyInput, optFns ...func(*ecr.Options)) (*ecr.PutLifecyclePolicyOutput, error)
	GetAuthorizationToken(ctx context.Context, params *ecr.GetAuthorizationTokenInput, optFns ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
}

type ECRClient struct {
	client        ECRAPI
	ecrDomain     string
	authTokenMu   sync.RWMutex
	authToken     []byte
	cache         *ristretto.Cache
	scheduler     *gocron.Scheduler
	targetAccount string
	options       config.ECROptions
	cacheConfig   config.Cache
	backend       backend.Backend
}

// NewECRClient returns a client for the ECR registry in clientConfig. Images
// are inspected and copied with imageBackend, or the default backend if nil.
func NewECRClient(clientConfig config.AWS, cacheConfig config.Cache, imageBackend backend.Backend) (*ECRClient, error) {
	ecrDomain := clientConfig.EcrDomain()

	ctx := context.Background()

	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(clientConfig.Region),
		awsconfig.WithHTTPClient(awshttp.NewBuildableClient().WithTimeout(3*time.Second)),
	)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	if clientConfig.Role != "" {
		log.Info().Str("assumedRole", clientConfig.Role).Msg("assuming specified role")
		stsClient := sts.NewFromConfig(cfg)
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(stsClient, clientConfig.Role))
	}

	ecrClient := ecr.NewFromConfig(cfg)

	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e7,     // number of keys to track frequency of (10M).
		MaxCost:     1 << 30, // maximum cost of cache (1GB).
		BufferItems: 64,      // number of keys per Get buffer.
	})
	if err != nil {
		panic(err)
	}

	scheduler := gocron.NewScheduler(time.UTC)
	scheduler.StartAsync()

	client := &ECRClient{
		client:        ecrClient,
		ecrDomain:     ecrDomain,
		cache:         cache,
		scheduler:     scheduler,
		targetAccount: clientConfig.AccountID,
		options:       clientConfig.ECROptions,
		cacheConfig:   cacheConfig,
		backend:       backendOrDefault(imageBackend),
	}

	if err := client.scheduleTokenRenewal(); err != nil {
		return nil, err
	}

	return client, nil
}

func (e *ECRClient) Credentials() string {
	e.authTokenMu.RLock()
	defer e.authTokenMu.RUnlock()
	return string(e.authToken)
}

func (e *ECRClient) CreateRepository(ctx context.Context, name string) error {
	if _, found := e.cache.Get(name); found {
		return nil
	}

	log.Ctx(ctx).Debug().Str("repository", name).Msg("create repository")

	encryptionConfiguration := &ecrtypes.EncryptionConfiguration{
		EncryptionType: ecrtypes.EncryptionType(e.options.EncryptionConfiguration.EncryptionType),
	}

	if e.options.EncryptionConfiguration.EncryptionType == "KMS" {
		encryptionConfiguration.KmsKey = aws.String(e.options.EncryptionConfiguration.KmsKey)
	}

	_, err := e.client.CreateRepository(ctx, &ecr.CreateRepositoryInput{
		RepositoryName:          aws.String(name),
		EncryptionConfiguration: encryptionConfiguration,
		ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{
			ScanOnPush: e.options.ImageScanningConfiguration.ImageScanOnPush,
		},
		ImageTagMutability: ecrtypes.ImageTagMutability(e.options.ImageTagMutability),
		RegistryId:         &e.targetAccount,
		Tags:               e.buildEcrTags(),
	})

	if err != nil {
		// An already existing repository is a valid case, every other error is not.
		var alreadyExists *ecrtypes.RepositoryAlreadyExistsException
		if !errors.As(err, &alreadyExists) {
			return err
		}
	}

	if len(e.options.AccessPolicy) > 0 {
		log.Ctx(ctx).Debug().Str("repo", name).Str("accessPolicy", e.options.AccessPolicy).Msg("setting access policy on repo")
		_, err := e.client.SetRepositoryPolicy(ctx, &ecr.SetRepositoryPolicyInput{
			PolicyText:     &e.options.AccessPolicy,
			RegistryId:     &e.targetAccount,
			RepositoryName: aws.String(name),
		})

		if err != nil {
			log.Err(err).Msg(err.Error())
			return err
		}
	}

	if len(e.options.LifecyclePolicy) > 0 {
		log.Ctx(ctx).Debug().Str("repo", name).Str("lifecyclePolicy", e.options.LifecyclePolicy).Msg("setting lifecycle policy on repo")
		_, err := e.client.PutLifecyclePolicy(ctx, &ecr.PutLifecyclePolicyInput{
			LifecyclePolicyText: &e.options.LifecyclePolicy,
			RegistryId:          &e.targetAccount,
			RepositoryName:      aws.String(name),
		})

		if err != nil {
			log.Err(err).Msg(err.Error())
			return err
		}
	}

	e.cache.SetWithTTL(name, "", 1, time.Duration(24*time.Hour))

	return nil
}

func (e *ECRClient) buildEcrTags() []ecrtypes.Tag {
	ecrTags := []ecrtypes.Tag{}

	for _, t := range e.options.Tags {
		ecrTags = append(ecrTags, ecrtypes.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}

	return ecrTags
}

func (e *ECRClient) RepositoryExists() bool {
	panic("implement me")
}

func (e *ECRClient) CopyImage(ctx context.Context, srcRef ctypes.ImageReference, srcCreds string, destRef ctypes.ImageReference, destCreds string) error {
	return e.backend.Copy(ctx,
		srcRef, backend.Credentials{AuthFile: srcCreds},
		destRef, backend.Credentials{Creds: destCreds},
	)
}

// ImageDigest returns the digest of the image, using the client's credentials
// for images in this registry and the auth file srcCreds for others.
func (e *ECRClient) ImageDigest(ctx context.Context, imageRef ctypes.ImageReference, srcCreds string) (digest.Digest, error) {
	creds := backend.Credentials{AuthFile: srcCreds}
	if e.IsOrigin(imageRef) {
		creds = backend.Credentials{Creds: e.Credentials()}
	}
	return e.backend.Digest(ctx, imageRef, creds)
}

func (e *ECRClient) PullImage() error {
	panic("implement me")
}

func (e *ECRClient) PutImage() error {
	panic("implement me")
}

// ForgetImage drops imageRef from the image existence cache.
func (e *ECRClient) ForgetImage(imageRef ctypes.ImageReference) {
	e.cache.Del(imageRef.DockerReference().String())
}

func (e *ECRClient) ImageExists(ctx context.Context, imageRef ctypes.ImageReference) bool {
	ref := imageRef.DockerReference().String()
	if e.cacheConfig.Enabled() {
		if _, found := e.cache.Get(ref); found {
			log.Ctx(ctx).Trace().Str("ref", ref).Msg("found in cache")
			return true
		}
	}

	exists, err := e.backend.Exists(ctx, imageRef, backend.Credentials{Creds: e.Credentials()})
	if err != nil {
		log.Ctx(ctx).Err(err).Str("ref", ref).Msg("unable to check if the image exists")
		return false
	}
	if !exists {
		log.Ctx(ctx).Trace().Str("ref", ref).Msg("not found in target repository")
		return false
	}

	log.Ctx(ctx).Trace().Str("ref", ref).Msg("found in target repository")

	if e.cacheConfig.Enabled() {
		e.cache.SetWithTTL(ref, "", 1, e.cacheConfig.EntryTTL())
	}

	return true
}

func (e *ECRClient) Endpoint() string {
	return e.ecrDomain
}

// IsOrigin returns true if the references origin is from this registry
func (e *ECRClient) IsOrigin(imageRef ctypes.ImageReference) bool {
	domain := reference.Domain(imageRef.DockerReference())
	return domain == e.Endpoint()
}

// requestAuthToken requests and returns an authentication token from ECR with its expiration date
func (e *ECRClient) requestAuthToken() ([]byte, time.Time, error) {
	// The token grants access to every ECR registry the IAM principal can
	// reach, so there is no need to pass the (deprecated) RegistryIds field.
	getAuthTokenOutput, err := e.client.GetAuthorizationToken(context.Background(), &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return []byte(""), time.Time{}, err
	}

	if len(getAuthTokenOutput.AuthorizationData) == 0 {
		return []byte(""), time.Time{}, errors.New("ECR returned no authorization data")
	}

	authToken, err := base64.StdEncoding.DecodeString(*getAuthTokenOutput.AuthorizationData[0].AuthorizationToken)
	if err != nil {
		return []byte(""), time.Time{}, err
	}

	return authToken, *getAuthTokenOutput.AuthorizationData[0].ExpiresAt, nil
}

// minTokenRenewalDelay is the shortest time between two auth token renewals.
const minTokenRenewalDelay = time.Minute

// scheduleTokenRenewal sets a scheduler to execute token renewal before the token expires
func (e *ECRClient) scheduleTokenRenewal() error {
	token, expiryAt, err := e.requestAuthToken()
	if err != nil {
		return err
	}

	renewalAt := expiryAt.Add(-2 * time.Minute)
	// Never renew sooner than a minute from now, so a token that is already
	// (or nearly) expired, or a skewed clock, can't cause a tight renewal loop.
	if earliest := time.Now().Add(minTokenRenewalDelay); renewalAt.Before(earliest) {
		renewalAt = earliest
	}

	e.authTokenMu.Lock()
	e.authToken = token
	e.authTokenMu.Unlock()

	log.Debug().Time("expiryAt", expiryAt).Time("renewalAt", renewalAt).Msg("auth token set, schedule next token renewal")

	j, _ := e.scheduler.Every(1).StartAt(renewalAt).Do(e.scheduleTokenRenewal)
	j.LimitRunsTo(1)

	return nil
}

// For testing purposes
func NewDummyECRClient(region string, targetAccount string, role string, options config.ECROptions, authToken []byte) *ECRClient {
	return &ECRClient{
		targetAccount: targetAccount,
		options:       options,
		ecrDomain:     fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", targetAccount, region),
		authToken:     authToken,
		backend:       offlineBackend{},
	}
}

func NewMockECRClient(ecrClient ECRAPI, region string, ecrDomain string, targetAccount, role string) (*ECRClient, error) {
	client := &ECRClient{
		client:        ecrClient,
		ecrDomain:     ecrDomain,
		cache:         nil,
		scheduler:     nil,
		targetAccount: targetAccount,
		authToken:     []byte("mock-ecr-client-fake-auth-token"),
		backend:       offlineBackend{},
		options: config.ECROptions{
			ImageTagMutability:         "MUTABLE",
			ImageScanningConfiguration: config.ImageScanningConfiguration{ImageScanOnPush: true},
			EncryptionConfiguration:    config.EncryptionConfiguration{EncryptionType: "AES256"},
			Tags:                       []config.Tag{{Key: "CreatedBy", Value: "k8s-image-swapper"}, {Key: "AnotherTag", Value: "another-tag"}},
		},
	}

	return client, nil
}
