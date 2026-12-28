package openai

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
)

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// read response body
	var responsesResponse dto.OpenAIResponsesResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	err = common.Unmarshal(responseBody, &responsesResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if apiErr := responseFailure(&responsesResponse); apiErr != nil {
		return nil, apiErr
	}

	if responsesResponse.HasImageGenerationCall() {
		c.Set("image_generation_call", true)
		c.Set("image_generation_call_quality", responsesResponse.GetQuality())
		c.Set("image_generation_call_size", responsesResponse.GetSize())
	}

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	// compute usage
	usage := responsesResponse.Usage.ResponsesUsage()
	if info == nil || info.ResponsesUsageInfo == nil || info.ResponsesUsageInfo.BuiltInTools == nil {
		return &usage, nil
	}
	// 解析 Tools 用量
	for _, tool := range responsesResponse.Tools {
		buildToolinfo, ok := info.ResponsesUsageInfo.BuiltInTools[common.Interface2String(tool["type"])]
		if !ok || buildToolinfo == nil {
			logger.LogError(c, fmt.Sprintf("BuiltInTools not found for tool type: %v", tool["type"]))
			continue
		}
		buildToolinfo.CallCount++
	}
	return &usage, nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, "invalid response or response body")
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	var usage dto.Usage
	var streamErr *types.NewAPIError
	var responseTextBuilder strings.Builder
	var hasUsage, finished bool

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {

		var streamResponse dto.ResponsesStreamResponse
		if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
			logger.LogError(c, "failed to unmarshal stream response: "+err.Error())
			sr.Error(err)
			return
		}
		finish, failure := responsesTerminal(streamResponse)
		writeErr := helper.ResponseChunkData(c, streamResponse, data)
		if failure != nil {
			streamErr = failure
			if writeErr == nil {
				// The native error event is already on the wire. The controller
				// still needs the error to refund the reservation.
				common.SetContextKey(c, constant.ContextKeyStreamErrorSent, true)
			}
			sr.Stop(failure)
			return
		}
		if writeErr == nil && info.IsFirstResponsePending() && responsesEventHasOutput(streamResponse) {
			info.SetFirstResponseTime()
		}
		switch streamResponse.Type {
		case "response.completed", "response.done", "response.incomplete":
			if streamResponse.Response != nil {
				if details := streamResponse.Response.Usage; details != nil {
					usage = details.ResponsesUsage()
					hasUsage = true
				}
				if streamResponse.Response.HasImageGenerationCall() {
					c.Set("image_generation_call", true)
					c.Set("image_generation_call_quality", streamResponse.Response.GetQuality())
					c.Set("image_generation_call_size", streamResponse.Response.GetSize())
				}
			}
		case "response.output_text.delta":
			// 处理输出文本
			responseTextBuilder.WriteString(streamResponse.DeltaText())
		case dto.ResponsesOutputTypeItemDone:
			// 函数调用处理
			if streamResponse.Item != nil {
				switch streamResponse.Item.Type {
				case dto.BuildInCallWebSearchCall:
					if info != nil && info.ResponsesUsageInfo != nil && info.ResponsesUsageInfo.BuiltInTools != nil {
						if webSearchTool, exists := info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview]; exists && webSearchTool != nil {
							webSearchTool.CallCount++
						}
					}
				}
			}
		}
		if writeErr != nil {
			streamErr = types.NewError(writeErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			sr.Stop(writeErr)
			return
		}
		if finish != "" {
			finished = true
			sr.Delivered()
		}
	}, helper.WithManualFirstResponse())

	if streamErr != nil {
		return nil, streamErr
	}
	if err := unfinishedStreamError(c, info, finished); err != nil {
		return nil, err
	}
	if !hasUsage && responseTextBuilder.Len() > 0 {
		usage.CompletionTokens = service.CountTextToken(responseTextBuilder.String(), info.UpstreamModelName)
		usage.PromptTokens = info.GetEstimatePromptTokens()
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return &usage, nil
}

// A socket EOF alone does not prove success for per-call pricing. Keep
// the normal text-estimation fallback for metered, EOF-delimited streams.
func unfinishedStreamError(c *gin.Context, info *relaycommon.RelayInfo, finished bool) *types.NewAPIError {
	if finished {
		return nil
	}
	status := info.StreamStatus
	if status.IsNormalEnd() && !status.HasErrors() && info.ReceivedResponseCount > 0 {
		snap := info.TieredBillingSnapshot
		if status.EndReason == relaycommon.StreamEndReasonDone || snap == nil || !billingexpr.UsesFixedPricingByHash(snap.ExprString, snap.ExprHash) {
			return nil
		}
	}
	common.SetContextKey(c, constant.ContextKeyStreamFailed, true)
	if status.EndError != nil {
		return types.NewOpenAIError(status.EndError, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	return types.NewOpenAIError(fmt.Errorf("upstream stream ended without completion (%s)", status.EndReason), types.ErrorCodeBadResponse, http.StatusBadGateway)
}

func hasResponsesStreamOutput(data string) bool {
	var chunk dto.ResponsesStreamResponse
	return common.UnmarshalJsonStr(data, &chunk) == nil && responsesEventHasOutput(chunk)
}

func responsesEventHasOutput(chunk dto.ResponsesStreamResponse) bool {
	return hasNonEmptyJSONValue(chunk.Delta) || (chunk.Type == "response.output_item.added" && chunk.Item != nil && chunk.Item.Type == "function_call") || chunk.Type == "response.image_generation_call.partial_image"
}

func responseFailure(r *dto.OpenAIResponsesResponse) *types.NewAPIError {
	if r == nil {
		return nil
	}
	if e := r.GetOpenAIError(); e != nil {
		return types.WithOpenAIError(*e, http.StatusInternalServerError)
	}
	switch string(r.Status) {
	case `"failed"`, `"cancelled"`, `"canceled"`:
		return types.NewOpenAIError(fmt.Errorf("upstream response status: %s", r.Status), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	return nil
}

// responsesTerminal classifies both the native protocol and the response.done
// variant. An empty finish reason and no error means more events may follow.
func responsesTerminal(event dto.ResponsesStreamResponse) (string, *types.NewAPIError) {
	if e := responseFailure(event.Response); e != nil {
		return "", e
	}
	if e := dto.GetOpenAIError(event.Error); e != nil {
		return "", types.WithOpenAIError(*e, http.StatusInternalServerError)
	}
	switch event.Type {
	case "error", "response.error", "response.failed", "response.cancelled", "response.canceled":
		message := event.Message
		if message == "" {
			message = "responses stream error: " + event.Type
		}
		return "", types.WithOpenAIError(types.OpenAIError{Message: message, Code: event.Code}, http.StatusInternalServerError)
	case "response.completed", "response.done", "response.incomplete":
		if reason := event.Response.IncompleteFinishReason(); reason != "" {
			return reason, nil
		}
		if event.Type == "response.incomplete" {
			return "length", nil
		}
		if responsesCompleted(event) {
			return "stop", nil
		}
		return "", types.NewOpenAIError(fmt.Errorf("invalid responses terminal event: %s", event.Type), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	return "", nil
}

func responsesCompleted(event dto.ResponsesStreamResponse) bool {
	r := event.Response
	if r == nil || r.Error != nil || r.IncompleteDetails != nil {
		return false
	}
	switch event.Type {
	case "response.completed":
		return len(r.Status) == 0 || string(r.Status) == `"completed"`
	case "response.done":
		return string(r.Status) == `"completed"`
	}
	return false
}
