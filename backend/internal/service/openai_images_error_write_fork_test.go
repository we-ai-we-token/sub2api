//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：/v1/images 上通用错误出口写错误响应的方式保持合并前（openai_images_error_write_fork.go）。
// 期望的响应体都是在合并前的提交（backup/release-before-v0.2.33）上实跑得到的原样字节，照抄钉死。

func openAIImagesErrorWriteForkResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// writeOpenAIImagesErrorWriteForkPing 照 ConcurrencyHelper.waitForSlotWithPingTimeout 的写法发一次排队 ping：
// 响应头随之按 200 + text/event-stream 提交。
func writeOpenAIImagesErrorWriteForkPing(t *testing.T, c *gin.Context) {
	t.Helper()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	_, err := c.Writer.WriteString(":\n\n")
	require.NoError(t, err)
	c.Writer.Flush()
}

// 生图里唯一走通用错误出口的是二开 codex images 端点的流式出口（裸 context 即 image_use_responses_api=false）。
func forwardOpenAIImagesErrorWriteFork(t *testing.T, c *gin.Context, body []byte, resp *http.Response) error {
	t.Helper()
	require.False(t, groupUsesResponsesImageAPI(c), "必须落在二开 codex images 端点链路")
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: resp})
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	require.True(t, parsed.Stream)
	_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, directImagesTestAccount(), body, parsed, "")
	require.Error(t, err)
	return err
}

func TestOpenAIImagesErrorWriteFork_AfterSlotWaitPing(t *testing.T) {
	const generic = `{"error":{"message":"Upstream request failed","type":"upstream_error"}}`
	const invalidSize = `{"error":{"message":"Invalid size","type":"invalid_request_error","code":"invalid_size","param":"size"}}`
	const cyber = `{"error":{"message":"blocked by network policy","type":"invalid_request_error","code":"cyber_policy"}}`
	const operatorMessage = "custom message from operator"
	requestBody := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)

	for _, tc := range []struct {
		name     string
		status   int
		upstream string
		rule     bool
		want     string
	}{
		{"400_client_error_keeps_param_and_type", http.StatusBadRequest, invalidSize, false,
			`{"error":{"code":"invalid_size","message":"Invalid size","param":"size","type":"invalid_request_error"}}`},
		{"400_empty_body", http.StatusBadRequest, ``, false,
			`{"error":{"message":"Upstream rejected the request","type":"invalid_request_error"}}`},
		{"400_cyber_policy", http.StatusBadRequest, cyber, false, cyber},
		{"404", http.StatusNotFound, invalidSize, false, generic},
		{"408_overloaded", http.StatusRequestTimeout, imagesRequestTimeoutForkBody, false, generic},
		{"409", http.StatusConflict, invalidSize, false, generic},
		{"422", http.StatusUnprocessableEntity, invalidSize, false, generic},
		{"429_context_window", http.StatusTooManyRequests,
			`{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","code":"context_length_exceeded"}}`, false,
			`{"error":{"message":"Your input exceeds the context window of this model.","type":"rate_limit_error"}}`},
		{"408_passthrough_rule", http.StatusRequestTimeout, imagesRequestTimeoutForkBody, true,
			`{"error":{"message":"` + operatorMessage + `","type":"upstream_error"}}`},
	} {
		bindRule := func(c *gin.Context) {
			if !tc.rule {
				return
			}
			rules := &ErrorPassthroughService{}
			rules.setLocalCache([]*model.ErrorPassthroughRule{newNonFailoverPassthroughRule(tc.status, "overloaded", http.StatusTeapot, operatorMessage)})
			BindErrorPassthroughService(c, rules)
		}

		t.Run(tc.name+"/images", func(t *testing.T) {
			c, rec := newOpenAIImagesTestContext(t, requestBody)
			MarkOpenAIImagesLegacyRetryAfter(c)
			bindRule(c)
			writeOpenAIImagesErrorWriteForkPing(t, c)

			err := forwardOpenAIImagesErrorWriteFork(t, c, requestBody, openAIImagesErrorWriteForkResponse(tc.status, "application/json", tc.upstream))

			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusOK, rec.Code, "排队 ping 已按 200 提交")
			require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
			require.Equal(t, ":\n\n"+tc.want, rec.Body.String())
		})

		t.Run(tc.name+"/other_routes_follow_upstream", func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			bindRule(c)
			writeOpenAIImagesErrorWriteForkPing(t, c)

			_, err := newOpenAIImagesTestService(nil).handleErrorResponse(context.Background(),
				openAIImagesErrorWriteForkResponse(tc.status, "application/json", tc.upstream), c, directImagesTestAccount(), []byte(`{"model":"gpt-5.5"}`))

			require.Error(t, err)
			require.True(t, strings.HasPrefix(rec.Body.String(), ":\n\nevent: response.failed\ndata: "), rec.Body.String())
		})
	}
}

