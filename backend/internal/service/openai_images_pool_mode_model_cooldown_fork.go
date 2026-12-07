package service

import "context"

// 二开：OpenAI 分组 /v1/images 上的池模式账号遇到 model_not_found 时，保持 v0.2.28 之前的
// 30 分钟模型冷却。
//
// 上游 v0.2.28（76ddf1e78 / 4b43302f5 / 2ecf932f8）让池模式账号（且未开自定义错误码）在
// HandleUpstreamModelNotFound 里跳过模型冷却：本次照样换号，但不再写 (账号, 模型) 冷却。
// OpenAI 的快速路径（handleOpenAIAccountUpstreamError）合并前直接调这个函数，所以生图 API Key
// 出口上的池模式号合并前会被冷却 30 分钟、冷却期内调度直接跳过；合并后每个请求都会再打一次上游、
// 拿到 model_not_found 再换号，客户端耗时与最终错误都会变。生产上 4577（分组 23）/ 5472（分组 35）
// 这两个单号分组的池模式号每周各约 28–29 万次生图（2026-12-07 只读查库；近 8 天 ops_error_logs
// 里这两个号没有 model_not_found，暂时是潜在差异）。
//
// 判定用上游自己的 /v1/images 入站标记（handler/openai_images.go 的 WithOpenAIImagesEndpoint），
// 有标记时不进上游新加的池模式分支，执行合并前那段写冷却的代码；文本链路与没有标记的调用照走上游。
// Gemini 生图链路不受影响：gemini 走 HandleUpstreamError，池模式在更前面就早退（合并前即如此）。
//
// hook 行：ratelimit_service.go HandleUpstreamModelNotFound 的池模式 if。
// 兜底：openai_images_pool_mode_model_cooldown_fork_test.go。
func openAIImagesKeepPoolModeModelNotFoundCooldown(ctx context.Context) bool {
	return OpenAIImagesEndpointFromContext(ctx)
}
