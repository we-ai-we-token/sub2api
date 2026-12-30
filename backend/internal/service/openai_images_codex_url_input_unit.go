//go:build unit

package service

import (
	"net/http"
	"testing"
)

// SetOpenAIImagesInputURLTransportForTest 给 handler 包的用例换掉参考图下载客户端的 Transport，用例结束自动还原。
// guarded 是默认客户端自己的 Transport，私网地址、重定向到私网这类用例继续交给它做地址校验。
func SetOpenAIImagesInputURLTransportForTest(t testing.TB, wrap func(guarded http.RoundTripper) http.RoundTripper) {
	t.Helper()
	previous := openAIImagesInputURLClient
	t.Cleanup(func() { openAIImagesInputURLClient = previous })
	client := *defaultImageDownloadHTTPClient()
	client.Transport = wrap(client.Transport)
	openAIImagesInputURLClient = func() *http.Client { return &client }
}
