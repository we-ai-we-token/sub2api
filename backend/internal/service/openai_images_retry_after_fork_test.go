//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：通用错误出口 handleErrorResponse 的两行 hook（openai_images_retry_after_fork.go）。
// 带生图标记时执行合并前的行为，不带标记时与上游 v0.2.27 相同。

type openAIImagesRetryAfterForkRepo struct {
	AccountRepository
}

func (openAIImagesRetryAfterForkRepo) SetModelRateLimit(context.Context, int64, string, time.Time, ...string) error {
	return nil
}

func runOpenAIImagesRetryAfterForkErrorResponse(t *testing.T, svc *OpenAIGatewayService, marked bool, status int, header http.Header, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	return runOpenAIImagesRetryAfterForkErrorResponseForModel(t, svc, "gpt-image-2", marked, status, header, body)
}

func runOpenAIImagesRetryAfterForkErrorResponseForModel(t *testing.T, svc *OpenAIGatewayService, model string, marked bool, status int, header http.Header, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	if marked {
		MarkOpenAIImagesLegacyRetryAfter(c)
	}
	h := http.Header{"Content-Type": {"application/json"}}
	for k, v := range header {
		h[k] = v
	}
	resp := &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader([]byte(body)))}
	account := &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
	_, err := svc.handleErrorResponse(context.Background(), resp, c, account, []byte(`{"model":"`+model+`"}`))
	return rec, err
}

// 非换号的 429（上下文超窗）落到通用出口写错误响应：上游 v0.2.27 在写之前补 Retry-After（封顶 300）。
func TestOpenAIImagesRetryAfterFork_HandleErrorResponseRateLimitLine(t *testing.T) {
	const ctxWin = `{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","code":"context_length_exceeded"}}`
	svc := &OpenAIGatewayService{cfg: &config.Config{}}

	legacy, legacyErr := runOpenAIImagesRetryAfterForkErrorResponse(t, svc, true, http.StatusTooManyRequests, http.Header{"Retry-After": {"600"}}, ctxWin)
	upstream, upstreamErr := runOpenAIImagesRetryAfterForkErrorResponse(t, svc, false, http.StatusTooManyRequests, http.Header{"Retry-After": {"600"}}, ctxWin)

	require.Empty(t, legacy.Header().Get("Retry-After"), "生图链路：合并前这里不写 Retry-After")
	require.Equal(t, "300", upstream.Header().Get("Retry-After"), "其它链路：上游 v0.2.27")
	require.Equal(t, upstream.Code, legacy.Code)
	require.Equal(t, upstream.Body.String(), legacy.Body.String())
	require.EqualError(t, legacyErr, upstreamErr.Error())
}

// 账号停调、换号那一支：上游 v0.2.27 给 UpstreamFailoverError 带上 ResponseHeaders，合并前为 nil。
// 生图链路换号耗尽时走合并前的 copyFailoverRetryAfter，带上响应头就会多透传一个 Retry-After。
func TestOpenAIImagesRetryAfterFork_HandleErrorResponseFailoverHeadersLine(t *testing.T) {
	const notFound = `{"error":{"message":"The model gpt-image-2 does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`
	repo := openAIImagesRetryAfterForkRepo{}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil)}

	_, legacyErr := runOpenAIImagesRetryAfterForkErrorResponse(t, svc, true, http.StatusNotFound, http.Header{"Retry-After": {"600"}}, notFound)
	_, upstreamErr := runOpenAIImagesRetryAfterForkErrorResponse(t, svc, false, http.StatusNotFound, http.Header{"Retry-After": {"600"}}, notFound)

	var legacyFailover, upstreamFailover *UpstreamFailoverError
	require.True(t, errors.As(legacyErr, &legacyFailover), "%v", legacyErr)
	require.True(t, errors.As(upstreamErr, &upstreamFailover), "%v", upstreamErr)
	require.Nil(t, legacyFailover.ResponseHeaders, "生图链路：合并前不带响应头")
	require.Equal(t, "600", upstreamFailover.ResponseHeaders.Get("Retry-After"), "其它链路：上游 v0.2.27 带上响应头")
	legacyFailover.ResponseHeaders = upstreamFailover.ResponseHeaders
	require.Equal(t, upstreamFailover, legacyFailover, "除响应头外完全相同")
}

func TestOpenAIImagesRetryAfterFork_MarkerRoundTrip(t *testing.T) {
	require.False(t, OpenAIImagesLegacyRetryAfter(nil))
	MarkOpenAIImagesLegacyRetryAfter(nil) // 不 panic
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.False(t, OpenAIImagesLegacyRetryAfter(c))
	MarkOpenAIImagesLegacyRetryAfter(c)
	require.True(t, OpenAIImagesLegacyRetryAfter(c))
}

// 读源码钉住 handleErrorResponse 里的两行 hook；兄弟函数 handleCompatErrorResponse（生图链路不经过）保持上游原样。
func TestOpenAIImagesRetryAfterFork_HandleErrorResponseHookLines(t *testing.T) {
	src, err := os.ReadFile("openai_gateway_upstream_errors.go")
	require.NoError(t, err)
	text := string(src)
	start := strings.Index(text, "func (s *OpenAIGatewayService) handleErrorResponse(")
	require.GreaterOrEqual(t, start, 0)
	end := strings.Index(text[start+10:], "\nfunc ")
	require.Positive(t, end)
	body := text[start : start+10+end]

	require.Equal(t, 1, strings.Count(body, "ResponseHeaders:        openAIErrorResponseFailoverHeaders(c, resp.Header),"))
	require.Equal(t, 1, strings.Count(body, "setOpenAIErrorResponseRetryAfter(c, resp.StatusCode, resp.Header, body, s.cfg)"))
	require.NotContains(t, body, "resp.Header.Clone()", "handleErrorResponse 的换号分支必须经二开取响应头")
	require.NotContains(t, body, "\tSetUpstreamRateLimitRetryAfter(", "handleErrorResponse 写 Retry-After 必须经二开分派")
}
