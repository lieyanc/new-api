package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type responsesStreamTransport struct {
	calls  []string
	events [][]string
}

func (rt *responsesStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, err := io.Copy(io.Discard, req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	n := len(rt.calls)
	rt.calls = append(rt.calls, req.URL.Path)
	if n >= len(rt.events) {
		return nil, fmt.Errorf("unexpected call %d", n+1)
	}
	var stream strings.Builder
	for _, event := range rt.events[n] {
		fmt.Fprintf(&stream, "data: %s\n\n", event)
	}
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream.String()))}
	resp.Request = req
	resp.Header = http.Header{"Content-Type": []string{"text/event-stream"}}
	return resp, nil
}

func TestResponsesStreamBillingAndRetries(t *testing.T) {
	const first = `{"type":"response.output_text.delta","delta":"first partial"}`
	const fail = `{"type":"response.done","response":{"status":"failed","error":{"type":"server_error","message":"failed"}}}`
	const failStd = `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"failed"}}}`
	const bareError = `{"type":"error","code":"server_error","message":"upstream error","sequence_number":0}`
	const second = `{"type":"response.output_text.delta","delta":"second answer"}`
	const ok = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`
	for _, tc := range []struct {
		name         string
		chat         bool
		retries      int
		events       [][]string
		wantFee      int
		wantAttempts int
	}{
		{"success_control", false, 0, [][]string{{second, ok}}, 5000, 1},
		{"success_zero_tokens", false, 0, [][]string{{`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}}`}}, 5000, 1},
		{"native_failed", false, 0, [][]string{{failStd}}, 0, 1},
		{"native_partial_failed", false, 1, [][]string{{first, failStd}, {second, ok}}, 0, 1},
		{"native_done_failed", false, 0, [][]string{{fail}}, 0, 1},
		{"native_error", false, 0, [][]string{{bareError}}, 0, 1},
		{"chat_error", true, 0, [][]string{{bareError}}, 0, 1},
		{"retry_after_delta", true, 1, [][]string{{first, fail}, {second, ok}}, 0, 1},
		{"retry_before_delta", true, 1, [][]string{{fail}, {second, ok}}, 5000, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupModelListControllerTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}))
			const balance = 2000000
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "stream-test", Quota: balance, Group: "default"}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 1, UserId: 1, Key: "test-credential", RemainQuota: balance}).Error)
			ch := &model.Channel{Id: 1, Type: constant.ChannelTypeOpenAI, Key: "mock", Name: "mock", Models: "gpt-5", Group: "default", Status: common.ChannelStatusEnabled, BaseURL: common.GetPointer("https://example.invalid"), AutoBan: common.GetPointer(0)}
			require.NoError(t, db.Create(ch).Error)
			require.NoError(t, ch.AddAbilities(db))
			previousExport := common.DataExportEnabled
			common.DataExportEnabled = false
			t.Cleanup(func() { common.DataExportEnabled = previousExport })
			oldPolicy := model_setting.GetGlobalSettings().ChatCompletionsToResponsesPolicy
			oldRetry, oldCount, oldCache := common.RetryTimes, constant.CountToken, common.MemoryCacheEnabled
			t.Cleanup(func() {
				model_setting.GetGlobalSettings().ChatCompletionsToResponsesPolicy = oldPolicy
				common.RetryTimes, constant.CountToken, common.MemoryCacheEnabled = oldRetry, oldCount, oldCache
				service.InitHttpClient()
			})
			model_setting.GetGlobalSettings().ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{Enabled: true, AllChannels: true, ModelPatterns: []string{"^gpt-5$"}}
			common.RetryTimes, constant.CountToken, common.MemoryCacheEnabled = tc.retries, false, false
			withTieredBillingConfig(t, map[string]string{"gpt-5": "tiered_expr"}, map[string]string{"gpt-5": `tier("per-request",fixed(0.01))`})
			service.InitHttpClient()
			transport := &responsesStreamTransport{events: tc.events}
			service.GetHttpClient().Transport = transport
			var format types.RelayFormat = types.RelayFormatOpenAIResponses
			path := "/v1/responses"
			raw := `{"model":"gpt-5","stream":true,"input":"test"}`
			if tc.chat {
				format = types.RelayFormatOpenAI
				path = "/v1/chat/completions"
				raw = `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"test"}]}`
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			defer common.CleanupBodyStorage(c)
			for key, value := range map[string]any{"id": 1, "user_setting": dto.UserSetting{BillingPreference: "wallet_only"}, "user_quota": balance, "user_group": "default", "group": "default", "token_group": "default", "token_key": "test-credential", "token_id": 1, "token_quota": balance, "username": "stream-test"} {
				c.Set(key, value)
			}
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, ch, "gpt-5"))
			Relay(c, format)
			body := w.Body.String()
			require.NotEmpty(t, transport.calls, body)
			for _, p := range transport.calls {
				require.Equal(t, "/v1/responses", p)
			}
			var user model.User
			var token model.Token
			require.NoError(t, db.First(&user, 1).Error)
			require.NoError(t, db.First(&token, 1).Error)
			require.Len(t, transport.calls, tc.wantAttempts)
			require.Equal(t, tc.wantFee, balance-user.Quota)
			require.Equal(t, tc.wantFee, balance-token.RemainQuota)
			require.Equal(t, tc.wantFee == 0, common.GetContextKeyBool(c, constant.ContextKeyStreamFailed))
			var charges int64
			require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&charges).Error)
			if tc.wantFee == 0 {
				require.Zero(t, charges)
				require.NotContains(t, body, "second answer")
				require.NotContains(t, body, `"finish_reason":"stop"`)
				if !tc.chat {
					require.Equal(t, len(tc.events[0]), strings.Count(body, "data: "), body)
					require.Contains(t, body, tc.events[0][len(tc.events[0])-1])
				}
			} else {
				require.Equal(t, int64(1), charges)
			}
			if tc.events[0][0] == first {
				require.Contains(t, body, "first partial")
			}
			if tc.wantAttempts > 1 {
				require.Contains(t, body, "second answer")
				require.NotContains(t, body, "failed")
			}
		})
	}
}
