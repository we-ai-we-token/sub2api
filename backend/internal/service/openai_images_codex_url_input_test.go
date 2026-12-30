package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// 客户可见的行为（400、不换号、不计费等）在 handler/openai_images_codex_url_input_test.go 里从入口断言；
// 这里只测真实 HTTP 往返、日志和字段下标。

func useOpenAIImagesInputURLClient(t *testing.T, client *http.Client) {
	t.Helper()
	previous := openAIImagesInputURLClient
	t.Cleanup(func() { openAIImagesInputURLClient = previous })
	openAIImagesInputURLClient = func() *http.Client { return client }
}

func openAIImagesInputURLLogContext() (context.Context, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.InfoLevel)
	return logger.IntoContext(context.Background(), zap.New(core)), logs
}

// 同一个 parsed 再转发一次（同号重试、换号重试都是这样）不会再访问图床。
func TestOpenAIImagesCodexURLInput_RetryReusesDownload(t *testing.T) {
	var headers []http.Header
	imageHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Clone())
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(pngBytes)
	}))
	defer imageHost.Close()
	useOpenAIImagesInputURLClient(t, imageHost.Client())

	body := []byte(`{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"` + imageHost.URL + `/a.png?sig=1"}]}`)
	c, _ := newOpenAIImagesTestContext(t, body)
	c.Request.URL.Path = openAIImagesEditsEndpoint
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))},
		openAIImagesJSONResponse(),
	}}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	ctx, logs := openAIImagesInputURLLogContext()
	_, err = svc.ForwardImages(ctx, c, directImagesTestAccount(), body, parsed, "")
	require.Error(t, err)
	_, err = svc.ForwardImages(ctx, c, directImagesTestAccount(), body, parsed, "")
	require.NoError(t, err)

	require.Len(t, upstream.bodies, 2)
	require.Equal(t, upstream.bodies[0], upstream.bodies[1])
	require.Equal(t, openAIImagesBytesDataURL(pngBytes, "image/png"), gjson.GetBytes(upstream.bodies[1], "images.0.image_url").String())

	require.Len(t, headers, 1, "图床只访问一次")
	require.Equal(t, http.Header{
		"User-Agent":      {"Mozilla/5.0 (compatible; ImageFetcher/1.0)"},
		"Accept":          {"image/*,*/*;q=0.8"},
		"Accept-Encoding": {"gzip"},
	}, headers[0])

	entries := logs.FilterMessage("openai.images.input_url_downloaded").AllUntimed()
	require.Len(t, entries, 1)
	require.EqualValues(t, 1, entries[0].ContextMap()["image_count"])
	require.EqualValues(t, len(pngBytes), entries[0].ContextMap()["total_bytes"])
	require.Contains(t, entries[0].ContextMap(), "duration_ms")
}

// 日志里的 URL 只留主机名：路径、查询串、重定向目标都不出现，也不出现在返回的错误里。
func TestOpenAIImagesCodexURLInput_FailureLogKeepsOnlyHost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
		status   int
		reason   string
	}{
		{name: "http_status", status: http.StatusGone, reason: "the server returned HTTP 410"},
		{name: "unparsable_redirect", status: http.StatusFound, location: "https://cdn.example.test/%zz/PATHSECRET?sig=QUERYSECRET", reason: "the server could not be reached or returned an invalid response"},
		{name: "redirect_loop", status: http.StatusFound, location: "/PATHSECRET?sig=QUERYSECRET", reason: "the server could not be reached or returned an invalid response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useOpenAIImagesInputURLClient(t, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {tc.location}}, Body: http.NoBody, Request: req}, nil
			})})
			ctx, logs := openAIImagesInputURLLogContext()
			err := newOpenAIImagesTestService(nil).inlineOpenAIImagesCodexInputURLs(ctx, &OpenAIImagesRequest{
				Endpoint:     openAIImagesEditsEndpoint,
				MaskImageURL: "https://img.example.test/PATHSECRET?sig=QUERYSECRET",
			})

			var inputErr *OpenAIImagesInputURLError
			require.ErrorAs(t, err, &inputErr)
			require.Equal(t, "mask.image_url", inputErr.Param)
			require.Equal(t, "Failed to download the image URL: "+tc.reason+".", inputErr.Message)
			require.Equal(t, 1, logs.Len())
			fields := logs.All()[0].ContextMap()
			require.Equal(t, "img.example.test", fields["host"])
			require.Equal(t, inputErr.Message, fields["reason"])
			require.NotContains(t, fmt.Sprint(fields, err), "SECRET")
		})
	}
}

// 解析时跳过了 images[] 里没有 image_url 的项，报错的下标要对得上客户的请求体。
func TestOpenAIImagesCodexURLInput_ParamUsesClientIndex(t *testing.T) {
	useOpenAIImagesInputURLClient(t, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: req}, nil
	})})
	for want, images := range map[string]string{
		"images[0].image_url": `[{"image_url":"https://img.example.test/a"}]`,
		"images[1].image_url": `[{"image_url":"data:image/png;base64,AA=="},{"image_url":"https://img.example.test/a"}]`,
		"images[3].image_url": `[{},{"image_url":"data:image/png;base64,AA=="},{"image_url":" "},{"image_url":"https://img.example.test/a"}]`,
	} {
		body := []byte(`{"model":"gpt-image-2","prompt":"edit","images":` + images + `}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		c.Request.URL.Path = openAIImagesEditsEndpoint
		svc := newOpenAIImagesTestService(nil)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)

		var inputErr *OpenAIImagesInputURLError
		require.ErrorAs(t, svc.inlineOpenAIImagesCodexInputURLs(context.Background(), parsed), &inputErr)
		require.Equal(t, want, inputErr.Param)
	}
}

// 一个请求带大量 URL 时，同时发起的下载数有上限，第一张失败后不再发起新的。
func TestOpenAIImagesCodexURLInput_BoundsParallelDownloads(t *testing.T) {
	var calls atomic.Int32
	full := make(chan struct{})
	useOpenAIImagesInputURLClient(t, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == openAIImagesInputURLParallel {
			close(full)
		}
		<-full
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: req}, nil
	})})
	parsed := &OpenAIImagesRequest{Endpoint: openAIImagesEditsEndpoint}
	for range 1000 {
		parsed.InputImageURLs = append(parsed.InputImageURLs, "https://img.example.test/a")
	}

	require.Error(t, newOpenAIImagesTestService(nil).inlineOpenAIImagesCodexInputURLs(context.Background(), parsed))
	require.Less(t, calls.Load(), int32(100))
}
