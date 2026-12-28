package service

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCachedMediaConservesInputAcrossPricingModes(t *testing.T) {
	var raw dto.Usage
	require.NoError(t, common.UnmarshalJsonStr(`{"input_tokens":1000,"input_tokens_details":{"cached_tokens":800,"image_tokens":900,"text_tokens":100,"cached_tokens_details":{"image_tokens":750,"text_tokens":50}}}`, &raw))
	usage := raw.ResponsesUsage()
	for _, expr := range []string{"p", "p+img", "p+cr", "p+img_cr", "p+img+img_cr", "p+cr+img", "p+cr+img_cr", "p+img+cr+img_cr"} {
		vars := billingexpr.UsedVars(expr)
		params := BuildTieredTokenParams(&usage, false, vars)
		total, _, err := billingexpr.RunExpr(expr, params)
		require.NoError(t, err)
		require.Equal(t, 1000.0, total, expr)
		require.Equal(t, 1000.0, params.Len)
		if vars["img"] && vars["cr"] {
			require.Equal(t, 150.0, params.Img)
		}
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{PriceData: types.PriceData{
		ModelRatio: 1, CacheRatio: 0.25, ImageRatio: 2, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1},
	}}
	summary := calculateTextQuotaSummary(c, info, &usage)
	require.Equal(t, 550, summary.Quota) // 50 + 800*.25 + 150*2
	require.Equal(t, 900, usage.PromptTokensDetails.ImageTokens)
}

func TestCachedMediaMissingAndInvalidDetails(t *testing.T) {
	expr := "p+cr+img+img_cr+ai"
	for _, tc := range []struct {
		details                              string
		cache, image, audio, imageHit, wantP float64
	}{
		{`null`, 800, 150, 50, 0, 0},
		{`{"image_tokens":-1}`, 800, 150, 50, 0, 0},
		{`{"image_tokens":2000}`, 800, 150, 50, 0, 0},
		{`{"image_tokens":650,"text_tokens":180}`, 800, 150, 50, 0, 0},
		{`{"image_tokens":100,"audio_tokens":50}`, 700, 50, 50, 100, 100},
	} {
		var u dto.Usage
		require.NoError(t, common.UnmarshalJsonStr(`{"prompt_tokens":1000,"prompt_tokens_details":{"image_tokens":150,"audio_tokens":100,"cached_tokens":800,"cached_tokens_details":`+tc.details+`}}`, &u))
		p := BuildTieredTokenParams(&u, false, billingexpr.UsedVars(expr))
		require.Equal(t, tc.imageHit, p.ImgCR, tc.details)
		require.Equal(t, tc.image, p.Img, tc.details)
		require.Equal(t, tc.audio, p.AI, tc.details)
		require.Equal(t, tc.cache, p.CR, tc.details)
		require.Equal(t, tc.wantP, p.P, tc.details)
	}
}
