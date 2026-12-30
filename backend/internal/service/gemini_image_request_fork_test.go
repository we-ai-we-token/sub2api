//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：GeminiMessagesCompatService 转发的生图请求保持合并前的账号冷却（gemini_image_request_fork.go）。
// 期望值取自合并前的判断原文，并在合并前的提交（backup/release-before-v0.2.33）上实跑核对过。

// geminiImageRequestForkMappings 是生产上在用的客户端模型名到账号映射后名字的几种组合。
var geminiImageRequestForkMappings = map[string]string{
	"gemini-nano-banana-3":       "gemini-nano-banana-3",
	"gemini-nano-banana-2.1":     "gemini-nano-banana-2.1",
	"gemini-3-pro-image-preview": "gemini-3-pro-image-preview",
	"gemini-3.0-pro-image":       "[A.s]nano-banana-pro",
	"gemini-3.1-flash-image":     "[A.s]nano-banana2",
	"gemini-3-pro-image":         "gemini-image-pro",
}

func geminiImageRequestForkAccount() *Account {
	account := geminiPoolModeAPIKeyAccount()
	mapping := map[string]any{"gemini-4-neon": "gemini-4-neon"}
	for from, to := range geminiImageRequestForkMappings {
		mapping[from] = to
	}
	account.Credentials["model_mapping"] = mapping
	return account
}

func TestGeminiForwardsImageRequest(t *testing.T) {
	type testCase struct {
		name      string
		requested string // 渠道映射前客户端发的名字（ctxkey.Model）
		models    []string
		body      string
		want      bool
	}
	const plain = `{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}`
	cases := []testCase{
		{name: "channel alias falls back to requested name", requested: "gemini-3-pro-image-preview", models: []string{"[A.s]nano-banana-pro", "[A.s]nano-banana-pro"}, body: plain, want: true},
		{name: "only the image record predicate matches", models: []string{"gemini-3-pro-image_4k"}, body: plain, want: true},
		{name: "only the upstream gate matches: nb3 variant", models: []string{"gemini-nano-banana-3-preview"}, body: plain, want: true},
		{name: "only the upstream gate matches: models/ prefix", models: []string{"models/gemini-3-pro-image"}, body: plain, want: true},
		{name: "alias asking for image modality", models: []string{"my-banana"}, body: `{"contents":[],"generationConfig":{"responseModalities":["TEXT","IMAGE"]}}`, want: true},
		{name: "alias with image config", models: []string{"my-banana"}, body: `{"contents":[],"generationConfig":{"imageConfig":{"imageSize":"4K"}}}`, want: true},
		{name: "text model", requested: "gemini-4-neon", models: []string{"gemini-4-neon", "gemini-4-neon"}, body: plain},
		{name: "text model without body", models: []string{"gemini-3.8-flash"}},
		{name: "text model talking about images", models: []string{"gemini-2.5-pro"}, body: `{"contents":[{"role":"user","parts":[{"text":"describe the image"},{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`},
	}
	for from, to := range geminiImageRequestForkMappings {
		cases = append(cases, testCase{name: "production: " + from + " -> " + to, models: []string{from, to}, body: plain, want: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newGeminiNativeTestContext(t)
			if tc.requested != "" {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, tc.requested))
			}
			require.Equal(t, tc.want, geminiForwardsImageRequest(c, []byte(tc.body), tc.models...))
		})
	}
	require.True(t, geminiForwardsImageRequest(nil, nil, "gemini-nano-banana-3"))
	require.False(t, geminiForwardsImageRequest(&gin.Context{}, nil, "gemini-4-neon"))
}

func geminiImageRequestForkTransportErrors() map[string]error {
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: "https://up.test/x", Err: err} }
	dial := func(errno syscall.Errno) error {
		return wrap(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)})
	}
	return map[string]error{
		"refused":     dial(syscall.ECONNREFUSED),
		"no_route":    dial(syscall.EHOSTUNREACH),
		"unreachable": dial(syscall.ENETUNREACH),
		"dns":         wrap(&net.DNSError{Err: "no such host", Name: "up.test", IsNotFound: true}),
		"proxy_auth":  wrap(errors.New("Proxy Authentication Required")),
		"eof":         wrap(io.ErrUnexpectedEOF),
		"reset":       wrap(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}),
		"timeout":     wrap(errors.New("net/http: timeout awaiting response headers")),
	}
}

