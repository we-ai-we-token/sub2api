//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/googleapi"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type nb3MemoryImageStorage struct {
	savedKeys []string
}

func (s *nb3MemoryImageStorage) Save(_ context.Context, key, _ string, _ []byte) (string, error) {
	s.savedKeys = append(s.savedKeys, key)
	return "https://r2.test/" + key, nil
}

type nb3StepCancelReader struct {
	ctx                 context.Context
	steps               [][]byte
	idx                 int
	disconnectAfterStep int
	disconnected        bool
	onDisconnect        func()
	chunk3StepIdx       int
	chunk3Delivered     bool
}

func (r *nb3StepCancelReader) Read(p []byte) (int, error) {
	if r.disconnectAfterStep > 0 && r.idx >= r.disconnectAfterStep {
		if !r.disconnected {
			r.disconnected = true
			if r.onDisconnect != nil {
				r.onDisconnect()
			}
		}
		if r.ctx != nil {
			if err := r.ctx.Err(); err != nil {
				return 0, err
			}
		}
	}
	if r.idx < len(r.steps) {
		if r.chunk3StepIdx > 0 && r.idx >= r.chunk3StepIdx {
			r.chunk3Delivered = true
		}
		n := copy(p, r.steps[r.idx])
		if n < len(r.steps[r.idx]) {
			r.steps[r.idx] = r.steps[r.idx][n:]
		} else {
			r.idx++
		}
		return n, nil
	}
	return 0, io.EOF
}

func nb3ForwardNativeService(cfg *config.Config, contentType string, body io.Reader) *GeminiMessagesCompatService {
	if cfg == nil {
		cfg = &config.Config{}
	}
	return &GeminiMessagesCompatService{
		httpUpstream: &geminiCompatHTTPUpstreamStub{
			response: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{contentType}, "X-Request-Id": []string{"nb3-req-1"}},
				Body:       io.NopCloser(body),
			},
		},
		cfg:              cfg,
		rateLimitService: NewRateLimitService(&errorPolicyRepoStub{}, nil, cfg, nil, nil),
	}
}

func TestGeminiNB3_ModelAllowlistIncludesNanoBanana3(t *testing.T) {
	require.True(t, IsGeminiImagesPassthroughModel("gemini-nano-banana-3"))
	require.True(t, IsGeminiImagesPassthroughModel(" Gemini-Nano-Banana-3 "))
	require.NoError(t, validateCompatibleImagesModel("gemini-nano-banana-3"))

	// 不碰旧判据与上游共享谓词
	require.False(t, IsGeminiImageGenerationModel("gemini-nano-banana-3"))
	// 上游 v0.2.31 起 isImageGenerationModel 认 NB3；「0 图兜底按 1 张计费」由 isGeminiImageCountFallbackModel 排除。
	require.True(t, isImageGenerationModel("gemini-nano-banana-3"))
	require.False(t, isGeminiImageCountFallbackModel("gemini-nano-banana-3"))
	require.False(t, isOpenAIImageGenerationModel("gemini-nano-banana-3"))
}

