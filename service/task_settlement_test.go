package service

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func pricedVideoTask(t *testing.T) *model.Task {
	t.Helper()
	truncate(t)
	const expr = `tier("base",u("seconds")*0.4) * (header("X-Plan") == "fast" ? 2 : 1) * (param("quality") == "hd" && u("seconds") > 6 ? 1.5 : 1)`
	require.NoError(t, billing_setting.SmokeTestExpr(expr))
	info := &relaycommon.RelayInfo{
		OriginModelName: "video",
		BillingRequestInput: &billingexpr.RequestInput{
			Headers: map[string]string{"X-Plan": "fast", "X-Other": "private-header"},
			Body:    []byte(`{"quality":"hd","prompt":"private-prompt"}`),
		},
	}
	price, err := TaskExpressionPrice(info, expr, types.GroupRatioInfo{GroupRatio: 1}, map[string]any{"seconds": 5.0})
	require.NoError(t, err)
	require.Equal(t, 2000000, price.Quota)
	seedUser(t, 1, 8000000)
	seedToken(t, 1, 1, "task", 8000000)
	seedChannel(t, 1)
	model.UpdateUserUsedQuotaAndRequestCount(1, price.Quota)
	model.UpdateChannelUsedQuota(1, price.Quota)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("used_quota", price.Quota).Error)
	task := makeTask(1, 1, price.Quota, 1, BillingSourceWallet, 0)
	task.PrivateData.BillingContext.Expression = info.TieredBillingSnapshot
	task.SubmitTime = time.Now().Unix()
	require.NoError(t, task.Insert())
	var stored model.Task
	require.NoError(t, model.DB.First(&stored, task.ID).Error)
	data, err := common.Marshal(stored.PrivateData.BillingContext.Expression)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-prompt")
	require.NotContains(t, string(data), "private-header")
	require.Len(t, stored.PrivateData.BillingContext.Expression.TaskConditions, 2)
	return &stored
}

func TestVideoTaskConcurrentSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		actual       int
	}{
		{"measured", model.TaskStatusSuccess, 4800000},
		{"failed", model.TaskStatusFailure, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := pricedVideoTask(t)
			// Independent snapshots represent a realtime fetch and competing pollers.
			const n = 8
			copies := make([]model.Task, n)
			for i := range copies {
				require.NoError(t, model.DB.First(&copies[i], task.ID).Error)
			}
			billingexpr.InvalidateCache()
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range copies {
				wg.Go(func() {
					<-start
					result := &relaycommon.TaskInfo{Status: tc.status, Reason: "failed", Url: "https://example.invalid/result"}
					if err := ApplyVideoTaskResult(t.Context(), nil, &copies[i], result, []byte(`{"usage":{"seconds":8}}`)); err != nil {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
			for _, v := range copies {
				require.Equal(t, tc.status, string(v.Status))
				require.Equal(t, tc.actual, v.Quota)
			}
			require.Empty(t, model.GetAllUnFinishSyncTasks(10))
			require.Equal(t, int64(1), countLogs(t))
			require.Equal(t, 10000000-tc.actual, getUserQuota(t, 1))
			require.Equal(t, 10000000-tc.actual, getTokenRemainQuota(t, 1))
			require.Equal(t, tc.actual, getTokenUsedQuota(t, 1))
			var user model.User
			var ch model.Channel
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&ch, 1).Error)
			require.Equal(t, tc.actual, user.UsedQuota)
			require.EqualValues(t, tc.actual, ch.UsedQuota)
			require.Equal(t, 1, user.RequestCount)
		})
	}
}

func TestVideoTaskRollsBackAndRetriesSettlement(t *testing.T) {
	task := pricedVideoTask(t)
	task.PrivateData.BillingSource = BillingSourceSubscription
	task.PrivateData.SubscriptionId = 9
	require.NoError(t, task.Update())
	seedSubscription(t, 9, 1, 3000000, 2000000)
	result := &relaycommon.TaskInfo{Status: model.TaskStatusSuccess}
	raw := []byte(`{"usage":{"seconds":8}}`)
	require.Error(t, ApplyVideoTaskResult(t.Context(), nil, task, result, raw))
	require.False(t, task.IsTerminal())
	require.Len(t, model.GetAllUnFinishSyncTasks(10), 1)
	require.Equal(t, int64(2000000), getSubscriptionUsed(t, 9))
	require.Equal(t, 8000000, getTokenRemainQuota(t, 1))
	require.Zero(t, countLogs(t))
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", 9).Update("amount_total", 5000000).Error)
	require.NoError(t, ApplyVideoTaskResult(t.Context(), nil, task, result, raw))
	require.Equal(t, int64(4800000), getSubscriptionUsed(t, 9))
	require.Equal(t, 5200000, getTokenRemainQuota(t, 1))
	require.Equal(t, 8000000, getUserQuota(t, 1))
	require.Equal(t, int64(1), countLogs(t))
}

