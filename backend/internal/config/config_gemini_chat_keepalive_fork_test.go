package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 二开：gateway.gemini_chat_keepalive_enabled 默认开启，且与 gateway.stream_keepalive_interval 互不影响。
func TestLoadDefaultGeminiChatKeepaliveEnabled(t *testing.T) {
	resetViperWithJWTSecret(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, cfg.Gateway.GeminiChatKeepaliveEnabled)
}

func TestLoadGeminiChatKeepaliveDisabledFromEnv(t *testing.T) {
	resetViperWithJWTSecret(t)
	t.Setenv("GATEWAY_GEMINI_CHAT_KEEPALIVE_ENABLED", "false")
	cfg, err := Load()
	require.NoError(t, err)
	require.False(t, cfg.Gateway.GeminiChatKeepaliveEnabled)
	require.Equal(t, 10, cfg.Gateway.StreamKeepaliveInterval)
}

func TestLoadGeminiChatKeepaliveIndependentOfStreamKeepaliveInterval(t *testing.T) {
	resetViperWithJWTSecret(t)
	t.Setenv("GATEWAY_STREAM_KEEPALIVE_INTERVAL", "0")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 0, cfg.Gateway.StreamKeepaliveInterval)
	require.True(t, cfg.Gateway.GeminiChatKeepaliveEnabled)
}
