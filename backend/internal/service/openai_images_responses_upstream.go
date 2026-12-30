package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

// 说明：
// OAuth 生图存在两条链路（见 docs/CODEX_IMAGE_GENERATION.md）：
//   - 上游 Responses 链路：把 /v1/images/* 转换成 Responses-API 的 image_generation
//     工具请求，发往 /backend-api/codex/responses（本文件恢复自上游 v0.1.146）。
//   - 二开专用 images 端点链路：直接调用 codex images 端点（openai_images_codex.go）。
// 通过分组开关 Group.ImageUseResponsesAPI 选择：开（默认）走上游 Responses 链路，
// 关走二开专用 images 端点链路。无分组的 key 默认走 Responses 链路。

// groupUsesResponsesImageAPI 依据请求所属分组决定 OAuth 生图是否走上游 Responses 链路。
// 分组存在时按其开关（DB 列默认 true，故所有真实分组默认走 Responses 链路）；
// 无分组（退化场景，实际无法调度到账号，仅单元测试触及）保留二开专用 codex images 端点旧行为。
func groupUsesResponsesImageAPI(c *gin.Context) bool {
	group := apiKeyGroup(getAPIKeyFromContext(c))
	if group == nil {
		return false
	}
	return group.ImageUseResponsesAPI
}

