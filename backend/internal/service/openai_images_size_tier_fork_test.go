//go:build unit

package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// v0230ClassifyImageBillingTier 是合并前（v0.2.30）ClassifyImageBillingTier 的逐字副本，当裁判用。
func v0230ClassifyImageBillingTier(size string) (string, bool) {
	trimmed := strings.TrimSpace(size)
	normalized := strings.ToLower(trimmed)
	switch normalized {
	case "", "auto":
		return "", false
	case "1k":
		return ImageBillingSize1K, true
	case "2k":
		return ImageBillingSize2K, true
	case "4k":
		return ImageBillingSize4K, true
	case "2048x2048", "2048x1152":
		return ImageBillingSize2K, true
	case "3840x2160", "2160x3840":
		return ImageBillingSize4K, true
	}

	width, height, ok := parseImageBillingDimensions(trimmed)
	if !ok {
		return "", false
	}
	maxEdge := width
	if height > maxEdge {
		maxEdge = height
	}
	switch {
	case maxEdge <= 1024:
		return ImageBillingSize1K, true
	case maxEdge <= 2048:
		return ImageBillingSize2K, true
	default:
		return ImageBillingSize4K, true
	}
}

func openAIImagesSizeTierForkSamples() []string {
	sizes := []string{
		"", " ", "auto", "AUTO", "1k", "1K", " 2k ", "4K", "4k", "8K", "8k", " 8K ", "16K", "3K", "hd", "low",
		"1024", "x", "1024x", "x1024", "0x0", "-1x1024", "1024x1024x3", "1024 x 1024", "4096X4096", "1e3x1e3",
	}
	edges := []int{1, 512, 1023, 1024, 1025, 1536, 2047, 2048, 2049, 2160, 3060, 3840, 4095, 4096, 4097, 5440, 7680, 8192, 12288, 22528}
	for _, w := range edges {
		for _, h := range edges {
			sizes = append(sizes, fmt.Sprintf("%dx%d", w, h))
		}
	}
	return sizes
}

func TestOpenAIImagesSizeTierForkMatchesPreMergeClassifier(t *testing.T) {
	for _, size := range openAIImagesSizeTierForkSamples() {
		wantTier, wantOK := v0230ClassifyImageBillingTier(size)
		gotTier, gotOK := classifyOpenAIImagesBillingTier(size)
		require.Equal(t, wantOK, gotOK, "%q", size)
		require.Equal(t, wantTier, gotTier, "%q", size)

		want := wantTier
		if !wantOK {
			want = ImageBillingSize2K
		}
		require.Equal(t, want, normalizeOpenAIImagesBillingTierOrDefault(size), "%q", size)

		input := resolveOpenAIImagesBillingSize(size, nil)
		require.Equal(t, want, input.BillingSize, "%q", size)
		output := resolveOpenAIImagesBillingSize("", []string{size, "1024x1024"})
		if wantOK && wantTier != ImageBillingSize1K {
			require.Equal(t, wantTier, output.BillingSize, "%q", size)
			require.Equal(t, map[string]int{wantTier: 1, ImageBillingSize1K: 1}, output.Breakdown, "%q", size)
		} else {
			require.Equal(t, ImageBillingSize1K, output.BillingSize, "%q", size)
		}
	}
}

