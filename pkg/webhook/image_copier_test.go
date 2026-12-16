package webhook

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/estahn/k8s-image-swapper/v2/pkg/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.podman.io/image/v5/transports/alltransports"
	corev1 "k8s.io/api/core/v1"
)

func TestImageCopier_withDeadline(t *testing.T) {
	mutator := NewImageSwapperWithOpts(
		nil,
		ImageCopyDeadline(8*time.Second),
	)

	imageSwapper, _ := mutator.(*ImageSwapper)

	imageCopier := &ImageCopier{
		imageSwapper: imageSwapper,
		context:      context.Background(),
	}

	imageCopier = imageCopier.withDeadline()
	deadline, hasDeadline := imageCopier.context.Deadline()

	// test that a deadline has been set
	assert.Equal(t, true, hasDeadline)

	// test that the deadline is future
	assert.GreaterOrEqual(t, deadline, time.Now())

	// test that the context can be canceled
	assert.NotEqual(t, nil, imageCopier.context.Done())

	imageCopier.cancelContext()

	_, ok := <-imageCopier.context.Done()
	// test that the Done channel is closed, meaning the context is canceled
	assert.Equal(t, false, ok)

}

func TestImageCopier_tasksTimeout(t *testing.T) {
	ecrClient := new(mockECRClient)
	ecrClient.On(
		"CreateRepository",
		mock.AnythingOfType("*context.timerCtx"),
		&ecr.CreateRepositoryInput{
			ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{
				ScanOnPush: true,
			},
			ImageTagMutability: ecrtypes.ImageTagMutabilityMutable,
			RepositoryName:     aws.String("docker.io/library/init-container"),
			RegistryId:         aws.String("123456789"),
			Tags: []ecrtypes.Tag{
				{
					Key:   aws.String("CreatedBy"),
					Value: aws.String("k8s-image-swapper"),
				},
			},
		}).Return(mock.Anything)

	registryClient, _ := registry.NewMockECRClient(ecrClient, "ap-southeast-2", "123456789.dkr.ecr.ap-southeast-2.amazonaws.com", "123456789", "arn:aws:iam::123456789:role/fakerole")

	// image swapper with an instant timeout for testing purpose
	mutator := NewImageSwapperWithOpts(
		registryClient,
		ImageCopyDeadline(0*time.Second),
	)

	imageSwapper, _ := mutator.(*ImageSwapper)

	srcRef, _ := alltransports.ParseImageName("docker://library/init-container:latest")
	targetRef, _ := alltransports.ParseImageName("docker://123456789.dkr.ecr.ap-southeast-2.amazonaws.com/docker.io/library/init-container:latest")
	imageCopier := &ImageCopier{
		imageSwapper:    imageSwapper,
		context:         context.Background(),
		sourceImageRef:  srcRef,
		targetImageRef:  targetRef,
		imagePullPolicy: corev1.PullAlways,
		sourcePod: &corev1.Pod{
			Spec: corev1.PodSpec{
				ServiceAccountName: "service-account",
				ImagePullSecrets:   []corev1.LocalObjectReference{},
			},
		},
	}
	imageCopier = imageCopier.withDeadline()

	// test that copy steps generate timeout errors
	var timeoutError error

	timeoutError = imageCopier.run(imageCopier.taskCheckImage)
	assert.Equal(t, context.DeadlineExceeded, timeoutError)

	timeoutError = imageCopier.run(imageCopier.taskCreateRepository)
	assert.Equal(t, context.DeadlineExceeded, timeoutError)

	timeoutError = imageCopier.run(imageCopier.taskCopyImage)
	assert.Equal(t, context.DeadlineExceeded, timeoutError)

	timeoutError = imageCopier.taskCheckImage()
	assert.Equal(t, context.DeadlineExceeded, timeoutError)

	timeoutError = imageCopier.taskCreateRepository()
	assert.Equal(t, context.DeadlineExceeded, timeoutError)

	timeoutError = imageCopier.taskCopyImage()
	assert.Equal(t, context.DeadlineExceeded, timeoutError)
}

func TestImageCopier_createRepositoryDisabled(t *testing.T) {
	ecrClient := new(mockECRClient)

	registryClient, _ := registry.NewMockECRClient(ecrClient, "ap-southeast-2", "123456789.dkr.ecr.ap-southeast-2.amazonaws.com", "123456789", "arn:aws:iam::123456789:role/fakerole")

	mutator := NewImageSwapperWithOpts(
		registryClient,
		CreateRepository(false),
	)

	imageSwapper, _ := mutator.(*ImageSwapper)

	srcRef, _ := alltransports.ParseImageName("docker://library/nginx:latest")
	imageCopier := &ImageCopier{
		imageSwapper:   imageSwapper,
		context:        context.Background(),
		sourceImageRef: srcRef,
	}

	assert.NoError(t, imageCopier.taskCreateRepository())
	ecrClient.AssertNotCalled(t, "CreateRepository", mock.Anything, mock.Anything)
}

func TestImageCopier_createRepositoryEnabledByDefault(t *testing.T) {
	mutator := NewImageSwapperWithOpts(nil)
	imageSwapper, _ := mutator.(*ImageSwapper)

	assert.True(t, imageSwapper.createRepository)
}

// Regression test for #135: a failure to write the temporary auth file must be
// returned as an error rather than panic on a nil *os.File.
func TestImageCopier_taskCopyImageAuthFileError(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))

	mutator := NewImageSwapperWithOpts(nil)
	imageSwapper, _ := mutator.(*ImageSwapper)

	imageCopier := &ImageCopier{
		imageSwapper: imageSwapper,
		context:      context.Background(),
		sourcePod:    &corev1.Pod{},
	}

	var err error
	assert.NotPanics(t, func() { err = imageCopier.taskCopyImage() })
	assert.ErrorContains(t, err, "generating auth file")
}