// buildOpenAIImagesResponsesRequest 将下游 images 请求转换为 Responses-API 的
// image_generation 工具请求体（上游 v0.1.146 实现，恢复备用）。
func buildOpenAIImagesResponsesRequest(parsed *OpenAIImagesRequest, toolModel string) ([]byte, error) {
	if parsed == nil {
		return nil, fmt.Errorf("parsed images request is required")
	}
	if parsed.MarkupImageURL != "" || parsed.MarkupUpload != nil || parsed.SVG != nil || parsed.FrameCount != nil || parsed.FrameDurationMS != nil {
		return nil, fmt.Errorf("markup, SVG author options and GIF frame controls require the native Images endpoint")
	}
	prompt := strings.TrimSpace(parsed.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	inputImages := make([]string, 0, len(parsed.InputImageURLs)+len(parsed.Uploads))
	for _, imageURL := range parsed.InputImageURLs {
		if trimmed := strings.TrimSpace(imageURL); trimmed != "" {
			inputImages = append(inputImages, trimmed)
		}
	}
	for _, upload := range parsed.Uploads {
		dataURL, err := openAIImageUploadToDataURL(upload)
		if err != nil {
			return nil, err
		}
		inputImages = append(inputImages, dataURL)
	}
	if parsed.IsEdits() && len(inputImages) == 0 {
		return nil, fmt.Errorf("image input is required")
	}

	req := []byte(`{"instructions":"","stream":true,"reasoning":{"effort":"medium","summary":"auto"},"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"model":"","store":false,"tool_choice":{"type":"image_generation"}}`)
	req, _ = sjson.SetBytes(req, "model", openAIImagesResponsesMainModelValue())
	req, _ = sjson.SetBytes(req, "instructions", openAIImagesVerbatimPromptInstructions)

	var inputBuf bytes.Buffer
	_, _ = inputBuf.WriteString(`[{"type":"message","role":"user","content":[{"type":"input_text","text":`)
	_, _ = inputBuf.Write(appendSJSONString(nil, prompt))
	_ = inputBuf.WriteByte('}')
	for _, imageURL := range inputImages {
		_, _ = inputBuf.WriteString(`,{"type":"input_image","image_url":`)
		_, _ = inputBuf.Write(appendSJSONString(nil, imageURL))
		_ = inputBuf.WriteByte('}')
	}
	_, _ = inputBuf.WriteString(`]}]`)
	req, _ = sjson.SetRawBytes(req, "input", inputBuf.Bytes())

	action := "generate"
	if parsed.IsEdits() || len(inputImages) > 0 {
		action = "edit"
	}
	tool := []byte(`{"type":"image_generation","action":"","model":""}`)
	tool, _ = sjson.SetBytes(tool, "action", action)
	tool, _ = sjson.SetBytes(tool, "model", strings.TrimSpace(toolModel))
	if shouldPassOpenAIImagesN(toolModel, parsed.N) {
		tool, _ = sjson.SetBytes(tool, "n", parsed.N)
	}

	for _, field := range []struct {
		path  string
		value string
	}{
		{path: "size", value: parsed.Size},
		{path: "quality", value: parsed.Quality},
		{path: "complexity", value: parsed.Complexity},
		{path: "background", value: parsed.Background},
		{path: "output_format", value: parsed.OutputFormat},
		{path: "moderation", value: parsed.Moderation},
		{path: "style", value: parsed.Style},
	} {
		if trimmed := strings.TrimSpace(field.value); trimmed != "" {
			tool, _ = sjson.SetBytes(tool, field.path, trimmed)
		}
	}
	if parsed.OutputCompression != nil {
		tool, _ = sjson.SetBytes(tool, "output_compression", *parsed.OutputCompression)
	}
	if parsed.PartialImages != nil {
		tool, _ = sjson.SetBytes(tool, "partial_images", *parsed.PartialImages)
	}

	maskImageURL := strings.TrimSpace(parsed.MaskImageURL)
	if parsed.MaskUpload != nil {
		dataURL, err := openAIImageUploadToDataURL(*parsed.MaskUpload)
		if err != nil {
			return nil, err
		}
		maskImageURL = dataURL
	}
	if maskImageURL != "" {
		tool, _ = sjson.SetBytes(tool, "input_image_mask.image_url", maskImageURL)
	}

	req, _ = sjson.SetRawBytes(req, "tools", []byte(`[]`))
	req, _ = sjson.SetRawBytes(req, "tools.-1", tool)
	return req, nil
}

func shouldPassOpenAIImagesN(model string, n int) bool {
	if n <= 1 {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(model), "dall-e-3")
}

func openAIImageUploadToDataURL(upload OpenAIImagesUpload) (string, error) {
	if len(upload.Data) == 0 {
		return "", fmt.Errorf("upload %q is empty", strings.TrimSpace(upload.FileName))
	}
	contentType := strings.TrimSpace(upload.ContentType)
	if contentType == "" {
		contentType = http.DetectContentType(upload.Data)
	}
	return "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(upload.Data), nil
}

// openAIImagesSelfBuiltRequestContextKey marks a request whose upstream body was
// fully constructed by buildOpenAIImagesResponsesRequest, i.e. tool_choice and the
// matching image_generation tool are always both present and never client-controlled.
type openAIImagesSelfBuiltRequestContextKey struct{}

func withOpenAIImagesSelfBuiltRequest(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIImagesSelfBuiltRequestContextKey{}, true)
}

func isOpenAIImagesSelfBuiltRequest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	selfBuilt, _ := ctx.Value(openAIImagesSelfBuiltRequestContextKey{}).(bool)
	return selfBuilt
}

func openAIImagesUpstreamErrorResponseBody(err *OpenAIImagesUpstreamError) []byte {
	if err == nil {
		return nil
	}
	body := []byte(`{"error":{"type":"","message":""}}`)
	body, _ = sjson.SetBytes(body, "error.type", err.clientErrorType())
	body, _ = sjson.SetBytes(body, "error.message", err.clientMessage())
	if code := strings.TrimSpace(err.Code); code != "" {
		body, _ = sjson.SetBytes(body, "error.code", code)
	}
	if param := strings.TrimSpace(err.Param); param != "" {
		body, _ = sjson.SetBytes(body, "error.param", param)
	}
	return body
}

const (
	openAIImagesOAuthUnavailableDefaultCooldown = 30 * time.Minute
	openAIImagesOAuthUnavailableReason          = "openai_images_oauth_tool_unavailable"
)

