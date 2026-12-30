//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：codex images 端点（OAuth 账号 + ImageUseResponsesAPI=false）的参考图 URL 由网关下载后内联
// （service/openai_images_codex_url_input.go）。这里从 Images 入口走完整条链路，图床和上游都在内存里，
// 时间是 synctest 的虚拟时钟。

const codexURLInputHost = "https://img.example.test"

var (
	codexURLInputPNG  = []byte("\x89PNG\r\n\x1a\nimage-one")
	codexURLInputJPEG = []byte("\xff\xd8\xff\xe0image-two")
)

func codexURLInputDataURL(contentType string, data []byte) string {
	return "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

type codexURLInputServe func(*http.Request) (*http.Response, error)

// codexURLInputReply 按给定的状态码和 Content-Length（-1 表示没有）应答，响应体每次请求新建。
func codexURLInputReply(status int, contentType string, length int64, body func(*http.Request) io.Reader) codexURLInputServe {
	return func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, ContentLength: length, Body: io.NopCloser(body(req)), Request: req}, nil
	}
}

func codexURLInputImage(contentType string, data []byte) codexURLInputServe {
	return codexURLInputReply(http.StatusOK, contentType, int64(len(data)), func(*http.Request) io.Reader { return bytes.NewReader(data) })
}

func codexURLInputFail(err error) codexURLInputServe {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

// codexURLInputHang 一直不应答，直到下载被取消。
func codexURLInputHang(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// codexURLInputImages 是内存图床：按路径应答并计数。其它主机交给默认下载客户端自己的 Transport。
type codexURLInputImages struct {
	guarded http.RoundTripper
	serve   map[string]codexURLInputServe
	mu      sync.Mutex
	hits    map[string]int
}

func (h *codexURLInputImages) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "img.example.test" {
		return h.guarded.RoundTrip(req)
	}
	h.mu.Lock()
	h.hits[req.URL.Path]++
	h.mu.Unlock()
	return h.serve[req.URL.Path](req)
}

type codexURLInputUpstream struct {
	service.HTTPUpstream
	reply    func(call int) (status int, body string)
	accounts []int64
	urls     []string
	bodies   []string
}

func (u *codexURLInputUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.accounts = append(u.accounts, accountID)
	u.urls = append(u.urls, req.URL.String())
	u.bodies = append(u.bodies, string(body))
	status, reply := http.StatusOK, `{"created":1,"size":"1024x1024","data":[{"b64_json":"AA=="}],"usage":{"input_tokens":10,"output_tokens":30,"output_tokens_details":{"image_tokens":30}}}`
	if u.reply != nil {
		status, reply = u.reply(len(u.bodies))
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
}

// codexURLInputAccountRepo 记下所有账号状态写入。
type codexURLInputAccountRepo struct {
	imagesRetryAfterForkRepo
	writes []string
}

func (r *codexURLInputAccountRepo) SetError(context.Context, int64, string) error {
	r.writes = append(r.writes, "SetError")
	return nil
}
func (r *codexURLInputAccountRepo) SetRateLimited(context.Context, int64, time.Time) error {
	r.writes = append(r.writes, "SetRateLimited")
	return nil
}
func (r *codexURLInputAccountRepo) SetOverloaded(context.Context, int64, time.Time) error {
	r.writes = append(r.writes, "SetOverloaded")
	return nil
}
func (r *codexURLInputAccountRepo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	r.writes = append(r.writes, "SetTempUnschedulable")
	return nil
}
func (r *codexURLInputAccountRepo) SetModelRateLimit(context.Context, int64, string, time.Time, ...string) error {
	r.writes = append(r.writes, "SetModelRateLimit")
	return nil
}

type codexURLInputUsageRepo struct {
	service.UsageLogRepository
	logs int
}

func (r *codexURLInputUsageRepo) Create(context.Context, *service.UsageLog) (bool, error) {
	r.logs++
	return true, nil
}

type codexURLInputBillingRepo struct {
	service.UsageBillingRepository
	charges int
}

func (r *codexURLInputBillingRepo) Apply(context.Context, *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	r.charges++
	return &service.UsageBillingApplyResult{}, nil
}

type codexURLInputRecordRepo struct {
	service.ImageGenerationRecordRepository
	rows []*service.ImageGenerationRecordInput
}

func (r *codexURLInputRecordRepo) Insert(_ context.Context, input *service.ImageGenerationRecordInput) error {
	r.rows = append(r.rows, input)
	return nil
}

type codexURLInputCase struct {
	path         string // 默认 /v1/images/edits
	contentType  string // 默认 application/json
	body         string
	images       map[string]codexURLInputServe
	reply        func(call int) (int, string)
	accounts     []service.Account // 默认两个 OAuth 账号
	responsesAPI bool
	queued       bool          // 流式请求先排队拿用户槽，期间写出 ping
	disconnect   time.Duration // 客户端多久后断开
	heartbeat    int           // 非流式 JSON 心跳间隔（秒），0 为关闭
	maxBodySize  int64
}

type codexURLInputResult struct {
	rec       *httptest.ResponseRecorder
	elapsed   time.Duration
	hits      map[string]int
	upstream  *codexURLInputUpstream
	writes    []string
	usageLogs int
	charges   int
	record    *service.ImageGenerationRecordInput
	scheduler service.OpenAIAccountSchedulerMetricsSnapshot
}

func runCodexURLInput(t *testing.T, tc codexURLInputCase) codexURLInputResult {
	t.Helper()
	gin.SetMode(gin.TestMode)
	service.EnableOpenAIAdvancedSchedulerStickyWeightedForTest(t) // 打开后才能看到调度结果上报
	host := &codexURLInputImages{serve: tc.images, hits: map[string]int{}}
	service.SetOpenAIImagesInputURLTransportForTest(t, func(guarded http.RoundTripper) http.RoundTripper {
		host.guarded = guarded
		return host
	})

	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxBodySize = tc.maxBodySize
	handlerCfg := &config.Config{RunMode: config.RunModeSimple}
	handlerCfg.Gateway.ImageNonstreamKeepaliveInterval = tc.heartbeat
	accounts := tc.accounts
	if accounts == nil {
		accounts = imagesRetryAfterForkOAuth(101, 102)
	}
	accountRepo := &codexURLInputAccountRepo{imagesRetryAfterForkRepo: imagesRetryAfterForkRepo{accounts: accounts}}
	upstream := &codexURLInputUpstream{reply: tc.reply}
	usageRepo, billingRepo, recordRepo := &codexURLInputUsageRepo{}, &codexURLInputBillingRepo{}, &codexURLInputRecordRepo{}
	rateLimits := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
	pricing := service.NewBillingService(cfg, nil)
	concurrency, userConcurrency := service.NewConcurrencyService(nil), 0
	if tc.queued {
		userConcurrency = 1
		tries := 0
		concurrency = service.NewConcurrencyService(&concurrencyCacheMock{
			acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { tries++; return tries > 3, nil },
			acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
		})
	}
	gateway := service.NewOpenAIGatewayService(accountRepo, usageRepo, billingRepo, nil, nil, nil, nil, cfg, nil, concurrency, pricing, rateLimits, nil, upstream,
		&service.DeferredService{}, nil, nil, service.NewModelPricingResolver(nil, pricing), nil, nil, nil, nil)
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, handlerCfg, nil)
	t.Cleanup(billingCache.Stop)
	h := NewOpenAIGatewayHandler(gateway, nil, concurrency, billingCache,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, handlerCfg), nil, nil, nil, nil, service.NewImageGenerationRecordService(recordRepo), handlerCfg)
	h.maxAccountSwitches = 10
	h.concurrencyHelper = NewConcurrencyHelper(concurrency, SSEPingFormatComment, 150*time.Millisecond)

	path, contentType := tc.path, tc.contentType
	if path == "" {
		path = "/v1/images/edits"
	}
	if contentType == "" {
		contentType = "application/json"
	}
	groupID := int64(4)
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, Hydrated: true, AllowImageGeneration: true,
		ImageUseResponsesAPI: tc.responsesAPI, RateMultiplier: 1, ImageRateMultiplier: 1}

	result := codexURLInputResult{rec: httptest.NewRecorder(), hits: host.hits, upstream: upstream}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if tc.disconnect > 0 {
			time.AfterFunc(tc.disconnect, cancel)
		}
		c, _ := gin.CreateTestContext(result.rec)
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body)).WithContext(ctx)
		c.Request.Header.Set("Content-Type", contentType)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 99, UserID: 100, GroupID: &groupID, Group: group, User: &service.User{ID: 100, Balance: 1000}})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: userConcurrency})
		started := time.Now()
		h.Images(c)
		result.elapsed = time.Since(started)
	})
	require.Len(t, recordRepo.rows, 1)
	result.writes, result.usageLogs, result.charges, result.record = accountRepo.writes, usageRepo.logs, billingRepo.charges, recordRepo.rows[0]
	result.scheduler = gateway.SnapshotOpenAIAccountSchedulerMetrics()
	return result
}