// 第一个号 200 但没出图，响应头已写成 text/event-stream（还没提交）；换到第二个号报错时，合并前
// c.JSON 不覆盖已有的 Content-Type。
func TestOpenAIImagesErrorWriteFork_KeepsContentTypeLeftByPreviousAttempt(t *testing.T) {
	const want = `{"error":{"message":"Upstream request failed","type":"upstream_error"}}`

	t.Run("images", func(t *testing.T) {
		requestBody := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
		c, rec := newOpenAIImagesTestContext(t, requestBody)
		MarkOpenAIImagesLegacyRetryAfter(c)

		err := forwardOpenAIImagesErrorWriteFork(t, c, requestBody, openAIImagesErrorWriteForkResponse(http.StatusOK, "text/event-stream", "data: [DONE]\n\n"))
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr, "前提：第一个号没出图，要求换号")
		require.False(t, c.Writer.Written(), "前提：响应还没提交")
		require.Equal(t, "text/event-stream", c.Writer.Header().Get("Content-Type"), "前提：响应头已被第一个号写过")

		err = forwardOpenAIImagesErrorWriteFork(t, c, requestBody, openAIImagesErrorWriteForkResponse(http.StatusRequestTimeout, "application/json", imagesRequestTimeoutForkBody))
		require.NotErrorAs(t, err, &failoverErr)
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
		require.Equal(t, want, rec.Body.String())
	})

	t.Run("other_routes_follow_upstream", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Header("Content-Type", "text/event-stream")

		_, err := newOpenAIImagesTestService(nil).handleErrorResponse(context.Background(),
			openAIImagesErrorWriteForkResponse(http.StatusRequestTimeout, "application/json", imagesRequestTimeoutForkBody), c, directImagesTestAccount(), []byte(`{"model":"gpt-5.5"}`))

		require.Error(t, err)
		require.Equal(t, "application/json; charset=utf-8", rec.Result().Header.Get("Content-Type"))
		require.Equal(t, want, rec.Body.String())
	})
}

func TestOpenAIImagesErrorWriteForkHookLines(t *testing.T) {
	functionBody := func(file, signature string) string {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		start := strings.Index(string(src), signature)
		require.GreaterOrEqual(t, start, 0, "%s 里找不到 %s", file, signature)
		end := strings.Index(string(src)[start:], "\n}\n")
		require.Positive(t, end)
		return string(src)[start : start+end]
	}

	committed := functionBody("openai_compact_stream_bridge.go", "func isOpenAISSEStreamCommitted(")
	compact := strings.Index(committed, "if StopOpenAICompactSSEKeepaliveCommitted(c) {")
	hook := strings.Index(committed, "if OpenAIImagesLegacyRetryAfter(c) {")
	written := strings.Index(committed, "c.Writer.Written()")
	require.GreaterOrEqual(t, compact, 0)
	require.Greater(t, hook, compact, "compact 心跳的判断合并前就有，要排在前面")
	require.Greater(t, written, hook, "上游新加的判断必须排在二开 hook 之后")

	write := functionBody("openai_gateway_upstream_errors.go", "func writeOpenAIJSONOrCommittedSSEError(")
	require.Equal(t, 1, strings.Count(write, "\tsetOpenAIErrorResponseJSONContentType(c)"))
	require.NotContains(t, write, `Set("Content-Type"`)
}
