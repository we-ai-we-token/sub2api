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

// 二开生图记录的计时起点：上游 v0.2.24 起请求体由 RejectConflictingRequestFields 在 handler
// 之前读完，auth_ms / total_ms 必须从读体之前算起，否则「客户端上传慢」从记录里整段消失。

func newImageRecordIngressForkContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	return c
}

func TestImageGenerationRecord_IngressStartCoversPreHandlerTime(t *testing.T) {
	c := newImageRecordIngressForkContext(t)
	middleware2.WithGatewayIngressStart(func(*gin.Context) {})(c)
	ingress, ok := middleware2.GatewayIngressStart(c)
	require.True(t, ok)

	// handler 入口比入口时刻晚 2s：这 2s 就是中间件读客户端上传体的时间。
	handlerStart := ingress.Add(2 * time.Second)
	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(ingress), "total_ms must be measured from before the body was read")
	require.Equal(t, int64(2000), st.preHandlerMs)

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(c, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, int64(2010), *input.AuthMs, "auth_ms keeps meaning 'handler pre-routing time including the client upload'")
}

func TestImageGenerationRecord_WithoutIngressStartKeepsHandlerStart(t *testing.T) {
	c := newImageRecordIngressForkContext(t)
	handlerStart := time.Now()
	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart))
	require.Zero(t, st.preHandlerMs)

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(c, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, int64(10), *input.AuthMs)
}

// 打点之前就早退的请求（审核拒绝、没抢到槽等）auth_ms 一直是 NULL，这条口径不变。
func TestImageGenerationRecord_EarlyExitAuthMsStaysNil(t *testing.T) {
	c := newImageRecordIngressForkContext(t)
	middleware2.WithGatewayIngressStart(func(*gin.Context) {})(c)
	ingress, _ := middleware2.GatewayIngressStart(c)

	st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, ingress.Add(time.Second))
	require.True(t, st.startedAt.Equal(ingress), "total_ms of early-exit rows still starts before the upload")
	input := buildImageGenerationRecordInput(c, st)
	require.Nil(t, input.AuthMs)
}

