package registry

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/dgraph-io/ristretto"
	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/go-co-op/gocron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeECRAPI struct {
	createErr      error
	createInput    *ecr.CreateRepositoryInput
	policyInput    *ecr.SetRepositoryPolicyInput
	lifecycleInput *ecr.PutLifecyclePolicyInput
	authOutput     *ecr.GetAuthorizationTokenOutput
}

func (f *fakeECRAPI) CreateRepository(_ context.Context, in *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
	f.createInput = in
	return &ecr.CreateRepositoryOutput{}, f.createErr
}

func (f *fakeECRAPI) SetRepositoryPolicy(_ context.Context, in *ecr.SetRepositoryPolicyInput, _ ...func(*ecr.Options)) (*ecr.SetRepositoryPolicyOutput, error) {
	f.policyInput = in
	return &ecr.SetRepositoryPolicyOutput{}, nil
}

func (f *fakeECRAPI) PutLifecyclePolicy(_ context.Context, in *ecr.PutLifecyclePolicyInput, _ ...func(*ecr.Options)) (*ecr.PutLifecyclePolicyOutput, error) {
	f.lifecycleInput = in
	return &ecr.PutLifecyclePolicyOutput{}, nil
}

func (f *fakeECRAPI) GetAuthorizationToken(_ context.Context, _ *ecr.GetAuthorizationTokenInput, _ ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	return f.authOutput, nil
}

func newTestECRClient(t *testing.T, api ECRAPI, options config.ECROptions) *ECRClient {
	t.Helper()
	cache, err := ristretto.NewCache(&ristretto.Config{NumCounters: 100, MaxCost: 100, BufferItems: 64})
	require.NoError(t, err)
	return &ECRClient{client: api, cache: cache, targetAccount: "123456789012", options: options}
}

func TestECRCreateRepository(t *testing.T) {
	api := &fakeECRAPI{}
	client := newTestECRClient(t, api, config.ECROptions{
		ImageTagMutability:         "IMMUTABLE",
		ImageScanningConfiguration: config.ImageScanningConfiguration{ImageScanOnPush: true},
		EncryptionConfiguration:    config.EncryptionConfiguration{EncryptionType: "KMS", KmsKey: "alias/key"},
		Tags:                       []config.Tag{{Key: "CreatedBy", Value: "k8s-image-swapper"}},
		AccessPolicy:               `{"Version":"2012-10-17"}`,
		LifecyclePolicy:            `{"rules":[]}`,
	})

	require.NoError(t, client.CreateRepository(context.Background(), "docker.io/library/nginx"))

	assert.Equal(t, &ecr.CreateRepositoryInput{
		RepositoryName: aws.String("docker.io/library/nginx"),
		EncryptionConfiguration: &ecrtypes.EncryptionConfiguration{
			EncryptionType: ecrtypes.EncryptionTypeKms,
			KmsKey:         aws.String("alias/key"),
		},
		ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{ScanOnPush: true},
		ImageTagMutability:         ecrtypes.ImageTagMutabilityImmutable,
		RegistryId:                 aws.String("123456789012"),
		Tags:                       []ecrtypes.Tag{{Key: aws.String("CreatedBy"), Value: aws.String("k8s-image-swapper")}},
	}, api.createInput)
	require.NotNil(t, api.policyInput)
	assert.Equal(t, `{"Version":"2012-10-17"}`, *api.policyInput.PolicyText)
	require.NotNil(t, api.lifecycleInput)
	assert.Equal(t, `{"rules":[]}`, *api.lifecycleInput.LifecyclePolicyText)
}

func TestECRCreateRepositoryAlreadyExists(t *testing.T) {
	api := &fakeECRAPI{createErr: &ecrtypes.RepositoryAlreadyExistsException{Message: aws.String("exists")}}
	client := newTestECRClient(t, api, config.ECROptions{AccessPolicy: `{}`})

	require.NoError(t, client.CreateRepository(context.Background(), "docker.io/library/nginx"))
	assert.NotNil(t, api.policyInput, "access policy should still be applied to an existing repository")
}

func TestECRCreateRepositoryError(t *testing.T) {
	api := &fakeECRAPI{createErr: errors.New("access denied")}
	client := newTestECRClient(t, api, config.ECROptions{AccessPolicy: `{}`})

	assert.EqualError(t, client.CreateRepository(context.Background(), "docker.io/library/nginx"), "access denied")
	assert.Nil(t, api.policyInput)
}

func TestECRRequestAuthToken(t *testing.T) {
	expiresAt := time.Now().Add(12 * time.Hour)
	api := &fakeECRAPI{authOutput: &ecr.GetAuthorizationTokenOutput{
		AuthorizationData: []ecrtypes.AuthorizationData{{
			AuthorizationToken: aws.String(base64.StdEncoding.EncodeToString([]byte("AWS:secret"))),
			ExpiresAt:          &expiresAt,
		}},
	}}
	client := newTestECRClient(t, api, config.ECROptions{})

	token, expiry, err := client.requestAuthToken()
	require.NoError(t, err)
	assert.Equal(t, []byte("AWS:secret"), token)
	assert.Equal(t, expiresAt, expiry)
}

func TestECRRequestAuthTokenEmpty(t *testing.T) {
	client := newTestECRClient(t, &fakeECRAPI{authOutput: &ecr.GetAuthorizationTokenOutput{}}, config.ECROptions{})

	_, _, err := client.requestAuthToken()
	assert.Error(t, err)
}

func newTokenTestClient(t *testing.T, expiresAt time.Time) *ECRClient {
	t.Helper()
	api := &fakeECRAPI{authOutput: &ecr.GetAuthorizationTokenOutput{
		AuthorizationData: []ecrtypes.AuthorizationData{{
			AuthorizationToken: aws.String(base64.StdEncoding.EncodeToString([]byte("AWS:secret"))),
			ExpiresAt:          &expiresAt,
		}},
	}}
	client := newTestECRClient(t, api, config.ECROptions{})
	client.scheduler = gocron.NewScheduler(time.UTC)
	client.scheduler.StartAsync()
	t.Cleanup(client.scheduler.Stop)
	return client
}

func TestECRScheduleTokenRenewal(t *testing.T) {
	expiresAt := time.Now().Add(12 * time.Hour)
	client := newTokenTestClient(t, expiresAt)

	require.NoError(t, client.scheduleTokenRenewal())
	assert.Equal(t, "AWS:secret", client.Credentials())

	jobs := client.scheduler.Jobs()
	require.Len(t, jobs, 1)
	assert.WithinDuration(t, expiresAt.Add(-2*time.Minute), jobs[0].NextRun(), time.Second)
}

func TestECRScheduleTokenRenewalExpiredToken(t *testing.T) {
	client := newTokenTestClient(t, time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC))

	require.NoError(t, client.scheduleTokenRenewal())

	// An already expired token must not trigger an immediate renewal loop.
	jobs := client.scheduler.Jobs()
	require.Len(t, jobs, 1)
	assert.WithinDuration(t, time.Now().Add(minTokenRenewalDelay), jobs[0].NextRun(), 5*time.Second)
}
