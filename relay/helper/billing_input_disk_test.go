package helper

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func configureDiskPricing(t testing.TB) {
	t.Helper()
	prev := common.GetDiskCacheConfig()
	common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: true, ThresholdMB: 1, MaxSizeMB: 256, Path: t.TempDir()})
	t.Cleanup(func() { common.SetDiskCacheConfig(prev) })
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "billing_setting.") {
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"test-fixed":"tiered_expr","test-param":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"test-fixed":"tier(\"call\",fixed(0.01))","test-param":"param(\"quality\") == \"hd\" ? tier(\"hd\",fixed(0.02)) : tier(\"base\",fixed(0.01))"}`,
	}))
}

type billingBodyProbe struct {
	common.BodyStorage
	reads int
}

func (s *billingBodyProbe) Bytes() ([]byte, error) {
	s.reads++
	return s.BodyStorage.Bytes()
}

func diskPricingContext(t testing.TB, model string, size int) (*gin.Context, *billingBodyProbe) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	payload := `{"model":"` + model + `","quality":"hd","input":"` + strings.Repeat("a", size) + `"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("group", "default")
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	require.True(t, storage.IsDisk())
	probe := &billingBodyProbe{BodyStorage: storage}
	c.Set(common.KeyBodyStorage, probe)
	return c, probe
}

func TestFixedPricingSkipsDiskBody(t *testing.T) {
	configureDiskPricing(t)
	c, storage := diskPricingContext(t, "test-fixed", 2<<20)
	info := &relaycommon.RelayInfo{OriginModelName: "test-fixed", UserGroup: "default", UsingGroup: "default"}
	price, err := ModelPriceHelper(c, info, 100, &types.TokenCountMeta{})
	require.NoError(t, err)
	require.Equal(t, 5000, price.QuotaToPreConsume)
	require.Zero(t, storage.reads)
	require.NotNil(t, info.BillingRequestInput)
	require.Empty(t, info.BillingRequestInput.Body)
	require.Empty(t, info.BillingRequestInput.Headers)
	info.OriginModelName = "test-param"
	price, err = ModelPriceHelper(c, info, 100, &types.TokenCountMeta{})
	require.NoError(t, err)
	require.Equal(t, 10000, price.QuotaToPreConsume)
	require.Equal(t, 1, storage.reads)
	require.Len(t, info.BillingRequestInput.Body, int(storage.Size()))
}

// Measure the pricing phase separately from upload and JSON decoding. Keep
// each request alive until all concurrent readers finish the simulated retry.
func BenchmarkDiskPricingReplay(b *testing.B) {
	configureDiskPricing(b)
	for _, name := range []string{"test-fixed", "test-param"} {
		for _, concurrency := range []int{1, 4} {
			b.Run(fmt.Sprintf("%s/%d", name, concurrency), func(b *testing.B) {
				contexts := make([]*gin.Context, concurrency)
				stores := make([]*billingBodyProbe, concurrency)
				for i := range contexts {
					contexts[i], stores[i] = diskPricingContext(b, name, 8<<20)
				}
				b.ReportAllocs()
				b.ResetTimer()
				var retained int64
				for range b.N {
					infos := make([]relaycommon.RelayInfo, concurrency)
					var wg sync.WaitGroup
					for i := range contexts {
						wg.Go(func() {
							info := &infos[i]
							info.OriginModelName, info.UserGroup, info.UsingGroup = name, "default", "default"
							if _, err := ModelPriceHelper(contexts[i], info, 100, &types.TokenCountMeta{}); err != nil {
								b.Error(err)
								return
							}
							for range 2 {
								r, err := stores[i].NewReader()
								if err != nil {
									b.Error(err)
									return
								}
								_, err = io.Copy(io.Discard, r)
								r.Close()
								if err != nil {
									b.Error(err)
									return
								}
							}
						})
					}
					wg.Wait()
					for i := range infos {
						if input := infos[i].BillingRequestInput; input != nil {
							retained += int64(len(input.Body))
						}
					}
				}
				b.ReportMetric(float64(retained)/float64(b.N*concurrency), "body-B/request")
			})
		}
	}
}
