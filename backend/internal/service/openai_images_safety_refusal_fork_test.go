//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开 codex images 端点（Group.ImageUseResponsesAPI=false；裸 context 无分组也落在这条）的
// 流式出口：上游在流开始前回 HTTP 400 安全拒绝时，必须像非流式出口一样返回
// *OpenAIImagesUpstreamError，Images handler 才会把它写进风控中心（上游 75e6df8f4）。
func TestOpenAIImagesCodexFork_StreamSafetyRefusalIsTypedForHandler(t *testing.T) {
	const refusal = `{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"gpt-image-2","prompt":"draw","stream":%t}`, stream))
			c, rec := newOpenAIImagesTestContext(t, body)
			require.False(t, groupUsesResponsesImageAPI(c), "裸 context 必须落在二开 codex images 端点链路")
			require.Equal(t, AccountTypeOAuth, directImagesTestAccount().Type, "API Key 账号会走另一条出口，这条用例就测不到流式 hook 了")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"req-safety-1"}},
				Body:       io.NopCloser(strings.NewReader(refusal)),
			}}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)

			result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.Nil(t, result)
			var upErr *OpenAIImagesUpstreamError
			require.ErrorAs(t, err, &upErr, "the images handler only records *OpenAIImagesUpstreamError")
			require.True(t, IsOpenAIImagesSafetyRefusal(upErr))
			require.False(t, IsRetryableOpenAIImagesUpstreamError(upErr), "a safety refusal must not be retried on another account")
			require.Equal(t, "moderation_blocked", upErr.Code)

			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.True(t, gjson.Valid(rec.Body.String()), "the response must be written exactly once: %s", rec.Body.String())
			require.Equal(t, "moderation_blocked", gjson.Get(rec.Body.String(), "error.code").String())
			require.Contains(t, gjson.Get(rec.Body.String(), "error.message").String(), "safety system")
		})
	}
}

// 反例：流式出口的普通 400（参数错误）仍由通用出口处理并返回无类型 error，
// TestOpenAIImagesCodexFork_FlatUpstream400KeepsErrorCode 钉住的那条链路不变。
func TestOpenAIImagesCodexFork_StreamNonSafety400StaysGeneric(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"code":"unsupported_parameter","message":"Unsupported parameter: background."}`)),
	}}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
	require.Error(t, err)
	var upErr *OpenAIImagesUpstreamError
	require.NotErrorAs(t, err, &upErr)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "unsupported_parameter", gjson.Get(rec.Body.String(), "error.code").String())
}

func TestOpenAIImagesCodexStreamSafetyRefusalError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	refusal := []byte(`{"error":{"code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`)
	generic := errors.New("upstream error: 400 message=rejected")
	account := directImagesTestAccount()

	written := func(status int) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		c.JSON(status, gin.H{"error": gin.H{"message": "x"}})
		return c
	}
	call := func(c *gin.Context, body []byte, genericErr error) error {
		return openAIImagesCodexStreamSafetyRefusalError(c, account, false, http.StatusBadRequest, nil, body, genericErr)
	}

	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, call(written(http.StatusBadRequest), refusal, generic), &upErr)

	require.NoError(t, call(written(http.StatusBadRequest), refusal, nil))

	// failover 信号（停号、请求体过大）原样到达 handler。
	failover := &UpstreamFailoverError{StatusCode: http.StatusBadRequest, ResponseBody: refusal}
	require.Same(t, error(failover), call(written(http.StatusBadRequest), refusal, failover))

	// 通用出口没有把 400 写给客户端（错误透传规则 / 自定义错误码把它改写成了别的状态码）时不接管。
	require.Same(t, generic, call(written(http.StatusInternalServerError), refusal, generic))

	// 还没写出响应时不接管：类型化错误会让 handler 以为响应已经发出。
	unwritten, _ := gin.CreateTestContext(httptest.NewRecorder())
	unwritten.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	require.Same(t, generic, call(unwritten, refusal, generic))

	// cyber_policy 已打标的保持通用出口的结果不变（Images handler 目前不为它留证，见实现处注释）。
	cyber := written(http.StatusBadRequest)
	MarkOpsCyberPolicy(cyber, CyberPolicyMark{Code: "cyber_policy"})
	require.Same(t, generic, call(cyber, refusal, generic))

	// 不是安全拒绝的 400（带 param 的参数错误）不接管。
	paramErr := []byte(`{"error":{"message":"Invalid size","type":"invalid_request_error","param":"size"}}`)
	require.Same(t, generic, call(written(http.StatusBadRequest), paramErr, generic))
}

