package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// 二开：codex images 端点的参考图支持 http(s) URL。
//
// 这个端点只收内联图片。客户在 /v1/images/edits 里传 URL 时，网关先把图下载下来，就地换成 data URL，
// 再走原来的拼请求体流程。换号和重试用的是同一个 parsed，换完就没有远程 URL 了，所以一次客户请求只下载一次。
//
// 选定 OAuth 账号、确定走这个端点之后才下载。API Key、Gemini、Responses 桥和直调链路都不经过这里，
// URL 照旧原样交给上游；generations 在这个端点上不带参考图，也不下载。
//
// hook 两处：openai_images_responses.go 的 forwardOpenAIImagesOAuth（分流之后、转发之前）调
// inlineOpenAIImagesCodexInputURLs；handler/openai_images.go 在其它错误分支之前处理 OpenAIImagesInputURLError。

const (
	// openAIImagesInputURLTimeout 是一次请求整个下载阶段的上限，不是每张图的。
	openAIImagesInputURLTimeout = 60 * time.Second
	// openAIImagesInputURLParallel 是同时下载的张数。公开 API 一次最多 16 张参考图，正常请求全部并行；
	// 图片张数本身没有上限，这里要防一个请求带几万个 URL、同时发起几万个下载。
	openAIImagesInputURLParallel = 16
	// openAIImagesInputURLDefaultTotalBytes 等于 gateway.max_body_size 的默认值，没有配置时用它。
	openAIImagesInputURLDefaultTotalBytes = 256 << 20
	openAIImagesInputURLUserAgent         = "Mozilla/5.0 (compatible; ImageFetcher/1.0)"
)

// openAIImagesInputURLClient 是变量，方便用例替换：默认客户端拒绝本机地址。
var openAIImagesInputURLClient = defaultImageDownloadHTTPClient

// OpenAIImagesInputURLError 表示客户给的参考图 URL 下载不了。这是客户端错误：handler 回 400，
// 不换号、不重试、不计费，也不上报调度结果。
type OpenAIImagesInputURLError struct {
	Param   string // 客户请求体里的字段，如 images[0].image_url
	Message string // 给客户看的原因，不含 URL 和解析出来的地址

	host, detail string // 只进日志
}

func (e *OpenAIImagesInputURLError) Error() string {
	return e.Param + ": " + e.Message
}

// openAIImagesInputURL 是请求里一张要下载的图。
type openAIImagesInputURL struct {
	field string  // images / mask / markup
	index int     // field 为 images 时，在 InputImageURLs 里的下标
	url   *string // parsed 里的字段，下载后就地换成 data URL
}

// param 返回客户请求体里的字段名。解析时跳过了 images[] 里没有 image_url 的项，下标要按原始请求体数。
func (in openAIImagesInputURL) param(body []byte) string {
	if in.field != "images" {
		return in.field + ".image_url"
	}
	skipped := 0
	for i, item := range gjson.GetBytes(body, "images").Array() {
		if strings.TrimSpace(item.Get("image_url").String()) == "" {
			skipped++
		} else if i-skipped == in.index {
			break
		}
	}
	return fmt.Sprintf("images[%d].image_url", in.index+skipped)
}

// inlineOpenAIImagesCodexInputURLs 把 edits 请求里 http(s) 形式的参考图、蒙版、标注图下载下来，就地换成 data URL。
// 没有这种 URL 时什么都不做；任何一张失败都返回 *OpenAIImagesInputURLError。
func (s *OpenAIGatewayService) inlineOpenAIImagesCodexInputURLs(ctx context.Context, parsed *OpenAIImagesRequest) error {
	if !parsed.IsEdits() {
		return nil
	}
	var inputs []openAIImagesInputURL
	add := func(field string, index int, rawURL *string) {
		if isOpenAIImagesRemoteURL(*rawURL) {
			inputs = append(inputs, openAIImagesInputURL{field: field, index: index, url: rawURL})
		}
	}
	for i := range parsed.InputImageURLs {
		add("images", i, &parsed.InputImageURLs[i])
	}
	add("mask", 0, &parsed.MaskImageURL)
	add("markup", 0, &parsed.MarkupImageURL)
	if len(inputs) == 0 {
		return nil
	}

	quota := &openAIImagesInputURLQuota{limit: openAIImagesInputURLDefaultTotalBytes}
	if s.cfg != nil && s.cfg.Gateway.MaxBodySize > 0 {
		quota.limit = s.cfg.Gateway.MaxBodySize
	}
	// 请求体本身也占额度：同样的图直接放进请求体，受的就是这个上限。
	quota.used.Store(int64(len(parsed.Body)))

	startedAt := time.Now()
	downloadCtx, cancel := context.WithTimeout(ctx, openAIImagesInputURLTimeout)
	defer cancel()
	group, groupCtx := errgroup.WithContext(downloadCtx)
	group.SetLimit(openAIImagesInputURLParallel)
	dataURLs := make([]string, len(inputs))
	for i, input := range inputs {
		if groupCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			dataURL, err := downloadOpenAIImagesInputURL(groupCtx, *input.url, quota)
			if err != nil {
				return newOpenAIImagesInputURLError(input.param(parsed.Body), *input.url, err)
			}
			dataURLs[i] = dataURL
			return nil
		})
	}
	err := group.Wait()

	log := logger.FromContext(ctx).With(
		zap.String("component", "service.openai_gateway"),
		zap.Int("image_count", len(inputs)),
		zap.Int64("total_bytes", quota.used.Load()-int64(len(parsed.Body))),
		zap.Int64("duration_ms", time.Since(startedAt).Milliseconds()),
	)
	if err != nil {
		var inputErr *OpenAIImagesInputURLError
		if errors.As(err, &inputErr) {
			log = log.With(
				zap.String("param", inputErr.Param),
				zap.String("host", inputErr.host),
				zap.String("reason", inputErr.Message),
				zap.String("detail", inputErr.detail),
			)
		}
		log.Warn("openai.images.input_url_download_failed")
		return err
	}
	for i, input := range inputs {
		*input.url = dataURLs[i]
	}
	log.Info("openai.images.input_url_downloaded")
	return nil
}

