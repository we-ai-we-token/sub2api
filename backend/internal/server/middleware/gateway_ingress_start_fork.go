package middleware

import (
	"time"

	"github.com/gin-gonic/gin"
)

// 二开：量出「RejectConflictingRequestFields 读请求体」花了多久，供生图记录计时用。
//
// 上游 v0.2.24（2b67d1ede）新增的 RejectConflictingRequestFields 对所有分组在 handler 之前
// 把请求体读完——这一步原本是生图 handler 自己做的。handler 第一行的 requestStart 因此落在
// 「客户端上传完成之后」，二开生图记录的 auth_ms / total_ms 静默丢掉了上传耗时，而 auth_ms
// 正是判断「慢在客户上传」的那一列。
//
// 这里只补回被挪走的那一段、不多不少：在该中间件之前记一个时刻（gateway.go 里包在它外面），
// 在它读完请求体的那一行之后再记一个时刻（request_field_conflict.go 里一行 hook），两者之差
// 就是原本发生在 handler 里的那次读取。handler/image_generation_recorder.go 把这段时间加回
// auth_ms / total_ms，别处不读这两个值。字段歧义扫描和后面几个中间件的处理时间不算在内
// （合并前计时从 handler 入口开始，本来就不含它们）。
//
// 请求体若在更早的中间件里已经读过（开了模型白名单的分组由白名单中间件读），这里量到的近似
// 为 0，与合并前一致——那类分组的上传耗时本来就不在这两列里。
const (
	gatewayIngressStartKey = "fork_gateway_ingress_start"
	gatewayBodyReadDoneKey = "fork_gateway_body_read_done"
)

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

// MarkGatewayBodyReadDone 在 RejectConflictingRequestFields 读完请求体之后调用，记下读完的时刻
// （同一请求只记第一次；没有起始时刻时不记）。只写 context，不影响请求处理。
func MarkGatewayBodyReadDone(c *gin.Context) {
	if c == nil {
		return
	}
	if _, exists := c.Get(gatewayIngressStartKey); !exists {
		return
	}
	if _, exists := c.Get(gatewayBodyReadDoneKey); exists {
		return
	}
	c.Set(gatewayBodyReadDoneKey, time.Now())
}

// GatewayBodyReadDuration 返回 RejectConflictingRequestFields 读请求体所花的时间；
// 两个时刻有一个没记到时 ok 为 false。
func GatewayBodyReadDuration(c *gin.Context) (time.Duration, bool) {
	if c == nil {
		return 0, false
	}
	startValue, exists := c.Get(gatewayIngressStartKey)
	if !exists {
		return 0, false
	}
	doneValue, exists := c.Get(gatewayBodyReadDoneKey)
	if !exists {
		return 0, false
	}
	start, ok := startValue.(time.Time)
	if !ok || start.IsZero() {
		return 0, false
	}
	done, ok := doneValue.(time.Time)
	if !ok || done.Before(start) {
		return 0, false
	}
	return done.Sub(start), true
}