func TestGeminiNB3_ForwardNative_8KAndMultiLayerAndTooLargeGoogleError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("non-streaming 6x 2336x1752 PNG layers resolve to 2K output breakdown", func(t *testing.T) {
		parts := make([]string, 0, 6)
		for i := range 6 {
			b64 := encodeNB3MinimalPNGHeader(2336, 1752, []byte(fmt.Sprintf("layer-%d-payload", i)))
			parts = append(parts, fmt.Sprintf(`{"inlineData":{"mimeType":"image/png","data":"%s"}}`, b64))
		}
		respBody := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":9000}}`,
			strings.Join(parts, ","),
		)

		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, rec := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"decompose into 6 layers"}]}],"generationConfig":{"imageConfig":{"imageSize":"2K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 6, result.ImageCount)
		require.True(t, result.ImageEndpoint)
		require.Equal(t, ImageBillingSize2K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize2K: 6}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
		require.Equal(t, "2336x1752", result.ImageOutputSize)

		// 幂等校验：RecordUsage 再次调用不得篡改结果
		snapshot := *result
		ApplyForwardImageBillingResolution(result)
		require.Equal(t, snapshot.ImageSize, result.ImageSize)
		require.Equal(t, snapshot.ImageInputSize, result.ImageInputSize)
		require.Equal(t, snapshot.ImageSizeSource, result.ImageSizeSource)
		require.Equal(t, snapshot.ImageSizeBreakdown, result.ImageSizeBreakdown)
	})

	t.Run("streaming single chunk 8192x8192 PNG with imageSize=8K resolves to 8K", func(t *testing.T) {
		png8K := encodeNB3MinimalPNGHeader(8192, 8192, []byte("nb3-8k-single-chunk"))
		sseBody := fmt.Sprintf(
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"inlineData\":{\"mimeType\":\"image/png\",\"data\":\"%s\"}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":50,\"candidatesTokenCount\":11340}}\n\n",
			png8K,
		)

		svc := nb3ForwardNativeService(nil, "text/event-stream; charset=utf-8", strings.NewReader(sseBody))
		c, rec := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"8k landscape"}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "streamGenerateContent", true, reqBody)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, sseBody, rec.Body.String(), "流式零拷贝透传必须与上游逐字节一致")
		require.Equal(t, 1, result.ImageCount)
		require.True(t, result.ImageEndpoint)
		require.Equal(t, ImageBillingSize8K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, "8K", result.ImageInputSize)
		require.Equal(t, "8192x8192", result.ImageOutputSize)
		require.Equal(t, map[string]int{ImageBillingSize8K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("omitted imageSize with 1024x1024 PNG resolves to 1K output", func(t *testing.T) {
		png1K := encodeNB3RealPNG(t, 1024, 1024, color.NRGBA{R: 0x10, G: 0x80, B: 0xf0, A: 0xff})
		respBody := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":1120}}`,
			png1K,
		)

		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, rec := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"default size cat"}]}]}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize1K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, "", result.ImageInputSize)
		require.Equal(t, "1024x1024", result.ImageOutputSize)
		require.Equal(t, map[string]int{ImageBillingSize1K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("non-streaming mixed 2K+4K layers resolve to mixed with breakdown", func(t *testing.T) {
		png2K := encodeNB3MinimalPNGHeader(2336, 1752, []byte("mix-2k"))
		png4K := encodeNB3MinimalPNGHeader(4672, 3504, []byte("mix-4k"))
		respBody := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}]}`,
			png2K, png4K,
		)

		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, _ := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"upscale"}]}],"generationConfig":{"imageConfig":{"imageSize":"4K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.Equal(t, 2, result.ImageCount)
		require.Equal(t, ImageBillingSizeMixed, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize2K: 1, ImageBillingSize4K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("non-streaming fileData without inline pixels falls back to input imageSize=8K", func(t *testing.T) {
		respBody := `{"candidates":[{"content":{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://files.example/nb3-8k.png"}}]},"finishReason":"STOP"}]}`

		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, _ := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"8k file"}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize8K, result.ImageSize)
		require.Equal(t, ImageSizeSourceInput, result.ImageSizeSource)
		require.Equal(t, "8K", result.ImageInputSize)
		require.Nil(t, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("non-streaming response exceeding UpstreamResponseReadMaxBytes writes Google error envelope", func(t *testing.T) {
		cfg := &config.Config{
			Gateway: config.GatewayConfig{
				UpstreamResponseReadMaxBytes: 64,
			},
		}
		oversized := `{"candidates":[{"content":{"parts":[{"text":"` + strings.Repeat("A", 256) + `"}]}}]}`
		svc := nb3ForwardNativeService(cfg, "application/json", strings.NewReader(oversized))
		c, rec := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)

		result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-nano-banana-3", "generateContent", false, reqBody)
		require.Nil(t, result)
		require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
		require.Equal(t, http.StatusBadGateway, rec.Code)

		// 必须是 Google 错误信封，而不是 OpenAI 的 {"error":{"type":"upstream_error",...}}
		parsedErr := gjson.ParseBytes(rec.Body.Bytes())
		require.Equal(t, int64(http.StatusBadGateway), parsedErr.Get("error.code").Int())
		require.Equal(t, "Upstream response too large", parsedErr.Get("error.message").String())
		require.Equal(t, googleapi.HTTPStatusToGoogleStatus(http.StatusBadGateway), parsedErr.Get("error.status").String())
		require.False(t, parsedErr.Get("error.type").Exists(), "must not emit OpenAI error.type field")
	})

	t.Run("streaming OAuth unwrap via ReadLine preserves exact SSE wire output", func(t *testing.T) {
		png2K := encodeNB3MinimalPNGHeader(2336, 1752, []byte("oauth-stream-2k"))
		inner := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1290}}`, png2K)
		wrappedSSE := fmt.Sprintf("data: {\"response\":%s}\n\n", inner)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:streamGenerateContent", nil)
		beginGeminiImageOutputObservation(c)

		svc := &GeminiMessagesCompatService{cfg: &config.Config{}}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(wrappedSSE)),
		}
		streamRes, err := svc.handleNativeStreamingResponse(c, resp, c.GetTime("unused"), true, geminiSignalTestAccount(), "req-oauth-1", nil)
		require.NoError(t, err)
		require.True(t, streamRes.finished)
		// 原始行 1 写出 "data: <inner>\n\n"，随后空行 "\n" 原样透传，与既有行为逐字节一致
		require.Equal(t, "data: "+inner+"\n\n\n", rec.Body.String())
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"2336x1752"}, observedGeminiImageOutputSizes(c))
	})
}

func TestGeminiNB3_ForwardNative_StreamClientDisconnectCountsDeliveredImages(t *testing.T) {
	gin.SetMode(gin.TestMode)

	png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("stream-disconnect-img-1"))
	png2 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("stream-disconnect-img-2"))
	png3 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("stream-disconnect-img-3"))
	chunk1 := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"inlineData\":{\"mimeType\":\"image/png\",\"data\":\"%s\"}}]}}]}\n", png1)
	chunk2 := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"inlineData\":{\"mimeType\":\"image/png\",\"data\":\"%s\"}}]}}]}\n", png2)
	chunk3 := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"inlineData\":{\"mimeType\":\"image/png\",\"data\":\"%s\"}}]},\"finishReason\":\"STOP\"}]}\n", png3)

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader := &nb3StepCancelReader{
		ctx: reqCtx,
		steps: [][]byte{
			[]byte(chunk1),
			[]byte("\n"),
			[]byte(chunk2),
			[]byte("\n"),
			[]byte(chunk3),
			[]byte("\n"),
		},
		disconnectAfterStep: 4,
		chunk3StepIdx:       4,
		onDisconnect:        cancel,
	}

	svc := nb3ForwardNativeService(nil, "text/event-stream; charset=utf-8", reader)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:streamGenerateContent", nil).WithContext(reqCtx)

	reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"generate 3 layers"}]}],"generationConfig":{"imageConfig":{"imageSize":"2K"}}}`)
	result, err := svc.ForwardNative(reqCtx, c, geminiSignalTestAccount(), "gemini-nano-banana-3", "streamGenerateContent", true, reqBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.ClientDisconnect)
	require.True(t, reader.disconnected)
	require.False(t, reader.chunk3Delivered, "客户端断开后不得继续交付 chunk3")
	require.Contains(t, rec.Body.String(), png1)
	require.Contains(t, rec.Body.String(), png2)
	require.NotContains(t, rec.Body.String(), png3)
	require.Equal(t, 2, result.ImageCount, "客户端断开前仅送达 2 张，只计 2 张")
	require.True(t, result.ImageEndpoint)
	require.Equal(t, ImageBillingSize2K, result.ImageSize)
	require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
	require.Equal(t, map[string]int{ImageBillingSize2K: 2}, result.ImageSizeBreakdown)
	require.True(t, result.ImageSizeByPixelArea)
}

func TestGeminiNB3_ForwardGeminiImagesPassthrough_8KMixedAndURLReturnOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("8192x8192 b64_json with size=8K resolves to 8K output", func(t *testing.T) {
		png8K := encodeNB3MinimalPNGHeader(8192, 8192, []byte("passthrough-8k"))
		reqBody := []byte(`{"model":"gemini-nano-banana-3","prompt":"8k city","size":"8K"}`)
		c, rec := geminiPassthroughTestContext(t, reqBody, "application/json")
		respJSON := fmt.Sprintf(`{"created":1,"size":"8K","data":[{"b64_json":"%s"}]}`, png8K)

		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}},
		}
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)

		result, err := svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), reqBody, parsed, "gemini-nano-banana-3")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize8K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, "8192x8192", result.ImageOutputSize)
		require.Equal(t, map[string]int{ImageBillingSize8K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)

		// 幂等校验
		snapshot := *result
		ApplyOpenAIImageBillingResolution(result)
		require.Equal(t, snapshot.ImageSize, result.ImageSize)
		require.Equal(t, snapshot.ImageInputSize, result.ImageInputSize)
		require.Equal(t, snapshot.ImageSizeSource, result.ImageSizeSource)
	})

	t.Run("mixed 2336x1752 + 4672x3504 probed BEFORE ImageReturnURL rewrite", func(t *testing.T) {
		png2K := encodeNB3MinimalPNGHeader(2336, 1752, []byte("url-return-2k"))
		png4K := encodeNB3MinimalPNGHeader(4672, 3504, []byte("url-return-4k"))
		reqBody := []byte(`{"model":"gemini-nano-banana-3","prompt":"upscale","size":"4K","response_format":"url"}`)
		c, rec := geminiPassthroughTestContext(t, reqBody, "application/json")
		c.Set("api_key", &APIKey{Group: &Group{
			ID:             33,
			Platform:       PlatformGemini,
			ImageReturnURL: true,
		}})
		respJSON := fmt.Sprintf(`{"created":1,"size":"4K","data":[{"b64_json":"%s"},{"b64_json":"%s"}]}`, png2K, png4K)

		storage := &nb3MemoryImageStorage{}
		uploader := NewImageResultUploader(storage, "nb3", 10<<20, nil)
		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}},
		}
		svc.SetImageStorageResolver(func() (*ImageResultUploader, bool) {
			return uploader, true
		})

		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)

		result, err := svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), reqBody, parsed, "gemini-nano-banana-3")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		// 确认 URL 改写确实发生，客户端拿到的是 url 且 b64_json 已移除
		require.Len(t, storage.savedKeys, 2)
		clientBody := gjson.ParseBytes(rec.Body.Bytes())
		require.Equal(t, "https://r2.test/"+storage.savedKeys[0], clientBody.Get("data.0.url").String())
		require.Equal(t, "https://r2.test/"+storage.savedKeys[1], clientBody.Get("data.1.url").String())
		require.False(t, clientBody.Get("data.0.b64_json").Exists())
		require.False(t, clientBody.Get("data.1.b64_json").Exists())

		// 确认在改写前已探测像素，正确识别 2K + 4K = mixed
		require.Equal(t, 2, result.ImageCount)
		require.Equal(t, ImageBillingSizeMixed, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize2K: 1, ImageBillingSize4K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("truncated fake b64_json falls back to root size=8K", func(t *testing.T) {
		reqBody := []byte(`{"model":"gemini-nano-banana-3","prompt":"8k"}`)
		c, rec := geminiPassthroughTestContext(t, reqBody, "application/json")
		respJSON := `{"created":1,"size":"8K","data":[{"b64_json":"aGk="}]}`

		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}},
		}
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)

		result, err := svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), reqBody, parsed, "gemini-nano-banana-3")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize8K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize8K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("item-level data[i].size fallback when b64_json is invalid", func(t *testing.T) {
		reqBody := []byte(`{"model":"gemini-nano-banana-3","prompt":"upscale"}`)
		c, _ := geminiPassthroughTestContext(t, reqBody, "application/json")
		respJSON := `{"created":1,"size":"4K","data":[{"b64_json":"aGk=","size":"2K"},{"url":"https://img.test/8k.png","size":"8K"}]}`

		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}},
		}
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)

		result, err := svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), reqBody, parsed, "gemini-nano-banana-3")
		require.NoError(t, err)
		require.Equal(t, 2, result.ImageCount)
		require.Equal(t, ImageBillingSizeMixed, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize2K: 1, ImageBillingSize8K: 1}, result.ImageSizeBreakdown)
		require.True(t, result.ImageSizeByPixelArea)
	})

	t.Run("item-level size=auto does not shadow valid root size=8K", func(t *testing.T) {
		reqBody := []byte(`{"model":"gemini-nano-banana-3","prompt":"8k"}`)
		c, _ := geminiPassthroughTestContext(t, reqBody, "application/json")
		respJSON := `{"created":1,"size":"8K","data":[{"b64_json":"aGk=","size":"auto"}]}`

		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}},
		}
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)

		result, err := svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), reqBody, parsed, "gemini-nano-banana-3")
		require.NoError(t, err)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize8K, result.ImageSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize8K: 1}, result.ImageSizeBreakdown)
	})
}

