package helper

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// streamKeepAliveWriter serializes pings with complete SSE frames, including multi-write events.
type streamKeepAliveWriter struct {
	gin.ResponseWriter
	mutex       sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
	pingContext *gin.Context
	// Only the foreground writer reads or changes inFrame. The ping goroutine
	// uses frameMu, never the foreground Write methods.
	inFrame       bool
	frameMu       sync.Mutex
	lastWrite     time.Time
	requestScoped bool
	pingFailed    chan error
}

func (writer *streamKeepAliveWriter) stop() {
	writer.cancel()
	<-writer.done
}

// Writes outside a scanner callback have no frame boundary, so they take
// exclusive ownership of the response as before.
func (writer *streamKeepAliveWriter) beforeWrite() {
	if !writer.inFrame {
		writer.stop()
	}
}

func (writer *streamKeepAliveWriter) writeFrame(data string, sr *StreamResult, handler func(string, *StreamResult)) {
	writer.frameMu.Lock()
	defer writer.frameMu.Unlock()
	writer.inFrame = true
	defer func() { writer.inFrame = false }()
	before := writer.ResponseWriter.Size()
	handler(data, sr)
	if writer.ResponseWriter.Size() > max(0, before) {
		writer.lastWrite = time.Now()
	}
	if sr.IsStopped() && !writer.lastWrite.IsZero() {
		writer.cancel()
	}
}

func (writer *streamKeepAliveWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (writer *streamKeepAliveWriter) Write(data []byte) (int, error) {
	writer.beforeWrite()
	return writer.ResponseWriter.Write(data)
}

func (writer *streamKeepAliveWriter) WriteString(data string) (int, error) {
	writer.beforeWrite()
	return writer.ResponseWriter.WriteString(data)
}

func (writer *streamKeepAliveWriter) WriteHeader(status int) {
	writer.beforeWrite()
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *streamKeepAliveWriter) WriteHeaderNow() {
	writer.beforeWrite()
	writer.ResponseWriter.WriteHeaderNow()
}

func (writer *streamKeepAliveWriter) Flush() {
	writer.beforeWrite()
	writer.ResponseWriter.Flush()
}

func (writer *streamKeepAliveWriter) Status() int {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return writer.ResponseWriter.Status()
}

func (writer *streamKeepAliveWriter) Size() int {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return writer.ResponseWriter.Size()
}

func (writer *streamKeepAliveWriter) Written() bool {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return writer.ResponseWriter.Written()
}

func (writer *streamKeepAliveWriter) ping(ctx context.Context, interval time.Duration) (time.Duration, error) {
	writer.frameMu.Lock()
	defer writer.frameMu.Unlock()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	// A downstream write may have made this wakeup obsolete. Upstream
	// comments and buffered events must not postpone the first ping.
	if remaining := interval - time.Since(writer.lastWrite); remaining > 0 {
		return remaining, nil
	}
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return interval, PingData(writer.pingContext)
}

// StartStreamKeepAlive 按 interval 发送心跳，覆盖请求准备和重试；业务写入开始后交给流处理器。
// 内层请求复用外层的保活，内层清理不会提前结束它。
func StartStreamKeepAlive(c *gin.Context, interval time.Duration) func() {
	return startStreamKeepAlive(c, interval, false)
}

// StartResponsesKeepAlive keeps a single idle timer through retries, upstream
// headers and SSE scanning. The caller must stop it before returning to Gin.
func StartResponsesKeepAlive(c *gin.Context, interval time.Duration) func() {
	return startStreamKeepAlive(c, interval, true)
}

func startStreamKeepAlive(c *gin.Context, interval time.Duration, requestScoped bool) func() {
	if previous := keepAliveWriter(c); previous != nil {
		select {
		case <-previous.done:
			if c.Writer == gin.ResponseWriter(previous) {
				c.Writer = previous.ResponseWriter
			}
		default:
			return func() {}
		}
	}
	if requestContextDone(c) {
		return func() {}
	}
	if interval <= 0 {
		interval = DefaultPingInterval
	}
	SetEventStreamHeaders(c)
	var ctx context.Context
	var cancel context.CancelFunc
	if requestScoped {
		ctx, cancel = context.WithCancel(c.Request.Context())
	} else {
		ctx, cancel = context.WithTimeout(c.Request.Context(), 120*time.Minute)
	}
	pingContext := c.Copy()
	// 心跳使用原 writer，业务写入才会触发交接。
	pingContext.Writer = c.Writer
	writer := &streamKeepAliveWriter{
		ResponseWriter: c.Writer, cancel: cancel, done: make(chan struct{}),
		pingContext: pingContext, requestScoped: requestScoped, pingFailed: make(chan error, 1),
	}
	c.Writer = writer
	go writer.keepAlive(ctx, time.NewTimer(interval), interval)
	return writer.stop
}

// keepAliveWriter 返回 c.Writer 链上的请求保活，包括被其他 writer（如请求插件的回复检查）包裹的情况。
func keepAliveWriter(c *gin.Context) *streamKeepAliveWriter {
	var writer http.ResponseWriter = c.Writer
	for writer != nil {
		if keepAlive, ok := writer.(*streamKeepAliveWriter); ok {
			return keepAlive
		}
		unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		writer = unwrapper.Unwrap()
	}
	return nil
}

func (writer *streamKeepAliveWriter) keepAlive(ctx context.Context, timer *time.Timer, interval time.Duration) {
	defer close(writer.done)
	defer writer.cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			writer.pingFailed <- fmt.Errorf("SSE ping panic: %v", recovered)
		}
	}()
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			next, err := writer.ping(ctx, interval)
			if err != nil {
				if ctx.Err() == nil {
					writer.pingFailed <- err
				}
				return
			}
			timer.Reset(next)
		}
	}
}

