package relay

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type taskFetchTransport struct {
	code     int
	response string
}

func (tr taskFetchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: tr.code, Request: req, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tr.response))}, nil
}

func TestRealtimeGeminiTaskAndStalePollSettleOnce(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldSQLite, oldRedis := common.UsingSQLite, common.RedisEnabled
	model.DB, model.LOG_DB = db, db
	common.UsingSQLite, common.RedisEnabled = true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.UsingSQLite, common.RedisEnabled = oldSQLite, oldRedis
	})
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.Channel{}, &model.User{}, &model.Log{}))
	require.NoError(t, db.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeGemini, Name: "gemini", BaseURL: common.GetPointer("https://example.invalid")}).Error)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "test", Quota: 5000000}).Error)
	if service.GetHttpClient() == nil {
		service.InitHttpClient()
	}
	client := service.GetHttpClient()
	oldTransport := client.Transport
	t.Cleanup(func() { client.Transport = oldTransport })
	platform := constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeGemini))
	for _, tc := range []struct {
		name, body string
		actual     int
		openAI     bool
	}{
		{"failed", `{"done":true,"error":{"message":"job failed"}}`, 0, false},
		{"success", `{"done":true,"response":{},"usage":{"seconds":8}}`, 1600000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before, after model.User
			require.NoError(t, db.First(&before, 1).Error)
			info := &relaycommon.RelayInfo{OriginModelName: "veo"}
			price, err := service.TaskExpressionPrice(info, `tier("video",u("seconds")*0.4)`, types.GroupRatioInfo{GroupRatio: 1}, map[string]any{"seconds": 5.0})
			require.NoError(t, err)
			task := &model.Task{
				TaskID: tc.name, UserId: 1, ChannelId: 1, Platform: platform, Quota: price.Quota,
				Status: model.TaskStatusInProgress, Progress: "50%", Data: []byte(`{}`),
				PrivateData: model.TaskPrivateData{
					UpstreamTaskID: taskcommon.EncodeLocalTaskID("operations/1"),
					BillingContext: &model.TaskBillingContext{Expression: info.TieredBillingSnapshot},
				},
			}
			require.NoError(t, model.DecreaseUserQuota(1, price.Quota, false))
			model.UpdateUserUsedQuotaAndRequestCount(1, price.Quota)
			model.UpdateChannelUsedQuota(1, price.Quota)
			require.NoError(t, task.Insert())
			stale := *task
			client.Transport = taskFetchTransport{http.StatusTooManyRequests, `{"error":{"message":"retry later"}}`}
			require.Empty(t, tryRealtimeFetch(task, tc.openAI))
			require.Len(t, model.GetAllUnFinishSyncTasks(10), 1)
			client.Transport = taskFetchTransport{http.StatusOK, tc.body}
			tryRealtimeFetch(task, tc.openAI)
			require.Empty(t, model.GetAllUnFinishSyncTasks(10))
			require.Equal(t, tc.actual, task.Quota)
			// A late poll must observe the committed winner, even with a conflicting result.
			require.NoError(t, service.ApplyVideoTaskResult(t.Context(), nil, &stale, relaycommon.FailTaskInfo("late failure"), []byte(`{}`)))
			require.Equal(t, task.Status, stale.Status)
			require.Equal(t, tc.actual, stale.Quota)
			require.NoError(t, db.First(&after, 1).Error)
			require.Equal(t, tc.actual, before.Quota-after.Quota)
		})
	}
}
