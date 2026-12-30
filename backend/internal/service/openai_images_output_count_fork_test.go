//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 二开：/v1/images 的计张与零图计费保持合并前（openai_images_output_count_fork.go）。
// 期望值都是在合并前的提交（backup/release-before-v0.2.33）上实跑得到的。

func forwardOpenAIImagesOutputCountFork(t *testing.T, account *Account, model, upstreamSSE string) (*OpenAIForwardResult, *httptest.ResponseRecorder, error) {
	t.Helper()
	body := []byte(`{"model":"` + model + `","prompt":"draw","size":"1024x1024","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
	MarkOpenAIImagesLegacyRetryAfter(c)
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}})
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	ctx := WithOpenAIImagesPlainRequestTimeoutAsUserError(WithOpenAIImagesEndpoint(context.Background()))
	result, err := svc.ForwardImages(ctx, c, account, body, parsed, "")
	return result, rec, err
}

func openAIImagesOutputCountForkCompleted(extra string) string {
	return "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\"," + extra + "\"size\":\"1024x1024\",\"b64_json\":\"aGVsbG8=\"}\n\n"
}

func billOpenAIImagesOutputCountFork(t *testing.T, result *OpenAIForwardResult, group *Group, resolver *ModelPricingResolver) (*UsageLog, *UsageBillingCommand) {
	t.Helper()
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	billingRepo := &openAIRecordUsageBillingRepoStub{}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	svc.resolver = resolver
	svc.usageBillingRepo = billingRepo
	require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: result, OriginalModel: result.Model, BillingModelSource: BillingModelSourceRequested,
		InboundEndpoint: "/v1/images/generations", UpstreamEndpoint: "/v1/images/generations",
		APIKey:  &APIKey{ID: 100, GroupID: &group.ID, Group: group},
		User:    &User{ID: 200},
		Account: &Account{ID: 300, Platform: group.Platform, Type: AccountTypeAPIKey},
	}))
	require.NotNil(t, usageRepo.lastLog)
	require.NotNil(t, billingRepo.lastCmd)
	return usageRepo.lastLog, billingRepo.lastCmd
}

// 完成事件里的 status 不影响计张，原文出现 partial_image 字样则不计：两条都是合并前的判据。
func TestOpenAIImagesOutputCountFork_StreamCountsMatchPreMerge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
		want  int
	}{
		{"plain", ``, 1},
		{"status_completed", `"status":"completed",`, 1},
		{"status_generating", `"status":"generating",`, 1},
		{"status_in_progress", `"status":"in_progress",`, 1},
		{"partial_images_echo", `"partial_images":2,`, 0},
		{"prompt_mentions_partial_image", `"revised_prompt":"a partial_image pipeline",`, 0},
	} {
		sse := openAIImagesOutputCountForkCompleted(tc.extra)

		t.Run("api_key/"+tc.name, func(t *testing.T) {
			result, rec, err := forwardOpenAIImagesOutputCountFork(t, newOpenAIImagesAPIKeyAccount(), "gpt-image-2", sse)
			require.NoError(t, err)
			require.Equal(t, tc.want, result.ImageCount)
			require.Equal(t, sse, rec.Body.String())
		})

		t.Run("direct/"+tc.name, func(t *testing.T) {
			result, rec, err := forwardOpenAIImagesOutputCountFork(t, directImagesTestAccount(), "gpt-image-2.6-flare", sse)
			require.Equal(t, 1, strings.Count(rec.Body.String(), "aGVsbG8="), "图照常下发")
			if tc.want == 0 {
				// 直调出口数到 0 张就当没出图：返回错误、不计费（handler 随后补一帧 error）。
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, result.ImageCount)
		})
	}

	// 共享计数器的默认判据跟随上游。
	shared := func(extra string) int {
		counter := newOpenAIImageOutputCounter()
		counter.AddSSEData([]byte(strings.TrimSpace(strings.SplitN(openAIImagesOutputCountForkCompleted(extra), "data: ", 2)[1])))
		return counter.Count()
	}
	require.Equal(t, 0, shared(`"status":"in_progress",`))
	require.Equal(t, 1, shared(`"partial_images":2,`))
}

// 上游回 200 JSON、图放在 output[] / response.output[] 里时，计张、尺寸与扣费同样是合并前的判据。走到这里的有
// 三条路：API Key 非流式、请求带 stream=true 但上游回 JSON、Gemini 分组的 /v1/images。一张都没数到时按请求的
// n（这里是 3）计、尺寸按请求走，所以张数和尺寸要一起看。
func TestOpenAIImagesOutputCountFork_JSONCountsMatchPreMerge(t *testing.T) {
	const size = "3840x2160"
	item := func(id, extra string) string {
		return `{"id":"` + id + `","type":"image_generation_call",` + extra + `"size":"` + size + `","result":"aGVsbG8="}`
	}
	pair := func(extra string) string { return item("ig_1", extra) + "," + item("ig_2", extra) }
	output := func(items string) string { return `{"created":1,"output":[` + items + `]}` }
	const data = `"data":[{"b64_json":"aGVsbG8="}],`

	routes := []struct {
		name     string
		platform string
		forward  func(t *testing.T, upstreamJSON string) (*OpenAIForwardResult, error)
	}{
		{"api_key", PlatformOpenAI, func(t *testing.T, upstreamJSON string) (*OpenAIForwardResult, error) {
			return forwardOpenAIImagesOutputCountForkJSON(t, `{"model":"gpt-image-2","prompt":"draw","n":3}`, upstreamJSON)
		}},
		{"api_key_stream_request", PlatformOpenAI, func(t *testing.T, upstreamJSON string) (*OpenAIForwardResult, error) {
			return forwardOpenAIImagesOutputCountForkJSON(t, `{"model":"gpt-image-2","prompt":"draw","n":3,"stream":true}`, upstreamJSON)
		}},
		{"gemini", PlatformGemini, func(t *testing.T, upstreamJSON string) (*OpenAIForwardResult, error) {
			body := []byte(`{"model":"gemini-3-pro-image","prompt":"draw","n":3}`)
			c, _ := geminiPassthroughTestContext(t, body, "application/json")
			svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: openAIImagesOutputCountForkJSONResponse(upstreamJSON)})
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			return svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), body, parsed, "gemini-3-pro-image")
		}},
	}
	type want struct {
		count int
		sizes []string
		cost  float64 // 分组价 1K / 2K / 4K = 0.1 / 0.2 / 0.4
	}
	both := []string{size, size}
	for _, tc := range []struct {
		name     string
		upstream string
		openai   want
		gemini   want
	}{
		{"completed", output(pair(`"status":"completed",`)), want{2, both, 0.8}, want{2, both, 0.4}},
		{"in_progress", output(pair(`"status":"in_progress",`)), want{2, both, 0.8}, want{2, both, 0.4}},
		{"generating", output(pair(`"status":"generating",`)), want{2, both, 0.8}, want{2, both, 0.4}},
		{"partial_images_echo", output(pair(`"status":"completed","partial_images":2,`)), want{3, nil, 0.6}, want{3, nil, 0.6}},
		{"prompt_mentions_partial_image", output(item("ig_1", `"status":"completed","revised_prompt":"a partial_image diagram",`)), want{3, nil, 0.6}, want{3, nil, 0.6}},
		{"one_plain_one_echo", output(item("ig_1", ``) + "," + item("ig_2", `"partial_images":2,`)), want{1, both[:1], 0.4}, want{1, both[:1], 0.2}},
		{"response_output_in_progress", `{"response":{"output":[` + pair(`"status":"in_progress",`) + `]}}`, want{2, both, 0.8}, want{2, both, 0.4}},
		{"response_output_echo", `{"response":{"output":[` + pair(`"partial_images":2,`) + `]}}`, want{3, nil, 0.6}, want{3, nil, 0.6}},
		{"data_and_output_in_progress", `{` + data + `"output":[` + pair(`"status":"in_progress",`) + `]}`, want{2, both, 0.8}, want{2, nil, 0.4}},
		{"data_and_output_echo", `{` + data + `"output":[` + pair(`"partial_images":2,`) + `]}`, want{1, nil, 0.2}, want{1, nil, 0.2}},
	} {
		for _, route := range routes {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				expected := tc.openai
				if route.platform == PlatformGemini {
					expected = tc.gemini
				}
				result, err := route.forward(t, tc.upstream)
				require.NoError(t, err)
				require.Equal(t, expected.count, result.ImageCount)
				require.Equal(t, expected.sizes, result.ImageOutputSizes)

				usageLog, cmd := billOpenAIImagesOutputCountFork(t, result, &Group{ID: 2334, Platform: route.platform, Hydrated: true, RateMultiplier: 1,
					ImagePrice1K: f64p(0.1), ImagePrice2K: f64p(0.2), ImagePrice4K: f64p(0.4)}, nil)
				require.Equal(t, expected.count, usageLog.ImageCount)
				require.InDelta(t, expected.cost, usageLog.TotalCost, 1e-12)
				require.InDelta(t, expected.cost, cmd.BalanceCost, 1e-12)
			})
		}
	}
}

func openAIImagesOutputCountForkJSONResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func forwardOpenAIImagesOutputCountForkJSON(t *testing.T, request, upstreamJSON string) (*OpenAIForwardResult, error) {
	t.Helper()
	body := []byte(request)
	c, rec := newOpenAIImagesTestContext(t, body)
	MarkOpenAIImagesLegacyRetryAfter(c)
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: openAIImagesOutputCountForkJSONResponse(upstreamJSON)})
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	ctx := WithOpenAIImagesPlainRequestTimeoutAsUserError(WithOpenAIImagesEndpoint(context.Background()))
	result, err := svc.ForwardImages(ctx, c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
	require.Equal(t, upstreamJSON, rec.Body.String(), "响应体原样下发")
	return result, err
}

// 价卡按图片计费、一张图都没数到时，合并前照收 1 张；上游 v0.2.33 对其它链路免单。
func TestOpenAIImagesOutputCountFork_ZeroImageStreamStillBillsOne(t *testing.T) {
	const partial = "event: image_generation.partial_image\ndata: {\"type\":\"image_generation.partial_image\",\"partial_image_index\":0,\"b64_json\":\"aGVsbG8=\"}\n\n"
	bill := func(t *testing.T, result *OpenAIForwardResult) (*UsageLog, *UsageBillingCommand) {
		groupID := int64(2333)
		return billOpenAIImagesOutputCountFork(t, result, &Group{ID: groupID, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1},
			newOpenAIImageChannelPricingResolverForTest(t, groupID, "gpt-image-2", 0.5))
	}

	for name, sse := range map[string]string{
		"error_event_only":  "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"image_generation_user_error\",\"code\":\"moderation_blocked\",\"message\":\"rejected by the safety system\"}}\n\n",
		"partials_then_eof": partial + partial,
		"empty_stream":      "data: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			result, _, err := forwardOpenAIImagesOutputCountFork(t, newOpenAIImagesAPIKeyAccount(), "gpt-image-2", sse)
			require.NoError(t, err)
			require.True(t, result.ImageEndpoint)
			require.Zero(t, result.ImageCount)

			usageLog, cmd := bill(t, result)
			require.Zero(t, usageLog.ImageCount)
			require.Equal(t, string(BillingModeImage), *usageLog.BillingMode)
			require.InDelta(t, 0.5, usageLog.TotalCost, 1e-12)
			require.InDelta(t, 0.5, cmd.BalanceCost, 1e-12)
		})
	}

	t.Run("other_routes_follow_upstream", func(t *testing.T) {
		usageLog, cmd := bill(t, &OpenAIForwardResult{RequestID: "responses", Model: "gpt-image-2", UpstreamModel: "gpt-image-2", Stream: true})
		require.Zero(t, usageLog.TotalCost)
		require.Zero(t, cmd.BalanceCost)
	})
}

func TestOpenAIImagesOutputCountForkHookLines(t *testing.T) {
	for file, lines := range map[string][]string{
		"openai_images.go": {
			"imageCounter := newOpenAIImagesOutputCounter()",
			"outputs := openAIImagesOutputsFromJSONBytes(body)",
			"return usage, outputs.Count(), outputs.Sizes(), nil",
		},
		"gemini_images_passthrough_fork.go": {
			"counter := newOpenAIImagesOutputCounter()",
			"imageCount = openAIImagesOutputsFromJSONBytes(body).Count()",
			"fallback := openAIImagesOutputsFromJSONBytes(body).Sizes()",
		},
		"image_output_accounting.go": {"if c.skipsPartialImageOutputItem(item, itemType) {"},
		"openai_gateway_usage.go":    {"imageCountUnmeasured = result.ImageCountUnmeasured || result.ImageEndpoint"},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range lines {
			require.Equal(t, 1, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
}

// /v1/images 的文件里不能直接用共享判据的计数函数：上游以后往这里新加一处，编译和其它用例都不会红，只是
// 那个出口的计张悄悄换成了新判据。
func TestOpenAIImagesOutputCountForkSharedCounterHookLines(t *testing.T) {
	shared := regexp.MustCompile(`\b(newOpenAIImageOutputCounter|countOpenAIResponseImageOutputsFromJSONBytes|collectOpenAIResponseImageOutputSizesFromJSONBytes|` +
		`countOpenAIImageOutputsFromSSEBody|collectOpenAIImageOutputSizesFromSSEBody|extractOpenAIImageCountFromJSONBytes|extractOpenAIImagesBillableCountFromJSONBytes)\(`)
	images, err := filepath.Glob("openai_images*.go")
	require.NoError(t, err)
	gemini, err := filepath.Glob("gemini_images_passthrough*.go")
	require.NoError(t, err)
	var found []string
	for _, file := range append(images, gemini...) {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range strings.Split(string(src), "\n") {
			if line = strings.TrimSpace(line); !strings.HasPrefix(line, "//") && shared.MatchString(line) {
				found = append(found, file+": "+line)
			}
		}
	}
	require.Equal(t, []string{
		// 上游留在 openai_images.go 里的两个辅助函数，只有测试在用，没有出口会走到。
		"openai_images.go: func extractOpenAIImagesBillableCountFromJSONBytes(body []byte) int {",
		"openai_images.go: if count := extractOpenAIImageCountFromJSONBytes(body); count > 0 {",
		"openai_images.go: func extractOpenAIImageCountFromJSONBytes(body []byte) int {",
		"openai_images.go: return countOpenAIResponseImageOutputsFromJSONBytes(body)",
		"openai_images_output_count_fork.go: counter := newOpenAIImageOutputCounter()",
	}, found)
}
