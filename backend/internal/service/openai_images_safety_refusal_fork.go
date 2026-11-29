package service

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

// 二开：codex images 端点流式出口的「上游安全拒绝」补留证。
//
// 上游 v0.2.26（75e6df8f4）把生图安全拒绝留证（风控中心 action=image_safety）挂在 Images
// handler 的 *OpenAIImagesUpstreamError 分支上。上游自己的各条链路以及二开 codex 端点的
// 非流式出口都返回这个类型；只有二开流式出口 forwardOpenAIImagesOAuthStreaming 在流开始前
// 收到 HTTP 400 时走通用 handleErrorResponse，返回的是无类型 error，handler 走的是最后那条
// 兜底分支，留证接不上。
//
// 原则：这条出口的既有行为一个字节都不动——响应照旧由通用出口写，返回给 handler 的 error
// 照旧是那个无类型 error，handler 照旧走兜底分支（调度上报、日志都和合并前一样）。这里只是
// 额外在 gin context 上记一笔「这次是上游安全拒绝」，handler 的兜底分支多调一次留证。

const openAIImagesStreamSafetyRefusalContextKey = "fork_openai_images_stream_safety_refusal"

// markOpenAIImagesCodexStreamSafetyRefusal 在通用错误出口返回后调用：若这次终态错误是上游
// 安全系统拒绝，把类型化的上游错误记到 context 上，供 handler 留证。不改变任何返回值。
//
// headersCommittedBefore 是调用通用出口之前 c.Writer.Written() 的值。
func markOpenAIImagesCodexStreamSafetyRefusal(
	c *gin.Context,
	account *Account,
	headersCommittedBefore bool,
	statusCode int,
	header http.Header,
	body []byte,
	genericErr error,
) {
	if upErr := openAIImagesCodexStreamSafetyRefusal(c, account, headersCommittedBefore, statusCode, header, body, genericErr); upErr != nil {
		c.Set(openAIImagesStreamSafetyRefusalContextKey, upErr)
	}
}

// OpenAIImagesStreamSafetyRefusalFromContext 取出（并清掉）markOpenAIImagesCodexStreamSafetyRefusal
// 记下的上游安全拒绝；没有时返回 nil。
func OpenAIImagesStreamSafetyRefusalFromContext(c *gin.Context) *OpenAIImagesUpstreamError {
	if c == nil {
		return nil
	}
	v, ok := c.Get(openAIImagesStreamSafetyRefusalContextKey)
	if !ok {
		return nil
	}
	c.Set(openAIImagesStreamSafetyRefusalContextKey, nil)
	upErr, _ := v.(*OpenAIImagesUpstreamError)
	return upErr
}

func openAIImagesCodexStreamSafetyRefusal(
	c *gin.Context,
	account *Account,
	headersCommittedBefore bool,
	statusCode int,
	header http.Header,
	body []byte,
	genericErr error,
) *OpenAIImagesUpstreamError {
	if genericErr == nil {
		return nil
	}
	// 停号 / 请求体过大等 failover：请求还会换号继续，不是终态拒绝。
	var failoverErr *UpstreamFailoverError
	if errors.As(genericErr, &failoverErr) {
		return nil
	}
	// 只认「通用出口确实把上游的拒绝写给了客户端」的情况。cyber_policy 已打标的不记。
	if c == nil || c.Writer == nil || !c.Writer.Written() || GetOpsCyberPolicy(c) != nil {
		return nil
	}
	if headersCommittedBefore {
		// 请求在排队等用户槽 / 账号槽时，SSE 注释 ping 已经按 200 提交了响应头；gin 此后不再接受
		// 改写状态码，Status() 恒为 200，没法再用它判断通用出口走了哪个分支。这里只排除「账号
		// 不处理该状态码」（自定义错误码）那一支。
		if account == nil || !account.ShouldHandleErrorCode(statusCode) {
			return nil
		}
	} else if c.Writer.Status() != http.StatusBadRequest {
		// 通用出口把它改写成了别的状态码（错误透传规则、自定义错误码）：不记。
		return nil
	}
	upErr := openAIImagesUpstreamErrorFromHTTP(statusCode, header, body)
	if !IsOpenAIImagesSafetyRefusal(upErr) {
		return nil
	}
	return upErr
}
