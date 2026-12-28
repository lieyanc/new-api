package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func responsesTestContext(t *testing.T) (*gin.Context, *httptest.ResponseRecorder, *relaycommon.RelayInfo) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-5", Stream: common.GetPointer(true)}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-5"}
	info.DisablePing = true
	return c, w, info
}

func TestIncompleteResponsesStopWithoutEOF(t *testing.T) {
	for _, tc := range []struct {
		name, kind, reason, expected string
		chat, tool                   bool
	}{
		{"native", "response.incomplete", "max_output_tokens", "", false, false},
		{"chat", "response.incomplete", "max_output_tokens", "length", true, false},
		{"tool", "response.done", "max_output_tokens", "length", true, true},
		{"filtered", "response.done", "content_filter", "content_filter", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := responsesTestContext(t)
			reader, writer := io.Pipe()
			defer writer.Close()
			handler := OaiResponsesToChatStreamHandler
			if !tc.chat {
				info.RelayFormat = types.RelayFormatOpenAIResponses
				handler = OaiResponsesStreamHandler
			}
			var usage *dto.Usage
			var apiErr *types.NewAPIError
			done := make(chan struct{})
			go func() {
				defer close(done)
				usage, apiErr = handler(c, info, &http.Response{Body: reader})
			}()
			if tc.tool {
				_, err := io.WriteString(writer, `data: {"type":"response.output_item.added","item":{"id":"item","type":"function_call","call_id":"call","name":"lookup","arguments":""}}

data: {"type":"response.function_call_arguments.delta","item_id":"item","delta":"{"}

`)
				require.NoError(t, err)
			}
			_, err := fmt.Fprintf(writer, `data: {"type":%q,"response":{"status":"incomplete","incomplete_details":{"reason":%q},"usage":{"input_tokens":100,"output_tokens":50,"input_tokens_details":{"cached_tokens":40,"image_tokens":10},"output_tokens_details":{"reasoning_tokens":15}}}}

`, tc.kind, tc.reason)
			require.NoError(t, err)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				writer.Close()
				<-done
				t.Fatal("handler waited for upstream EOF")
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.Equal(t, 150, usage.TotalTokens)
			require.Equal(t, 40, usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, 10, usage.PromptTokensDetails.ImageTokens)
			require.Equal(t, 15, usage.CompletionTokenDetails.ReasoningTokens)
			if tc.chat {
				require.Contains(t, w.Body.String(), `"finish_reason":"`+tc.expected+`"`)
				require.NotContains(t, w.Body.String(), `"finish_reason":"tool_calls"`)
				require.Equal(t, 1, strings.Count(w.Body.String(), "[DONE]"))
			} else {
				require.Contains(t, w.Body.String(), tc.kind)
			}
		})
	}
}

func TestResponsesStructuredDeltaIsDelivered(t *testing.T) {
	c, w, info := responsesTestContext(t)
	info.RelayFormat = types.RelayFormatOpenAIResponses
	const event = `{"type":"response.custom.delta","delta":{"text":"Hi"}}`
	body := "data: " + event + "\n\ndata: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	_, apiErr := OaiResponsesStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.Contains(t, w.Body.String(), event)
	require.True(t, info.HasSendResponse())
	require.False(t, info.StreamStatus.HasErrors())
	require.True(t, common.GetContextKeyBool(c, constant.ContextKeyStreamOutput))
}

func TestOpenAIUnsuccessfulFixedStreams(t *testing.T) {
	const expr = `tier("request",fixed(0.01))`
	for _, tc := range []struct {
		name, body string
		handler    func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"empty", "", OaiResponsesStreamHandler},
		{"eof", `data: {"type":"response.output_text.delta","delta":"partial"}`, OaiResponsesToChatStreamHandler},
		{"malformed", "data: {", OaiResponsesStreamHandler},
		{"chat_error", `data: {"error":{"message":"failed","code":"upstream"}}`, OaiStreamHandler},
		{"chat_eof", `data: {"choices":[{"delta":{"content":"partial"}}]}`, OaiStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := responsesTestContext(t)
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{ExprString: expr, ExprHash: billingexpr.ExprHashString(expr)}
			_, apiErr := tc.handler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(tc.body + "\n\n"))})
			require.NotNil(t, apiErr)
			require.True(t, common.GetContextKeyBool(c, constant.ContextKeyStreamFailed))
			require.NotContains(t, w.Body.String(), `"finish_reason":"stop"`)
		})
	}
}

func TestResponsesUsageWithoutCacheBreakdown(t *testing.T) {
	const body = `{"status":"completed","usage":{"input_tokens":1000,"input_tokens_details":{"image_tokens":900,"audio_tokens":10,"text_tokens":90},"output_tokens":50,"output_tokens_details":{"audio_tokens":8,"image_tokens":7}}}`
	for _, kind := range []string{"native", "chat", "compact"} {
		t.Run(kind, func(t *testing.T) {
			c, _, info := responsesTestContext(t)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
			var usage *dto.Usage
			var apiErr *types.NewAPIError
			switch kind {
			case "native":
				usage, apiErr = OaiResponsesHandler(c, info, resp)
			case "chat":
				usage, apiErr = OaiResponsesToChatHandler(c, info, resp)
			case "compact":
				usage, apiErr = OaiResponsesCompactionHandler(c, resp)
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.Equal(t, 1050, usage.TotalTokens)
			require.Equal(t, 900, usage.PromptTokensDetails.ImageTokens)
			require.Equal(t, 10, usage.PromptTokensDetails.AudioTokens)
			require.Equal(t, 8, usage.CompletionTokenDetails.AudioTokens)
			require.Equal(t, 7, usage.CompletionTokenDetails.ImageTokens)
		})
	}
}
