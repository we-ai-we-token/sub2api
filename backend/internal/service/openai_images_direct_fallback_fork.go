package service

import "net/http"

// 二开：Responses 链路分组（image_use_responses_api=true）上非 2.6 的直调模型，404 / 405
// 保持 v0.2.28 之前的回退语义——同号改走 Responses 桥。
//
// 上游 v0.2.28（547c35acf / c3f1b4bc7，#9156）在 forwardOpenAIImagesOAuthResponses 的
// 4xx 处理里改了两处，对所有直调模型生效：
//   - edits 遇到 404 / 405 先在同号改打 /images/generations，再 404 / 405 才回退 Responses；
//   - 404 的 body 若被 isOpenAICompatibleModelNotFoundBody 判成 model_not_found，不再回退
//     Responses（404 不在 failover 名单里，客户端直接拿到错误；二开放宽过该判定，影响面更大）。
//
// 用户只接受了 gpt-image-2.6* 的变化（全部走直调）。gpt-image-1.5 / gpt-image-2 /
// gpt-image-2.5-* 合并前是「直调 404 / 405 一律同号回退 Responses」，这里在上游那两个分支之前
// 原样执行合并前那一行判断；命中就走合并前的回退，之后上游分支对这些模型不可达。2.6* 不命中，
// 照走上游新逻辑。
//
// hook 行：openai_images_responses_upstream.go forwardOpenAIImagesOAuthResponses 的
// `endpointUnavailable :=` 之前那个 if。兜底：openai_images_direct_fallback_fork_test.go。
func openAIImagesDirectLegacyResponsesFallback(direct bool, upstreamModel string, statusCode int) bool {
	return direct && !requiresCodexDirectImages(upstreamModel) &&
		(statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed)
}
