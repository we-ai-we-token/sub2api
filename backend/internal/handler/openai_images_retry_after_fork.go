package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 二开：/v1/images（OpenAI / Gemini 分组）保持 v0.2.27 之前的 Retry-After 行为，
// 背景与全部 hook 行见 service/openai_images_retry_after_fork.go。

// applyOpenAIFailoverRetryAfter 是 handleFailoverExhausted 里那一行：生图请求（handler 入口打了
// 标记）执行合并前的 copyFailoverRetryAfter，其余请求执行上游 v0.2.27 的 applyRateLimitRetryAfter。
func applyOpenAIFailoverRetryAfter(c *gin.Context, failoverErr *service.UpstreamFailoverError, cfg *config.Config) {
	if service.OpenAIImagesLegacyRetryAfter(c) {
		if failoverErr != nil {
			copyFailoverRetryAfter(c, failoverErr.ResponseHeaders)
		}
		return
	}
	applyRateLimitRetryAfter(c, failoverErr, cfg)
}

// applyNoAccountRetryAfter 是 classifyNoAccountErrorFromGin 里那一行：生图请求不下发
// Retry-After（合并前无可用账号的 429/503 不带这个头），其余请求执行上游的 applyRetryAfter。
func applyNoAccountRetryAfter(c *gin.Context, classification noAccountErrorClassification) {
	if service.OpenAIImagesLegacyRetryAfter(c) {
		return
	}
	classification.applyRetryAfter(c)
}

// copyFailoverRetryAfter / isSafeRetryAfter 是上游 v0.2.27 删掉的合并前原函数，逐字节保留
// （backup/release-before-v0.2.27:backend/internal/handler/openai_gateway_handler.go），只供
// 生图链路调用。上游以后若重新引入同名函数会编译冲突，届时核对两者是否一致再决定保留哪个。
func copyFailoverRetryAfter(c *gin.Context, headers http.Header) {
	if c == nil || headers == nil {
		return
	}
	retryAfter := strings.TrimSpace(headers.Get("Retry-After"))
	if retryAfter == "" || len(retryAfter) > 128 || strings.ContainsAny(retryAfter, "\r\n") || !isSafeRetryAfter(retryAfter) {
		return
	}
	c.Header("Retry-After", retryAfter)
}

func isSafeRetryAfter(value string) bool {
	digitsOnly := true
	for _, char := range value {
		if char < '0' || char > '9' {
			digitsOnly = false
			break
		}
	}
	if digitsOnly {
		seconds, err := strconv.ParseUint(value, 10, 32)
		return err == nil && seconds <= uint64((7*24*time.Hour)/time.Second)
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		return false
	}
	return !retryAt.After(time.Now().Add(7 * 24 * time.Hour))
}
