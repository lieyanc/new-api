package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func TestTaskExpressionRequestPricing(t *testing.T) {
	req := billingexpr.RequestInput{Body: []byte(`{"quality":"hd"}`), Headers: map[string]string{"X-Plan": "fast"}}
	group := types.GroupRatioInfo{GroupRatio: 1}
	for _, tc := range []struct {
		name, expr string
		want       int
	}{
		{"fixed", `param("quality")=="hd" ? tier("hd",fixed(0.4)) : tier("sd",fixed(0.1))`, 200000},
		{"legacy", `tier("video",u("seconds")*0.4)|||when(header("x-plan") has "fast") * 2`, 2000000},
		{"time", `tier("video",u("seconds")*0.4)*(hour("UTC") >= 0 ? 2:1)`, 2000000},
		{"or", `param("quality")=="hd" || u("seconds")>10 ? tier("hd",u("seconds")*0.4):tier("sd",u("seconds")*0.1)`, 1000000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, billing_setting.SmokeTestExpr(tc.expr))
			info := &relaycommon.RelayInfo{BillingRequestInput: &req}
			input := req
			input.Usage = map[string]any{"seconds": 5.0}
			price, err := TaskExpressionPrice(info, tc.expr, group, input.Usage)
			require.NoError(t, err)
			snap := info.TieredBillingSnapshot
			preview := *snap
			preview.TaskConditions = nil
			want, err := billingexpr.ComputeTieredQuotaWithRequest(&preview, billingexpr.TokenParams{}, input)
			require.NoError(t, err)
			require.Equal(t, tc.want, price.Quota)
			require.Equal(t, want.ActualQuotaAfterGroup, price.Quota)
			if snap.TaskUsageBilling {
				require.NotEmpty(t, snap.TaskConditions)
				actual, err := completedTaskExpressionQuota(&model.Task{Data: []byte(`{"usage":{"seconds":5}}`)}, nil, snap)
				require.NoError(t, err)
				require.Equal(t, tc.want, actual)
			}
		})
	}
}

func TestTaskExpressionFreezesBeforeProviderMeasurement(t *testing.T) {
	info := &relaycommon.RelayInfo{RequestHeaders: map[string]string{"X-Plan": "fast"}}
	expr := `tier("video",u("seconds") * 0.4) * (header("x-plan") == "fast" ? 2:1)`
	price, err := TaskExpressionPrice(info, expr, types.GroupRatioInfo{GroupRatio: 1}, nil)
	require.NoError(t, err)
	require.Equal(t, common.PreConsumedQuota, price.Quota)
	snap := info.TieredBillingSnapshot
	info.RequestHeaders["X-Plan"] = "slow"
	actual, err := completedTaskExpressionQuota(&model.Task{Data: []byte(`{"usage":{"duration":"8"}}`)}, nil, snap)
	require.NoError(t, err)
	require.Equal(t, 3200000, actual)
	_, err = completedTaskExpressionQuota(&model.Task{Data: []byte(`{}`)}, nil, snap)
	require.Error(t, err)
	snap.TaskConditions = append(snap.TaskConditions, false)
	_, err = completedTaskExpressionQuota(&model.Task{}, nil, snap)
	require.Error(t, err)
}

func TestTaskExpressionRejectsUnfreezableInputs(t *testing.T) {
	expr := `tier("base",u("seconds") * param("price"))`
	require.Error(t, billing_setting.SmokeTestExpr(expr))
	_, err := billingexpr.CompileFromCache(expr)
	require.Error(t, err)
	_, err = TaskExpressionPrice(&relaycommon.RelayInfo{}, expr, types.GroupRatioInfo{GroupRatio: 1}, nil)
	require.Error(t, err)
}