// URL 换成 data URL 之后，上游收到的请求体与客户自己传 data URL 时逐字节相同。
func TestOpenAIImagesCodexURLInput_UpstreamBodyMatchesInlineRequest(t *testing.T) {
	png, jpeg := codexURLInputDataURL("image/png", codexURLInputPNG), codexURLInputDataURL("image/jpeg", codexURLInputJPEG)
	// 响应头里的类型是错的，以字节为准。
	images := map[string]codexURLInputServe{
		"/a": codexURLInputImage("text/plain", codexURLInputPNG),
		"/b": codexURLInputImage("image/png", codexURLInputJPEG),
		"/m": codexURLInputImage("application/octet-stream", codexURLInputPNG),
	}
	for _, tc := range []struct {
		name, fields, inlined string
		hits                  int
	}{
		{"images", `"images":[{"image_url":"` + codexURLInputHost + `/a?sig=1"}]`, `"images":[{"image_url":"` + png + `"}]`, 1},
		{"images_mixed_with_data_url", `"images":[{"image_url":"HTTPS://img.example.test/b"},{"image_url":"` + png + `"},{"image_url":"` + codexURLInputHost + `/a"}]`,
			`"images":[{"image_url":"` + jpeg + `"},{"image_url":"` + png + `"},{"image_url":"` + png + `"}]`, 2},
		{"mask", `"images":[{"image_url":"` + jpeg + `"}],"mask":{"image_url":"http://img.example.test/m"}`,
			`"images":[{"image_url":"` + jpeg + `"}],"mask":{"image_url":"` + png + `"}`, 1},
		{"markup", `"images":[{"image_url":"` + jpeg + `"}],"markup":{"image_url":"` + codexURLInputHost + `/b"}`,
			`"images":[{"image_url":"` + jpeg + `"}],"markup":{"image_url":"` + jpeg + `"}`, 1},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				request := `{"model":"gpt-image-2","prompt":"edit","size":"1024x1024","stream":` + fmt.Sprint(stream) + `,%s}`
				got := runCodexURLInput(t, codexURLInputCase{body: fmt.Sprintf(request, tc.fields), images: images})
				want := runCodexURLInput(t, codexURLInputCase{body: fmt.Sprintf(request, tc.inlined)})

				require.Equal(t, http.StatusOK, got.rec.Code, got.rec.Body.String())
				require.Equal(t, []string{"https://chatgpt.com/backend-api/codex/images/edits"}, got.upstream.urls)
				require.Equal(t, want.upstream.bodies, got.upstream.bodies)
				require.Equal(t, want.rec.Body.String(), got.rec.Body.String())
				require.Len(t, got.hits, tc.hits)
				require.Empty(t, want.hits)
				require.True(t, got.record.Success)
				// 对照组：成功请求会计费并上报调度结果，下面失败用例里的 0 才有意义。
				require.Equal(t, 1, got.usageLogs)
				require.Equal(t, 1, got.charges)
				require.Equal(t, 1, got.scheduler.RuntimeStatsAccountCount)
			})
		}
	}
}

