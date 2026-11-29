package middleware

import (
	"time"

	"github.com/gin-gonic/gin"
)

// 二开：网关链上「第一个可能读请求体的中间件」之前的时刻。
//
// 上游 v0.2.24（2b67d1ede）新增的 RejectConflictingRequestFields 对所有分组在 handler 之前
// 把请求体读完。生图 handler 第一行的 requestStart 因此落在「客户端上传完成之后」，二开生图
// 记录的 auth_ms / total_ms 静默丢掉了上传耗时——而 auth_ms 正是判断「慢在客户上传」的那一列。
//
// 这里把计时锚点记在分组白名单准入之前：它紧跟 apiKeyAuth，是每条网关链上第一个可能读请求体
// 的中间件。由 handler/image_generation_recorder.go 取用，别处不读这个值。
//
// 与合并前口径的关系：
//   - 没开模型白名单、也不是 composite 的分组（生图分组基本都是）：合并前请求体由 handler 自己读，
//     auth_ms / total_ms 含上传；现在仍然含，只是多算了白名单准入、字段歧义扫描这几个中间件的
//     处理时间（对 30MB 的请求体是几十毫秒量级）。
//   - 开了模型白名单或 composite 的分组：合并前请求体就已经由这些中间件先读掉，上传耗时本来不在
//     这两列里；现在统一算进来，所有分组口径一致。
const gatewayIngressStartKey = "fork_gateway_ingress_start"

// WithGatewayIngressStart 包一层 next：先记下当前时刻（同一请求只记第一次），再执行 next。
// 用包装而不是独立中间件，是为了不改各条网关链的挂载顺序——上游用例按字面量钉死了那些链。
func WithGatewayIngressStart(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, exists := c.Get(gatewayIngressStartKey); !exists {
			c.Set(gatewayIngressStartKey, time.Now())
		}
		next(c)
	}
}

// GatewayIngressStart 返回 WithGatewayIngressStart 记录的时刻；未挂载时 ok 为 false。
func GatewayIngressStart(c *gin.Context) (time.Time, bool) {
	if c == nil {
		return time.Time{}, false
	}
	v, exists := c.Get(gatewayIngressStartKey)
	if !exists {
		return time.Time{}, false
	}
	t, ok := v.(time.Time)
	if !ok || t.IsZero() {
		return time.Time{}, false
	}
	return t, true
}