func FlushWriter(c *gin.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("flush panic recovered: %v", r)
		}
	}()

	if c == nil || c.Writer == nil {
		return nil
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return errors.New("streaming error: flusher not found")
	}

	flusher.Flush()
	// Gin's http.Flusher wrapper discards the underlying FlushError result.
	// Flush wrappers first so their buffers are preserved, then surface any
	// stored write error from an error-aware writer underneath them.
	var writer http.ResponseWriter = c.Writer
	for {
		if flusher, ok := writer.(interface{ FlushError() error }); ok {
			return flusher.FlushError()
		}
		unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		writer = unwrapper.Unwrap()
	}
	return nil
}

func requestContextDone(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.Context().Err() != nil
}

func SetEventStreamHeaders(c *gin.Context) {
	// 检查是否已经设置过头部
	if _, exists := c.Get("event_stream_headers_set"); exists {
		return
	}

	// 设置标志，表示头部已经设置过
	c.Set("event_stream_headers_set", true)

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("Transfer-Encoding", "chunked")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer = &streamResponseWriter{ResponseWriter: c.Writer}
}

func ClaudeData(c *gin.Context, resp dto.ClaudeResponse) error {
	if requestContextDone(c) {
		return nil
	}

	jsonData, err := common.Marshal(resp)
	if err != nil {
		return err
	}
	return writeStreamEvent(c, resp.Type, string(jsonData))
}

func ClaudeChunkData(c *gin.Context, resp dto.ClaudeResponse, data string) error {
	return writeStreamEvent(c, resp.Type, data)
}

func ResponseChunkData(c *gin.Context, resp dto.ResponsesStreamResponse, data string) error {
	return writeStreamEvent(c, resp.Type, data)
}

