package routes

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGatewayRoutesStampIngressStartBeforeBodyReadingMiddleware 钉住两件事：
//  1. gateway.go 里那一行二开 hook；
//  2. rejectConflictingFields（对所有分组读请求体）的每个挂载点前面都紧挨着白名单准入。
//
// 为什么要读源码：hook 是把上游的 `middleware.GroupModelAllowlist()` 包进
// `middleware.WithGatewayIngressStart(...)`，合并时那一行若取了上游版本，编译、路由和所有
// 行为用例都照常通过，只是生图记录的 auth_ms / total_ms 又悄悄不含客户端上传耗时。
//
// 上游两条源码守卫各管一半，都不是第 2 条要的方向：
//   - TestGatewayRoutesGroupModelAllowlistMountedOnEveryGatewayRoute：按链名断言每条网关链都挂了白名单；
//   - TestGatewayRoutesRejectConflictingFieldsMountedOnEveryGatewayRoute：每处白名单后面紧跟
//     rejectConflictingFields（白名单 ⇒ 后面有读体中间件）。
//
// 反方向上游没有断言：在一条不挂白名单的链上、或在白名单之前再挂一次 rejectConflictingFields，
// 上面两条都不红，锚点却落到读体之后。
//
// 仍然覆盖不到：上游在白名单之前新增一个别的读体中间件。源码计数认不出来，合并时人工看
// `git diff <prev-tag> <new-tag> -- backend/internal/server/routes/gateway.go`。
// 另外，上游若在 gateway.go 的注释里写出 rejectConflictingFields 这个标识符，第 2 条会误红
// （上游自己的用例对 groupModelAllowlist 有同样的脆弱性），当作合并提醒处理即可。
func TestGatewayRoutesStampIngressStartBeforeBodyReadingMiddleware(t *testing.T) {
	routeSource, err := os.ReadFile("gateway.go")
	require.NoError(t, err)
	source := string(routeSource)

	require.Regexp(t,
		regexp.MustCompile(`groupModelAllowlist := middleware\.WithGatewayIngressStart\(middleware\.GroupModelAllowlist\(`),
		source,
		"gateway.go must wrap the allowlist middleware with WithGatewayIngressStart (see middleware/gateway_ingress_start_fork.go)")

	conflictUses := regexp.MustCompile(`\brejectConflictingFields\b`).FindAllStringIndex(source, -1)
	rightAfterAllowlist := regexp.MustCompile(`\bgroupModelAllowlist(\)\s+\w+\.Use\(|, )rejectConflictingFields\b`).FindAllStringIndex(source, -1)
	// conflictUses 里有一处是变量定义本身。
	require.Len(t, rightAfterAllowlist, len(conflictUses)-1,
		"every rejectConflictingFields mount must sit right after groupModelAllowlist, otherwise the body is read before the ingress stamp")
}
