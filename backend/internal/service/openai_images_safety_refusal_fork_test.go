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

// 二开 codex images 端点（Group.ImageUseResponsesAPI=false；裸 context 无分组也落在这条）的流式
// 出口：上游在流开始前回 HTTP 400 安全拒绝时，既有行为一个字节不动——响应照旧由通用出口写，
// 返回的照旧是无类型 error——只是在 context 上多记一笔，供 handler 把它写进风控中心
// （上游 75e6df8f4 的留证）。
func TestOpenAIImagesCodexFork_StreamSafetyRefusalIsMarkedWithoutChangingTheError(t *testing.T) {
	const refusal = `{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`
	body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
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
	require.Error(t, err)
	var typed *OpenAIImagesUpstreamError
	require.NotErrorAs(t, err, &typed, "the error handed to the handler stays the untyped one, as before the merge")
	var failoverErr *UpstreamFailoverError
	require.NotErrorAs(t, err, &failoverErr)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.True(t, gjson.Valid(rec.Body.String()), rec.Body.String())
	require.Equal(t, "moderation_blocked", gjson.Get(rec.Body.String(), "error.code").String())

	marked := OpenAIImagesStreamSafetyRefusalFromContext(c)
	require.NotNil(t, marked, "the handler needs this to record the refusal in risk control")
	require.True(t, IsOpenAIImagesSafetyRefusal(marked))
	require.Equal(t, "moderation_blocked", marked.Code)
	require.Equal(t, "req-safety-1", marked.UpstreamRequestID)
	require.Nil(t, OpenAIImagesStreamSafetyRefusalFromContext(c), "the mark is consumed once")
}

// 反例：流式出口的普通 400（参数错误）不记；非流式出口本来就返回类型化错误，不走这个标记。
func TestOpenAIImagesCodexFork_StreamNonSafety400IsNotMarked(t *testing.T) {
	for _, tc := range []struct {
		name, reqBody, upstreamBody string
	}{
		{"stream_parameter_error", `{"model":"gpt-image-2","prompt":"draw","stream":true}`, `{"code":"unsupported_parameter","message":"Unsupported parameter: background."}`},
		{"non_stream_safety_refusal", `{"model":"gpt-image-2","prompt":"draw"}`, `{"error":{"code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.reqBody)
			c, rec := newOpenAIImagesTestContext(t, body)
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.upstreamBody)),
			}}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)

			_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Nil(t, OpenAIImagesStreamSafetyRefusalFromContext(c))
		})
	}
}

func TestOpenAIImagesCodexStreamSafetyRefusal(t *testing.T) {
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
	decide := func(c *gin.Context, body []byte, genericErr error) *OpenAIImagesUpstreamError {
		return openAIImagesCodexStreamSafetyRefusal(c, account, false, http.StatusBadRequest, nil, body, genericErr)
	}

	require.NotNil(t, decide(written(http.StatusBadRequest), refusal, generic))

	require.Nil(t, decide(written(http.StatusBadRequest), refusal, nil))

	// failover（停号、请求体过大）：请求还会换号继续，不是终态拒绝。
	require.Nil(t, decide(written(http.StatusBadRequest), refusal, &UpstreamFailoverError{StatusCode: http.StatusBadRequest, ResponseBody: refusal}))

	// 通用出口没有把 400 写给客户端（错误透传规则 / 自定义错误码把它改写成了别的状态码）时不记。
	require.Nil(t, decide(written(http.StatusInternalServerError), refusal, generic))

	// 还没写出响应时不记。
	unwritten, _ := gin.CreateTestContext(httptest.NewRecorder())
	unwritten.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	require.Nil(t, decide(unwritten, refusal, generic))

	// cyber_policy 已打标的不记。
	cyber := written(http.StatusBadRequest)
	MarkOpsCyberPolicy(cyber, CyberPolicyMark{Code: "cyber_policy"})
	require.Nil(t, decide(cyber, refusal, generic))

	// 不是安全拒绝的 400（带 param 的参数错误）不记。
	paramErr := []byte(`{"error":{"message":"Invalid size","type":"invalid_request_error","param":"size"}}`)
	require.Nil(t, decide(written(http.StatusBadRequest), paramErr, generic))
}

// 流式请求在排队等用户槽 / 账号槽时，SSE 注释 ping 会先按 200 提交响应头；gin 此后不再改写
// 状态码，Status() 恒为 200。不能因此漏记安全拒绝。
func TestOpenAIImagesCodexStreamSafetyRefusal_HeadersCommittedBySlotWaitPing(t *testing.T) {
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

	require.NotNil(t, openAIImagesCodexStreamSafetyRefusal(pinged(), directImagesTestAccount(), true, http.StatusBadRequest, nil, refusal, generic))

	// 同一个场景若不告诉它「响应头早已提交」，就只能按 Status() 判断，于是漏掉——
	// 证明 headersCommittedBefore 这条分支确实在起作用。
	require.Nil(t, openAIImagesCodexStreamSafetyRefusal(pinged(), directImagesTestAccount(), false, http.StatusBadRequest, nil, refusal, generic))

	// 账号不处理该状态码（自定义错误码未列 400）时，通用出口写的是屏蔽后的 500，不记。
	masked := newOpenAIImagesAPIKeyAccount()
	masked.Credentials["custom_error_codes_enabled"] = true
	masked.Credentials["custom_error_codes"] = []any{float64(http.StatusTooManyRequests)}
	require.Nil(t, openAIImagesCodexStreamSafetyRefusal(pinged(), masked, true, http.StatusBadRequest, nil, refusal, generic))
	require.Nil(t, openAIImagesCodexStreamSafetyRefusal(pinged(), nil, true, http.StatusBadRequest, nil, refusal, generic))
}

// 记下来的上游错误会被写进风控日志，必须先按 Agent Identity 账号脱敏；出口本身用的那份错误体
// 不动（与合并前一样由通用出口自己脱敏后写给客户端）。
func TestOpenAIImagesCodexFork_StreamSafetyRefusalMarkIsRedacted(t *testing.T) {
	const taskID = "task-leak-sentinel-7f3a"
	refusal := fmt.Sprintf(`{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system. task %s"}}`, taskID)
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
	require.Error(t, err)
	marked := OpenAIImagesStreamSafetyRefusalFromContext(c)
	require.NotNil(t, marked)
	require.NotContains(t, marked.Message, taskID)
	require.NotContains(t, rec.Body.String(), taskID)
}