func TestGeminiNB3_CollectGeminiSSEObserved_MultiChunkMediaVsFastPath(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("incremental multi-chunk media preserves thought+final images and terminal metadata without duplication", func(t *testing.T) {
		thoughtPNG := encodeNB3MinimalPNGHeader(1024, 1024, []byte("thought-draft"))
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("final-layer-1"))
		png2 := encodeNB3MinimalPNGHeader(4672, 3504, []byte("final-layer-2"))

		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, thoughtPNG),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png1),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png2),
			`data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","safetyRatings":[{"category":"HARM_CATEGORY_HATE_SPEECH","probability":"NEGLIGIBLE"}]}],"modelVersion":"gemini-nano-banana-3","usageMetadata":{"promptTokenCount":88,"candidatesTokenCount":3000}}`,
			"",
		}, "\n\n")

		collected, usage, stats, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)
		require.Equal(t, 4, stats.dataEvents)
		require.Equal(t, 88, usage.InputTokens)
		require.Equal(t, 3000, usage.OutputTokens)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)

		root := gjson.ParseBytes(aggregated)
		parts := root.Get("candidates.0.content.parts").Array()
		require.Len(t, parts, 3, "聚合 JSON 必须保留全部 3 张图（含 thought: true 草稿图），无重复")
		require.True(t, parts[0].Get("thought").Bool())
		require.Equal(t, thoughtPNG, parts[0].Get("inlineData.data").String())
		require.False(t, parts[1].Get("thought").Bool())
		require.Equal(t, png1, parts[1].Get("inlineData.data").String())
		require.False(t, parts[2].Get("thought").Bool())
		require.Equal(t, png2, parts[2].Get("inlineData.data").String())

		require.Equal(t, "STOP", root.Get("candidates.0.finishReason").String())
		require.Equal(t, "HARM_CATEGORY_HATE_SPEECH", root.Get("candidates.0.safetyRatings.0.category").String())
		require.Equal(t, "gemini-nano-banana-3", root.Get("modelVersion").String())
		require.Equal(t, int64(3000), root.Get("usageMetadata.candidatesTokenCount").Int())

		// 计费观测跳过 thought: true 草稿图，精确计 2 张并探测出 2K+4K 尺寸
		c, _ := newGeminiNativeTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, aggregated)
		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"2336x1752", "4672x3504"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("incremental multi-chunk media keeps thought text separate from normal text", func(t *testing.T) {
		thoughtPNG := encodeNB3MinimalPNGHeader(1024, 1024, []byte("thought-text-draft"))
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("thought-text-final-1"))
		png2 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("thought-text-final-2"))

		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Planning...","thought":true},{"thought":true,"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, thoughtPNG),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Layer 1"},{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png1),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":" and 2"},{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png2),
			`data: {"candidates":[{"content":{},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":500}}`,
			"",
		}, "\n\n")

		collected, _, _, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)

		parts := gjson.GetBytes(aggregated, "candidates.0.content.parts").Array()
		var thoughtTexts, normalTexts []string
		mediaCount := 0
		for _, p := range parts {
			if p.Get("inlineData").Exists() {
				mediaCount++
				continue
			}
			if p.Get("text").Exists() {
				if p.Get("thought").Bool() {
					thoughtTexts = append(thoughtTexts, p.Get("text").String())
				} else {
					normalTexts = append(normalTexts, p.Get("text").String())
				}
			}
		}
		require.Equal(t, []string{"Planning..."}, thoughtTexts, "thought 文本必须保留 thought: true")
		require.Equal(t, []string{"Layer 1 and 2"}, normalTexts, "thought 文本绝不能混入正文")
		require.Equal(t, 3, mediaCount)
		require.Equal(t, "STOP", gjson.GetBytes(aggregated, "candidates.0.finishReason").String())
	})

	t.Run("earlier media chunk followed by text-only chunk does not lose media", func(t *testing.T) {
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("early-media-late-text"))
		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png1),
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Here is your image."}]}}]}`,
			`data: {"candidates":[{"content":{},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":100}}`,
			"",
		}, "\n\n")

		collected, _, _, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)
		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)

		require.Equal(t, 1, countGeminiImageOutputs(aggregated))
		require.Contains(t, string(aggregated), "Here is your image.")
		require.Equal(t, "STOP", gjson.GetBytes(aggregated, "candidates.0.finishReason").String())
	})

	t.Run("cumulative multi-chunk media does not duplicate images", func(t *testing.T) {
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("cum-1"))
		png2 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("cum-2"))
		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png1),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}]}`, png1, png2),
			"data: [DONE]",
			"",
		}, "\n\n")

		collected, _, _, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)
		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)

		parts := gjson.GetBytes(aggregated, "candidates.0.content.parts").Array()
		require.Len(t, parts, 2)
		require.Equal(t, 2, countGeminiImageOutputs(aggregated))
	})

	t.Run("single chunk SSE (gemini-go shape) takes fast path with exact 2 PNGs and no duplication", func(t *testing.T) {
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("single-chunk-1"))
		png2 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("single-chunk-2"))
		payloadJSON := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":2580}}`,
			png1, png2,
		)
		sse := "data: " + payloadJSON + "\n\n"

		// 显式验证单分片媒体流上 geminiSSEMediaCollector.needsMerge() == false（确实走快速路径而非跨分片合并）
		var singleParsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(payloadJSON), &singleParsed))
		var probeCollector geminiSSEMediaCollector
		probeCollector.observeParts(extractGeminiParts(singleParsed))
		require.False(t, probeCollector.needsMerge(), "单分片媒体流必须走快速路径，不触发跨 chunk 合并")

		collected, usage, stats, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, stats.dataEvents)
		require.Equal(t, 2580, usage.OutputTokens)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)
		parts := gjson.GetBytes(aggregated, "candidates.0.content.parts").Array()
		require.Len(t, parts, 2)
		require.Equal(t, 2, countGeminiImageOutputs(aggregated))
	})

	t.Run("multi-chunk media adopts authoritative usageMetadata from last chunk even when base already had finishReason and intermediate usageMetadata", func(t *testing.T) {
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("usage-last-1"))
		png2 := encodeNB3MinimalPNGHeader(4672, 3504, []byte("usage-last-2"))
		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}]}`, png1),
			fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":1200,"totalTokenCount":1250}}`, png2),
			`data: {"candidates":[{"content":{"role":"model","parts":[]}}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":4800,"totalTokenCount":4850}}`,
			"",
		}, "\n\n")

		collected, usage, stats, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, stats.dataEvents)
		require.Equal(t, 50, usage.InputTokens)
		require.Equal(t, 4800, usage.OutputTokens)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)
		require.Equal(t, 2, countGeminiImageOutputs(aggregated))
		require.Equal(t, "STOP", gjson.GetBytes(aggregated, "candidates.0.finishReason").String())
		require.Equal(t, int64(50), gjson.GetBytes(aggregated, "usageMetadata.promptTokenCount").Int())
		require.Equal(t, int64(4800), gjson.GetBytes(aggregated, "usageMetadata.candidatesTokenCount").Int())
		require.Equal(t, int64(4850), gjson.GetBytes(aggregated, "usageMetadata.totalTokenCount").Int())
	})

	t.Run("OAuth wrapped incremental multi-chunk media unwraps and aggregates without duplication", func(t *testing.T) {
		png1 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("oauth-inc-1"))
		png2 := encodeNB3MinimalPNGHeader(4672, 3504, []byte("oauth-inc-2"))
		sse := strings.Join([]string{
			fmt.Sprintf(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}],"modelVersion":"gemini-nano-banana-3"}}`, png1),
			fmt.Sprintf(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}}],"modelVersion":"gemini-nano-banana-3"}}`, png2),
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":4000}}}`,
			"",
		}, "\n\n")

		collected, usage, stats, err := collectGeminiSSEObserved(nil, strings.NewReader(sse), true, nil)
		require.NoError(t, err)
		require.Equal(t, 3, stats.dataEvents)
		require.Equal(t, 4000, usage.OutputTokens)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)
		require.Equal(t, 2, countGeminiImageOutputs(aggregated))
		require.Equal(t, "STOP", gjson.GetBytes(aggregated, "candidates.0.finishReason").String())
		require.Equal(t, "gemini-nano-banana-3", gjson.GetBytes(aggregated, "modelVersion").String())
	})

	t.Run("text-only SSE with terminal PROHIBITED_CONTENT keeps exact upstream fast path behavior", func(t *testing.T) {
		var observed []string
		collected, usage, stats, err := collectGeminiSSEObserved(nil, strings.NewReader(geminiSignalTestProhibitedSSE), false, func(raw []byte) {
			observed = append(observed, string(raw))
		})
		require.NoError(t, err)
		require.Len(t, observed, 3)
		require.Equal(t, 3, stats.dataEvents)
		require.Equal(t, 21775, usage.InputTokens)

		aggregated, err := json.Marshal(collected)
		require.NoError(t, err)
		require.NotContains(t, string(aggregated), "PROHIBITED_CONTENT")
		require.Contains(t, string(aggregated), "hello world")
	})
}

