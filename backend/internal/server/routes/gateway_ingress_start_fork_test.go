package routes

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGatewayRoutesMeasureBodyReadForImageRecords 钉住生图记录计时用的两行二开 hook。
//
// 为什么要读源码：
//   - gateway.go 里是把上游的 `middleware.RejectConflictingRequestFields()` 包进
//     `middleware.WithGatewayIngressStart(...)`；
//   - middleware/request_field_conflict.go 里是在读完请求体之后加一行
//     `MarkGatewayBodyReadDone(c)`。
//
// 合并时任何一行取了上游版本，编译、路由和所有行为用例都照常通过，只是生图记录的
// auth_ms / total_ms 又悄悄不含客户端上传耗时。
//
// 覆盖不到的情况：上游以后在这个中间件之前再加一个对所有分组读请求体的中间件——源码认不出来，
// 合并时人工看 `git diff <prev-tag> <new-tag> -- backend/internal/server/routes/gateway.go`。
func TestGatewayRoutesMeasureBodyReadForImageRecords(t *testing.T) {
	routeSource, err := os.ReadFile("gateway.go")
	require.NoError(t, err)
	require.Regexp(t,
		regexp.MustCompile(`rejectConflictingFields := middleware\.WithGatewayIngressStart\(middleware\.RejectConflictingRequestFields\(`),
		string(routeSource),
		"gateway.go must wrap RejectConflictingRequestFields with WithGatewayIngressStart (see middleware/gateway_ingress_start_fork.go)")

	middlewareSource, err := os.ReadFile("../middleware/request_field_conflict.go")
	require.NoError(t, err)
	// 位置也要对：在请求体读完之后、字段歧义扫描之前，这样量到的只是「读」这一段。
	require.Regexp(t,
		regexp.MustCompile(`(?s)httputil\.ReadRequestBodyWithPrealloc\(c\.Request\).*?MarkGatewayBodyReadDone\(c\).*?requestmodel\.ConflictingField\(`),
		string(middlewareSource),
		"request_field_conflict.go must mark the body-read time right after reading the body (see gateway_ingress_start_fork.go)")
}
