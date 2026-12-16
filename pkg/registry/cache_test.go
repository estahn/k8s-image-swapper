package registry

import (
	"context"
	"testing"
	"time"

	"github.com/containers/image/v5/transports/alltransports"
	"github.com/dgraph-io/ristretto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/estahn/k8s-image-swapper/v2/pkg/config"
)

func newTestCache(t *testing.T) *ristretto.Cache {
	t.Helper()
	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e4,
		MaxCost:     1 << 20,
		BufferItems: 64,
	})
	require.NoError(t, err)
	return cache
}

// TestImageExistsCache checks that a cached entry is only trusted while the cache is enabled.
// The lookup context is cancelled, so any call that bypasses the cache fails fast and reports false.
func TestImageExistsCache(t *testing.T) {
	imageRef, err := alltransports.ParseImageName("docker://12345678912.dkr.ecr.us-east-1.amazonaws.com/library/nginx:latest")
	require.NoError(t, err)
	ref := imageRef.DockerReference().String()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name     string
		cache    config.Cache
		expFound bool
	}{
		{name: "enabled cache returns cached entry", cache: config.Cache{TTL: time.Hour}, expFound: true},
		{name: "disabled cache ignores cached entry", cache: config.Cache{TTL: 0}, expFound: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clients := map[string]Client{}

			ecrCache := newTestCache(t)
			ecrCache.SetWithTTL(ref, "", 1, time.Hour)
			ecrCache.Wait()
			clients["ecr"] = &ECRClient{cache: ecrCache, cacheConfig: test.cache, authToken: []byte("u:p")}

			garCache := newTestCache(t)
			garCache.SetWithTTL(ref, "", 1, time.Hour)
			garCache.Wait()
			clients["gar"] = &GARClient{cache: garCache, cacheConfig: test.cache, authToken: []byte("u:p")}

			for name, client := range clients {
				assert.Equal(t, test.expFound, client.ImageExists(ctx, imageRef), name)
			}
		})
	}
}