func TestOpenAIImagesCodexURLInput_FailuresReturn400(t *testing.T) {
	endless := func(*http.Request) io.Reader {
		return io.MultiReader(bytes.NewReader(codexURLInputPNG), codexURLInputZeros{})
	}
	unreadable := func(*http.Request) io.Reader { return codexURLInputUnreadable{} }
	redirect := func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"http://169.254.169.254/latest/meta-data/"}}, Body: http.NoBody, Request: req}, nil
	}
	// 域名解析到内网：地址校验在建连时拒绝，错误文本里带着解析出来的地址。
	resolvedPrivate := &net.OpError{Op: "dial", Net: "tcp", Err: &net.AddrError{Err: "address not allowed for image download", Addr: "10.9.8.7:443"}}
	const imageURL = codexURLInputHost + "/a.png?sig=SECRET"

	for _, tc := range []struct {
		name        string
		url         string
		serve       codexURLInputServe
		maxBodySize int64
		reason      string
		elapsed     time.Duration
	}{
		{name: "http_404", serve: codexURLInputReply(http.StatusNotFound, "image/png", -1, endless), reason: "the server returned HTTP 404"},
		{name: "timeout", serve: codexURLInputHang, reason: "the download timed out", elapsed: 60 * time.Second},
		{name: "body_stalls", serve: codexURLInputReply(http.StatusOK, "image/png", -1, func(req *http.Request) io.Reader { return codexURLInputStalled{req.Context()} }), reason: "the download timed out", elapsed: 60 * time.Second},
		{name: "too_large_by_content_length", serve: codexURLInputReply(http.StatusOK, "image/png", 50<<20+1, unreadable), reason: "the image is larger than 50 MB"},
		{name: "too_large_without_content_length", serve: codexURLInputReply(http.StatusOK, "image/png", -1, endless), reason: "the image is larger than 50 MB"},
		{name: "total_too_large_by_content_length", serve: codexURLInputReply(http.StatusOK, "image/png", 1<<20, unreadable), maxBodySize: 1 << 20, reason: "the images exceed the 1 MB request size limit"},
		{name: "total_too_large_without_content_length", serve: codexURLInputReply(http.StatusOK, "image/png", -1, endless), maxBodySize: 1 << 20, reason: "the images exceed the 1 MB request size limit"},
		{name: "html", serve: codexURLInputImage("image/png", []byte("<!DOCTYPE html><html>login</html>")), reason: "the content is not a PNG, JPEG, WebP or GIF image"},
		{name: "empty_body", serve: codexURLInputImage("image/png", nil), reason: "the content is not a PNG, JPEG, WebP or GIF image"},
		{name: "loopback", url: "http://127.0.0.1:8080/a.png?sig=SECRET", reason: "the address is not allowed"},
		{name: "private_network", url: "http://10.9.8.7/a.png?sig=SECRET", reason: "the address is not allowed"},
		{name: "cloud_metadata", url: "http://169.254.169.254/latest/meta-data/?sig=SECRET", reason: "the address is not allowed"},
		{name: "resolves_to_private", serve: codexURLInputFail(resolvedPrivate), reason: "the address is not allowed"},
		{name: "redirect_to_private", serve: redirect, reason: "the address is not allowed"},
		{name: "dns_failure", serve: codexURLInputFail(&net.DNSError{Err: "no such host", Name: "img.example.test", Server: "10.9.8.7:53", IsNotFound: true}), reason: "the host could not be resolved"},
		{name: "connection_refused", serve: codexURLInputFail(&net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.9.8.7"), Port: 443}, Err: errors.New("connection refused")}), reason: "the server could not be reached or returned an invalid response"},
		{name: "invalid_url", url: "http://img.example.test:port/a.png?sig=SECRET", reason: "the URL is invalid"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				url := tc.url
				if url == "" {
					url = imageURL
				}
				got := runCodexURLInput(t, codexURLInputCase{
					body:        fmt.Sprintf(`{"model":"gpt-image-2","prompt":"edit","stream":%t,"images":[{"image_url":%q}]}`, stream, url),
					images:      map[string]codexURLInputServe{"/a.png": tc.serve},
					maxBodySize: tc.maxBodySize,
				})

				require.Equal(t, http.StatusBadRequest, got.rec.Code, got.rec.Body.String())
				require.Equal(t, "application/json; charset=utf-8", got.rec.Header().Get("Content-Type"))
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_image_url","param":"images[0].image_url","message":"Failed to download the image URL: `+tc.reason+`."}}`, got.rec.Body.String())
				require.Equal(t, tc.elapsed, got.elapsed)
				requireCodexURLInputNoSideEffects(t, got)
				require.Equal(t, http.StatusBadRequest, got.record.StatusCode)
			})
		}
	}
}

