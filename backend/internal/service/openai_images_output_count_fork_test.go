//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 二开：OpenAI 分组 /v1/images 流式出口的计张与零图计费保持合并前（openai_images_output_count_fork.go）。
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

// 价卡按图片计费、一张图都没数到时，合并前照收 1 张；上游 v0.2.33 对其它链路免单。
func TestOpenAIImagesOutputCountFork_ZeroImageStreamStillBillsOne(t *testing.T) {
	const partial = "event: image_generation.partial_image\ndata: {\"type\":\"image_generation.partial_image\",\"partial_image_index\":0,\"b64_json\":\"aGVsbG8=\"}\n\n"
	bill := func(t *testing.T, result *OpenAIForwardResult) (*UsageLog, *UsageBillingCommand) {
		groupID := int64(2333)
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		billingRepo := &openAIRecordUsageBillingRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = newOpenAIImageChannelPricingResolverForTest(t, groupID, "gpt-image-2", 0.5)
		svc.usageBillingRepo = billingRepo
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: result, OriginalModel: "gpt-image-2", BillingModelSource: BillingModelSourceRequested,
			InboundEndpoint: "/v1/images/generations", UpstreamEndpoint: "/v1/images/generations",
			APIKey:  &APIKey{ID: 100, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1}},
			User:    &User{ID: 200},
			Account: &Account{ID: 300, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		}))
		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, billingRepo.lastCmd)
		return usageRepo.lastLog, billingRepo.lastCmd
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
		"openai_images.go":           {"imageCounter := newOpenAIImagesStreamOutputCounter()"},
		"image_output_accounting.go": {"if c.skipsPartialImageOutputItem(item, itemType) {"},
		"openai_gateway_usage.go":    {"imageCountUnmeasured = result.ImageCountUnmeasured || result.ImageEndpoint"},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range lines {
			require.Equal(t, 1, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
	src, err := os.ReadFile("openai_images.go")
	require.NoError(t, err)
	require.NotContains(t, string(src), "newOpenAIImageOutputCounter()", "/v1/images 的流式计数必须用合并前判据的计数器")
}
