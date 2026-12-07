package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 期望值按合并前（backup/release-before-v0.2.28）的 forwardOpenAIImagesOAuthResponses 手写：
// 非 2.6 直调模型 404 / 405 一律同号回退 Responses，edits 不改打 /images/generations，
// model_not_found 的 404 也回退。
func TestOpenAIImagesDirectLegacyResponsesFallbackFork(t *testing.T) {
	const (
		directGenerations = "/backend-api/codex/images/generations"
		directEdits       = "/backend-api/codex/images/edits"
		responses         = "/backend-api/codex/responses"
	)
	bodies := map[string]string{
		"plain_404":         `{"error":{"type":"not_found_error","message":"edits endpoint retired"}}`,
		"mnf_error_code":    `{"error":{"code":"model_not_found","message":"The model 'x' does not exist"}}`,
		"mnf_toplevel_code": `{"code":"model_not_found","message":"The model 'x' does not exist"}`,
		"mnf_message":       `{"error":{"message":"unknown model x"}}`,
		"plain_405":         `{"error":{"message":"method not allowed"}}`,
	}
	statusOf := func(kind string) int {
		if kind == "plain_405" {
			return http.StatusMethodNotAllowed
		}
		return http.StatusNotFound
	}
	responsesOK := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"image_generation_call\",\"result\":\"aGVsbG8=\"}]}}\n\n"))}
	}

	for _, model := range []string{"gpt-image-1.5", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst-2026-09-08"} {
		for _, edits := range []bool{false, true} {
			for kind, errBody := range bodies {
				name := fmt.Sprintf("%s/edits=%v/%s", model, edits, kind)
				t.Run(name, func(t *testing.T) {
					var paths []string
					upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
						paths = append(paths, req.URL.Path)
						if len(paths) == 1 {
							return &http.Response{StatusCode: statusOf(kind), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(errBody))}, nil
						}
						return responsesOK(), nil
					}}
					var body []byte
					if edits {
						body = []byte(fmt.Sprintf(`{"model":%q,"prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`, model))
					} else {
						body = []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw"}`, model))
					}
					c, rec := newOpenAIImagesTestContext(t, body)
					if edits {
						c.Request.URL.Path = openAIImagesEditsEndpoint
					}
					c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
					svc := newOpenAIImagesTestService(upstream)
					parsed, err := svc.ParseOpenAIImagesRequest(c, body)
					require.NoError(t, err)
					result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
					require.NoError(t, err)
					require.NotNil(t, result)
					first := directGenerations
					if edits {
						first = directEdits
					}
					require.Equal(t, []string{first, responses}, paths)
					require.Equal(t, http.StatusOK, rec.Code)
					require.Equal(t, 1, result.ImageCount)
				})
			}
		}
	}

	// 2.6* 不命中 hook，照走上游：edits 遇到非 model_not_found 的 404 / 405 同号改打 generations；
	// model_not_found 的 404 不重试、不回退。
	t.Run("gpt-image-2.6-flare/edits/plain_404_follows_upstream", func(t *testing.T) {
		var paths []string
		upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			if len(paths) == 1 {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(bodies["plain_404"]))}, nil
			}
			return openAIImagesJSONResponse(), nil
		}}
		body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		c.Request.URL.Path = openAIImagesEditsEndpoint
		c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, []string{directEdits, directGenerations}, paths)
	})
	t.Run("gpt-image-2.6/generations/404_no_responses_fallback", func(t *testing.T) {
		var paths []string
		upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(bodies["plain_404"]))}, nil
		}}
		body := []byte(`{"model":"gpt-image-2.6","prompt":"draw"}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
		require.Error(t, err)
		require.Equal(t, []string{directGenerations}, paths)
	})

	// 回退后的 Responses 请求体与合并前相同：generations 走 action=generate，不带 input_image。
	t.Run("gpt-image-2/generations/fallback_body_is_generate", func(t *testing.T) {
		var lastBody []byte
		calls := 0
		upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			lastBody, _ = io.ReadAll(req.Body)
			if calls == 1 {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(bodies["mnf_error_code"]))}, nil
			}
			return responsesOK(), nil
		}}
		body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, "generate", gjson.GetBytes(lastBody, "tools.0.action").String())
		require.Equal(t, "gpt-image-2", gjson.GetBytes(lastBody, "tools.0.model").String())
	})
}

// 钉住 hook 行：必须在上游 endpointUnavailable 判断之前，否则上游分支先命中。
func TestOpenAIImagesDirectLegacyResponsesFallbackForkHookLine(t *testing.T) {
	src, err := os.ReadFile("openai_images_responses_upstream.go")
	require.NoError(t, err)
	text := string(src)
	hook := "if openAIImagesDirectLegacyResponsesFallback(direct, upstreamModel, resp.StatusCode) {"
	require.Equal(t, 1, strings.Count(text, hook))
	hookAt := strings.Index(text, hook)
	upstreamAt := strings.Index(text, "endpointUnavailable := ")
	require.Greater(t, upstreamAt, hookAt)
	require.Contains(t, text[hookAt:upstreamAt], "return s.forwardOpenAIImagesOAuth(withOpenAIImagesForceResponses(ctx), c, account, parsed, channelMappedModel)")
}