func measureAllocBytesPerCall(runs int, fn func()) uint64 {
	// 先预热一次，排除 sync.Once / logger 初始化等一次性分配。
	fn()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	if after.TotalAlloc <= before.TotalAlloc {
		return 0
	}
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

func assertStringsDetachedFromBytes(t *testing.T, body []byte, vals []string) {
	t.Helper()
	if len(body) == 0 {
		return
	}
	base := uintptr(unsafe.Pointer(unsafe.SliceData(body)))
	end := base + uintptr(len(body))
	for i, s := range vals {
		if len(s) == 0 {
			continue
		}
		ptr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		require.Falsef(
			t,
			ptr >= base && ptr < end,
			"returned string[%d]=%q points inside body backing array [%#x, %#x)",
			i, s, base, end,
		)
	}
}

func TestGeminiNB3_URLReturnZeroCopyLengthEquivalence(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 构造含 '/' 的真实 JPEG base64（jsonQuoteWithEscapedSlashes 会生成 '\/' 转义、
	// \u002f 形态用 unicode 转义 '/'）与不含 '/' 的纯字母 base64，
	// 在 limit-1 / limit / limit+1 边界上分别与原 len(String()) 判定严格等价。
	plainB64 := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("ABC", 40)))
	require.NotContains(t, plainB64, "/")

	// 含 '/' 的有效 JPEG base64（JPEG SOI 0xFF 0xD8 0xFF -> "/9j/"，天然含 '/'）
	slashB64 := encodeNB3RealJPEG(t, 16, 16, color.NRGBA{R: 0xee, G: 0x11, B: 0x22, A: 0xff})
	require.Contains(t, slashB64, "/")

	plainBody := []byte(fmt.Sprintf(`{"created":1,"data":[{"b64_json":%q}]}`, plainB64))
	escapedBody := []byte(fmt.Sprintf(`{"created":1,"data":[{"b64_json":%s}]}`, jsonQuoteWithEscapedSlashes(slashB64)))
	unicodeEscapedLiteral := `"` + strings.ReplaceAll(slashB64, "/", `\u002f`) + `"`
	unicodeEscapedBody := []byte(fmt.Sprintf(`{"created":1,"data":[{"b64_json":%s}]}`, unicodeEscapedLiteral))

	// 确认 escapedBody / unicodeEscapedBody 确实包含转义，使 len(Raw)-2 > len(String())
	escapedRes := gjson.GetBytes(escapedBody, "data.0.b64_json")
	require.Contains(t, escapedRes.Raw, `\/`)
	require.Greater(t, len(escapedRes.Raw)-2, len(escapedRes.String()))
	unicodeRes := gjson.GetBytes(unicodeEscapedBody, "data.0.b64_json")
	require.Contains(t, unicodeRes.Raw, `\u002f`)
	require.Greater(t, len(unicodeRes.Raw)-2, len(unicodeRes.String()))

	for _, tc := range []struct {
		name      string
		body      []byte
		actualLen int64
	}{
		{name: "plain base64", body: plainBody, actualLen: int64(len(plainB64))},
		{name: "escaped slash base64", body: escapedBody, actualLen: int64(len(slashB64))},
		{name: "unicode escaped slash base64", body: unicodeEscapedBody, actualLen: int64(len(slashB64))},
	} {
		for _, delta := range []int64{-1, 0, 1} {
			limit := tc.actualLen + delta
			wantSkipped := tc.actualLen > limit
			t.Run(fmt.Sprintf("%s_limit_delta_%+d", tc.name, delta), func(t *testing.T) {
				storage := &nb3MemoryImageStorage{}
				uploader := NewImageResultUploader(storage, "eq", limit, nil)
				svc := &OpenAIGatewayService{}
				svc.SetImageStorageResolver(func() (*ImageResultUploader, bool) {
					return uploader, true
				})
				c := imageURLReturnContext(t, PlatformGemini, true)

				got := svc.rewriteOpenAIImagesToStorageURL(context.Background(), c, &OpenAIImagesRequest{ResponseFormat: "url"}, tc.body)
				if wantSkipped {
					require.Equal(t, string(tc.body), string(got), "actualLen=%d > limit=%d must skip rewrite", tc.actualLen, limit)
					require.Empty(t, storage.savedKeys)
				} else {
					require.NotEqual(t, string(tc.body), string(got), "actualLen=%d <= limit=%d must rewrite to url", tc.actualLen, limit)
					require.Len(t, storage.savedKeys, 1)
					require.True(t, gjson.GetBytes(got, "data.0.url").Exists())
					require.False(t, gjson.GetBytes(got, "data.0.b64_json").Exists())
				}
			})
		}
	}

	// 直接验证 openAIImageB64JSONLength 在各类 JSON 形态（含代理对、转义键、重复键、嵌套、非字符串、非法转义）下与 len(gjson.Get(...).String()) 恒等
	t.Run("exact equivalence with gjson across all JSON value and escape shapes", func(t *testing.T) {
		samples := []string{
			`{"b64_json":""}`,
			`{"b64_json":"QUJD"}`,
			`{"b64_json":"a\/b\/c"}`,
			`{"b64_json":"a\u002fb\u002fc"}`,
			`{"b64_json":"a/b"}`,
			`{"b64_json":"line1\nline2\t\"quote\"\\slash\/\b\f\r"}`,
			`{"b64_json":"emoji:\uD83D\uDE00end"}`,
			`{"b64_json":"unpaired_hi:\uD83Dtail"}`,
			`{"b64_json":"unpaired_lo:\uDE00tail"}`,
			`{"b64_json":"bad_pair:\uD83D\u0041tail"}`,
			`{"b64_json":"中文\/图\u4e2d"}`,
			`{"b64_json":"ends_with_bs\\"}`,
			`{"b64\u005fjson":"escaped_key_val\/ok"}`,
			`{"meta":{"b64_json":"nested_ignored"},"arr":[{"b64_json":"arr_ignored"}],"prompt":"} ] \"b64_json\":\"fake\" { [","b64_json":"real\/val"}`,
			`{"b64_json":"first","b64_json":"second_much_longer"}`,
			`{"b64_json":null,"b64_json":"second_after_null"}`,
			`{"b64_json":null}`,
			`{"b64_json":true}`,
			`{"b64_json":false}`,
			`{"b64_json":12345}`,
			`{"b64_json":-42}`,
			`{"b64_json":-0}`,
			`{"b64_json":1.50}`,
			`{"b64_json":1e5}`,
			`{"b64_json":0.0}`,
			`{"b64_json":{"a":1,"b":"x"}}`,
			`{"b64_json":[1,2,3]}`,
			`{}`,
			`{"other":"value"}`,
			`{"b64_json":"bad\xescape"}`,
			`{"b64_json":"trunc\u12"}`,
			`{"b64_json":"badhex\uzzzz"}`,
		}
		for _, sampleJSON := range samples {
			want := int64(len(gjson.Get(sampleJSON, "b64_json").String()))
			got := openAIImageB64JSONLength(sampleJSON)
			require.Equalf(t, want, got, "sample=%s", sampleJSON)
		}
		// 非对象条目恒返回 0
		for _, nonObj := range []string{`123`, `"abc"`, `null`, `true`, `["x"]`, ``} {
			require.Equal(t, int64(0), openAIImageB64JSONLength(nonObj), "nonObj=%s", nonObj)
		}
	})

	// 真实大包内存分配测试：4 MiB 未转义与 \/ 转义 payload，验证跳过改写路径单次分配严格 < 64 KiB（彻底消除 2×4 MiB 整数组拷贝与 4 MiB unescape 拷贝）
	t.Run("4MiB payload zero-copy precheck allocates strictly less than 64 KiB", func(t *testing.T) {
		const rawBytes = 3 * 1024 * 1024 // base64 后约 4 MiB
		plain4MiB := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'A'}, rawBytes))
		require.GreaterOrEqual(t, len(plain4MiB), 4*1024*1024)
		require.NotContains(t, plain4MiB, "/")

		// 0xFF 0xFE 0xFF -> "//7/"，4 MiB 中含约 300 万个 '/'，转义后含大量 '\/'
		slash4MiB := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff, 0xfe, 0xff}, rawBytes/3))
		require.GreaterOrEqual(t, len(slash4MiB), 4*1024*1024)
		require.Contains(t, slash4MiB, "/")

		plainItem := fmt.Sprintf(`{"b64_json":"%s"}`, plain4MiB)
		escapedItem := fmt.Sprintf(`{"b64_json":%s}`, jsonQuoteWithEscapedSlashes(slash4MiB))
		require.Greater(t, len(escapedItem), len(slash4MiB)+100_000, "escaped payload must contain extensive \\/ escapes")

		// 1. 直接验证 openAIImageB64JSONLength 严格 0 次堆分配，且对 \/ 转义串返回精确反转义长度（不虚高）
		require.Equal(t, int64(len(plain4MiB)), openAIImageB64JSONLength(plainItem))
		require.Equal(t, int64(len(slash4MiB)), openAIImageB64JSONLength(escapedItem))
		require.Equal(t, float64(0), testing.AllocsPerRun(5, func() {
			if n := openAIImageB64JSONLength(plainItem); n != int64(len(plain4MiB)) {
				t.Fatalf("unexpected plain length: %d", n)
			}
		}), "openAIImageB64JSONLength on 4 MiB unescaped payload must do 0 allocs")
		require.Equal(t, float64(0), testing.AllocsPerRun(5, func() {
			if n := openAIImageB64JSONLength(escapedItem); n != int64(len(slash4MiB)) {
				t.Fatalf("unexpected escaped length: %d", n)
			}
		}), "openAIImageB64JSONLength on 4 MiB \\/-escaped payload must do 0 allocs")

		// 2. 端到端验证 rewriteOpenAIImagesToStorageURL 超限跳过路径单次分配 < 64 KiB
		plainBody4MiB := []byte(`{"created":1,"data":[` + plainItem + `]}`)
		escapedBody4MiB := []byte(`{"created":1,"data":[` + escapedItem + `]}`)

		const maxAllowedBytes uint64 = 64 * 1024
		for _, tc := range []struct {
			name      string
			body      []byte
			actualLen int64
		}{
			{name: "4MiB unescaped", body: plainBody4MiB, actualLen: int64(len(plain4MiB))},
			{name: "4MiB escaped slashes", body: escapedBody4MiB, actualLen: int64(len(slash4MiB))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				storage := &nb3MemoryImageStorage{}
				// limit = actualLen - 1，触发超限跳过改写
				uploader := NewImageResultUploader(storage, "alloc", tc.actualLen-1, nil)
				svc := &OpenAIGatewayService{}
				svc.SetImageStorageResolver(func() (*ImageResultUploader, bool) {
					return uploader, true
				})
				c := imageURLReturnContext(t, PlatformGemini, true)
				req := &OpenAIImagesRequest{ResponseFormat: "url"}

				allocPerCall := measureAllocBytesPerCall(5, func() {
					got := svc.rewriteOpenAIImagesToStorageURL(context.Background(), c, req, tc.body)
					if len(got) != len(tc.body) {
						t.Fatalf("expected skipped body len=%d, got %d", len(tc.body), len(got))
					}
				})
				t.Logf("%s: alloc=%d B/call (limit < %d B)", tc.name, allocPerCall, maxAllowedBytes)
				require.Empty(t, storage.savedKeys)
				require.Lessf(
					t,
					allocPerCall,
					maxAllowedBytes,
					"%s rewriteOpenAIImagesToStorageURL over-limit skip allocated %d bytes/call (must be < %d)",
					tc.name, allocPerCall, maxAllowedBytes,
				)
			})
		}
	})

	// 源码锚定：确认 openai_images_url_return.go 不再调用 gjson.GetBytes(body, "data") 或 item.Get("b64_json")
	src, err := os.ReadFile("openai_images_url_return.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "unsafe.String(unsafe.SliceData(body), len(body))")
	require.Contains(t, string(src), "runtime.KeepAlive(body)")
	require.Contains(t, string(src), "openAIImageB64JSONLength(item.Raw)")
	require.NotContains(t, string(src), `gjson.GetBytes(body, "data")`)
	require.NotContains(t, string(src), `item.Get("b64_json")`)
}