// shouldCoolOpenAIImagesToolForError decides whether an image_generation_unavailable
// verdict is durable enough to park the account's image tool for
// openAIImagesOAuthUnavailableCooldown.
//
// Only an upstream error frame that names the condition qualifies. A verdict the
// gateway synthesized from the model's plain-text reply does not: it merely says
// this prompt produced words instead of an image, which is prompt-dependent and
// happens on healthy accounts. Writing a 30-minute account-level cooldown from it
// is doubly wrong because the very same error is classified retryable
// (IsOpenAIImagesRetryableUpstreamError: status >= 500) and drives
// newOpenAIAccountFailoverError — so one such reply walks the pool and cools every
// account the retry touches.
//
// This mirrors the rule the alpha/search path already states in words: a
// tool-endpoint failure "仍允许本次请求换号，但不修改任何账号状态"
// (see shouldApplyOpenAIAlphaSearchAccountErrorSideEffects).
func shouldCoolOpenAIImagesToolForError(upstreamErr *OpenAIImagesUpstreamError) bool {
	return upstreamErr != nil && !upstreamErr.SynthesizedFromModelText
}

func (s *OpenAIGatewayService) coolOpenAIImagesOAuthTool(ctx context.Context, account *Account) {
	if s == nil || s.accountRepo == nil || account == nil || account.Platform != PlatformOpenAI {
		return
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	cooldown := openAIImagesOAuthUnavailableDefaultCooldown
	if s.settingService != nil {
		settings, err := s.settingService.GetOpenAIImagesOAuthUnavailableCooldownSettings(stateCtx)
		if err != nil {
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Images OAuth tool cooldown setting read failed error=%v", err)
		} else {
			cooldown = time.Duration(settings.CooldownMinutes) * time.Minute
		}
	}
	resetAt := time.Now().Add(cooldown)
	if err := s.accountRepo.SetModelRateLimit(stateCtx, account.ID, openAIImageGenerationRateLimitKey, resetAt, openAIImagesOAuthUnavailableReason); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Images OAuth tool cooldown write failed account_id=%d error=%v", account.ID, err)
		return
	}
	logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Images OAuth tool unavailable account_id=%d reset_in=%s", account.ID, time.Until(resetAt).Truncate(time.Second))
}

