package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开生图记录的计时：上游 v0.2.24 起请求体由 RejectConflictingRequestFields 在 handler 之前读完，
// 「读请求体」这段时间要加回 auth_ms / total_ms（合并前它发生在 handler 里），不多不少。

func newImageRecordIngressForkContext(t *testing.T, path string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	return c
}

// markImageRecordBodyRead 用真实的两个 hook 在 context 上留下一段不短于 d 的「读请求体」耗时。
func markImageRecordBodyRead(t *testing.T, c *gin.Context, d time.Duration) time.Duration {
	t.Helper()
	middleware2.WithGatewayIngressStart(func(c *gin.Context) {
		time.Sleep(d)
		middleware2.MarkGatewayBodyReadDone(c)
	})(c)
	readDuration, ok := middleware2.GatewayBodyReadDuration(c)
	require.True(t, ok)
	require.GreaterOrEqual(t, readDuration, d)
	return readDuration
}

func TestImageGenerationRecord_BodyReadTimeIsAddedBack(t *testing.T) {
	c := newImageRecordIngressForkContext(t, "/v1/images/edits")
	readDuration := markImageRecordBodyRead(t, c, 20*time.Millisecond)

	handlerStart := time.Now()
	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart.Add(-readDuration)), "total_ms = handler time + exactly the body read time")
	require.Equal(t, readDuration.Milliseconds(), st.preHandlerMs)

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(c, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, 10+readDuration.Milliseconds(), *input.AuthMs, "auth_ms keeps meaning 'handler pre-routing time including the client upload'")
}

func TestImageGenerationRecord_WithoutBodyReadMarksKeepsHandlerStart(t *testing.T) {
	c := newImageRecordIngressForkContext(t, "/v1/images/edits")
	handlerStart := time.Now()
	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart))
	require.Zero(t, st.preHandlerMs)

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(c, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, int64(10), *input.AuthMs)

	// 只有起始时刻、没有读完时刻（例如中间件读体失败后中止）：量不到，不加。
	half := newImageRecordIngressForkContext(t, "/v1/images/edits")
	middleware2.WithGatewayIngressStart(func(*gin.Context) {})(half)
	_, ok := middleware2.GatewayBodyReadDuration(half)
	require.False(t, ok)
	// 没有起始时刻时，读完时刻也不记。
	orphan := newImageRecordIngressForkContext(t, "/v1/images/edits")
	middleware2.MarkGatewayBodyReadDone(orphan)
	_, ok = middleware2.GatewayBodyReadDuration(orphan)
	require.False(t, ok)
}

// 打点之前就早退的请求（审核拒绝、没抢到槽等）auth_ms 一直是 NULL，这条口径不变；
// total_ms 仍然含读请求体的时间（合并前这类请求也是在 handler 里读完请求体之后才早退的）。
func TestImageGenerationRecord_EarlyExitAuthMsStaysNil(t *testing.T) {
	c := newImageRecordIngressForkContext(t, "/v1/images/edits")
	readDuration := markImageRecordBodyRead(t, c, 5*time.Millisecond)

	handlerStart := time.Now()
	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart.Add(-readDuration)))
	input := buildImageGenerationRecordInput(c, st)
	require.Nil(t, input.AuthMs)
}

// 同一请求里两个时刻都只记第一次。
func TestGatewayBodyReadMarks_KeepFirstTimestamps(t *testing.T) {
	c := newImageRecordIngressForkContext(t, "/v1/images/edits")
	first := markImageRecordBodyRead(t, c, 5*time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	middleware2.WithGatewayIngressStart(func(c *gin.Context) { middleware2.MarkGatewayBodyReadDone(c) })(c)
	again, ok := middleware2.GatewayBodyReadDuration(c)
	require.True(t, ok)
	require.Equal(t, first, again)
}

// slowUploadBody 模拟慢上传：读到末尾之前先阻塞一段时间，并记下第一次被读的时刻。
type slowUploadBody struct {
	r         io.Reader
	delay     time.Duration
	firstRead time.Time
}

func (b *slowUploadBody) Read(p []byte) (int, error) {
	if b.firstRead.IsZero() {
		b.firstRead = time.Now()
		time.Sleep(b.delay)
	}
	return b.r.Read(p)
}

func (b *slowUploadBody) Close() error { return nil }

// 端到端走一遍真实的中间件顺序（白名单准入 → 字段歧义拒绝 → 后续中间件 → handler）。
//
// 断言都不依赖耗时上限，负载高的 CI 机器上也不会抖：
//   - 「请求体在 handler 开始计时之前就被读过了」是一个先后关系（上游读体前移带来的口径变化）；
//   - 加回之后 auth_ms / total_ms 不小于上传耗时，是下界；
//   - 加回的恰好是「读请求体」那一段：计时起点 = handler 入口 − 读请求体耗时，后面中间件花的
//     时间（这里故意让一个中间件睡一会儿）不在里面，是一个等式。
func TestImageGenerationRecord_UploadTimeSurvivesBodyReadingMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const uploadDelay = 120 * time.Millisecond
	const laterMiddlewareDelay = 40 * time.Millisecond

	type outcome struct {
		authMs, totalMs       int64
		bodyReadBeforeHandler bool
		startedAt             time.Time
		requestStart          time.Time
		readDuration          time.Duration
		measured              bool
	}
	run := func(rejectConflicting gin.HandlerFunc) outcome {
		var out outcome
		upload := &slowUploadBody{r: strings.NewReader(`{"model":"gpt-image-2","prompt":"a cat"}`), delay: uploadDelay}
		router := gin.New()
		router.Use(middleware2.GroupModelAllowlist(), rejectConflicting, func(c *gin.Context) {
			time.Sleep(laterMiddlewareDelay) // 合成路由 / 分组校验等后续中间件
			c.Next()
		})
		router.POST("/v1/images/edits", func(c *gin.Context) {
			requestStart := time.Now() // 与三个生图 handler 的第一行相同
			out.requestStart = requestStart
			out.bodyReadBeforeHandler = !upload.firstRead.IsZero() && upload.firstRead.Before(requestStart)
			out.readDuration, out.measured = middleware2.GatewayBodyReadDuration(c)
			st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, requestStart)
			out.startedAt = st.startedAt
			service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())
			input := buildImageGenerationRecordInput(c, st)
			require.NotNil(t, input.AuthMs)
			out.authMs, out.totalMs = *input.AuthMs, input.TotalMs
			c.Status(http.StatusNoContent)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
		req.Body = upload
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		return out
	}

	// 不加二开的包装：请求体在 handler 计时之前读完，且量不到读取耗时。
	plain := run(middleware2.RejectConflictingRequestFields())
	require.True(t, plain.bodyReadBeforeHandler, "premise: RejectConflictingRequestFields reads the body before the handler starts timing")
	require.False(t, plain.measured)
	require.True(t, plain.startedAt.Equal(plain.requestStart))

	got := run(middleware2.WithGatewayIngressStart(middleware2.RejectConflictingRequestFields()))
	require.True(t, got.bodyReadBeforeHandler)
	require.True(t, got.measured)
	require.GreaterOrEqual(t, got.readDuration, uploadDelay)
	require.GreaterOrEqual(t, got.authMs, uploadDelay.Milliseconds())
	require.GreaterOrEqual(t, got.totalMs, uploadDelay.Milliseconds())
	require.True(t, got.startedAt.Equal(got.requestStart.Add(-got.readDuration)),
		"only the body read is added back; time spent in later middlewares stays outside, as before the merge")
}

