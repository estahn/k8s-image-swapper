package secrets

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
	"github.com/estahn/k8s-image-swapper/v2/pkg/registry"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

//type ExampleTestSuite struct {
//	suite.Suite
//}
//
//func (suite *ExampleTestSuite) SetupTest() {
//}
//func (suite *ExampleTestSuite) TestExample() {
//	assert.Equal(suite.T(), 5, 1)
//}
//
//func TestExampleTestSuite(t *testing.T) {
//	suite.Run(t, new(ExampleTestSuite))
//}

// Test:
//+------------------+-----+----------------+
//|                  | Pod | ServiceAccount |
//+------------------+-----+----------------+
//| ImagePullSecrets | Y   | Y              |
//+------------------+-----+----------------+
//| ImagePullSecrets | Y   | N              |
//+------------------+-----+----------------+
//| ImagePullSecrets | N   | Y              |
//+------------------+-----+----------------+
//| ImagePullSecrets | N   | N              |
//+------------------+-----+----------------+
//
// Multple image pull secrets on pod + service account
// Pod secret should override service account secret

func TestKubernetesCredentialProvider_GetImagePullSecrets(t *testing.T) {
	clientSet := fake.NewSimpleClientset()

	svcAccount := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-service-account",
		},
		ImagePullSecrets: []corev1.LocalObjectReference{
			{Name: "my-sa-secret"},
		},
	}
	svcAccountSecretDockerConfigJson := []byte(`{"auths":{"my-sa-secret.registry.example.com":{"username":"my-sa-secret","password":"xxxxxxxxxxx","email":"jdoe@example.com","auth":"c3R...zE2"}}}`)
	svcAccountSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-sa-secret",
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: svcAccountSecretDockerConfigJson,
		},
	}
	podSecretDockerConfigJson := []byte(`{"auths":{"my-pod-secret.registry.example.com":{"username":"my-sa-secret","password":"xxxxxxxxxxx","email":"jdoe@example.com","auth":"c3R...zE2"}}}`)
	podSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-pod-secret",
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: podSecretDockerConfigJson,
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "my-pod",
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: "my-service-account",
			ImagePullSecrets: []corev1.LocalObjectReference{
				{Name: "my-pod-secret"},
			},
		},
	}

	_, _ = clientSet.CoreV1().ServiceAccounts("test-ns").Create(context.TODO(), svcAccount, metav1.CreateOptions{})
	_, _ = clientSet.CoreV1().Secrets("test-ns").Create(context.TODO(), svcAccountSecret, metav1.CreateOptions{})
	_, _ = clientSet.CoreV1().Secrets("test-ns").Create(context.TODO(), podSecret, metav1.CreateOptions{})

	provider := NewKubernetesImagePullSecretsProvider(clientSet)
	result, err := provider.GetImagePullSecrets(context.Background(), pod)

	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Len(t, result.Secrets, 2)
	assert.Equal(t, svcAccountSecretDockerConfigJson, result.Secrets["my-sa-secret"])
	assert.Equal(t, podSecretDockerConfigJson, result.Secrets["my-pod-secret"])
}

// TestImagePullSecretsResult_WithDefault tests if authenticated private registries work
func TestImagePullSecretsResult_WithDefault(t *testing.T) {
	fakeToken := []byte("token")
	fakeBase64Token := base64.StdEncoding.EncodeToString(fakeToken)
	fakeAccountIds := []string{"12345678912", "9876543210"}
	fakeRegions := []string{"us-east-1", "us-west-1"}
	fakeEcrDomains := []string{
		fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", fakeAccountIds[0], fakeRegions[0]),
		fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", fakeAccountIds[1], fakeRegions[1]),
	}

	expected := &ImagePullSecretsResult{
		Secrets: map[string][]byte{
			"source-ecr-0": []byte("{\"auths\":{\"" + fakeEcrDomains[0] + "\":{\"auth\":\"" + fakeBase64Token + "\"}}}"),
			"source-ecr-1": []byte("{\"auths\":{\"" + fakeEcrDomains[1] + "\":{\"auth\":\"" + fakeBase64Token + "\"}}}"),
		},
		Aggregate: []byte("{\"auths\":{\"" + fakeEcrDomains[0] + "\":{\"auth\":\"" + fakeBase64Token + "\"},\"" + fakeEcrDomains[1] + "\":{\"auth\":\"" + fakeBase64Token + "\"}}}"),
	}

	fakeRegistry1 := registry.NewDummyECRClient(fakeRegions[0], fakeAccountIds[0], "", config.ECROptions{}, fakeToken)
	fakeRegistry2 := registry.NewDummyECRClient(fakeRegions[1], fakeAccountIds[1], "", config.ECROptions{}, fakeToken)
	fakeRegistries := []registry.Client{fakeRegistry1, fakeRegistry2}

	r := NewImagePullSecretsResultWithDefaults(fakeRegistries)

	assert.Equal(t, r, expected)
}

// TestImagePullSecretsResult_Add tests if aggregation works
func TestImagePullSecretsResult_Add(t *testing.T) {
	expected := &ImagePullSecretsResult{
		Secrets: map[string][]byte{
			"foo": []byte("{\"foo\":\"123\"}"),
			"bar": []byte("{\"bar\":\"456\"}"),
		},
		Aggregate: []byte("{\"bar\":\"456\",\"foo\":\"123\"}"),
	}

	r := NewImagePullSecretsResult()
	r.Add("foo", []byte("{\"foo\":\"123\"}"))
	r.Add("bar", []byte("{\"bar\":\"456\"}"))

	assert.Equal(t, r, expected)
}

// TestKubernetesCredentialProvider_GetImagePullSecretsMissingServiceAccount checks that a service account
// which can't be fetched (missing or forbidden) is not fatal and pod secrets are still collected.
func TestKubernetesCredentialProvider_GetImagePullSecretsMissingServiceAccount(t *testing.T) {
	clientSet := fake.NewSimpleClientset()

	podSecretDockerConfigJson := []byte(`{"auths":{"my-pod-secret.registry.example.com":{"auth":"c3R...zE2"}}}`)
	_, _ = clientSet.CoreV1().Secrets("test-ns").Create(context.TODO(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pod-secret"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: podSecretDockerConfigJson},
	}, metav1.CreateOptions{})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "my-pod"},
		Spec: corev1.PodSpec{
			ServiceAccountName: "missing",
			ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "my-pod-secret"}},
		},
	}

	result, err := NewKubernetesImagePullSecretsProvider(clientSet).GetImagePullSecrets(context.Background(), pod)

	assert.NoError(t, err)
	assert.Len(t, result.Secrets, 1)
	assert.Equal(t, podSecretDockerConfigJson, result.Secrets["my-pod-secret"])
}

// TestImagePullSecretsResult_AuthFile checks the aggregate is written to a temp file, and that an
// unusable temp dir surfaces as an error rather than a nil file.
func TestImagePullSecretsResult_AuthFile(t *testing.T) {
	result := NewImagePullSecretsResult()
	result.Add("secret", []byte(`{"auths":{"registry.example.com":{"auth":"eHg6eHg="}}}`))

	t.Setenv("TMPDIR", t.TempDir())
	f, err := result.AuthFile()
	assert.NoError(t, err)
	content, err := os.ReadFile(f.Name())
	assert.NoError(t, err)
	assert.Equal(t, result.Aggregate, content)

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))
	f, err = result.AuthFile()
	assert.Error(t, err)
	assert.Nil(t, f)
}