func TestGeminiNB3_CollectGeminiImagesPassthroughOutputSizes_ZeroCopyAndDetached(t *testing.T) {
	// 1. 4 MiB PNG（未转义与 \/ 转义）实测堆分配 < 128 KiB 且返回字符串完全脱离 body 底层数组
	t.Run("4MiB PNG unescaped and escaped slashes allocate strictly less than 128 KiB and detach", func(t *testing.T) {
		const rawPad = 3 * 1024 * 1024
		pngUnescaped := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{'A'}, rawPad))
		require.GreaterOrEqual(t, len(pngUnescaped), 4*1024*1024)

		// 0xFF 填充使 PNG IHDR 之后紧跟着大量 '/'，覆盖前 16 KiB 与整份 4 MiB 的 \/ 转义
		pngWithSlashes := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{0xff}, rawPad))
		require.GreaterOrEqual(t, len(pngWithSlashes), 4*1024*1024)
		require.Contains(t, pngWithSlashes[:1024], "/")

		unescapedBody := []byte(fmt.Sprintf(`{"created":1,"size":"8K","data":[{"b64_json":"%s"}]}`, pngUnescaped))
		escapedLiteral := jsonQuoteWithEscapedSlashes(pngWithSlashes)
		require.Contains(t, escapedLiteral[:1024], `\/`)
		escapedBody := []byte(fmt.Sprintf(`{"created":1,"size":"8K","data":[{"b64_json":%s}]}`, escapedLiteral))

		const maxAllowedBytes uint64 = 128 * 1024
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{name: "4MiB unescaped PNG", body: unescapedBody},
			{name: "4MiB escaped-slash PNG", body: escapedBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var got []string
				allocPerCall := measureAllocBytesPerCall(5, func() {
					got = collectGeminiImagesPassthroughOutputSizes(tc.body)
				})
				t.Logf("%s: alloc=%d B/call (limit < %d B)", tc.name, allocPerCall, maxAllowedBytes)
				require.Equal(t, []string{"8192x8192"}, got)
				assertStringsDetachedFromBytes(t, tc.body, got)
				require.Lessf(
					t,
					allocPerCall,
					maxAllowedBytes,
					"%s collectGeminiImagesPassthroughOutputSizes allocated %d bytes/call (must be < %d)",
					tc.name, allocPerCall, maxAllowedBytes,
				)
			})
		}
	})

	// 2. data[i].size（含转义）与根 size（位于 4 MiB data 之后）回落路径同样脱离 body 且低分配
	t.Run("item size and root size fallback paths detach from body without copying data array", func(t *testing.T) {
		itemSizeBody := []byte(`{"created":1,"size":"4K","data":[{"b64_json":"aGk=","size":"2K"},{"url":"https://img.test/8k.png","size":"8\u004b"}]}`)
		gotItem := collectGeminiImagesPassthroughOutputSizes(itemSizeBody)
		require.Equal(t, []string{"2K", "8K"}, gotItem)
		assertStringsDetachedFromBytes(t, itemSizeBody, gotItem)

		// 构造含 4 MiB 有效 PNG + 1 条 URL 项且根 size 放在 data 之后的响应，
		// 验证 loadRootSize() 跳过 4 MiB data 数组而不拷贝整数组（单次分配 < 128 KiB）且返回切片全部脱离 body。
		png4MiB := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{'A'}, 3*1024*1024))
		rootFallbackBody := []byte(fmt.Sprintf(
			`{"created":1,"data":[{"b64_json":"%s"},{"url":"https://img.test/fallback.png"}],"size":"8K"}`,
			png4MiB,
		))
		var gotRoot []string
		allocPerCall := measureAllocBytesPerCall(5, func() {
			gotRoot = collectGeminiImagesPassthroughOutputSizes(rootFallbackBody)
		})
		t.Logf("root size fallback after 4MiB data: alloc=%d B/call (limit < 131072 B)", allocPerCall)
		require.Equal(t, []string{"8192x8192", "8K"}, gotRoot)
		assertStringsDetachedFromBytes(t, rootFallbackBody, gotRoot)
		require.Less(t, allocPerCall, uint64(128*1024), "root size fallback after 4 MiB data must not copy data array")
	})

	// 3. !data.IsArray() 回落分支同样必须将每个返回元素 strings.Clone，既不指向 body 也不 pin 住大 string(body)
	t.Run("non-array fallback clones every returned element and does not pin large body string", func(t *testing.T) {
		smallBody := []byte(`{"output":[{"type":"image_generation_call","id":"call_1","result":"QUJD","size":"4K"}]}`)
		gotSmall := collectGeminiImagesPassthroughOutputSizes(smallBody)
		require.Equal(t, []string{"4K"}, gotSmall)
		assertStringsDetachedFromBytes(t, smallBody, gotSmall)

		// 构造 8 MiB Responses 形态负载，验证保留返回切片期间不会把 8 MiB string(body) 滞留在堆上
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		retained := func() []string {
			bigBody := []byte(fmt.Sprintf(
				`{"output":[{"type":"image_generation_call","id":"call_big","result":"%s","size":"4K"}]}`,
				strings.Repeat("A", 8*1024*1024),
			))
			out := collectGeminiImagesPassthroughOutputSizes(bigBody)
			assertStringsDetachedFromBytes(t, bigBody, out)
			return out
		}()

		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		require.Equal(t, []string{"4K"}, retained)
		runtime.KeepAlive(retained)

		var retainedDelta uint64
		if after.HeapAlloc > before.HeapAlloc {
			retainedDelta = after.HeapAlloc - before.HeapAlloc
		}
		require.Lessf(
			t,
			retainedDelta,
			uint64(4*1024*1024),
			"non-array fallback retained %d bytes on heap after GC; strings.Clone must detach from 8 MiB string(body)",
			retainedDelta,
		)
	})

	// 4. 源码锚定：确认 gemini_images_passthrough_fork.go 使用零拷贝视图且不再调用 gjson.GetBytes(body, "data") / item.Get("b64_json") / extractOpenAIUsageFromJSONBytes
	src, err := os.ReadFile("gemini_images_passthrough_fork.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "unsafe.String(unsafe.SliceData(body), len(body))")
	require.Contains(t, string(src), "runtime.KeepAlive(body)")
	require.Contains(t, string(src), "extractGeminiImagesPassthroughUsageAndCount(body)")
	require.NotContains(t, string(src), `gjson.GetBytes(body, "data")`)
	require.NotContains(t, string(src), `item.Get("b64_json")`)
	require.NotContains(t, string(src), "extractOpenAIUsageFromJSONBytes(")
}