// preMergeGeminiTransportCooldown 是合并前 GeminiMessagesCompatService.handleUpstreamTransportError 的冷却判断：
// classifyUpstreamTransportError(err) != upstreamTransportTransient 时停 gatewayTransportErrorTempUnschedDuration。
func preMergeGeminiTransportCooldown(err error) time.Duration {
	if classifyUpstreamTransportError(err) != upstreamTransportTransient {
		return 10 * time.Minute
	}
	return 0
}

func TestGeminiImageRequestFork_TransportCooldown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newContext := func(path, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		return c
	}
	native := func(action string, stream bool) func(*GeminiMessagesCompatService, string) error {
		return func(svc *GeminiMessagesCompatService, model string) error {
			c := newContext("/v1beta/models/"+model+":"+action, geminiTransportTestNativeBody)
			_, err := svc.ForwardNative(context.Background(), c, geminiImageRequestForkAccount(), model, action, stream, []byte(geminiTransportTestNativeBody))
			return err
		}
	}
	entries := map[string]func(*GeminiMessagesCompatService, string) error{
		"native":              native("generateContent", false),
		"native_stream":       native("streamGenerateContent", true),
		"native_count_tokens": native("countTokens", false),
		"chat": func(svc *GeminiMessagesCompatService, model string) error {
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"draw"}]}`
			_, err := svc.ForwardAsChatCompletions(context.Background(), newContext("/v1/chat/completions", body), geminiImageRequestForkAccount(), []byte(body))
			return err
		},
		"messages": func(svc *GeminiMessagesCompatService, model string) error {
			body := `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"draw"}]}`
			_, err := svc.Forward(context.Background(), newContext("/v1/messages", body), geminiImageRequestForkAccount(), []byte(body))
			return err
		},
	}

	run := func(t *testing.T, entry, model string, upstreamErr error, want time.Duration) {
		t.Helper()
		svc, httpStub, repo := newGeminiTransportErrorService(upstreamErr)
		before := time.Now()
		err := entries[entry](svc, model)
		after := time.Now()

		require.Equal(t, 1, httpStub.calls)
		if entry == "native_count_tokens" {
			require.NoError(t, err, "countTokens 用本地估算兜底")
		} else {
			requireGeminiTransportFailover(t, err)
		}
		if want == 0 {
			require.Zero(t, repo.calls)
			return
		}
		require.Equal(t, 1, repo.calls)
		require.Equal(t, geminiImageRequestForkAccount().ID, repo.lastID)
		require.WithinRange(t, repo.lastUntil, before.Add(want), after.Add(want))
		require.Equal(t, "upstream transport error (proxy/network): "+upstreamErr.Error(), repo.lastReason)
	}

	differsFromUpstream := 0
	for errName, upstreamErr := range geminiImageRequestForkTransportErrors() {
		upstream := classifyUpstreamTransportError(upstreamErr).cooldown()
		want := preMergeGeminiTransportCooldown(upstreamErr)
		if want != upstream {
			differsFromUpstream++
		}
		for entry := range entries {
			for model := range geminiImageRequestForkMappings {
				t.Run(entry+"/"+errName+"/"+model, func(t *testing.T) { run(t, entry, model, upstreamErr, want) })
			}
			t.Run(entry+"/"+errName+"/text_follows_upstream", func(t *testing.T) { run(t, entry, "gemini-4-neon", upstreamErr, upstream) })
		}
	}
	require.Positive(t, differsFromUpstream, "上游的冷却时长已与合并前相同时，这个 hook 可以删掉")
}

func TestGeminiImageRequestForkHookLines(t *testing.T) {
	for file, lines := range map[string]map[string]int{
		"gemini_upstream_transport_error.go": {
			"if cooldown := geminiTransportCooldown(ctx, classifyUpstreamTransportError(err)); cooldown > 0 {": 1,
		},
		"gemini_messages_compat_service.go": {
			"transportErr := s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, body, originalModel, mappedModel), c, account, err)":  1,
			"return nil, s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, geminiReq, originalModel, mappedModel), c, account, err)": 1,
			"s.handleUpstreamTransportError(": 2,
		},
		"gemini_chat_completions_compat_service.go": {
			"return nil, s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, geminiReq, originalModel, mappedModel), c, account, err)": 1,
			"s.handleUpstreamTransportError(": 1,
		},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for line, count := range lines {
			require.Equal(t, count, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
}
