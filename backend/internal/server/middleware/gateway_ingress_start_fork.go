package middleware

import (
	"time"

	"github.com/gin-gonic/gin"
)

// 二开：生图记录计时用的入口时刻。
//
// 上游 v0.2.24（2b67d1ede）新增的 RejectConflictingRequestFields 对所有分组在 handler 之前
// 把请求体读完——这一步原本是生图 handler 自己做的。handler 第一行的 requestStart 因此落在
// 「客户端上传完成之后」，二开生图记录的 auth_ms / total_ms 静默丢掉了上传耗时，而 auth_ms
// 正是判断「慢在客户上传」的那一列。
//
// 这里把时刻记在 RejectConflictingRequestFields 之前（gateway.go 里包在它外面），由
// handler/image_generation_recorder.go 取用，别处不读这个值。这样两列的口径回到合并前：
// 「读请求体」这段时间在不在里面，和合并前一致——
//   - 普通分组：合并前由 handler 读，在里面；现在由这个中间件读，仍在里面。
//   - 开了模型白名单的分组：合并前请求体由白名单中间件先读，不在里面；白名单中间件排在
//     这个时刻之前，现在仍不在里面。
//
// 与合并前仍有的差别：多算了这个中间件扫描请求体和它后面两个中间件的处理时间（30MB 的请求体
// 是几十毫秒量级）；composite 分组合并前由合成路由中间件先读、不在里面，现在在里面（生产没有
// composite 分组）。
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
