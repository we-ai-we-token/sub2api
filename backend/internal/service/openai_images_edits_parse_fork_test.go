package service

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 期望值按合并前（backup/release-before-v0.2.28）parseOpenAIImagesJSONRequest 的 edits 分支手写。
func TestOpenAIImagesEditsJSONParseLegacyFork(t *testing.T) {
	type want struct {
		err      string
		images   []string
		mask     string
		hasMask  bool
		markup   string
		nativeOp bool
	}
	cases := []struct {
		name string
		body string
		want want
	}{
		// 合并前 400、上游新解析 200 的放宽项
		{"image_string_only", `{"prompt":"e","image":"data:image/png;base64,AA=="}`, want{err: "images[].image_url is required"}},
		{"image_object_only", `{"prompt":"e","image":{"image_url":"data:image/png;base64,AA=="}}`, want{err: "images[].image_url is required"}},
		{"image_array_only", `{"prompt":"e","image":["data:image/png;base64,AA=="]}`, want{err: "images[].image_url is required"}},
		{"images_string_items", `{"prompt":"e","images":["data:image/png;base64,AA=="]}`, want{err: "images[].image_url is required"}},
		{"images_url_key", `{"prompt":"e","images":[{"url":"https://example.com/a.png"}]}`, want{err: "images[].image_url is required"}},
		{"images_null_with_image", `{"prompt":"e","images":null,"image":"data:image/png;base64,AA=="}`, want{err: "invalid images field type"}},
		{"markup_url_key", `{"prompt":"e","images":[{"image_url":"data:A"}],"markup":{"url":"data:K"}}`, want{err: "markup.image_url is required"}},
		// 报错文案
		{"images_null", `{"prompt":"e","images":null}`, want{err: "invalid images field type"}},
		{"images_bad_type", `{"prompt":"e","images":"x"}`, want{err: "invalid images field type"}},
		{"images_empty", `{"prompt":"e","images":[]}`, want{err: "images[].image_url is required"}},
		{"no_images", `{"prompt":"e"}`, want{err: "images[].image_url is required"}},
		{"images_file_id", `{"prompt":"e","images":[{"file_id":"f"}]}`, want{err: "images[].file_id is not supported (use images[].image_url instead)"}},
		{"mask_file_id", `{"prompt":"e","images":[{"image_url":"data:A"}],"mask":{"file_id":"m"}}`, want{err: "mask.file_id is not supported (use mask.image_url instead)"}},
		{"markup_bad_type", `{"prompt":"e","images":[{"image_url":"data:A"}],"markup":"data:K"}`, want{err: "invalid markup field type"}},
		{"markup_file_id", `{"prompt":"e","images":[{"image_url":"data:A"}],"markup":{"file_id":"k"}}`, want{err: "markup.file_id is not supported (use markup.image_url instead)"}},
		// 合并前跳过、上游新解析 400 的收紧项
		{"images_empty_object_item", `{"prompt":"e","images":[{"image_url":"data:A"},{}]}`, want{images: []string{"data:A"}, nativeOp: false}},
		{"images_empty_string_item", `{"prompt":"e","images":[{"image_url":"data:A"},""]}`, want{images: []string{"data:A"}}},
		{"images_number_item", `{"prompt":"e","images":[{"image_url":"data:A"},5]}`, want{images: []string{"data:A"}}},
		{"images_url_and_file_id", `{"prompt":"e","images":[{"image_url":"data:A","file_id":"f"}]}`, want{images: []string{"data:A"}}},
		{"mask_empty_object", `{"prompt":"e","images":[{"image_url":"data:A"}],"mask":{}}`, want{images: []string{"data:A"}, hasMask: true}},
		// mask / image 的忽略项
		{"mask_string_ignored", `{"prompt":"e","images":[{"image_url":"data:A"}],"mask":"data:M"}`, want{images: []string{"data:A"}, hasMask: true}},
		{"mask_url_key_ignored", `{"prompt":"e","images":[{"image_url":"data:A"}],"mask":{"url":"data:M"}}`, want{images: []string{"data:A"}, hasMask: true}},
		{"mask_null_counts_as_mask", `{"prompt":"e","images":[{"image_url":"data:A"}],"mask":null}`, want{images: []string{"data:A"}, hasMask: true}},
		{"image_field_ignored", `{"prompt":"e","images":[{"image_url":"data:A"}],"image":"data:B"}`, want{images: []string{"data:A"}}},
		{"mask_and_markup", `{"prompt":"e","images":[{"image_url":" data:A "}],"mask":{"image_url":"data:M"},"markup":{"image_url":"data:K"}}`, want{images: []string{"data:A"}, mask: "data:M", hasMask: true, markup: "data:K", nativeOp: true}},
		{"native_option_null_counts", `{"prompt":"e","images":[{"image_url":"data:A"}],"quality":null}`, want{images: []string{"data:A"}, nativeOp: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			c, _ := newOpenAIImagesTestContext(t, body)
			c.Request.URL.Path = openAIImagesEditsEndpoint
			parsed, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c, body)
			if tc.want.err != "" {
				require.EqualError(t, err, tc.want.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want.images, parsed.InputImageURLs)
			require.Equal(t, tc.want.mask, parsed.MaskImageURL)
			require.Equal(t, tc.want.hasMask, parsed.HasMask)
			require.Equal(t, tc.want.markup, parsed.MarkupImageURL)
			require.Equal(t, tc.want.nativeOp, parsed.HasNativeOptions)
			require.Equal(t, OpenAIImagesCapabilityNative, parsed.RequiredCapability)
		})
	}

	// generations 不走 hook，照走上游 (a)：字符串项 / image 字段都被解析。
	t.Run("generations_follow_upstream", func(t *testing.T) {
		body := []byte(`{"prompt":"g","images":["data:A"],"image":{"url":"data:B"}}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		parsed, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		require.Equal(t, []string{"data:A", "data:B"}, parsed.InputImageURLs)
		bad := []byte(`{"prompt":"g","images":[{"image_url":"data:A"},{}]}`)
		c2, _ := newOpenAIImagesTestContext(t, bad)
		_, err = newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c2, bad)
		require.Error(t, err)
	})
}

func TestOpenAIImagesEditsJSONParseLegacyForkHookLine(t *testing.T) {
	src, err := os.ReadFile("openai_images.go")
	require.NoError(t, err)
	text := string(src)
	hook := "if req.IsEdits() { // 二开：edits 的图片字段解析保持合并前口径"
	require.Equal(t, 1, strings.Count(text, hook))
	hookAt := strings.Index(text, hook)
	upstreamAt := strings.Index(text, "hasExplicitImagesField := false")
	require.Greater(t, upstreamAt, hookAt)
	require.Contains(t, text[hookAt:upstreamAt], "return parseOpenAIImagesJSONEditsLegacy(body, req)")
}
