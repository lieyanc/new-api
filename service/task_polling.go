package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

// TaskPollingAdaptor 定义轮询所需的最小适配器接口，避免 service -> relay 的循环依赖
type TaskPollingAdaptor interface {
	Init(info *relaycommon.RelayInfo)
	FetchTask(baseURL string, key string, body map[string]any, proxy string) (*http.Response, error)
	ParseTaskResult(body []byte) (*relaycommon.TaskInfo, error)
	// AdjustBillingOnComplete 在任务到达终态（成功/失败）时由轮询循环调用。
	// 返回正数触发差额结算（补扣/退还），返回 0 保持预扣费金额不变。
	AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int
}

// GetTaskAdaptorFunc 由 main 包注入，用于获取指定平台的任务适配器。
// 打破 service -> relay -> relay/channel -> service 的循环依赖。
var GetTaskAdaptorFunc func(platform constant.TaskPlatform) TaskPollingAdaptor

// sweepTimedOutTasks 在主轮询之前独立清理超时任务。
// 每次最多处理 100 条，剩余的下个周期继续处理。
// 超时状态和应退额度在同一事务内提交，避免与正常轮询重复结算。
func sweepTimedOutTasks(ctx context.Context) {
	if constant.TaskTimeoutMinutes <= 0 {
		return
	}
	cutoff := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60
	tasks := model.GetTimedOutUnfinishedTasks(cutoff, 100)
	if len(tasks) == 0 {
		return
	}

	const legacyTaskCutoff int64 = 1740182400 // 2025-02-22 00:00:00 UTC
	reason := fmt.Sprintf("任务超时（%d分钟）", constant.TaskTimeoutMinutes)
	legacyReason := "任务超时（旧系统遗留任务，不进行退款，请联系管理员）"
	for _, task := range tasks {
		actual, detail := 0, reason
		if task.SubmitTime > 0 && task.SubmitTime < legacyTaskCutoff {
			actual, detail = task.Quota, legacyReason
		}
		if err := finishTask(task, model.TaskStatusFailure, actual, detail); err != nil {
			logger.LogError(ctx, fmt.Sprintf("sweepTimedOutTasks: %v", err))
		}
	}
}

// TaskPollingLoop 主轮询循环，每 15 秒检查一次未完成的任务
func TaskPollingLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		common.SysLog("任务进度轮询开始")
		sweepTimedOutTasks(ctx)
		pollPendingTasks(ctx, model.GetAllUnFinishSyncTasks(constant.TaskQueryLimit))
		common.SysLog("任务进度轮询完成")
	}
}

// Upstream IDs are local to the issuing channel. Keep the lookup scoped
// to that channel, even when several channels use the same platform.
func pollPendingTasks(ctx context.Context, tasks []*model.Task) {
	type group struct {
		platform constant.TaskPlatform
		channel  int
	}
	groups := make(map[group][]*model.Task)
	for _, task := range tasks {
		key := group{task.Platform, task.ChannelId}
		groups[key] = append(groups[key], task)
	}
	for key, pending := range groups {
		if ctx.Err() != nil {
			return
		}
		ids := make([]string, 0, len(pending))
		byID := make(map[string]*model.Task, len(pending))
		for _, task := range pending {
			id := task.GetUpstreamTaskID()
			if id == "" {
				if err := finishTask(task, model.TaskStatusFailure, 0, "missing upstream task ID"); err != nil {
					logger.LogError(ctx, err.Error())
				}
				continue
			}
			if byID[id] == nil {
				ids = append(ids, id)
				byID[id] = task
			}
		}
		if len(ids) > 0 {
			DispatchPlatformUpdate(ctx, key.platform, map[int][]string{key.channel: ids}, byID)
		}
	}
}

// DispatchPlatformUpdate 按平台分发轮询更新
func DispatchPlatformUpdate(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) {
	switch platform {
	case constant.TaskPlatformMidjourney:
		// MJ 轮询由其自身处理，这里预留入口
	case constant.TaskPlatformSuno:
		_ = UpdateSunoTasks(ctx, taskChannelM, taskM)
	default:
		if err := UpdateVideoTasks(ctx, platform, taskChannelM, taskM); err != nil {
			common.SysLog(fmt.Sprintf("UpdateVideoTasks fail: %s", err))
		}
	}
}

