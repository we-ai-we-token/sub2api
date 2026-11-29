//go:build unit

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开 codex images 端点（OAuth 账号 + Group.ImageUseResponsesAPI=false）上的安全拒绝也要写进
// 风控中心。上游 75e6df8f4 的用例只覆盖 API Key 原生链路；这条链路的流式出口走通用错误出口，
// 合并后一度完全不留证（见 service/openai_images_safety_refusal_fork.go）。
func TestOpenAIGatewayHandlerImages_CodexEndpointSafetyRefusalRecordedInRiskControl(t *testing.T) {
	const refusal = `{"error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"Your request was rejected by the safety system."}}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{"stream", `{"model":"gpt-image-2","prompt":"draw a forbidden thing","stream":true}`},
		{"non_stream", `{"model":"gpt-image-2","prompt":"draw a forbidden thing"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			groupID := int64(2621)
			accountRepo := openAIImagesFailoverAccountRepo{accounts: []service.Account{{
				ID:          1,
				Name:        "image-oauth",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{"access_token": "token-1", "chatgpt_account_id": "acct-1"},
			}}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			gatewayService := service.NewOpenAIGatewayService(
				accountRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil,
				&openAIImagesStaticHTTPUpstream{status: http.StatusBadRequest, body: refusal},
				nil, nil, nil, nil, nil, nil, nil, nil,
			)
			billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingService.Stop)
			h := NewOpenAIGatewayHandler(
				gatewayService,
				nil,
				service.NewConcurrencyService(nil),
				billingService,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
				nil, nil, nil, nil, nil,
				cfg,
			)
			repo := &contentModerationHandlerTestRepo{}
			h.contentModerationService = service.NewContentModerationService(
				&contentModerationHandlerSettingRepo{values: map[string]string{
					service.SettingKeyRiskControlEnabled:      "true",
					service.SettingKeyContentModerationConfig: `{"enabled":false,"mode":"off","all_groups":true}`,
				}},
				repo, nil, nil, nil, nil, nil, nil,
			)

			ctx := context.WithValue(context.Background(), ctxkey.RequestID, "gateway-req-codex-safety")
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(tc.body))).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = req
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
				ID:      99,
				Name:    "codex-key",
				GroupID: &groupID,
				// ImageUseResponsesAPI=false：二开 codex images 端点链路（生产分组 4/6/21）。
				Group: &service.Group{ID: groupID, Name: "codex-img-group", AllowImageGeneration: true, ImageUseResponsesAPI: false},
				User:  &service.User{ID: 100, Email: "user@example.com"},
			})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})

			h.Images(c)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.True(t, gjson.ValidBytes(rec.Body.Bytes()), "the refusal must be written exactly once: %s", rec.Body.String())
			require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "safety system")

			require.Eventually(t, func() bool { return len(repo.logSnapshot()) == 1 }, 2*time.Second, 10*time.Millisecond)
			log := repo.logSnapshot()[0]
			require.Equal(t, service.ContentModerationActionImageSafety, log.Action)
			require.Equal(t, service.ContentModerationModeRiskControlLogOnly, log.Mode)
			require.Equal(t, "gateway-req-codex-safety", log.RequestID)
			require.Equal(t, "codex-img-group", log.GroupName)
			require.Equal(t, "draw a forbidden thing", log.InputExcerpt)
			require.Contains(t, log.Error, "safety system")
		})
	}
}