// requireCodexURLInputNoSideEffects 断言下载失败只影响这一个请求：不打上游、不换号、不计费、不写账号状态、
// 不上报调度结果，生图记录记失败。
func requireCodexURLInputNoSideEffects(t *testing.T, got codexURLInputResult) {
	t.Helper()
	for path, hits := range got.hits {
		require.Equal(t, 1, hits, "%s 不重试", path)
	}
	require.Empty(t, got.upstream.bodies)
	require.Empty(t, got.writes)
	require.Zero(t, got.usageLogs)
	require.Zero(t, got.charges)
	require.Zero(t, got.scheduler.RuntimeStatsAccountCount)
	require.Zero(t, got.scheduler.AccountSwitchTotal)
	require.False(t, got.record.Success)
	require.Equal(t, "invalid_request_error", got.record.ErrorType)
	require.Equal(t, 1, got.record.Attempts)
	require.Zero(t, got.record.AccountSwitches)
}

// 流式请求排队时 ping 已经按 200 提交了 SSE 响应头：失败写成一帧 error 事件。
func TestOpenAIImagesCodexURLInput_FailureAfterQueuePing(t *testing.T) {
	got := runCodexURLInput(t, codexURLInputCase{
		body:   `{"model":"gpt-image-2","prompt":"edit","stream":true,"images":[{"image_url":"` + codexURLInputHost + `/a.png"}],"mask":{"image_url":"` + codexURLInputHost + `/m.png"}}`,
		images: map[string]codexURLInputServe{"/a.png": codexURLInputImage("image/png", codexURLInputPNG), "/m.png": codexURLInputReply(http.StatusForbidden, "", 0, func(*http.Request) io.Reader { return http.NoBody })},
		queued: true,
	})

	require.Equal(t, http.StatusOK, got.rec.Code)
	require.Equal(t, "text/event-stream", got.rec.Header().Get("Content-Type"))
	require.Equal(t, `event: error`+"\n"+`data: {"type":"error","error":{"type":"invalid_request_error","message":"Failed to download the image URL: the server returned HTTP 403.","code":"invalid_image_url","param":"mask.image_url"}}`+"\n\n",
		strings.TrimLeft(got.rec.Body.String(), ":\n"))
	require.True(t, strings.HasPrefix(got.rec.Body.String(), ":\n\n"), "先有排队 ping")
	requireCodexURLInputNoSideEffects(t, got)
}