func (s *OpenAIGatewayService) handleOpenAIImagesOAuthResponseError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	requestedModel string,
	upstreamURL string,
	resp *http.Response,
	writerSizeBeforeResponse int,
	err error,
) error {
	responseWritten := c != nil && c.Writer != nil && OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeResponse
	if code, message, ok := OpenAIUpstreamStreamReadErrorDetails(err); ok {
		// A body transport failure after a successful HTTP status is retryable only
		// until real image output has reached the client. Keep the upstream headers
		// and request ID available to the failover/error passthrough path.
		headers := http.Header(nil)
		requestID := ""
		statusCode := http.StatusBadGateway
		if resp != nil {
			headers = resp.Header.Clone()
			requestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
		}
		kind := "failover"
		if responseWritten {
			kind = "retry_exhausted_failover"
		}
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:   opsUpstreamProxyID(account),
			ProxyName: opsUpstreamProxyName(account),
			Platform:  account.Platform, AccountID: account.ID, AccountName: account.Name,
			UpstreamStatusCode: statusCode, UpstreamRequestID: requestID, UpstreamURL: upstreamURL,
			Kind: kind, Message: message,
		})
		if responseWritten {
			return err
		}
		responseBody := []byte(fmt.Sprintf(`{"error":{"type":"upstream_error","code":%q,"message":%q}}`, code, message))
		shouldDisable := s.handleOpenAIAccountUpstreamError(ctx, account, statusCode, headers, responseBody, requestedModel)
		return s.newOpenAIAccountFailoverError(
			account,
			statusCode,
			headers,
			responseBody,
			message,
			shouldDisable,
			!shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode),
		)
	}
	var upstreamErr *OpenAIImagesUpstreamError
	if !errors.As(err, &upstreamErr) {
		return err
	}
	if isOpenAIImagesMainModelError(upstreamErr.StatusCode, openAIImagesUpstreamErrorResponseBody(upstreamErr)) {
		if !responseWritten {
			writeOpenAIImagesUpstreamErrorResponse(c, upstreamErr)
		}
		return err
	}

	retryable := IsOpenAIImagesRetryableUpstreamError(upstreamErr)
	kind := "http_error"
	if retryable {
		kind = "failover"
		if responseWritten {
			kind = "retry_exhausted_failover"
		}
	}

	requestID := strings.TrimSpace(upstreamErr.UpstreamRequestID)
	headers := http.Header(nil)
	if resp != nil {
		headers = resp.Header.Clone()
		if requestID == "" {
			requestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
		}
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamErr.StatusCode,
		UpstreamRequestID:  requestID,
		UpstreamURL:        upstreamURL,
		Kind:               kind,
		Message:            upstreamErr.clientMessage(),
	})

	responseBody := openAIImagesUpstreamErrorResponseBody(upstreamErr)
	if upstreamErr.Code == "image_generation_unavailable" {
		if shouldCoolOpenAIImagesToolForError(upstreamErr) {
			s.coolOpenAIImagesOAuthTool(ctx, account)
		}
		if responseWritten {
			return err
		}
		return s.newOpenAIAccountFailoverError(
			account,
			upstreamErr.StatusCode,
			headers,
			responseBody,
			upstreamErr.clientMessage(),
			false,
			false,
		)
	}
	if !retryable || responseWritten {
		return err
	}
	shouldDisable := s.handleOpenAIAccountUpstreamError(ctx, account, upstreamErr.StatusCode, headers, responseBody, requestedModel)
	return s.newOpenAIAccountFailoverError(
		account,
		upstreamErr.StatusCode,
		headers,
		responseBody,
		upstreamErr.clientMessage(),
		shouldDisable,
		!shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(upstreamErr.StatusCode),
	)
}