// UpdateSunoTasks 按渠道更新所有 Suno 任务
func UpdateSunoTasks(ctx context.Context, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := updateSunoTasks(ctx, channelId, taskIds, taskM)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("渠道 #%d 更新异步任务失败: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateSunoTasks(ctx context.Context, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("渠道 #%d 未完成的任务有: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	ch, err := model.CacheGetChannel(channelId)
	if err != nil {
		// A cache or database error is not a terminal response from the provider.
		return fmt.Errorf("get task channel %d: %w", channelId, err)
	}
	adaptor := GetTaskAdaptorFunc(constant.TaskPlatformSuno)
	if adaptor == nil {
		return errors.New("adaptor not found")
	}
	proxy := ch.GetSetting().Proxy
	resp, err := adaptor.FetchTask(ch.GetBaseURL(), ch.Key, map[string]any{
		"ids": taskIds,
	}, proxy)
	if err != nil {
		common.SysLog(fmt.Sprintf("Get Task Do req error: %v", err))
		return err
	}
	if resp == nil || resp.Body == nil {
		return errors.New("empty Suno task response")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logger.LogError(ctx, fmt.Sprintf("Get Task status code: %d", resp.StatusCode))
		return fmt.Errorf("Get Task status code: %d", resp.StatusCode)
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		common.SysLog(fmt.Sprintf("Get Suno Task parse body error: %v", err))
		return err
	}
	var responseItems dto.TaskResponse[[]dto.SunoDataResponse]
	err = common.Unmarshal(responseBody, &responseItems)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("Get Suno Task parse body error2: %v, body: %s", err, string(responseBody)))
		return err
	}
	if !responseItems.IsSuccess() {
		common.SysLog(fmt.Sprintf("渠道 #%d 未完成的任务有: %d, 成功获取到任务数: %s", channelId, len(taskIds), string(responseBody)))
		return err
	}

	for _, item := range responseItems.Data {
		task := taskM[item.TaskID]
		if task == nil || task.ChannelId != channelId {
			continue
		}
		if err := applySunoTaskResult(ctx, adaptor, task, item); err != nil {
			logger.LogError(ctx, fmt.Sprintf("update Suno task %s: %v", task.TaskID, err))
		}
	}
	return nil
}

func applySunoTaskResult(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, item dto.SunoDataResponse) error {
	if task.IsTerminal() {
		return nil
	}
	next := *task
	if item.SubmitTime != 0 {
		next.SubmitTime = item.SubmitTime
	}
	if item.StartTime != 0 {
		next.StartTime = item.StartTime
	}
	if item.FinishTime != 0 {
		next.FinishTime = item.FinishTime
	}
	next.Data = item.Data
	switch {
	case item.FailReason != "" || item.Status == model.TaskStatusFailure:
		if err := finishTask(&next, model.TaskStatusFailure, 0, item.FailReason); err != nil {
			return err
		}
	case item.Status == model.TaskStatusSuccess:
		if err := settleTaskBillingOnComplete(ctx, adaptor, &next, &relaycommon.TaskInfo{Status: item.Status}); err != nil {
			return err
		}
	default:
		if item.Status != "" {
			next.Status = model.TaskStatus(item.Status)
		}
		return updatePendingTask(task, &next)
	}
	*task = next
	return nil
}