type nb3DiscardResponseWriter struct {
	header http.Header
	code   int
}

func (w *nb3DiscardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *nb3DiscardResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(p), nil
}

func (w *nb3DiscardResponseWriter) WriteHeader(statusCode int) {
	w.code = statusCode
}

func TestGeminiNB3_ExtractGeminiImagesPassthroughUsageAndCount_EquivalenceAndZeroCopy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("exact equivalence with extractOpenAIUsageFromJSONBytes and the pre-merge /v1/images counter", func(t *testing.T) {
		pngSmall := encodeNB3MinimalPNGHeader(1024, 1024, []byte("eq-small"))
		samples := []struct {
			name string
			body string
		}{
			{
				name: "root usage with quality and b64_json",
				body: fmt.Sprintf(`{"created":1,"quality":"high","data":[{"b64_json":"%s"}],"usage":{"input_tokens":12,"output_tokens":34,"input_tokens_details":{"cached_tokens":5},"output_tokens_details":{"image_tokens":20}}}`, pngSmall),
			},
			{
				name: "root usage with tool_usage.image_gen and url",
				body: `{"created":1,"data":[{"url":"https://img.test/a.png"},{"b64_json":"  \t\n "}],"usage":{"input_tokens":10,"output_tokens":0},"tool_usage":{"image_gen":{"input_tokens":3,"output_tokens":50,"quality":"medium"}}}`,
			},
			{
				name: "response.usage with quality fallback",
				body: `{"response":{"quality":"low","usage":{"prompt_tokens":7,"completion_tokens":11}},"data":[{"url":"https://img.test/1.png"},{"b64_json":"aGk="}]}`,
			},
			{
				name: "data object usage and data.response.usage",
				body: `{"data":{"usage":{"input_tokens":4,"output_tokens":9}}}`,
			},
			{
				name: "data.response.usage fallback",
				body: `{"data":{"response":{"usage":{"input_tokens":6,"output_tokens":8}}}}`,
			},
			{
				name: "data item with image_url only is not counted (matches upstream addDataArray)",
				body: `{"data":[{"image_url":"https://img.test/only-image-url.png"},{"b64_json":""},{"url":""}]}`,
			},
			{
				name: "data items with non-string primitives, null, object, escaped key",
				body: `{"data":[{"url":true},{"b64_json":123},{"url":null,"b64_json":null},{"url":{"nested":1}},{"b64_json":"a\/b"}]}`,
			},
			{
				name: "hybrid data array and output array takes max",
				body: `{"data":[{"b64_json":"QUJD"}],"output":[{"type":"image_generation_call","id":"c1","result":"QUJD"},{"type":"image_generation_call","id":"c2","result":"REVG"}]}`,
			},
			{
				name: "hybrid data array and output array with statuses and partial_images echo",
				body: `{"data":[{"b64_json":"QUJD"}],"output":[{"type":"image_generation_call","id":"c1","status":"in_progress","result":"QUJD"},{"type":"image_generation_call","id":"c2","status":"generating","result":"REVG"},{"type":"image_generation_call","id":"c3","partial_images":2,"result":"R0hJ"}]}`,
			},
			{
				name: "non-array output fallback",
				body: `{"output":[{"type":"image_generation_call","id":"c1","result":"QUJD","quality":"high"}],"usage":{"input_tokens":9,"output_tokens":15}}`,
			},
			{
				name: "empty and invalid JSON",
				body: `not-json`,
			},
			{
				name: "empty body",
				body: ``,
			},
		}

		for _, tc := range samples {
			t.Run(tc.name, func(t *testing.T) {
				body := []byte(tc.body)
				wantUsage, wantOK := extractOpenAIUsageFromJSONBytes(body)
				wantCount := openAIImagesOutputsFromJSONBytes(body).Count()

				gotUsage, gotCount := extractGeminiImagesPassthroughUsageAndCount(body)
				require.Equal(t, wantCount, gotCount)
				if !wantOK {
					require.Nil(t, gotUsage)
				} else {
					require.NotNil(t, gotUsage)
					require.Equal(t, wantUsage, *gotUsage)
					if gotUsage.Quality != "" {
						assertStringsDetachedFromBytes(t, body, []string{gotUsage.Quality})
					}
				}
			})
		}
	})

	t.Run("4MiB unescaped and escaped-slash PNG allocate strictly less than 64 KiB and detach Quality", func(t *testing.T) {
		const rawPad = 3 * 1024 * 1024
		pngUnescaped := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{'A'}, rawPad))
		pngWithSlashes := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{0xff}, rawPad))
		escapedLiteral := jsonQuoteWithEscapedSlashes(pngWithSlashes)
		require.Contains(t, escapedLiteral[:1024], `\/`)

		unescapedBody := []byte(fmt.Sprintf(
			`{"created":1,"data":[{"b64_json":"%s"}],"quality":"high","usage":{"input_tokens":100,"output_tokens":2000}}`,
			pngUnescaped,
		))
		escapedBody := []byte(fmt.Sprintf(
			`{"created":1,"data":[{"b64_json":%s}],"quality":"high","usage":{"input_tokens":100,"output_tokens":2000}}`,
			escapedLiteral,
		))

		const maxAllowedBytes uint64 = 64 * 1024
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{name: "4MiB unescaped PNG", body: unescapedBody},
			{name: "4MiB escaped-slash PNG", body: escapedBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotUsage *OpenAIUsage
				var gotCount int
				allocPerCall := measureAllocBytesPerCall(5, func() {
					gotUsage, gotCount = extractGeminiImagesPassthroughUsageAndCount(tc.body)
				})
				t.Logf("%s extractGeminiImagesPassthroughUsageAndCount: alloc=%d B/call (limit < %d B)", tc.name, allocPerCall, maxAllowedBytes)
				require.Equal(t, 1, gotCount)
				require.NotNil(t, gotUsage)
				require.Equal(t, 100, gotUsage.InputTokens)
				require.Equal(t, 2000, gotUsage.OutputTokens)
				require.Equal(t, "high", gotUsage.Quality)
				assertStringsDetachedFromBytes(t, tc.body, []string{gotUsage.Quality})
				require.Lessf(t, allocPerCall, maxAllowedBytes, "%s allocated %d B/call (limit < %d)", tc.name, allocPerCall, maxAllowedBytes)

				// 验证 handleGeminiImagesNonStreamingResponse 整体额外开销（排除 ReadUpstreamResponseBody 本身）远小于 4 MiB
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				parsed := &OpenAIImagesRequest{Model: "gemini-nano-banana-3", Size: "8K"}
				readOnlyAlloc := measureAllocBytesPerCall(3, func() {
					resp := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(tc.body)),
					}
					_, err := ReadUpstreamResponseBody(resp.Body, svc.cfg, nil, nil)
					if err != nil {
						t.Fatalf("unexpected read err: %v", err)
					}
				})
				var respUsage OpenAIUsage
				var respCount int
				var respSizes []string
				handlerAlloc := measureAllocBytesPerCall(3, func() {
					c, _ := gin.CreateTestContext(&nb3DiscardResponseWriter{})
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
					resp := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(tc.body)),
					}
					var err error
					respUsage, respCount, respSizes, err = svc.handleGeminiImagesNonStreamingResponse(
						context.Background(), resp, c, geminiPassthroughAccount(), parsed,
					)
					if err != nil {
						t.Fatalf("unexpected handler err: %v", err)
					}
				})
				require.Equal(t, 1, respCount)
				require.Equal(t, 2000, respUsage.OutputTokens)
				require.Equal(t, "high", respUsage.Quality)
				require.Equal(t, []string{"8192x8192"}, respSizes)
				var extraOverhead uint64
				if handlerAlloc > readOnlyAlloc {
					extraOverhead = handlerAlloc - readOnlyAlloc
				}
				t.Logf("%s handleGeminiImagesNonStreamingResponse extra overhead over ReadUpstreamResponseBody: %d B/call", tc.name, extraOverhead)
				require.Lessf(t, extraOverhead, uint64(512*1024), "%s extra overhead=%d B indicates unexpected full-body copy", tc.name, extraOverhead)
			})
		}
	})
}