// Gemini 系 16:9 的 4K 图是 5440x3060，长边超过 4096：上游共享函数会判成 8K，
// OpenAI 平台分组没有 8K 价时就掉到内置默认价。这里走真实的 RecordUsage 钉住仍按 4K 收费。
func TestOpenAIImagesSizeTierForkBillsGemini4KOutputAs4K(t *testing.T) {
	shared, ok := ClassifyImageBillingTier("5440x3060")
	require.True(t, ok)
	require.Equal(t, ImageBillingSize8K, shared, "共享函数若不再这样判，本文件的 hook 可以重新评估")

	price4K := 0.12
	for _, tc := range []struct {
		name, input, output, wantSize string
		wantCost                      float64
	}{
		{name: "gemini 16:9 4K output", input: "4K", output: "5440x3060", wantSize: ImageBillingSize4K, wantCost: price4K},
		{name: "8192 square output", input: "", output: "8192x8192", wantSize: ImageBillingSize4K, wantCost: price4K},
		{name: "8K label without output keeps default tier", input: "8K", output: "", wantSize: ImageBillingSize2K, wantCost: 0.201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groupID := int64(7301)
			repo := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(repo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			result := &OpenAIForwardResult{
				RequestID: "resp_size_tier_fork", Model: "gemini-3-pro-image", ImageCount: 1, ImageEndpoint: true,
				ImageSize: normalizeOpenAIImagesBillingTierOrDefault(tc.input), ImageInputSize: tc.input, Duration: time.Second,
			}
			if tc.output != "" {
				result.ImageOutputSizes = []string{tc.output}
			}
			require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: result,
				APIKey: &APIKey{ID: 17301, GroupID: i64p(groupID), Group: &Group{
					ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1, ImagePrice4K: &price4K,
				}},
				User:    &User{ID: 27301},
				Account: &Account{ID: 37301, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
			}))
			require.NotNil(t, repo.lastLog)
			require.NotNil(t, repo.lastLog.ImageSize)
			require.Equal(t, tc.wantSize, *repo.lastLog.ImageSize)
			require.InDelta(t, tc.wantCost, repo.lastLog.TotalCost, 1e-9)
		})
	}
}

// 限定了档位的账号仍能承接长边超过 4096 的请求（合并前归 4K）。
func TestOpenAIImagesSizeTierForkKeepsSizeRouting(t *testing.T) {
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			svc := newOpenAIImageSizeSchedulerTestService(mode, []Account{
				newOpenAIImageSizeTestAccount(87301, 0, "1K", "2K"),
				newOpenAIImageSizeTestAccount(87302, 5, "4K"),
			}, nil, schedulerTestConcurrencyCache{})
			for _, size := range []string{"5440x3060", "8192x8192"} {
				selection, err := selectOpenAIImageSizeTestAccount(t, svc, 97301, "", size)
				require.NoError(t, err, size)
				require.Equal(t, int64(87302), selection.Account.ID, size)
			}
		})
	}

	groupID := int64(97302)
	svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{newOpenAIImageSizeTestAccount(87303, 0, "1K", "2K")}}}
	tier, unsupported := svc.OpenAIImageSizeTierUnsupported(context.Background(), &groupID, "gpt-image-2", "8192x8192", "", OpenAIImagesCapabilityNative)
	require.True(t, unsupported)
	require.Equal(t, ImageBillingSize4K, tier, "400 文案里的档位与合并前一致")
	_, unsupported = svc.OpenAIImageSizeTierUnsupported(context.Background(), &groupID, "gpt-image-2", "8K", "", OpenAIImagesCapabilityNative)
	require.False(t, unsupported, "合并前 \"8K\" 不是可识别的尺寸，按未指定处理")

	require.True(t, openAIImageSizeRoutingUsesPreference(WithOpenAIImageSizeRouting(context.Background(), "8K")))
}

func TestOpenAIImagesSizeTierForkHookLines(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		require.NoError(t, err)
		return string(b)
	}
	routing := read("openai_image_size_routing.go")
	require.Equal(t, 3, strings.Count(routing, "classifyOpenAIImagesBillingTier(size)"))
	require.NotContains(t, routing, ":= ClassifyImageBillingTier(size)")
	require.Equal(t, 1, strings.Count(read("openai_images.go"), "req.SizeTier = normalizeOpenAIImagesBillingTierOrDefault(req.Size)"))
	require.Equal(t, 1, strings.Count(read("image_billing_size.go"), "resolved = resolveOpenAIImagesBillingSize(inputSize, outputSizes)"))
}