func isOpenAIImagesRemoteURL(raw string) bool {
	scheme, _, _ := strings.Cut(raw, ":")
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

// openAIImagesInputURLQuota 是一次请求里所有图共用的字节额度。它作为 io.TeeReader 的写端边读边记账，
// 几张图并行下载时合计也不会超限。
type openAIImagesInputURLQuota struct {
	limit int64
	used  atomic.Int64
}

func (q *openAIImagesInputURLQuota) Write(p []byte) (int, error) {
	if q.used.Add(int64(len(p))) > q.limit {
		return 0, q.exceeded()
	}
	return len(p), nil
}

func (q *openAIImagesInputURLQuota) exceeded() error {
	return openAIImagesInputURLReason(fmt.Sprintf("the images exceed the %d MB request size limit", q.limit>>20))
}

// openAIImagesInputURLReason 是可以直接写给客户看的失败原因。
type openAIImagesInputURLReason string

func (r openAIImagesInputURLReason) Error() string { return string(r) }

// downloadOpenAIImagesInputURL 下载一张图并编码成 data URL。单张上限与 multipart 上传相同；类型只看字节，不信响应头。
func downloadOpenAIImagesInputURL(ctx context.Context, rawURL string, quota *openAIImagesInputURLQuota) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", openAIImagesInputURLReason("the URL is invalid")
	}
	req.Header.Set("User-Agent", openAIImagesInputURLUserAgent)
	req.Header.Set("Accept", "image/*,*/*;q=0.8")
	resp, err := openAIImagesInputURLClient().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", openAIImagesInputURLReason(fmt.Sprintf("the server returned HTTP %d", resp.StatusCode))
	}

	tooLarge := openAIImagesInputURLReason(fmt.Sprintf("the image is larger than %d MB", openAIImageMaxUploadPartSize>>20))
	if resp.ContentLength > openAIImageMaxUploadPartSize {
		return "", tooLarge
	}
	if quota.used.Load()+resp.ContentLength > quota.limit {
		return "", quota.exceeded()
	}
	data, err := io.ReadAll(io.TeeReader(io.LimitReader(resp.Body, openAIImageMaxUploadPartSize+1), quota))
	if err != nil {
		return "", err
	}
	if len(data) > openAIImageMaxUploadPartSize {
		return "", tooLarge
	}
	if !isBackfillImageContent(data) {
		return "", openAIImagesInputURLReason("the content is not a PNG, JPEG, WebP or GIF image")
	}
	return openAIImagesBytesDataURL(data, detectedImageContentType(data)), nil
}

// newOpenAIImagesInputURLError 给下载错误归类。net/http 的错误文本带完整 URL 和解析出来的地址，不能写给客户。
func newOpenAIImagesInputURLError(param, rawURL string, err error) *OpenAIImagesInputURLError {
	inputErr := &OpenAIImagesInputURLError{Param: param}
	if parsedURL, parseErr := url.Parse(rawURL); parseErr == nil {
		inputErr.host = parsedURL.Hostname()
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	// 拆掉 url.Error 之后，文本里若还有 URL（如重定向地址解析失败）一定在引号里，日志从引号处截断。
	inputErr.detail, _, _ = strings.Cut(err.Error(), `"`)

	var known openAIImagesInputURLReason
	var netErr net.Error
	var dnsErr *net.DNSError
	reason := "the server could not be reached or returned an invalid response"
	switch {
	case errors.As(err, &known):
		reason = string(known)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		reason = "the download timed out"
	case strings.Contains(inputErr.detail, "not allowed"): // 下载客户端的地址校验，见 image_storage.go
		reason = "the address is not allowed"
	case errors.As(err, &dnsErr):
		reason = "the host could not be resolved"
	}
	inputErr.Message = "Failed to download the image URL: " + reason + "."
	return inputErr
}

// WriteOpenAIImagesInputURLError 把参考图下载失败写给客户：一般是 400 JSON；流式请求排队时的 ping 已经按 200
// 提交了响应头的话，写成这条链路流内的 error 事件。
func (s *OpenAIGatewayService) WriteOpenAIImagesInputURLError(c *gin.Context, inputErr *OpenAIImagesInputURLError) {
	clientErr := &OpenAIImagesUpstreamError{
		StatusCode: http.StatusBadRequest,
		ErrorType:  "invalid_request_error",
		Code:       "invalid_image_url",
		Message:    inputErr.Message,
		Param:      inputErr.Param,
	}
	if !writeOpenAIImagesUpstreamErrorResponse(c, clientErr) {
		_ = s.writeOpenAIImagesStreamEvent(c, c.Writer, "error", buildOpenAIImagesStreamErrorBodyFromUpstream(clientErr))
	}
	if c.Writer.Status() != clientErr.StatusCode {
		// 响应头已经按 200 提交，运维日志和生图记录靠这个标记归类。
		MarkOpsStreamError(c, clientErr.ErrorType, clientErr.Message, clientErr.StatusCode)
	}
}