func TestGeminiNB3_ForwardNative_AntigravityAPIKeyIsolated(t *testing.T) {
	gin.SetMode(gin.TestMode)

	require.True(t, isGeminiNative8KBillingAccount(nil))
	require.True(t, isGeminiNative8KBillingAccount(&Account{Platform: ""}))
	require.True(t, isGeminiNative8KBillingAccount(&Account{Platform: PlatformGemini}))
	require.False(t, isGeminiNative8KBillingAccount(&Account{Platform: PlatformAntigravity}))
	require.False(t, isGeminiNative8KBillingAccount(&Account{Platform: PlatformOpenAI}))

	antigravityAccount := &Account{
		ID:       8801,
		Name:     "ag-apikey",
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "ag-secret",
			"base_url": "https://ag.example.com",
		},
	}

	t.Run("Antigravity API Key with imageSize=8K and 256x256 PNG follows upstream input tier and skips pixel-area billing", func(t *testing.T) {
		png256 := encodeNB3MinimalPNGHeader(256, 256, []byte("ag-small"))
		respBody := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100}}`,
			png256,
		)
		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, rec := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, antigravityAccount, "gemini-3-pro-image", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, ImageBillingSize8K, result.ImageSize, "Antigravity 沿用上游 normalizeOpenAIImageSizeTier（v0.2.31 起认 8K），不走像素面积口径")
		require.Equal(t, "8K", result.ImageInputSize)
		require.False(t, result.ImageSizeByPixelArea)
		require.Nil(t, result.ImageOutputSizes)
		require.Empty(t, result.ImageOutputSize)
		require.Nil(t, result.ImageSizeBreakdown)
		require.Empty(t, result.ImageSizeSource)
	})

	t.Run("Antigravity API Key with mixed 2K+4K PNGs does not trigger Gemini mixed breakdown", func(t *testing.T) {
		png2K := encodeNB3MinimalPNGHeader(2336, 1752, []byte("ag-2k"))
		png4K := encodeNB3MinimalPNGHeader(4672, 3504, []byte("ag-4k"))
		respBody := fmt.Sprintf(
			`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}]}`,
			png2K, png4K,
		)
		svc := nb3ForwardNativeService(nil, "application/json", strings.NewReader(respBody))
		c, _ := newGeminiNativeTestContext(t)
		reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"imageConfig":{"imageSize":"4K"}}}`)

		result, err := svc.ForwardNative(context.Background(), c, antigravityAccount, "gemini-3-pro-image", "generateContent", false, reqBody)
		require.NoError(t, err)
		require.Equal(t, 2, result.ImageCount)
		require.Equal(t, ImageBillingSize4K, result.ImageSize)
		require.False(t, result.ImageSizeByPixelArea)
		require.Nil(t, result.ImageOutputSizes)
		require.Nil(t, result.ImageSizeBreakdown)
	})
}