// 同一请求里只记第一次：白名单中间件在多条链上复用同一个包装，不能被后挂的覆盖。
func TestWithGatewayIngressStart_KeepsFirstTimestamp(t *testing.T) {
	c := newImageRecordIngressForkContext(t)
	wrapped := middleware2.WithGatewayIngressStart(func(*gin.Context) {})
	wrapped(c)
	first, ok := middleware2.GatewayIngressStart(c)
	require.True(t, ok)
	time.Sleep(5 * time.Millisecond)
	wrapped(c)
	second, _ := middleware2.GatewayIngressStart(c)
	require.True(t, second.Equal(first))

	_, ok = middleware2.GatewayIngressStart(newImageRecordIngressForkContext(t))
	require.False(t, ok)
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

// 端到端走一遍真实的中间件顺序（白名单准入 → 字段歧义拒绝 → handler）。
//
// 断言都不依赖耗时上限，负载高的 CI 机器上也不会抖：
//   - 「请求体在 handler 开始计时之前就被读过了」是一个先后关系（这就是上游读体前移带来的口径
//     变化，也说明不加锚点时上传耗时必然落在计时区间之外）；
//   - 加上锚点后 auth_ms / total_ms 不小于上传耗时，是下界。
func TestImageGenerationRecord_UploadTimeSurvivesBodyReadingMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const uploadDelay = 120 * time.Millisecond

	run := func(rejectConflicting gin.HandlerFunc) (authMs, totalMs int64, bodyReadBeforeHandler bool) {
		upload := &slowUploadBody{r: strings.NewReader(`{"model":"gpt-image-2","prompt":"a cat"}`), delay: uploadDelay}
		router := gin.New()
		router.Use(middleware2.GroupModelAllowlist(), rejectConflicting)
		router.POST("/v1/images/edits", func(c *gin.Context) {
			requestStart := time.Now() // 与三个生图 handler 的第一行相同
			bodyReadBeforeHandler = !upload.firstRead.IsZero() && upload.firstRead.Before(requestStart)
			st := newImageGenerationRecordState(c, nil, service.PlatformOpenAI, "gpt-image-2", false, requestStart)
			service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())
			input := buildImageGenerationRecordInput(c, st)
			require.NotNil(t, input.AuthMs)
			authMs, totalMs = *input.AuthMs, input.TotalMs
			c.Status(http.StatusNoContent)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
		req.Body = upload
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		return authMs, totalMs, bodyReadBeforeHandler
	}

	_, _, readBefore := run(middleware2.RejectConflictingRequestFields())
	require.True(t, readBefore, "premise: RejectConflictingRequestFields reads the body before the handler starts timing")

	authMs, totalMs, readBefore := run(middleware2.WithGatewayIngressStart(middleware2.RejectConflictingRequestFields()))
	require.True(t, readBefore)
	require.GreaterOrEqual(t, authMs, uploadDelay.Milliseconds())
	require.GreaterOrEqual(t, totalMs, uploadDelay.Milliseconds())
}

// 开了模型白名单的分组，合并前请求体就由白名单中间件先读，上传耗时本来不在 auth_ms / total_ms
// 里。时刻记在白名单之后，这一点保持不变：请求体被读的时刻早于记下的入口时刻。
func TestImageGenerationRecord_AllowlistGroupsKeepUploadOutsideLikeBefore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upload := &slowUploadBody{r: strings.NewReader(`{"model":"gpt-image-2","prompt":"a cat"}`), delay: 30 * time.Millisecond}
	var readBeforeStamp, stamped bool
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
		ingress, ok := middleware2.GatewayIngressStart(c)
		stamped = ok
		readBeforeStamp = ok && !upload.firstRead.IsZero() && upload.firstRead.Before(ingress)
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	req.Body = upload
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.True(t, stamped)
	require.True(t, readBeforeStamp, "the allowlist middleware reads the upload before the stamp, so it stays outside auth_ms / total_ms as before the merge")
}

// 异步生图任务（/v1/images/*/async）用 c.Copy() 重入同步 handler，入口时刻会随 Keys 一起被拷贝。
// 异步行只计后台执行这一段：提交请求的上传 / 审核 / 建任务耗时不能并进来。
func TestImageGenerationRecord_AsyncTaskReentryIgnoresIngressStart(t *testing.T) {
	c := newImageRecordIngressForkContext(t)
	middleware2.WithGatewayIngressStart(func(*gin.Context) {})(c)
	ingress, ok := middleware2.GatewayIngressStart(c)
	require.True(t, ok)

	// 用真实的任务上下文构造函数：它负责 c.Copy() 与 MarkImagesAsyncManaged，
	// 以后合并若丢了那一行标记，这条用例会红。
	taskCtx, _, cancel, err := newAsyncImageContext(c, []byte(`{"model":"gpt-image-2","prompt":"a cat"}`), time.Minute)
	require.NoError(t, err)
	defer cancel()
	_, copied := middleware2.GatewayIngressStart(taskCtx)
	require.True(t, copied, "premise: c.Copy() carries the ingress stamp into the task context; otherwise the guard under test is dead code")

	handlerStart := ingress.Add(2 * time.Second)
	st := newImageGenerationRecordState(taskCtx, nil, service.PlatformOpenAI, "gpt-image-2", false, handlerStart)
	require.True(t, st.startedAt.Equal(handlerStart), "async rows measure the background execution only")
	require.Zero(t, st.preHandlerMs)

	service.SetOpsLatencyMs(taskCtx, service.OpsAuthLatencyMsKey, 10)
	input := buildImageGenerationRecordInput(taskCtx, st)
	require.NotNil(t, input.AuthMs)
	require.Equal(t, int64(10), *input.AuthMs)
}