func writeStreamEvent(c *gin.Context, eventType, data string) error {
	if c == nil || c.Writer == nil {
		return errors.New("context or writer is nil")
	}
	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	event := common.CustomEvent{Data: fmt.Sprintf("event: %s\n", eventType)}
	if !c.Writer.Written() && c.Writer.Header().Get("Content-Type") == "" {
		event.WriteContentType(c.Writer)
	}
	if err := event.Render(c.Writer); err != nil {
		return err
	}
	// The event header has already been committed, even if the data write fails.
	common.SetContextKey(c, constant.ContextKeyStreamOutput, true)
	event.Data = fmt.Sprintf("data: %s", data)
	if err := event.Render(c.Writer); err != nil {
		return err
	}
	return FlushWriter(c)
}

func StringData(c *gin.Context, str string) error {
	if c == nil || c.Writer == nil {
		return errors.New("context or writer is nil")
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	event := common.CustomEvent{Data: "data: " + str}
	if !c.Writer.Written() && c.Writer.Header().Get("Content-Type") == "" {
		event.WriteContentType(c.Writer)
	}
	if err := event.Render(c.Writer); err != nil {
		return err
	}
	common.SetContextKey(c, constant.ContextKeyStreamOutput, true)
	return FlushWriter(c)
}

func PingData(c *gin.Context) error {
	if c == nil || c.Writer == nil {
		return errors.New("context or writer is nil")
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	if _, err := c.Writer.Write([]byte(": PING\n\n")); err != nil {
		return fmt.Errorf("write ping data failed: %w", err)
	}
	return FlushWriter(c)
}

func ObjectData(c *gin.Context, object interface{}) error {
	if object == nil {
		return errors.New("object is nil")
	}
	jsonData, err := common.Marshal(object)
	if err != nil {
		return fmt.Errorf("error marshalling object: %w", err)
	}
	return StringData(c, string(jsonData))
}

func Done(c *gin.Context) {
	_ = StringData(c, "[DONE]")
}

func WssString(c *gin.Context, ws *websocket.Conn, str string) error {
	if ws == nil {
		logger.LogError(c, "websocket connection is nil")
		return errors.New("websocket connection is nil")
	}
	//common.LogInfo(c, fmt.Sprintf("sending message: %s", str))
	return ws.WriteMessage(1, []byte(str))
}

func WssObject(c *gin.Context, ws *websocket.Conn, object interface{}) error {
	jsonData, err := common.Marshal(object)
	if err != nil {
		return fmt.Errorf("error marshalling object: %w", err)
	}
	if ws == nil {
		logger.LogError(c, "websocket connection is nil")
		return errors.New("websocket connection is nil")
	}
	//common.LogInfo(c, fmt.Sprintf("sending message: %s", jsonData))
	return ws.WriteMessage(1, jsonData)
}

func WssError(c *gin.Context, ws *websocket.Conn, openaiError types.OpenAIError) {
	if ws == nil {
		return
	}
	errorObj := &dto.RealtimeEvent{
		Type:    "error",
		EventId: GetLocalRealtimeID(c),
		Error:   &openaiError,
	}
	_ = WssObject(c, ws, errorObj)
}

func GetResponseID(c *gin.Context) string {
	logID := c.GetString(common.RequestIdKey)
	return fmt.Sprintf("chatcmpl-%s", logID)
}

func GetLocalRealtimeID(c *gin.Context) string {
	logID := c.GetString(common.RequestIdKey)
	return fmt.Sprintf("evt_%s", logID)
}

func GenerateStartEmptyResponse(id string, createAt int64, model string, systemFingerprint *string) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: systemFingerprint,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				Delta: dto.ChatCompletionsStreamResponseChoiceDelta{
					Role:    "assistant",
					Content: common.GetPointer(""),
				},
			},
		},
	}
}

func GenerateStopResponse(id string, createAt int64, model string, finishReason string) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: nil,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				FinishReason: &finishReason,
			},
		},
	}
}

func GenerateFinalUsageResponse(id string, createAt int64, model string, usage dto.Usage) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: nil,
		Choices:           make([]dto.ChatCompletionsStreamResponseChoice, 0),
		Usage:             &usage,
	}
}