// 非流式请求开了 JSON 心跳时，状态码同样已经按 200 提交：错误体照写，生图记录仍按客户端错误归类。
func TestOpenAIImagesCodexURLInput_FailureAfterJSONHeartbeat(t *testing.T) {
	got := runCodexURLInput(t, codexURLInputCase{
		body:      `{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"` + codexURLInputHost + `/a.png"}]}`,
		images:    map[string]codexURLInputServe{"/a.png": codexURLInputHang},
		heartbeat: 25,
	})

	require.Equal(t, http.StatusOK, got.rec.Code)
	require.True(t, strings.HasPrefix(got.rec.Body.String(), " \n \n{"), got.rec.Body.String())
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_image_url","param":"images[0].image_url","message":"Failed to download the image URL: the download timed out."}}`, got.rec.Body.String())
	requireCodexURLInputNoSideEffects(t, got)
}

func TestOpenAIImagesCodexURLInput_DownloadedOnceAcrossAccountSwitch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			got := runCodexURLInput(t, codexURLInputCase{
				body: fmt.Sprintf(`{"model":"gpt-image-2","prompt":"edit","stream":%t,"images":[{"image_url":"%s/a"}],"mask":{"image_url":"%s/m"}}`, stream, codexURLInputHost, codexURLInputHost),
				images: map[string]codexURLInputServe{
					"/a": codexURLInputImage("image/jpeg", codexURLInputJPEG),
					"/m": codexURLInputImage("image/png", codexURLInputPNG),
				},
				reply: func(call int) (int, string) {
					if call == 1 {
						return http.StatusBadGateway, `{"error":{"message":"bad gateway","type":"upstream_error"}}`
					}
					return http.StatusOK, `{"created":1,"data":[{"b64_json":"AA=="}]}`
				},
			})

			require.Equal(t, http.StatusOK, got.rec.Code, got.rec.Body.String())
			require.ElementsMatch(t, []int64{101, 102}, got.upstream.accounts)
			require.Equal(t, got.upstream.bodies[0], got.upstream.bodies[1])
			require.Equal(t, codexURLInputDataURL("image/jpeg", codexURLInputJPEG), gjson.Get(got.upstream.bodies[1], "images.0.image_url").String())
			require.Equal(t, map[string]int{"/a": 1, "/m": 1}, got.hits)
		})
	}
}