func TestGeminiNB3_ResponseSignal_ZeroCopyAndDetached(t *testing.T) {
	t.Run("4MiB normal STOP payloads allocate strictly less than 64 KiB across signal and empty checks", func(t *testing.T) {
		const rawPad = 3 * 1024 * 1024
		pngUnescaped := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{'A'}, rawPad))
		pngWithSlashes := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{0xff}, rawPad))
		escapedLiteral := jsonQuoteWithEscapedSlashes(pngWithSlashes)
		require.Contains(t, escapedLiteral[:1024], `\/`)

		rawObj := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]},"finishReason":"STOP"}]}`, pngUnescaped)
		escapedObj := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%s}}]},"finishReason":"STOP"}]}`, escapedLiteral)
		wrappedObj := fmt.Sprintf(`{"response":%s}`, escapedObj)
		arrayObj := fmt.Sprintf(`[%s]`, escapedObj)

		const maxAllowedBytes uint64 = 64 * 1024
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{name: "4MiB unescaped STOP", body: []byte(rawObj)},
			{name: "4MiB escaped-slash STOP", body: []byte(escapedObj)},
			{name: "4MiB Code Assist wrapped STOP", body: []byte(wrappedObj)},
			{name: "4MiB JSON array STOP", body: []byte(arrayObj)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sigAlloc := measureAllocBytesPerCall(5, func() {
					if sig, ok := detectGeminiResponseSignalInBody(tc.body); ok {
						t.Fatalf("unexpected signal: %+v", sig)
					}
				})
				emptyAlloc := measureAllocBytesPerCall(5, func() {
					if isGeminiEmptyResponseBody(tc.body) {
						t.Fatalf("unexpected empty response")
					}
				})
				t.Logf("%s: detectSignal=%d B/call, isEmpty=%d B/call (limit < %d B)", tc.name, sigAlloc, emptyAlloc, maxAllowedBytes)
				require.Less(t, sigAlloc, maxAllowedBytes)
				require.Less(t, emptyAlloc, maxAllowedBytes)
			})
		}

		// 直接验证 geminiPrimaryCandidate 在 4 MiB string 上 0 分配
		require.Equal(t, float64(0), testing.AllocsPerRun(5, func() {
			cand := geminiPrimaryCandidate(escapedObj)
			if cand.Get("finishReason").String() != "STOP" {
				t.Fatalf("expected STOP")
			}
		}))
	})

	t.Run("all signal kinds return exact values with strings detached from payload buffer", func(t *testing.T) {
		longPad := strings.Repeat("Z", 4096)

		// 1. Error envelope (> 2048 B to exercise truncateString + strings.Clone detachment)
		errBody := []byte(fmt.Sprintf(`{"error":{"code":503,"status":"UNAVAILABLE","message":"upstream overloaded"},"extra":"%s"}`, longPad))
		sig, ok := detectGeminiResponseSignalInBody(errBody)
		require.True(t, ok)
		require.Equal(t, geminiSignalError, sig.Kind)
		require.Equal(t, "UNAVAILABLE", sig.Reason)
		require.Equal(t, "upstream overloaded", sig.Message)
		require.Equal(t, http.StatusServiceUnavailable, sig.Status)
		require.NotEmpty(t, sig.Detail)
		require.LessOrEqual(t, len(sig.Detail), 2048+len("...(truncated)"))
		assertStringsDetachedFromBytes(t, errBody, []string{sig.Reason, sig.Message, sig.Detail})

		// 2. Code Assist wrapped error inside JSON array
		wrappedArr := []byte(`[{"candidates":[{"finishReason":"SAFETY"}]},{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota hit"}}}]`)
		sigArr, ok := detectGeminiResponseSignalInBody(wrappedArr)
		require.True(t, ok)
		require.Equal(t, geminiSignalError, sigArr.Kind)
		require.Equal(t, "RESOURCE_EXHAUSTED", sigArr.Reason)
		require.Equal(t, "quota hit", sigArr.Message)
		require.Equal(t, http.StatusTooManyRequests, sigArr.Status)
		assertStringsDetachedFromBytes(t, wrappedArr, []string{sigArr.Reason, sigArr.Message, sigArr.Detail})

		// 3. promptFeedback.blockReason (already uppercase -> verifies strings.Clone even when strings.ToUpper is no-op)
		blockBody := []byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`)
		sigBlock, ok := detectGeminiResponseSignal(blockBody)
		require.True(t, ok)
		require.Equal(t, geminiSignalPromptBlocked, sigBlock.Kind)
		require.Equal(t, "SAFETY", sigBlock.Reason)
		require.Equal(t, http.StatusBadRequest, sigBlock.Status)
		assertStringsDetachedFromBytes(t, blockBody, []string{sigBlock.Reason, sigBlock.Message})

		// 4. Content filter finishReason with custom finishMessage
		filterBody := []byte(`{"candidates":[{"index":0,"finishReason":"PROHIBITED_CONTENT","finishMessage":"blocked by policy"}]}`)
		sigFilter, ok := detectGeminiResponseSignal(filterBody)
		require.True(t, ok)
		require.Equal(t, geminiSignalContentFilter, sigFilter.Kind)
		require.Equal(t, "PROHIBITED_CONTENT", sigFilter.Reason)
		require.Contains(t, sigFilter.Message, "blocked by policy")
		require.Equal(t, http.StatusBadRequest, sigFilter.Status)
		assertStringsDetachedFromBytes(t, filterBody, []string{sigFilter.Reason, sigFilter.Message})

		// 5. Empty vs non-empty checks
		require.True(t, isGeminiEmptyResponseBody(nil))
		require.True(t, isGeminiEmptyResponseBody([]byte(`{}`)))
		require.True(t, isGeminiEmptyResponseBody([]byte(`{"candidates":[]}`)))
		require.True(t, isGeminiEmptyResponseBody([]byte(`{"response":{"candidates":[]}}`)))
		require.True(t, isGeminiEmptyResponseBody([]byte(`[{"candidates":[]},{}]`)))
		require.False(t, isGeminiEmptyResponseBody([]byte(`{"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`)))
		require.False(t, isGeminiEmptyResponseBody([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)))
	})

	// 源码锚定：确认 gemini_response_signal.go 全面零拷贝且脱离字符串
	src, err := os.ReadFile("gemini_response_signal.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "unsafe.String(unsafe.SliceData(")
	require.Contains(t, string(src), "runtime.KeepAlive(")
	require.Contains(t, string(src), "strings.Clone(")
	require.NotContains(t, string(src), "gjson.GetBytes(")
	require.NotContains(t, string(src), "gjson.ParseBytes(")
	require.NotContains(t, string(src), "[]byte(inner.Raw)")
	require.NotContains(t, string(src), "[]byte(item.Raw)")
	require.NotContains(t, string(src), "len(candidates.Array())")
}

func TestGeminiNB3_GroupServiceCreate_ImageCountBillingErrorMentionsGemini(t *testing.T) {
	svc := NewGroupService(nil, nil)
	_, err := svc.Create(context.Background(), CreateGroupRequest{
		Name:              "anth-group",
		ImageCountBilling: true,
	})
	require.Error(t, err)
	require.Equal(t, "image_count_billing is only supported for composite, openai, or gemini groups with image generation enabled", err.Error())
}

func TestGeminiNB3_Task5ForkHooksPinned(t *testing.T) {
	// 1. openai_images.go 的共享 handleOpenAIImagesNonStreamingResponse 必须完全不动
	openaiImagesSrc, err := os.ReadFile("openai_images.go")
	require.NoError(t, err)
	require.NotContains(t, string(openaiImagesSrc), "collectGeminiImagesPassthroughOutputSizes")
	require.NotContains(t, string(openaiImagesSrc), "handleGeminiImagesNonStreamingResponse")

	// 2. gemini_images_passthrough.go 必须调用专属响应处理与 ApplyOpenAIImageBillingResolution
	passthroughSrc, err := os.ReadFile("gemini_images_passthrough.go")
	require.NoError(t, err)
	require.Contains(t, string(passthroughSrc), `"gemini-nano-banana-3":`)
	require.Contains(t, string(passthroughSrc), "s.handleGeminiImagesNonStreamingResponse(")
	require.Contains(t, string(passthroughSrc), "NormalizeGeminiImageBillingTierOrDefault(parsed.Size)")
	require.Contains(t, string(passthroughSrc), "ApplyOpenAIImageBillingResolution(result)")

	// 3. gemini_messages_compat_service.go 的 ForwardNative / handleNativeNonStreamingResponse / collectGeminiSSEObserved / handleNativeStreamingResponse 锚点
	compatSrc, err := os.ReadFile("gemini_messages_compat_service.go")
	require.NoError(t, err)
	require.Contains(t, string(compatSrc), "isGeminiNative8KBillingAccount(account)")
	require.Contains(t, string(compatSrc), "NormalizeGeminiImageBillingTierOrDefault(imageInputSize)")
	require.Contains(t, string(compatSrc), "observedGeminiImageOutputSizes(c)")
	require.Contains(t, string(compatSrc), "ApplyForwardImageBillingResolution(result)")
	require.Contains(t, string(compatSrc), `s.writeGoogleError(c, http.StatusBadGateway, "Upstream response too large")`)

	// 确保 handleNativeNonStreamingResponse 不再传 openAITooLargeError
	idx := strings.Index(string(compatSrc), "func (s *GeminiMessagesCompatService) handleNativeNonStreamingResponse(")
	require.Greater(t, idx, 0)
	endIdx := strings.Index(string(compatSrc)[idx:], "func (s *GeminiMessagesCompatService) handleNativeStreamingResponse(")
	require.Greater(t, endIdx, 0)
	nativeNonStreamBody := string(compatSrc)[idx : idx+endIdx]
	require.NotContains(t, nativeNonStreamBody, "openAITooLargeError")

	// 确保 collectGeminiSSEObserved 使用 ReadLine() 与跨 chunk 媒体合并，不退回 ReadLineString(
	collectStart := strings.Index(string(compatSrc), "func collectGeminiSSEObserved(")
	require.Greater(t, collectStart, 0)
	collectEnd := strings.Index(string(compatSrc)[collectStart:], "func pickGeminiCollectResult(")
	require.Greater(t, collectEnd, 0)
	collectBody := string(compatSrc)[collectStart : collectStart+collectEnd]
	require.Contains(t, collectBody, "reader.ReadLine()")
	require.Contains(t, collectBody, "mediaCollector.needsMerge()")
	require.Contains(t, collectBody, "mergeCollectedGeminiMediaParts(")
	require.NotContains(t, collectBody, "ReadLineString(")

	// 确保 handleNativeStreamingResponse 使用 ReadLine()，不退回 ReadLineString(
	streamStart := idx + endIdx
	streamEnd := strings.Index(string(compatSrc)[streamStart:], "\nfunc ")
	require.Greater(t, streamEnd, 0)
	streamBody := string(compatSrc)[streamStart : streamStart+streamEnd]
	require.Contains(t, streamBody, "reader.ReadLine()")
	require.NotContains(t, streamBody, "ReadLineString(")
}