// 流式请求在排队等用户槽 / 账号槽时，SSE 注释 ping 会先按 200 提交响应头；gin 此后不再改写
// 状态码，Status() 恒为 200。hook 不能因此漏掉安全拒绝。
func TestOpenAIImagesCodexStreamSafetyRefusalError_HeadersCommittedBySlotWaitPing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	refusal := []byte(`{"error":{"code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`)
	generic := errors.New("upstream error: 400 message=rejected")

	pinged := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		_, err := c.Writer.WriteString(":\n\n")
		require.NoError(t, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "x"}})
		require.Equal(t, http.StatusOK, c.Writer.Status(), "premise: gin keeps the already committed 200")
		return c
	}

	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, openAIImagesCodexStreamSafetyRefusalError(pinged(), directImagesTestAccount(), true, http.StatusBadRequest, nil, refusal, generic), &upErr)

	// 同一个场景若不告诉 hook「响应头早已提交」，它只能按 Status() 判断，于是漏掉——
	// 证明 headersCommittedBefore 这条分支确实在起作用。
	require.Same(t, generic, openAIImagesCodexStreamSafetyRefusalError(pinged(), directImagesTestAccount(), false, http.StatusBadRequest, nil, refusal, generic))

	// 账号不处理该状态码（自定义错误码未列 400）时，通用出口写的是屏蔽后的 500，不接管。
	masked := newOpenAIImagesAPIKeyAccount()
	masked.Credentials["custom_error_codes_enabled"] = true
	masked.Credentials["custom_error_codes"] = []any{float64(http.StatusTooManyRequests)}
	require.Same(t, generic, openAIImagesCodexStreamSafetyRefusalError(pinged(), masked, true, http.StatusBadRequest, nil, refusal, generic))
	require.Same(t, generic, openAIImagesCodexStreamSafetyRefusalError(pinged(), nil, true, http.StatusBadRequest, nil, refusal, generic))
}

// 端到端：响应头已被排队 ping 提交的流式请求，上游在出流前回 400 安全拒绝，仍然返回类型化错误。
func TestOpenAIImagesCodexFork_StreamSafetyRefusalAfterSlotWaitPing(t *testing.T) {
	const refusal = `{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`
	body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	_, err := c.Writer.WriteString(":\n\n") // handler 在等槽位时写出的 SSE 注释 ping
	require.NoError(t, err)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(refusal)),
	}}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.True(t, IsOpenAIImagesSafetyRefusal(upErr))
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusOK, rec.Code, "the ping already committed the status line")
	require.Contains(t, rec.Body.String(), "safety system")
}

// 流式出口读到上游错误体后必须先按 Agent Identity 账号脱敏（与非流式出口一致）：hook 用这份
// body 构造的类型化错误会被 Images handler 写进风控中心；通用出口 handleErrorResponse 自己的
// 那次脱敏只管写给客户端的 body，管不到这里。
func TestOpenAIImagesCodexFork_StreamSafetyRefusalRedactsAgentIdentityCredentials(t *testing.T) {
	const taskID = "task-leak-sentinel-7f3a"
	refusal := `{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system. task ` + taskID + `"}}`
	body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	require.False(t, groupUsesResponsesImageAPI(c), "裸 context 必须落在二开 codex images 端点链路")
	account := &Account{ID: 36, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"task_id":            taskID,
		"chatgpt_account_id": "test-account",
	}}
	require.True(t, account.IsOpenAIAgentIdentity(), "premise: 其他账号上脱敏是 no-op，这条用例就测不到了")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(refusal)),
	}}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	_, err = svc.ForwardImages(context.Background(), c, account, body, parsed, "")
	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.True(t, IsOpenAIImagesSafetyRefusal(upErr))
	// 兜底的是 forwardOpenAIImagesOAuthStreaming 里读完 body 后的那一行脱敏：删掉它，这条会挂。
	require.NotContains(t, upErr.Message, taskID)
	// 客户端 body 由通用出口再脱敏一次，这条断言不依赖上面那一行，只是顺带确认没有回显。
	require.NotContains(t, rec.Body.String(), taskID)
}