// runCodexURLInputSlowImages 发一个带 n 张参考图的请求，每张图都要 delay 才下载完。
func runCodexURLInputSlowImages(t *testing.T, n int, delay time.Duration) codexURLInputResult {
	t.Helper()
	images, urls := map[string]codexURLInputServe{}, []string{}
	for i := range n {
		path := fmt.Sprintf("/%d", i)
		urls = append(urls, `{"image_url":"`+codexURLInputHost+path+`"}`)
		images[path] = func(req *http.Request) (*http.Response, error) {
			select {
			case <-time.After(delay):
				return codexURLInputImage("image/png", append(bytes.Clone(codexURLInputPNG), path...))(req)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
	}
	return runCodexURLInput(t, codexURLInputCase{body: `{"model":"gpt-image-2","prompt":"edit","images":[` + strings.Join(urls, ",") + `]}`, images: images})
}

// 多张图同时下载：每张都要 10 秒，总共也只花 10 秒，顺序不变。
func TestOpenAIImagesCodexURLInput_DownloadsInParallel(t *testing.T) {
	got := runCodexURLInputSlowImages(t, 16, 10*time.Second)

	require.Equal(t, http.StatusOK, got.rec.Code, got.rec.Body.String())
	require.Equal(t, 10*time.Second, got.elapsed)
	sent := gjson.Get(got.upstream.bodies[0], "images").Array()
	require.Len(t, sent, 16)
	for i, image := range sent {
		require.Equal(t, codexURLInputDataURL("image/png", append(bytes.Clone(codexURLInputPNG), fmt.Sprintf("/%d", i)...)), image.Get("image_url").String())
	}
}

// 60 秒是整个下载阶段的上限：第 17 张等前面的下完（第 40 秒）才开始，自己只用了 20 秒也算超时。
func TestOpenAIImagesCodexURLInput_TimeoutCoversWholeDownload(t *testing.T) {
	got := runCodexURLInputSlowImages(t, 17, 40*time.Second)

	require.Equal(t, 60*time.Second, got.elapsed)
	require.Equal(t, http.StatusBadRequest, got.rec.Code)
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_image_url","param":"images[16].image_url","message":"Failed to download the image URL: the download timed out."}}`, got.rec.Body.String())
	requireCodexURLInputNoSideEffects(t, got)
}

func TestOpenAIImagesCodexURLInput_StopsWhenClientDisconnects(t *testing.T) {
	got := runCodexURLInput(t, codexURLInputCase{
		body:       `{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"` + codexURLInputHost + `/a"}]}`,
		images:     map[string]codexURLInputServe{"/a": codexURLInputHang},
		disconnect: 5 * time.Second,
	})

	require.Equal(t, 5*time.Second, got.elapsed)
	require.Empty(t, got.rec.Body.String())
	require.Empty(t, got.upstream.bodies)
	require.Empty(t, got.writes)
	require.Zero(t, got.scheduler.RuntimeStatsAccountCount)
	require.False(t, got.record.Success)
	require.Equal(t, "client_canceled", got.record.ErrorType)
}

// 不走 codex edits 端点的请求一律不下载，URL 照旧。
func TestOpenAIImagesCodexURLInput_OtherPathsDoNotDownload(t *testing.T) {
	const imageURL = codexURLInputHost + "/a.png?sig=1"
	edits := `{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"` + imageURL + `"}],"mask":{"image_url":"` + imageURL + `"}}`
	apiKeyAccount := []service.Account{{ID: 201, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{"api_key": "sk", "base_url": "https://relay.example.test"}}}
	for _, tc := range []struct {
		name string
		in   codexURLInputCase
		url  string
		body string
	}{
		{"api_key", codexURLInputCase{body: edits, accounts: apiKeyAccount}, "https://relay.example.test/v1/images/edits", edits},
		{"responses_api_group_direct", codexURLInputCase{body: edits, responsesAPI: true}, "https://chatgpt.com/backend-api/codex/images/edits",
			`{"images":[{"image_url":"` + imageURL + `"}],"mask":{"image_url":"` + imageURL + `"},"model":"gpt-image-2","prompt":"edit"}`},
		{"codex_generations", codexURLInputCase{path: "/v1/images/generations", body: edits}, "https://chatgpt.com/backend-api/codex/images/generations",
			`{"model":"gpt-image-2","prompt":"edit","n":1,"stream":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runCodexURLInput(t, tc.in)
			require.Equal(t, http.StatusOK, got.rec.Code, got.rec.Body.String())
			require.Equal(t, []string{tc.url}, got.upstream.urls)
			require.Equal(t, []string{tc.body}, got.upstream.bodies)
			require.Empty(t, got.hits)
		})
	}
}

// http(s) 之外的 scheme 不下载，仍是改动前的 502。
func TestOpenAIImagesCodexURLInput_OtherSchemesUnchanged(t *testing.T) {
	for _, imageURL := range []string{"ftp://img.example.test/a.png", "file:///etc/passwd", "img.example.test/a.png"} {
		t.Run(imageURL, func(t *testing.T) {
			got := runCodexURLInput(t, codexURLInputCase{body: `{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"` + imageURL + `"}]}`})
			require.Equal(t, http.StatusBadGateway, got.rec.Code)
			require.Equal(t, `{"error":{"message":"Upstream request failed","type":"upstream_error"}}`, got.rec.Body.String())
			require.Empty(t, got.upstream.bodies)
			require.Empty(t, got.hits)
		})
	}
}

// 期望值是改动前的提交上实跑出来的请求体。
func TestOpenAIImagesCodexURLInput_InlineInputsUnchanged(t *testing.T) {
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("model", "gpt-image-2"))
	require.NoError(t, writer.WriteField("prompt", "edit"))
	for _, name := range []string{"image", "mask"} {
		part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="` + name + `"; filename="` + name + `.png"`}, "Content-Type": {"image/png"}})
		require.NoError(t, err)
		_, err = part.Write(codexURLInputPNG)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())

	for _, tc := range []struct {
		name string
		in   codexURLInputCase
		body string
	}{
		{"data_url", codexURLInputCase{body: `{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"data:image/jpg;base64,QUI"}],"markup":{"image_url":"data:;base64,QUI="}}`},
			`{"model":"gpt-image-2","prompt":"edit","n":1,"stream":false,"images":[{"image_url":"data:image/jpg;base64,QUI="}],"markup":{"image_url":"data:text/plain; charset=utf-8;base64,QUI="}}`},
		{"multipart", codexURLInputCase{body: form.String(), contentType: writer.FormDataContentType()},
			`{"model":"gpt-image-2","prompt":"edit","n":1,"stream":false,"images":[{"image_url":"data:image/png;base64,iVBORw0KGgppbWFnZS1vbmU="}],"mask":{"image_url":"data:image/png;base64,iVBORw0KGgppbWFnZS1vbmU="}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runCodexURLInput(t, tc.in)
			require.Equal(t, http.StatusOK, got.rec.Code, got.rec.Body.String())
			require.Equal(t, []string{tc.body}, got.upstream.bodies)
			require.Empty(t, got.hits)
		})
	}
}

// codexURLInputZeros 是读不完的响应体。
type codexURLInputZeros struct{}

func (codexURLInputZeros) Read(p []byte) (int, error) { return len(p), nil }

// codexURLInputUnreadable 读一次就失败：Content-Length 已经超限时不该再读响应体。
type codexURLInputUnreadable struct{}

func (codexURLInputUnreadable) Read([]byte) (int, error) {
	return 0, errors.New("body must not be read")
}

// codexURLInputStalled 发完响应头就不再给数据。
type codexURLInputStalled struct{ ctx context.Context }

func (r codexURLInputStalled) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}