// UpdateVideoTasks 按渠道更新所有视频任务
func UpdateVideoTasks(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := updateVideoTasks(ctx, platform, channelId, taskIds, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update video async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateVideoTasks(ctx context.Context, platform constant.TaskPlatform, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("Channel #%d pending video tasks: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.CacheGetChannel(channelId)
	if err != nil {
		return fmt.Errorf("CacheGetChannel failed: %w", err)
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if adaptor == nil {
		return fmt.Errorf("video adaptor not found")
	}
	info := &relaycommon.RelayInfo{}
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelBaseUrl: cacheGetChannel.GetBaseURL(),
	}
	info.ApiKey = cacheGetChannel.Key
	adaptor.Init(info)
	for _, taskId := range taskIds {
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update video task %s: %s", taskId, err.Error()))
		}
		// sleep 1 second between each task to avoid hitting rate limits of upstream platforms
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}

func updateVideoSingleTask(ctx context.Context, adaptor TaskPollingAdaptor, ch *model.Channel, taskId string, taskM map[string]*model.Task) error {
	baseURL := constant.ChannelBaseURLs[ch.Type]
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	task := taskM[taskId]
	if task == nil || task.ChannelId != ch.Id {
		return fmt.Errorf("task %s not found for channel %d", taskId, ch.Id)
	}
	key := ch.Key

	privateData := task.PrivateData
	if privateData.Key != "" {
		key = privateData.Key
	}
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"task_id": task.GetUpstreamTaskID(),
		"action":  task.Action,
	}, proxy)
	if err != nil {
		return fmt.Errorf("fetchTask failed for task %s: %w", taskId, err)
	}
	if resp == nil || resp.Body == nil {
		return fmt.Errorf("empty fetch response for task %s", taskId)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fetch task %s: HTTP %d", taskId, resp.StatusCode)
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("readAll failed for task %s: %w", taskId, err)
	}

	logger.LogDebug(ctx, fmt.Sprintf("updateVideoSingleTask response: %s", string(responseBody)))

	taskResult := &relaycommon.TaskInfo{}
	// try parse as New API response format
	var responseItems dto.TaskResponse[model.Task]
	if err = common.Unmarshal(responseBody, &responseItems); err == nil && responseItems.IsSuccess() {
		logger.LogDebug(ctx, fmt.Sprintf("updateVideoSingleTask parsed as new api response format: %+v", responseItems))
		t := responseItems.Data
		taskResult.TaskID = t.TaskID
		taskResult.Status = string(t.Status)
		taskResult.Url = t.GetResultURL()
		taskResult.Progress = t.Progress
		taskResult.Reason = t.FailReason
	} else if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
		return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
	}

	logger.LogDebug(ctx, fmt.Sprintf("updateVideoSingleTask taskResult: %+v", taskResult))

	if taskResult == nil {
		return fmt.Errorf("empty task result for task %s", taskId)
	}
	if taskResult.Status == "" {
		//taskResult = relaycommon.FailTaskInfo("upstream returned empty status")
		errorResult := &dto.GeneralErrorResponse{}
		if err = common.Unmarshal(responseBody, &errorResult); err == nil {
			openaiError := errorResult.TryToOpenAIError()
			if openaiError != nil {
				// 返回规范的 OpenAI 错误格式，提取错误信息，判断错误是否为任务失败
				if openaiError.Code == "429" {
					// 429 错误通常表示请求过多或速率限制，暂时不认为是任务失败，保持原状态等待下一轮轮询
					return nil
				}

				// 其他错误认为是任务失败，记录错误信息并更新任务状态
				taskResult = relaycommon.FailTaskInfo("upstream returned error")
			} else {
				// unknown error format, log original response
				logger.LogError(ctx, fmt.Sprintf("Task %s returned empty status with unrecognized error format, response: %s", taskId, string(responseBody)))
				taskResult = relaycommon.FailTaskInfo("upstream returned unrecognized message")
			}
		}
	}

	return ApplyVideoTaskResult(ctx, adaptor, task, taskResult, responseBody)
}

// ApplyVideoTaskResult is shared by on-demand fetches and the polling loop.
// Work on a copy so a failed commit cannot expose a terminal result to a client.
func ApplyVideoTaskResult(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, result *relaycommon.TaskInfo, body []byte) error {
	if task.IsTerminal() {
		return nil
	}
	next := *task
	next.Data = redactVideoResponseBody(body)
	now := time.Now().Unix()
	switch result.Status {
	case model.TaskStatusSubmitted:
		next.Progress = taskcommon.ProgressSubmitted
	case model.TaskStatusQueued:
		next.Progress = taskcommon.ProgressQueued
	case model.TaskStatusInProgress:
		next.Progress = taskcommon.ProgressInProgress
		if next.StartTime == 0 {
			next.StartTime = now
		}
	case model.TaskStatusSuccess:
		if result.Url != "" && !strings.HasPrefix(result.Url, "data:") {
			next.PrivateData.ResultURL = result.Url
		} else {
			next.PrivateData.ResultURL = taskcommon.BuildProxyURL(next.TaskID)
		}
		if err := settleTaskBillingOnComplete(ctx, adaptor, &next, result); err != nil {
			return err
		}
		*task = next
		return nil
	case model.TaskStatusFailure:
		if err := finishTask(&next, model.TaskStatusFailure, 0, result.Reason); err != nil {
			return err
		}
		*task = next
		return nil
	default:
		return fmt.Errorf("unknown task status %q for task %s", result.Status, task.TaskID)
	}

	next.Status = model.TaskStatus(result.Status)
	if result.Progress != "" && result.Progress != taskcommon.ProgressComplete {
		next.Progress = result.Progress
	}
	return updatePendingTask(task, &next)
}

