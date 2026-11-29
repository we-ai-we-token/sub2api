package routes

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGatewayRoutesStampIngressStartBeforeBodyReadingMiddleware 钉住 gateway.go 里那一行二开 hook。
//
// 为什么要读源码：hook 是把上游的 `middleware.RejectConflictingRequestFields()` 包进
// `middleware.WithGatewayIngressStart(...)`，合并时那一行若取了上游版本，编译、路由和所有
// 行为用例都照常通过，只是生图记录的 auth_ms / total_ms 又悄悄不含客户端上传耗时。
//
// 时刻记在这个中间件之前，是因为它接走了原本由生图 handler 做的「读请求体」。覆盖不到的情况：
// 上游以后在它之前再加一个对所有分组读请求体的中间件——源码认不出来，合并时人工看
// `git diff <prev-tag> <new-tag> -- backend/internal/server/routes/gateway.go`。
func TestGatewayRoutesStampIngressStartBeforeBodyReadingMiddleware(t *testing.T) {
	routeSource, err := os.ReadFile("gateway.go")
	require.NoError(t, err)

	require.Regexp(t,
		regexp.MustCompile(`rejectConflictingFields := middleware\.WithGatewayIngressStart\(middleware\.RejectConflictingRequestFields\(`),
		string(routeSource),
		"gateway.go must wrap RejectConflictingRequestFields with WithGatewayIngressStart (see middleware/gateway_ingress_start_fork.go)")
}
