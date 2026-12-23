package channel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appcommon "github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

func TestReplayableRequestRedirect(t *testing.T) {
	previous := appcommon.GetDiskCacheConfig()
	t.Cleanup(func() { appcommon.SetDiskCacheConfig(previous) })
	input := []byte(`{"input":"same bytes after 307","stream":false}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, input) || r.ContentLength != int64(len(input)) {
			t.Errorf("bad replay: bytes=%s length=%d err=%v", got, r.ContentLength, err)
		}
		if r.URL.Path == "/first" {
			w.Header().Set("Location", "/second")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	for _, disk := range []bool{false, true} {
		appcommon.SetDiskCacheConfig(appcommon.DiskCacheConfig{Enabled: disk, ThresholdMB: 0, MaxSizeMB: 256, Path: t.TempDir()})
		body, owner, err := relaycommon.NewOutboundJSONBody(input)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest("POST", srv.URL+"/first", body)
		if err != nil {
			t.Fatal(err)
		}
		configureReplayableBody(req, body)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = owner.Close()
		if err != nil || string(got) != "ok" {
			t.Fatalf("redirect failed: %v", err)
		}
	}
}

type replayRoundTripper func(*http.Request) (*http.Response, error)

func (f replayRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type closeTracker struct {
	io.Reader
	closed bool
}

func (r *closeTracker) Close() error { r.closed = true; return nil }

func TestReplayableRequestNotClosedOnEarlyHeaders(t *testing.T) {
	service.InitHttpClient()
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	body := &closeTracker{Reader: strings.NewReader("still sending")}
	client.Transport = replayRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	req, _ := http.NewRequest("POST", "http://upstream.invalid/", body)
	resp, err := doRequest(c, req, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body.closed {
		t.Fatal("request body closed while transport may still be uploading")
	}
}

func TestDoRequestClientCancelDoesNotDisableChannel(t *testing.T) {
	service.InitHttpClient()
	client := service.GetHttpClient()
	prevTransport := client.Transport
	prevAutoDisable := appcommon.AutomaticDisableChannelEnabled
	prevRanges := append([]operation_setting.StatusCodeRange(nil), operation_setting.AutomaticDisableStatusCodeRanges...)
	t.Cleanup(func() {
		client.Transport = prevTransport
		appcommon.AutomaticDisableChannelEnabled = prevAutoDisable
		operation_setting.AutomaticDisableStatusCodeRanges = prevRanges
	})

	appcommon.AutomaticDisableChannelEnabled = true
	operation_setting.AutomaticDisableStatusCodeRanges = []operation_setting.StatusCodeRange{{Start: 500, End: 500}}

	t.Run("client cancel skips retry, error log and channel disable", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client.Transport = replayRoundTripper(func(r *http.Request) (*http.Response, error) {
			cancel()
			<-r.Context().Done()
			return nil, r.Context().Err()
		})

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
		req, err := http.NewRequest(http.MethodPost, "http://upstream.invalid/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}

		_, err = doRequest(c, req, &relaycommon.RelayInfo{
			IsStream:    true,
			DisablePing: true,
			ChannelMeta: &relaycommon.ChannelMeta{},
		})
		if err == nil {
			t.Fatal("expected error when client cancels")
		}
		apiErr := types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
		if !errors.Is(apiErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", apiErr)
		}
		if !types.IsSkipRetryError(apiErr) {
			t.Fatal("expected skipRetry on client cancel")
		}
		if types.IsRecordErrorLog(apiErr) {
			t.Fatal("expected client cancel not to record channel error log")
		}
		if service.ShouldDisableChannel(apiErr) {
			t.Fatal("client cancel must not disable a healthy channel")
		}
	})

	t.Run("upstream transport failure still allows channel disable", func(t *testing.T) {
		client.Transport = replayRoundTripper(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req, err := http.NewRequest(http.MethodPost, "http://upstream.invalid/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}

		_, err = doRequest(c, req, &relaycommon.RelayInfo{
			IsStream:    true,
			DisablePing: true,
			ChannelMeta: &relaycommon.ChannelMeta{},
		})
		if err == nil {
			t.Fatal("expected transport error")
		}
		apiErr := types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
		if types.IsSkipRetryError(apiErr) {
			t.Fatal("unexpected skipRetry on upstream transport failure")
		}
		if !types.IsRecordErrorLog(apiErr) {
			t.Fatal("expected upstream transport failure to record channel error log")
		}
		if !service.ShouldDisableChannel(apiErr) {
			t.Fatal("expected upstream transport failure with status 500 to match disable range")
		}
	})
}
