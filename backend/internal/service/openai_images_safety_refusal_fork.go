package service

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

// 二开：codex images 端点流式出口的「上游安全拒绝」类型化。
//
// 上游 v0.2.26（75e6df8f4）把生图安全拒绝留证（风控中心 action=image_safety）挂在 Images
// handler 的 *OpenAIImagesUpstreamError 分支上。上游自己的各条链路以及二开 codex 端点的
// 非流式出口都返回这个类型；只有二开流式出口 forwardOpenAIImagesOAuthStreaming 在流开始前
// 收到 HTTP 400 时走通用 handleErrorResponse，返回的是无类型 error，handler 认不出来：
// 既不留证，还把这次「用户内容被拒」记成了账号调度失败。
//
// 通用出口仍然负责写响应（错误透传规则、扁平 code 提升都靠它），这里只在它已经把上游的 400
// 写回客户端之后，把返回的 error 换成类型化错误交给 handler。handler 的那条分支只做调度上报、
// 留证和打日志，不会再写第二次响应。

// openAIImagesCodexStreamSafetyRefusalError 在通用错误出口返回后调用：若这次终态错误是上游
// 安全系统拒绝，返回 *OpenAIImagesUpstreamError；其余情况原样返回 genericErr。
//
// headersCommittedBefore 是调用通用出口之前 c.Writer.Written() 的值。
func openAIImagesCodexStreamSafetyRefusalError(
	c *gin.Context,
	account *Account,
	headersCommittedBefore bool,
	statusCode int,
	header http.Header,
	body []byte,
	genericErr error,
) error {
	if genericErr == nil {
		return nil
	}
	// 停号 / 请求体过大等 failover 信号必须原样到达 handler。
	var failoverErr *UpstreamFailoverError
	if errors.As(genericErr, &failoverErr) {
		return genericErr
	}
	// 通用出口必须已经把响应写给了客户端：类型化错误会让 handler 认为响应已发出。
	// cyber_policy 已打标的保持通用出口的结果不变。注意 Images handler 并不消费这个标记
	// （recordCyberPolicyIfMarked 只在 Responses / Messages / ChatCompletions / WS 四个 handler
	// 里调用），这条路径上 cyber 命中既没有风控留证，ops 错误日志也会被跳过——这是合并前就有的
	// 缺口，不在这里处理。
	if c == nil || c.Writer == nil || !c.Writer.Written() || GetOpsCyberPolicy(c) != nil {
		return genericErr
	}
	if headersCommittedBefore {
		// 请求在排队等用户槽 / 账号槽时，SSE 注释 ping 已经按 200 提交了响应头；gin 此后不再接受
		// 改写状态码，Status() 恒为 200，没法再用它判断通用出口走了哪个分支。这里只排除「账号
		// 不处理该状态码」（自定义错误码）那一支；错误透传规则是否改写过状态码认不出来，但类型化
		// 只改变 handler 的记账（留证、不算账号失败），不影响已经写出的响应。
		if account == nil || !account.ShouldHandleErrorCode(statusCode) {
			return genericErr
		}
	} else if c.Writer.Status() != http.StatusBadRequest {
		// 通用出口把它改写成了别的状态码（错误透传规则、自定义错误码）：不接管。
		return genericErr
	}
	upErr := openAIImagesUpstreamErrorFromHTTP(statusCode, header, body)
	// 可重试的类型化错误会让 handler 进入换号分支，而响应此时已经写出，不能交过去。
	if !IsOpenAIImagesSafetyRefusal(upErr) || IsRetryableOpenAIImagesUpstreamError(upErr) {
		return genericErr
	}
	return upErr
}
