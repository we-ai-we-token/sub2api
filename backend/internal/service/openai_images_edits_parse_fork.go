package service

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// 二开：/v1/images/edits 的 JSON 图片字段解析保持 v0.2.28 之前的口径。
//
// 上游 v0.2.28（547c35acf / c3f1b4bc7，#9156）为了让 /v1/images/generations 支持
// image / images / mask / markup，把 parseOpenAIImagesJSONRequest 里原本只对 edits 生效的
// 图片字段解析整段改写成对两个端点共用的新解析。用户接受的 (a) 只覆盖 generations；
// 同一段新解析在 edits 上也改了客户端可见的边界（OpenAI / Gemini 分组 /v1/images 各链路都受影响）：
//   - 放宽（合并前 400、合并后 200 并转发计费）：`image` 字段（字符串 / 对象 / 数组）、
//     images[] 的字符串项、images[] / mask / markup 的 `{"url":...}`；
//   - 收紧（合并前跳过、合并后 400）：images[] 里的 `{}` / 空串 / 数字项、`mask:{}`、
//     同时带 image_url 与 file_id 的 images[] 项；
//   - `images:null` 的报错文案从 "invalid images field type" 变成 "images[].image_url is required"；
//   - mask 字符串被当作蒙版地址转发（合并前忽略）。
//
// 做法：edits 端点在上游新解析之前原样执行合并前那段代码（含合并前 HasMask / HasNativeOptions
// 的取值），然后返回；generations 不受影响，照走上游。multipart 解析没有改 edits 的分支，不需要 hook。
//
// hook 行：openai_images.go parseOpenAIImagesJSONRequest 里 `hasExplicitImagesField := false`
// 之前的 `if req.IsEdits()`。兜底：openai_images_edits_parse_fork_test.go。
func parseOpenAIImagesJSONEditsLegacy(body []byte, req *OpenAIImagesRequest) error {
	req.HasMask = gjson.GetBytes(body, "mask").Exists()
	images := gjson.GetBytes(body, "images")
	if images.Exists() {
		if !images.IsArray() {
			return fmt.Errorf("invalid images field type")
		}
		for _, item := range images.Array() {
			if imageURL := strings.TrimSpace(item.Get("image_url").String()); imageURL != "" {
				req.InputImageURLs = append(req.InputImageURLs, imageURL)
				continue
			}
			if item.Get("file_id").Exists() {
				return fmt.Errorf("images[].file_id is not supported (use images[].image_url instead)")
			}
		}
	}
	if maskImageURL := strings.TrimSpace(gjson.GetBytes(body, "mask.image_url").String()); maskImageURL != "" {
		req.MaskImageURL = maskImageURL
		req.HasMask = true
	}
	if gjson.GetBytes(body, "mask.file_id").Exists() {
		return fmt.Errorf("mask.file_id is not supported (use mask.image_url instead)")
	}
	if markup := gjson.GetBytes(body, "markup"); markup.Exists() && markup.Type != gjson.Null {
		if !markup.IsObject() {
			return fmt.Errorf("invalid markup field type")
		}
		if markup.Get("file_id").Exists() {
			return fmt.Errorf("markup.file_id is not supported (use markup.image_url instead)")
		}
		req.MarkupImageURL = strings.TrimSpace(markup.Get("image_url").String())
		if req.MarkupImageURL == "" {
			return fmt.Errorf("markup.image_url is required")
		}
	}
	if len(req.InputImageURLs) == 0 {
		return fmt.Errorf("images[].image_url is required")
	}
	req.HasNativeOptions = hasOpenAINativeImageOptions(func(path string) bool {
		return gjson.GetBytes(body, path).Exists()
	})
	return nil
}