// 开了模型白名单的分组，合并前请求体就由白名单中间件先读，上传耗时本来不在 auth_ms / total_ms
// 里。现在也一样：白名单中间件读完之后，字段歧义中间件拿到的是已读好的请求体，量到的读取耗时
// 不包含那次上传。
func TestImageGenerationRecord_AllowlistGroupsKeepUploadOutsideLikeBefore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const uploadDelay = 300 * time.Millisecond
	upload := &slowUploadBody{r: strings.NewReader(`{"model":"gpt-image-2","prompt":"a cat"}`), delay: uploadDelay}
	var readDuration time.Duration
	var measured bool
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, Group: &service.Group{
			ID:             1,
			ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-image-2"}},
		}})
		c.Next()
	})
	router.Use(middleware2.GroupModelAllowlist(), middleware2.WithGatewayIngressStart(middleware2.RejectConflictingRequestFields()))
	router.POST("/v1/images/edits", func(c *gin.Context) {
		readDuration, measured = middleware2.GatewayBodyReadDuration(c)
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	req.Body = upload
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.False(t, upload.firstRead.IsZero(), "premise: the allowlist middleware read the upload")
	require.True(t, measured)
	// 已读好的请求体再「读」一次只是取回同一块内存；上界留了一半的余量，远离抖动。
	require.Less(t, readDuration, uploadDelay/2, "the upload happened in the allowlist middleware, so it is not part of the measured read")
}

// composite 分组经过合成路由中间件的链（/v1/images/*）：合并前请求体由那个中间件在 handler 之前
// 读完，不在计时区间内，照旧不加。Gemini 原生链（/v1beta）上合并前由 handler 读，照常加。
func TestImageGenerationRecord_CompositeRouteGroupsKeepUploadOutsideLikeBefore(t *testing.T) {
	composite := &service.APIKey{ID: 1, Group: &service.Group{ID: 1, Platform: service.PlatformComposite}}

	c := newImageRecordIngressForkContext(t, "/v1/images/edits")
	markImageRecordBodyRead(t, c, 5*time.Millisecond)
	handlerStart := time.Now()
	st := newImageGenerationRecordState(c, composite, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart))
	require.Zero(t, st.preHandlerMs)

	native := newImageRecordIngressForkContext(t, "/v1beta/models/gemini-3-pro-image-preview:generateContent")
	readDuration := markImageRecordBodyRead(t, native, 5*time.Millisecond)
	handlerStart = time.Now()
	st = newImageGenerationRecordState(native, composite, service.PlatformGemini, "gemini-3-pro-image-preview", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart.Add(-readDuration)))
}

// 异步生图任务（/v1/images/*/async）用 c.Copy() 重入同步 handler，两个时刻会随 Keys 一起被拷贝。
// 异步行只计后台执行这一段：提交请求读请求体的时间不能加进来。
func TestImageGenerationRecord_AsyncTaskReentryIgnoresBodyReadTime(t *testing.T) {
	c := newImageRecordIngressForkContext(t, "/v1/images/generations/async")
	markImageRecordBodyRead(t, c, 5*time.Millisecond)

	// 用真实的任务上下文构造函数：它负责 c.Copy() 与 MarkImagesAsyncManaged，
	// 以后合并若丢了那一行标记，这条用例会红。
	taskCtx, _, cancel, err := newAsyncImageContext(c, []byte(`{"model":"gpt-image-2","prompt":"a cat"}`), time.Minute)
	require.NoError(t, err)
	defer cancel()
	_, copied := middleware2.GatewayBodyReadDuration(taskCtx)
	require.True(t, copied, "premise: c.Copy() carries the marks into the task context; otherwise the guard under test is dead code")

	handlerStart := time.Now()
	st := newImageGenerationRecordState(taskCtx, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart), "async rows measure the background execution only")
	require.Zero(t, st.preHandlerMs)

	service.SetOpsLatencyMs(taskCtx, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(taskCtx, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, int64(10), *input.AuthMs)
}
