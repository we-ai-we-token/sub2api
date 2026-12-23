//go:build unit

package service

import (
	"io"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// 上游 v0.2.31（4f60f1373）在扫描器内部丢弃空 data 心跳，读协程的 lastReadAt 随之不再刷新：上游一直在发
// 心跳，满 stream_data_interval_timeout 却照样判超时换号，长静默的出图请求会被重跑一遍。
func TestOpenAISSEIdleHeartbeatForkEmptyDataKeepsStreamAlive(t *testing.T) {
	for name, heartbeat := range map[string]string{
		"bare empty data":           "data:\n\n",
		"named keepalive, no data":  "event: keepalive\ndata: \n\n",
		"json keepalive (official)": "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			recorder := newOpenAIResponseFlushRecorder()
			resultCh, errCh := runOpenAIResponseFlushTestAsync(recorder, reader, config.GatewayConfig{StreamDataIntervalTimeout: 1})

			for range 8 { // 静默约 2 秒，是空闲上限的两倍
				time.Sleep(250 * time.Millisecond)
				_, err := io.WriteString(writer, heartbeat)
				require.NoError(t, err)
			}
			_, err := io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			require.NoError(t, <-errCh)
			result := <-resultCh
			require.NotNil(t, result)
			require.Equal(t, 5, result.usage.InputTokens)
		})
	}
}

// 完全没有数据时仍要按空闲上限超时，不能因为上面的修复变成永不超时。
func TestOpenAISSEIdleHeartbeatForkSilentStreamStillTimesOut(t *testing.T) {
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	_, errCh := runOpenAIResponseFlushTestAsync(newOpenAIResponseFlushRecorder(), reader, config.GatewayConfig{StreamDataIntervalTimeout: 1})
	select {
	case err := <-errCh:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("silent upstream stream must hit the idle timeout")
	}
}