func updatePendingTask(task, next *model.Task) error {
	if task.SubmitTime == next.SubmitTime && task.Snapshot().Equal(next.Snapshot()) {
		return nil
	}
	won, err := next.UpdateWithStatus(task.Status)
	if err != nil {
		return err
	}
	if !won {
		return reloadTask(task)
	}
	*task = *next
	return nil
}

func reloadTask(task *model.Task) error {
	var current model.Task
	if err := model.DB.First(&current, task.ID).Error; err != nil {
		return err
	}
	*task = current
	return nil
}

func finishTask(task *model.Task, status model.TaskStatus, actual int, reason string) error {
	if task.IsTerminal() {
		return nil
	}
	next := *task
	next.Status = status
	if status == model.TaskStatusFailure {
		next.FailReason = reason
	}
	next.Progress = taskcommon.ProgressComplete
	if next.FinishTime == 0 {
		next.FinishTime = time.Now().Unix()
	}
	next.Quota = actual
	won, err := next.CommitTaskSettlement(task.Status, task.Quota, taskIsSubscription(task))
	if err != nil {
		return fmt.Errorf("settling task %s: %w", task.TaskID, err)
	}
	if !won {
		return reloadTask(task)
	}
	logTaskAdjustment(&next, task.Quota, reason)
	*task = next
	return nil
}

func redactVideoResponseBody(body []byte) []byte {
	var m map[string]any
	if err := common.Unmarshal(body, &m); err != nil {
		return body
	}
	resp, _ := m["response"].(map[string]any)
	if resp != nil {
		delete(resp, "bytesBase64Encoded")
		if v, ok := resp["video"].(string); ok {
			resp["video"] = truncateBase64(v)
		}
		if vs, ok := resp["videos"].([]any); ok {
			for i := range vs {
				if vm, ok := vs[i].(map[string]any); ok {
					delete(vm, "bytesBase64Encoded")
				}
			}
		}
	}
	b, err := common.Marshal(m)
	if err != nil {
		return body
	}
	return b
}

func truncateBase64(s string) string {
	const maxKeep = 256
	if len(s) <= maxKeep {
		return s
	}
	return s[:maxKeep] + "..."
}

// settleTaskBillingOnComplete commits the winning transition only once.
// On missing measurements retain the reservation per the expression contract.
func settleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, result *relaycommon.TaskInfo) error {
	actual, reason := task.Quota, ""
	bc := task.PrivateData.BillingContext
	switch {
	case bc != nil && bc.Expression != nil:
		if snap := bc.Expression; snap.TaskUsageBilling {
			quota, err := completedTaskExpressionQuota(task, result, snap)
			if err != nil {
				logger.LogError(ctx, fmt.Sprintf("task %s usage billing: %v", task.TaskID, err))
			} else {
				actual, reason = quota, "任务用量表达式"
			}
		}
	case bc != nil && bc.PerCallBilling:
		// A successful fixed-price task keeps the original reservation.
	default:
		if quota := adaptor.AdjustBillingOnComplete(task, result); quota > 0 {
			actual, reason = quota, "adaptor计费调整"
		} else if result.TotalTokens > 0 {
			if quota, detail := taskQuotaByTokens(task, result.TotalTokens); quota > 0 {
				actual, reason = quota, detail
			}
		}
	}
	return finishTask(task, model.TaskStatusSuccess, actual, reason)
}