func TestTaskSettlementLegacyRequestConditionsKeepReservation(t *testing.T) {
	task := pricedVideoTask(t)
	task.PrivateData.BillingContext.Expression.TaskConditions = nil
	require.NoError(t, task.Update())
	require.NoError(t, ApplyVideoTaskResult(t.Context(), nil, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess}, []byte(`{"usage":{"seconds":8}}`)))
	require.Equal(t, 2000000, task.Quota)
	require.Equal(t, 8000000, getUserQuota(t, 1))
	require.Zero(t, countLogs(t))
}

func TestTimedOutTaskRefundBeatsStaleSuccess(t *testing.T) {
	task := pricedVideoTask(t)
	old := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 1
	t.Cleanup(func() { constant.TaskTimeoutMinutes = old })
	task.SubmitTime = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, task.Update())
	sweepTimedOutTasks(t.Context())
	require.NoError(t, ApplyVideoTaskResult(t.Context(), nil, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess}, []byte(`{"usage":{"seconds":8}}`)))
	require.EqualValues(t, model.TaskStatusFailure, task.Status)
	require.Zero(t, task.Quota)
	require.Equal(t, 10000000, getUserQuota(t, 1))
	require.Equal(t, 10000000, getTokenRemainQuota(t, 1))
	require.Equal(t, int64(1), countLogs(t))
}

func TestSunoTaskBillingTransitions(t *testing.T) {
	for _, tc := range []struct {
		status string
		actual int
	}{
		{model.TaskStatusSuccess, 4800000},
		{model.TaskStatusFailure, 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			task := pricedVideoTask(t)
			stale := *task
			result := dto.SunoDataResponse{Status: tc.status, Data: []byte(`{"usage":{"seconds":8}}`)}
			require.NoError(t, applySunoTaskResult(t.Context(), nil, task, result))
			require.NoError(t, applySunoTaskResult(t.Context(), nil, &stale, result))
			require.Equal(t, tc.actual, task.Quota)
			require.Equal(t, 10000000-tc.actual, getUserQuota(t, 1))
			require.Equal(t, int64(1), countLogs(t))
		})
	}
}

type channelPollAdaptor struct{ mockAdaptor }

func (*channelPollAdaptor) FetchTask(_ string, key string, _ map[string]any, _ string) (*http.Response, error) {
	status := model.TaskStatusSuccess
	if key == "second" {
		status = model.TaskStatusFailure
	}
	body := `{"code":"success","data":[{"task_id":"shared","status":"` + status + `","data":{}}]}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestPollPendingTasksScopesUpstreamIDToChannel(t *testing.T) {
	truncate(t)
	oldAdaptor, oldCache := GetTaskAdaptorFunc, common.MemoryCacheEnabled
	t.Cleanup(func() { GetTaskAdaptorFunc, common.MemoryCacheEnabled = oldAdaptor, oldCache })
	common.MemoryCacheEnabled = false
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return &channelPollAdaptor{} }

	seedUser(t, 1, 9000)
	var pending []*model.Task
	for i, name := range []string{"first", "second"} {
		ch := &model.Channel{Id: i + 1, Key: name, Name: name}
		require.NoError(t, model.DB.Create(ch).Error)
		task := makeTask(1, ch.Id, 500, 0, BillingSourceWallet, 0)
		task.Platform, task.TaskID = constant.TaskPlatformSuno, name
		task.PrivateData.UpstreamTaskID = "shared"
		require.NoError(t, task.Insert())
		pending = append(pending, task)
	}
	pollPendingTasks(t.Context(), pending)
	require.EqualValues(t, model.TaskStatusSuccess, pending[0].Status)
	require.EqualValues(t, model.TaskStatusFailure, pending[1].Status)
	require.Empty(t, model.GetAllUnFinishSyncTasks(10))
	require.Equal(t, 9500, getUserQuota(t, 1))
	require.Equal(t, int64(1), countLogs(t))
}

func TestBillingInputsDuringCacheRefresh(t *testing.T) {
	const rule = `param("quality") == "hd" ? tier("hd",u("seconds")*0.4) : tier("sd",u("seconds")*0.1)`
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 24 {
				billingexpr.InvalidateCache()
				vars := billingexpr.UsedVars(rule)
				if !vars["param"] || !vars["u"] || !billingexpr.UsedUsageKeys(rule)["seconds"] {
					t.Error("incomplete billing inputs during cache refresh")
					return
				}
			}
		})
	}
	wg.Wait()
}