// forwardOpenAIImagesOAuthResponses 走上游 Responses 链路（image_generation 工具，
// 发往 /backend-api/codex/responses）。恢复自上游 v0.1.146 的 forwardOpenAIImagesOAuth，
// 共享响应处理器按二开签名传入 retryableEmptyOutput=false（保持上游不做空输出重试的行为）。
func (s *OpenAIGatewayService) forwardOpenAIImagesOAuthResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	parsed *OpenAIImagesRequest,
	channelMappedModel string,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()
	requestModel := strings.TrimSpace(parsed.Model)
	if mapped := strings.TrimSpace(channelMappedModel); mapped != "" {
		requestModel = mapped
	}
	if requestModel == "" {
		requestModel = "gpt-image-2"
	}
	if err := validateOpenAIImagesModel(requestModel); err != nil {
		return nil, err
	}
	upstreamModel := account.GetMappedModel(requestModel)
	if err := validateOpenAIImagesModel(upstreamModel); err != nil {
		return nil, err
	}
	direct := usesCodexDirectImages(upstreamModel) && !isOpenAIImagesForceResponses(ctx)
	beginUpstreamResponseModelObservation(c)
	SetOpsUpstreamModel(c, upstreamModel)
	uploadParts := make([]string, 0, len(parsed.Uploads))
	for _, upload := range parsed.Uploads {
		uploadParts = append(uploadParts, fmt.Sprintf("%s:%d", upload.ContentType, len(upload.Data)))
	}
	logger.LegacyPrintf(
		"service.openai_gateway",
		"[OpenAI] Images request routing (responses) request_model=%s endpoint=%s account_type=%s uploads=%d upload_parts=%v",
		requestModel,
		parsed.Endpoint,
		account.Type,
		len(parsed.Uploads),
		uploadParts,
	)
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx, s.openAIImageDrainTimeout())
	defer releaseUpstreamCtx()

	token, _, err := s.GetAccessToken(upstreamCtx, account)
	if err != nil {
		return nil, err
	}

	var responsesBody []byte
	var targetURL string
	if direct {
		responsesBody, targetURL, err = buildOpenAIImagesOAuthPayloadForContext(ctx, parsed, upstreamModel)
	} else {
		responsesBody, err = buildOpenAIImagesResponsesRequest(parsed, upstreamModel)
		targetURL = chatgptCodexURL
	}
	if err != nil {
		return nil, err
	}
	upstreamCtx = withOpenAIImagesSelfBuiltRequest(upstreamCtx)
	upstreamReq, err := s.buildUpstreamRequest(upstreamCtx, c, account, responsesBody, token, true, parsed.StickySessionSeed(), false)
	if err != nil {
		return nil, err
	}
	// 复用 Codex 认证、影子账号及指纹头；仅切换已构造请求的端点和响应协议。
	upstreamReq.URL, err = url.Parse(targetURL)
	if err != nil {
		return nil, err
	}
	// buildUpstreamRequest is shared with every text Responses call and tags the
	// request with HTTPUpstreamProfileOpenAI. This is an image route, so override
	// the profile here rather than in the shared builder; context.WithValue means
	// the later write wins.
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), s.openAIImagesUpstreamProfile(upstreamCtx)))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Accept", "text/event-stream")
	if direct {
		upstreamReq.Header.Del("OpenAI-Beta")
		if !parsed.Stream {
			upstreamReq.Header.Set("Accept", "application/json")
		}
	} else {
		upstreamReq.Header.Set("OpenAI-Beta", "responses=experimental")
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		safeErr := sanitizeUpstreamErrorMessage(err.Error())
		setOpsUpstreamError(c, 0, safeErr, "")
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: 0,
			UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
			Kind:               "request_error",
			Message:            safeErr,
		})
		return nil, fmt.Errorf("upstream request failed: %s", safeErr)
	}
	if resp == nil {
		return nil, fmt.Errorf("upstream request failed: empty response")
	}
	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		respBody = s.redactAgentIdentitySensitiveBody(upstreamCtx, account, respBody)
		if openAIImagesDirectLegacyResponsesFallback(direct, upstreamModel, resp.StatusCode) { // 二开：非 2.6 直调 404/405 保持合并前同号回退 Responses，见 openai_images_direct_fallback_fork.go
			return s.forwardOpenAIImagesOAuth(withOpenAIImagesForceResponses(ctx), c, account, parsed, channelMappedModel)
		}
		endpointUnavailable := resp.StatusCode == http.StatusMethodNotAllowed ||
			(resp.StatusCode == http.StatusNotFound && !isOpenAICompatibleModelNotFoundBody(respBody))
		if direct && parsed.IsEdits() && !isOpenAIImagesForceUnifiedGenerations(ctx) && endpointUnavailable {
			return s.forwardOpenAIImagesOAuth(withOpenAIImagesForceUnifiedGenerations(ctx), c, account, parsed, channelMappedModel)
		}
		if direct && !requiresCodexDirectImages(upstreamModel) && endpointUnavailable {
			return s.forwardOpenAIImagesOAuth(withOpenAIImagesForceResponses(ctx), c, account, parsed, channelMappedModel)
		}
		if !agentIdentityTaskRecoveryWasTried(ctx) && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
			expectedTaskID := account.GetCredential("task_id")
			if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
				return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
			}
			return s.forwardOpenAIImagesOAuth(markAgentIdentityTaskRecoveryTried(ctx), c, account, parsed, channelMappedModel)
		}
		resp.Body = io.NopCloser(bytes.NewReader(respBody))
		if !direct && isOpenAIImagesMainModelError(resp.StatusCode, respBody) {
			return s.handleOpenAIImagesErrorResponse(upstreamCtx, resp, c, account, upstreamModel)
		}
		upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
		upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
		if s.shouldFailoverOpenAIImagesUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody) { // 二开：纯 408 不换号，见 openai_images_request_timeout_fork.go
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
				Kind:               "failover",
				Message:            upstreamMsg,
			})
			shouldDisable := s.handleFailoverSideEffects(upstreamCtx, resp, account, respBody, upstreamModel)
			return nil, s.newOpenAIImagesAccountFailoverError( // 二开：额度耗尽的 429 保持合并前的同号重试，见 openai_images_rate_limit_fork.go
				ctx,
				account,
				resp.StatusCode,
				resp.Header,
				respBody,
				upstreamMsg,
				shouldDisable,
				!shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			)
		}
		return s.handleOpenAIImagesErrorResponse(upstreamCtx, resp, c, account, upstreamModel)
	}
	defer func() { _ = resp.Body.Close() }()

	var (
		usage            OpenAIUsage
		imageCount       int
		imageOutputSizes []string
		firstTokenMs     *int
	)
	// 与 handleOpenAIImagesOAuthResponseError 的比较端同口径：排除非流式 JSON
	// keepalive 心跳字节，避免 failover 第 2 轮起把上一轮心跳残留误判为已写响应。
	writerSizeBeforeResponse := OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c)
	if parsed.Stream {
		if direct {
			usage, imageCount, imageOutputSizes, firstTokenMs, err = s.handleOpenAIImagesStreamingResponse(resp, c, startTime, parsed)
		} else {
			usage, imageCount, imageOutputSizes, firstTokenMs, err = s.handleOpenAIImagesOAuthStreamingResponse(resp, c, startTime, parsed.ResponseFormat, openAIImagesStreamPrefix(parsed), upstreamModel, false)
		}
		if err != nil {
			if imageCount > 0 {
				return &OpenAIForwardResult{
					RequestID:                     resp.Header.Get("x-request-id"),
					UpstreamHeaders:               resp.Header,
					Usage:                         usage,
					Model:                         requestModel,
					UpstreamModel:                 upstreamModel,
					UpstreamEndpoint:              upstreamReq.URL.Path,
					UpstreamResponseModel:         observedUpstreamResponseModel(c),
					UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
					Stream:                        parsed.Stream,
					ResponseHeaders:               resp.Header.Clone(),
					Duration:                      time.Since(startTime),
					FirstTokenMs:                  firstTokenMs,
					ImageEndpoint:                 true,
					ImageCount:                    imageCount,
					ImageSize:                     parsed.SizeTier,
					ImageInputSize:                parsed.Size,
					ImageOutputSizes:              imageOutputSizes,
				}, err
			}
			return nil, s.handleOpenAIImagesOAuthResponseError(
				upstreamCtx,
				c,
				account,
				upstreamModel,
				safeUpstreamURL(upstreamReq.URL.String()),
				resp,
				writerSizeBeforeResponse,
				err,
			)
		}
	} else {
		if direct {
			usage, imageCount, imageOutputSizes, err = s.handleCodexDirectImagesNonStreamingResponse(resp, c, parsed)
		} else {
			usage, imageCount, imageOutputSizes, err = s.handleOpenAIImagesOAuthNonStreamingResponse(resp, c, parsed.ResponseFormat, requestModel, false)
		}
		if err != nil {
			return nil, s.handleOpenAIImagesOAuthResponseError(
				upstreamCtx,
				c,
				account,
				upstreamModel,
				safeUpstreamURL(upstreamReq.URL.String()),
				resp,
				writerSizeBeforeResponse,
				err,
			)
		}
	}
	imageCount = resolveBillableImageCount(imageCount, parsed.N, imageCountBillingEnabled(getAPIKeyFromContext(c)))
	return &OpenAIForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         requestModel,
		UpstreamModel:                 upstreamModel,
		UpstreamEndpoint:              upstreamReq.URL.Path,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		Stream:                        parsed.Stream,
		ResponseHeaders:               resp.Header.Clone(),
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		ImageEndpoint:                 true,
		ImageCount:                    imageCount,
		ImageSize:                     parsed.SizeTier,
		ImageInputSize:                parsed.Size,
		ImageOutputSizes:              imageOutputSizes,
	}, nil
}
