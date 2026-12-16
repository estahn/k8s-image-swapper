package config

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/stretchr/testify/assert"
)

var defaultCache = Cache{TTL: DefaultCacheTTL, Jitter: DefaultCacheJitter}

var defaultTarget = Registry{
	Type:             "aws",
	CreateRepository: true,
	AWS: AWS{
		ECROptions: ECROptions{
			ImageTagMutability: "MUTABLE",
			ImageScanningConfiguration: ImageScanningConfiguration{
				ImageScanOnPush: true,
			},
			EncryptionConfiguration: EncryptionConfiguration{
				EncryptionType: "AES256",
			},
		},
	},
}

// TestConfigParses validates if yaml annotation do not overlap
func TestConfigParses(t *testing.T) {
	tests := []struct {
		name   string
		cfg    string
		expCfg Config
		expErr bool
	}{
		{
			name: "should render empty config with defaults",
			cfg:  "",
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
						},
					},
				},
			},
		},
		{
			name: "should render multiple filters",
			cfg: `
source:
  filters:
    - jmespath: "obj.metadata.namespace == 'kube-system'"
    - jmespath: "obj.metadata.namespace != 'playground'"
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
						},
					},
				},
				Source: Source{
					Filters: []JMESPathFilter{
						{JMESPath: "obj.metadata.namespace == 'kube-system'"},
						{JMESPath: "obj.metadata.namespace != 'playground'"},
					},
				},
			},
		},
		{
			name: "should render tags config",
			cfg: `
target:
  type: aws
  aws:
    accountId: 123456789
    region: ap-southeast-2
    role: arn:aws:iam::123456789012:role/roleName
    ecrOptions:
      tags:
        - key: CreatedBy
          value: k8s-image-swapper
        - key: A
          value: B
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						AccountID: "123456789",
						Region:    "ap-southeast-2",
						Role:      "arn:aws:iam::123456789012:role/roleName",
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
							Tags: []Tag{
								{
									Key:   "CreatedBy",
									Value: "k8s-image-swapper",
								},
								{
									Key:   "A",
									Value: "B",
								},
							},
						},
					},
				},
			},
		},
		{
			name: "should render multiple source registries",
			cfg: `
source:
  registries:
    - type: "aws"
      aws:
        accountId: "12345678912"
        region: "us-west-1"
    - type: "aws"
      aws:
        accountId: "12345678912"
        region: "us-east-1"
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
						},
					},
				},
				Source: Source{
					Registries: []Registry{
						{
							Type: "aws",
							AWS: AWS{
								AccountID: "12345678912",
								Region:    "us-west-1",
							}},
						{
							Type: "aws",
							AWS: AWS{
								AccountID: "12345678912",
								Region:    "us-east-1",
							}},
					},
				},
			},
		},
		{
			name: "should render custom cache settings",
			cfg: `
cache:
  ttl: 1h
  jitter: 10m
`,
			expCfg: Config{
				Cache:           Cache{TTL: time.Hour, Jitter: 10 * time.Minute},
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target:          defaultTarget,
			},
		},
		{
			name: "should allow disabling the cache",
			cfg: `
cache:
  ttl: 0s
`,
			expCfg: Config{
				Cache:           Cache{TTL: 0, Jitter: DefaultCacheJitter},
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target:          defaultTarget,
			},
		},
		{
			name: "should use previous defaults",
			cfg: `
target:
  type: aws
  aws:
    accountId: 123456789
    region: ap-southeast-2
    role: arn:aws:iam::123456789012:role/roleName
    ecrOptions:
      tags:
        - key: CreatedBy
          value: k8s-image-swapper
        - key: A
          value: B
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						AccountID: "123456789",
						Region:    "ap-southeast-2",
						Role:      "arn:aws:iam::123456789012:role/roleName",
						ECROptions: ECROptions{
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
							ImageTagMutability: "MUTABLE",
							Tags: []Tag{
								{
									Key:   "CreatedBy",
									Value: "k8s-image-swapper",
								},
								{
									Key:   "A",
									Value: "B",
								},
							},
						},
					},
				},
			},
		},
		{
			name: "should disable repository creation",
			cfg: `
target:
  createRepository: false
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target: Registry{
					Type:             "aws",
					CreateRepository: false,
					AWS: AWS{
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
						},
					},
				},
			},
		},
		{
			name: "should render image copy skip registries",
			cfg: `
imageCopySkipRegistries:
  - docker.io
  - registry.k8s.io
`,
			expCfg: Config{
				Cache:                   defaultCache,
				ImageBackend:            DefaultImageBackend,
				ImageSwapPolicy:         DefaultImageSwapPolicy,
				ImageCopyPolicy:         DefaultImageCopyPolicy,
				Target:                  defaultTarget,
				ImageCopySkipRegistries: []string{"docker.io", "registry.k8s.io"},
			},
		},
		{
			name: "should render image replicated registries",
			cfg: `
imageReplicatedRegistries:
  - 123456789012.dkr.ecr.eu-west-1.amazonaws.com
`,
			expCfg: Config{
				Cache:                     defaultCache,
				ImageBackend:              DefaultImageBackend,
				ImageSwapPolicy:           DefaultImageSwapPolicy,
				ImageCopyPolicy:           DefaultImageCopyPolicy,
				Target:                    defaultTarget,
				ImageReplicatedRegistries: []string{"123456789012.dkr.ecr.eu-west-1.amazonaws.com"},
			},
		},
		{
			name: "should render image copy architectures",
			cfg: `
imageCopyArchitectures:
  - amd64
  - arm/v7
`,
			expCfg: Config{
				Cache:                  defaultCache,
				ImageBackend:           DefaultImageBackend,
				ImageSwapPolicy:        DefaultImageSwapPolicy,
				ImageCopyPolicy:        DefaultImageCopyPolicy,
				Target:                 defaultTarget,
				ImageCopyArchitectures: []string{"amd64", "arm/v7"},
			},
		},
		{
			name: "should render image copy signatures",
			cfg:  `imageCopySignatures: true`,
			expCfg: Config{
				Cache:               defaultCache,
				ImageBackend:        DefaultImageBackend,
				ImageSwapPolicy:     DefaultImageSwapPolicy,
				ImageCopyPolicy:     DefaultImageCopyPolicy,
				Target:              defaultTarget,
				ImageCopySignatures: true,
			},
		},
		{
			name: "should render image verification",
			cfg: `
imageVerification:
  policyFile: /etc/k8s-image-swapper/policy.json
  registriesDir: /etc/k8s-image-swapper/registries.d
`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
				Target:          defaultTarget,
				ImageVerification: ImageVerification{
					PolicyFile:    "/etc/k8s-image-swapper/policy.json",
					RegistriesDir: "/etc/k8s-image-swapper/registries.d",
				},
			},
		},
		{
			name: "should keep configured image swap and copy policies",
			cfg: `imageSwapPolicy: always
imageCopyPolicy: immediate`,
			expCfg: Config{
				Cache:           defaultCache,
				ImageBackend:    DefaultImageBackend,
				ImageSwapPolicy: "always",
				ImageCopyPolicy: "immediate",
				Target:          defaultTarget,
			},
		},
		{
			name: "should render skopeo image backend",
			cfg:  `imageBackend: skopeo`,
			expCfg: Config{
				Target: Registry{
					Type:             "aws",
					CreateRepository: true,
					AWS: AWS{
						ECROptions: ECROptions{
							ImageTagMutability: "MUTABLE",
							ImageScanningConfiguration: ImageScanningConfiguration{
								ImageScanOnPush: true,
							},
							EncryptionConfiguration: EncryptionConfiguration{
								EncryptionType: "AES256",
							},
						},
					},
				},
				Cache:           defaultCache,
				ImageBackend:    "skopeo",
				ImageSwapPolicy: DefaultImageSwapPolicy,
				ImageCopyPolicy: DefaultImageCopyPolicy,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)

			v := viper.New()
			v.SetConfigType("yaml")
			SetViperDefaults(v)

			readConfigError := v.ReadConfig(strings.NewReader(test.cfg))
			assert.NoError(readConfigError)

			gotCfg := Config{}
			err := v.Unmarshal(&gotCfg)

			if test.expErr {
				assert.Error(err)
			} else if assert.NoError(err) {
				assert.Equal(test.expCfg, gotCfg)
			}
		})
	}
}

func TestSelfHealingParses(t *testing.T) {
	v := viper.New()
	v.SetConfigType("yaml")
	SetViperDefaults(v)
	assert.NoError(t, v.ReadConfig(strings.NewReader(`
selfHealing:
  enabled: true
  cooldown: 2m
`)))

	cfg := Config{}
	assert.NoError(t, v.Unmarshal(&cfg))
	assert.Equal(t, SelfHealing{Enabled: true, Cooldown: 2 * time.Minute}, cfg.SelfHealing)
}

func TestCacheEntryTTL(t *testing.T) {
	t.Run("disabled when TTL is zero", func(t *testing.T) {
		c := Cache{TTL: 0, Jitter: time.Hour}
		assert.False(t, c.Enabled())
		assert.Equal(t, time.Duration(0), c.EntryTTL())
	})

	t.Run("disabled when TTL is negative", func(t *testing.T) {
		c := Cache{TTL: -time.Minute}
		assert.False(t, c.Enabled())
		assert.Equal(t, time.Duration(0), c.EntryTTL())
	})

	t.Run("no jitter", func(t *testing.T) {
		c := Cache{TTL: time.Hour}
		assert.True(t, c.Enabled())
		assert.Equal(t, time.Hour, c.EntryTTL())
	})

	t.Run("jitter stays within bounds", func(t *testing.T) {
		c := Cache{TTL: time.Hour, Jitter: 10 * time.Minute}
		for i := 0; i < 1000; i++ {
			ttl := c.EntryTTL()
			assert.GreaterOrEqual(t, ttl, time.Hour)
			assert.Less(t, ttl, time.Hour+10*time.Minute)
		}
	})
}

func TestEcrDomain(t *testing.T) {
	tests := []struct {
		name   string
		cfg    Config
		domain string
	}{
		{
			name: "commercial aws",
			cfg: Config{
				Target: Registry{
					Type: "aws",
					AWS: AWS{
						AccountID: "123456789",
						Region:    "ap-southeast-2",
					},
				},
			},
			domain: "123456789.dkr.ecr.ap-southeast-2.amazonaws.com",
		},
		{
			name: "aws in china",
			cfg: Config{
				Target: Registry{
					Type: "aws",
					AWS: AWS{
						AccountID: "123456789",
						Region:    "cn-north-1",
					},
				},
			},
			domain: "123456789.dkr.ecr.cn-north-1.amazonaws.com.cn",
		},
		{
			name: "aws with prefix",
			cfg: Config{
				Target: Registry{
					Type: "aws",
					AWS: AWS{
						AccountID: "123456789",
						Region:    "ap-southeast-2",
						Prefix:    "/prefix",
					},
				},
			},
			domain: "123456789.dkr.ecr.ap-southeast-2.amazonaws.com/prefix",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal(test.cfg.Target.AWS.EcrDomain(), test.domain)
		})
	}
}
