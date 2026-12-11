# Gemini Nano Banana 3（8K 分辨率档位与多图层/多图返回）实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在不改变任何既有 OpenAI / Grok / Antigravity / Gemini 1K–4K 生图链路客户端可见字节的前提下，端到端支持 Gemini Nano Banana 3 的 8K 收费档位与多图层/多图返回按张计费（覆盖 `/v1beta/models` 与 Gemini `/v1/images/*` 透传链路），并完成大包性能与生产配置加固。

**Architecture:** 共享 `ClassifyImageBillingTier` / `NormalizeImageBillingTierOrDefault` / `ResolveImageBillingSize` 保持 3 档逐字节不变；新增 Gemini 专属 4 档面积分级器与多图/SVG 轻量指纹 multiset-max 计数器集中在独立 `_fork.go` 文件中，经 `ForwardResult.ImageSizeByPixelArea` / `OpenAIForwardResult.ImageSizeByPixelArea` 与 `InflightEstimateRequest.ImageAllow8K` 精确隔离生效边界；定价走方案 A（渠道/分组逐模型 `intervals`，无 `groups.image_price_8k` 列）。

**Tech Stack:** Go 1.27 (`gin`, `tidwall/gjson`, `image.DecodeConfig`, PostgreSQL migration), Vue 3 + TypeScript + Vitest + pnpm 9, Caddy v2.

**Spec:** `docs/superpowers/specs/2026-12-11-gemini-nb3-8k-multilayer-design.md`

---

## Global Constraints

- 严格遵守 `image-path-byte-exact.md`：OpenAI `/v1/images/*`、OpenAI Responses、Grok `/v1/images/*`、Antigravity、以及既有 Gemini 1K/2K/4K 单图路径的状态码、响应头、响应体字节、换号/重试语义零变化；交付前必须做基线提交 `38ef6ae91` 与工作树的双 worktree 逐字节对比验证。
- 禁止修改共享 `ClassifyImageBillingTier`、`NormalizeImageBillingTierOrDefault`、`ResolveImageBillingSize`、`openAIImageSizeTierOrder`、`isOpenAIImageGenerationModel`、`isImageGenerationModel`、`handler/openai_images.go`、`forwardOpenAIImagesAPIKey`。
- 数据库 `usage_logs` 约 1 亿行：新增 CHECK 约束必须带 `NOT VALID`，严禁全表校验扫描；不修改 `groups` 表与 Ent schema，不升 `apiKeyAuthSnapshotVersion`。
- 上游合并友好：二开核心逻辑放独立 `*_fork.go` 与 `*_fork_test.go`，上游文件改动收敛到最小 hook，并配源码锚定单测。
- 工具链约束：Go 下载/构建带 `GOPROXY=https://goproxy.cn,direct`；单测必带 `-tags unit`；lint 用 `GOFLAGS=-mod=mod go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run --timeout=30m ./...`；前端固定用 `npx pnpm@9`（严禁 pnpm 11 改写 lockfile）。
- Git 提交约束：**仅在用户明确要求时执行 `git commit` / `git push`**；执行计划期间保持改动在工作区中供审查与验收。

## Review Focus

以下 5 类规格隐含但易漏测的高风险边界已全部锚定到对应任务的单元测试中：

1. **JSON 转义反斜杠 `\/` 出现在 base64 图像前缀中**：某些编码器会把 `/` 写成 `\/`，若首包探测未反转义会静默解码失败、退回 `default`（由 **Task 3** 单测钉死）。
2. **同一 chunk 内出现两张字节完全相同的图片**：若误用集合去重而非 multiset-max 会把 2 张错算成 1 张；累积流重复发同 chunk 又不能算成 4 张（由 **Task 3** 单测钉死）。
3. **`SVG_LAYERING` 响应中同时存在 `thought: true` PNG 草稿图与纯非 `thought` `[image/svg+xml]`**：必须先剔除 `thought: true` 再判栅格优先，计数为 1 且不误用草稿 PNG 像素（由 **Task 3** 单测钉死）。
4. **渠道别名映射 + snake_case `"8k"` + 大参考图组合进入 `/v1beta`**：`reqModel` 与 `mappedModel` 仅一侧是 `gemini-nano-banana-3` 时，生图记录建行、参考图 base64 剥离与 8K 在途预留三者必须全部命中（由 **Task 6** 单测钉死）。
5. **模型广场中仅配 `8K`（含 `$0` 免费 8K 档）且无 `1K/2K/4K`/flat 价的模型**：后端不以 `!= 0` 丢弃 `$0`，前端 `hasSize` 识别 `price_8k != null` 且在 TS 严格模式下安全收窄传给 `fold`（由 **Task 7** 与 **Task 8** 单测钉死）。

---

## 文件职责映射

- **Create**:
  - `backend/migrations/253_usage_logs_allow_8k_image_size.sql` — 放宽 `usage_logs_image_billing_size_check` 加入 `'8K'`（`NOT VALID`）
  - `backend/internal/service/gemini_image_billing_fork.go` — Gemini 4 档面积分类、多图/SVG 轻量指纹计数器、首包图像头探测、输入尺寸 `gjson` 提取、Gemini `/v1/images/*` 非流式像素提取、混合档位逐档求和辅助
  - `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go` — 后端 service 全量单测（含源码 hook 锚定测试）
  - `backend/internal/handler/gemini_nb3_handler_fork_test.go` — 后端 handler 全量单测（`/v1beta`、`/v1/images/*`、在途预留、模型广场、源码锚定）
- **Modify (Backend)**:
  - `backend/internal/repository/migrations_schema_integration_test.go:113-127`
  - `backend/internal/service/image_billing_size.go:18-32,164-208,267-294`
  - `backend/internal/service/gateway_service.go:730-748`
  - `backend/internal/service/openai_gateway_service.go:288-305`
  - `backend/internal/handler/composite_pool_attempt_policy.go:414-421`
  - `backend/internal/service/group.go:188-207`
  - `backend/internal/service/model_pricing_resolver.go:470-487`
  - `backend/internal/service/billing_service.go:2191-2224,2711-2775`
  - `backend/internal/service/gemini_image_output_accounting.go:1-135`
  - `backend/internal/service/gateway_usage_billing.go:1309-1394`
  - `backend/internal/service/openai_gateway_usage.go:885-1002`
  - `backend/internal/service/gemini_images_passthrough.go:23-25,168-186`
  - `backend/internal/service/gemini_messages_compat_service.go:1611-1637,2685-2845,2950,3032-3092,3254-3272,4541-4558`
  - `backend/internal/service/openai_images_url_return.go:146-158`
  - `backend/internal/service/billing_inflight_reservation.go:371-388,576-625`
  - `backend/internal/service/billing_inflight_reservation_fork.go:1-19`
  - `backend/internal/handler/gateway_inflight_reservation_fork.go:20-29`
  - `backend/internal/handler/gemini_v1beta_handler.go:421`
  - `backend/internal/handler/gemini_images.go:149`
  - `backend/internal/service/admin_group.go:558-559,895-897`
  - `backend/internal/service/group_service.go:221-229`
  - `backend/internal/repository/operation_image_report_repo.go:25-36,50-54,331`
  - `backend/internal/repository/operation_image_report_repo_test.go`
  - `backend/internal/service/model_plaza_service.go:307-348`
  - `backend/internal/handler/model_plaza_legacy_handler.go:69-76,427,482-488,531-544`
- **Modify (Frontend & Deploy)**:
  - `frontend/src/utils/imageUsage.ts:48,121`
  - `frontend/src/components/admin/channel/PricingEntryCard.vue:397`
  - `frontend/src/components/admin/channel/IntervalRow.vue:79`
  - `frontend/src/views/admin/GroupsView.vue:915,2577,5653`
  - `frontend/src/api/modelPlazaLegacy.ts:35-42`
  - `frontend/src/views/user/ModelPlazaView.vue:307-342`
  - `deploy/production/env.example`
  - `deploy/production/Caddyfile:34-48`

---

### Task 1: 数据库迁移（`usage_logs` 放行 `'8K'`）与集成测试

**Files:**
- Create: `backend/migrations/253_usage_logs_allow_8k_image_size.sql`
- Modify: `backend/internal/repository/migrations_schema_integration_test.go:113-127`

**Interfaces:**
- Produces: PostgreSQL `usage_logs_image_billing_size_check` 允许 `image_size IN ('1K', '2K', '4K', '8K', 'mixed')`（`NOT VALID`）。

- [ ] **Step 1: 更新迁移 schema 集成测试断言（先写红测试）**

在 `backend/internal/repository/migrations_schema_integration_test.go:113-127` 的 `usage_logs_image_billing_size_check` 断言列表中加入 `"'8K'"`，并确认在真实迁移后的 `usage_logs` 上写入 `image_size = '8K'` 与 `'mixed'` 满足该约束（在现有集成测试文件中补一条验证约束放行 `'8K'` / `'mixed'` 且仍拒 `'16K'` 的子测试）。

- [ ] **Step 2: 新增迁移文件 `backend/migrations/253_usage_logs_allow_8k_image_size.sql`**

严格按设计文档 §5.1.1 写入 `DROP CONSTRAINT IF EXISTS usage_logs_image_billing_size_check` 与 `ADD CONSTRAINT usage_logs_image_billing_size_check CHECK (image_count <= 0 OR billing_mode = 'video' OR COALESCE(video_count, 0) > 0 OR (image_size IS NOT NULL AND image_size IN ('1K', '2K', '4K', '8K', 'mixed'))) NOT VALID;`。

- [ ] **Step 3: 静态编译与集成测试验证**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go vet -tags integration ./internal/repository/
TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration ./internal/repository/ -run TestMigrationsSchema
```
Expected: `PASS`（若本地 Docker 未启动，先记录并在 Task 9 启动 Docker 后补跑完整集成验证）。

---

### Task 2: Gemini 8K 像素面积分类器、幂等解析守卫与定价解析防漏单

**Files:**
- Create: `backend/internal/service/gemini_image_billing_fork.go`
- Create: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`
- Modify: `backend/internal/service/image_billing_size.go:18-32,164-208,267-294`
- Modify: `backend/internal/service/gateway_service.go:730-748`
- Modify: `backend/internal/service/openai_gateway_service.go:288-305`
- Modify: `backend/internal/handler/composite_pool_attempt_policy.go:414-421`
- Modify: `backend/internal/service/group.go:188-207`
- Modify: `backend/internal/service/model_pricing_resolver.go:470-487`
- Modify: `backend/internal/service/billing_service.go:2191-2224,2711-2775`

**Interfaces:**
- Produces:
  - Constants (`image_billing_size.go`): `ImageBillingSize8K = "8K"`, `ImageBillingSizeMixed = "mixed"`
  - Struct fields: `ForwardResult.ImageSizeByPixelArea bool`, `OpenAIForwardResult.ImageSizeByPixelArea bool`
  - Functions (`gemini_image_billing_fork.go`):
    - `ClassifyGeminiImageBillingTier(size string) (string, bool)`
    - `NormalizeGeminiImageBillingTierOrDefault(size string) string`
    - `resolveGeminiImageBillingSize(inputSize string, outputSizes []string) ImageBillingSizeResolution`
    - `ExtractGeminiImageInputSize(body []byte) string`
  - Methods (`model_pricing_resolver.go`):
    - `(r *ModelPricingResolver) LookupRequestTierPrice(resolved *ResolvedPricing, tierLabel string) (float64, bool)`
    - `(r *ModelPricingResolver) LookupRequestTierPriceByContext(resolved *ResolvedPricing, totalContextTokens int) (float64, bool)`

- [ ] **Step 1: 编写失败单测（`backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`）**

编写以下 `//go:build unit` 测试用例：
- `TestGeminiNB3_SharedClassifierUntouchedFor8K`：断言 `ClassifyImageBillingTier("8K")` 返回 `("", false)`、`NormalizeImageBillingTierOrDefault("8K") == "2K"`、`ClassifyImageBillingTier("8192x8192") == ("4K", true)`（守住 OpenAI/Grok/Antigravity 不变）。
- `TestGeminiNB3_ClassifyGeminiImageBillingTier_All56OfficialSizes`：覆盖 NB3 全 14 种画幅 × 4 档（含 `1344x756 -> 1K`、`2336x1752 -> 2K`、`5632x704 -> 2K`、`11264x1408 -> 4K`、`12288x1536 -> 4K`、`22528x2816 -> 8K`、`8192x8192 -> 8K`、`10880x6120 -> 8K`、`7680x4320 -> 8K`）及大小写 `"8k"/"8K"`。
- `TestGeminiNB3_ResolveAndApplyResolution_Idempotent`：验证 `resolveGeminiImageBillingSize` 单档、多档混合（`-> "mixed"`）、无输出回退输入/默认；验证 `ApplyForwardImageBillingResolution` 与 `ApplyOpenAIImageBillingResolution` 连续调用两次结果完全一致（不把 `ImageSize` 写坏 `ImageInputSize`）。
- `TestGeminiNB3_ExtractGeminiImageInputSize`：覆盖 `generationConfig.imageConfig.imageSize`、`generationConfig.image_config.image_size`、`generation_config.image_config.image_size`、`generation_config.imageConfig.imageSize`（含大小写 `"8k"`）。
- `TestGeminiNB3_GroupGetImagePrice_ReturnsNilFor8KAndMixed`：分组配齐 `1K/2K/4K` 时，`GetImagePrice("8K") == nil` 且 `GetImagePrice("mixed") == nil`。
- `TestGeminiNB3_CalculatePerRequestCost_8KLookupAndSafeFallback`：
  - 大小写 `"8k"` 精确命中；
  - 显式 `$0` 8K 档不被回落覆盖；
  - 渠道仅配 `1K=0.04, 2K=0.06, 4K=0.12`（`MinTokens=0, MaxTokens=nil`）且请求携带 `Tokens{InputTokens: 500}`：
    - 配了 `DefaultPerRequestPrice = 0.08` 时，8K 命中 `0.08`（绝不误命中 `1K` 的 `0.04`）；
    - 未配 `DefaultPerRequestPrice`（`0`）时，8K 回落到 `4K` 的 `0.12`（绝不落 `$0` 或 `1K`）；
  - 纯上下文分档（`{MinTokens:0, MaxTokens:128000, TierLabel:"≤128K"}` 与 `{MinTokens:128000, MaxTokens:nil, TierLabel:">128K"}`）仍按 `totalContextTokens` 照常命中。
- `TestGeminiNB3_GetDefaultImagePrice_8KIs6x`：无渠道无分组配置时 `CalculateImageCost("gemini-nano-banana-3", "8K", 1, nil, 1.0)` 等于 `defaultImageGenerationPrice * 6`。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/hzbang/Desktop/project/sub2api/backend && GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run TestGeminiNB3_`
Expected: FAIL（编译失败，新符号未定义）。

- [ ] **Step 3: 实现常量、分类器、幂等守卫与定价解析**

1. `backend/internal/service/image_billing_size.go`：
   - 新增 `ImageBillingSize8K = "8K"`、`ImageBillingSizeMixed = "mixed"`；
   - `imageTierRank` 增加 `case ImageBillingSize8K: return 4`；
   - `normalizeImageSizeBreakdown` 顺序改为 `[]string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K}`；
   - `ApplyOpenAIImageBillingResolution` 与 `ApplyForwardImageBillingResolution` 开头加幂等守卫 `if strings.TrimSpace(result.ImageSizeSource) != "" { return }`，且当 `result.ImageSizeByPixelArea` 时改调 `resolveGeminiImageBillingSize(inputSize, outputSizes)`；
   - **绝不改动** `ClassifyImageBillingTier`、`NormalizeImageBillingTierOrDefault`、`ResolveImageBillingSize`。
2. `backend/internal/service/gateway_service.go` & `openai_gateway_service.go`：新增 `ImageSizeByPixelArea bool`；`backend/internal/handler/composite_pool_attempt_policy.go:414-421` 同步拷贝该字段。
3. `backend/internal/service/gemini_image_billing_fork.go`：
   - 实现 `ClassifyGeminiImageBillingTier`（面积阈值：`<= 2_000_000 -> 1K`，`<= 8_500_000 -> 2K`，`< 33_000_000 -> 4K`，`>= 33_000_000 -> 8K`；字符串标签大小写无关认 `1k/2k/4k/8k`）；
   - 实现 `NormalizeGeminiImageBillingTierOrDefault`；
   - 实现 `resolveGeminiImageBillingSize(inputSize string, outputSizes []string) ImageBillingSizeResolution`（1 档 → 该档/`output`，多档 → `ImageBillingSizeMixed`/`output`，0 档 → `input`/`default`）；
   - 实现 `ExtractGeminiImageInputSize(body []byte) string`（`gjson.GetBytes` 查 4 种 camelCase/snake_case 路径）。
4. `backend/internal/service/group.go:188-207`：`Group.GetImagePrice` 增加 `case ImageBillingSize8K, ImageBillingSizeMixed: return nil`。
5. `backend/internal/service/model_pricing_resolver.go:470-487`：
   - 实现 `LookupRequestTierPrice`（`strings.EqualFold(strings.TrimSpace(tier.TierLabel), strings.TrimSpace(tierLabel))`）并让 `GetRequestTierPrice` 委托它；
   - 实现 `LookupRequestTierPriceByContext`（跳过 `strings.TrimSpace(iv.TierLabel) != "" && iv.MinTokens == 0 && iv.MaxTokens == nil` 的纯标签媒体区间，其余逻辑复用 `FindMatchingInterval` 的边界判定）并让 `GetRequestTierPriceByContext` 委托它。
6. `backend/internal/service/billing_service.go:2191-2224, 2711-2775`：
   - `calculatePerRequestCost` 按设计 §5.1.3 四步查找（`LookupRequestTierPrice` → `LookupRequestTierPriceByContext` → `DefaultPerRequestPrice > 0` → `SizeTier == "8K"` 降序回落 `4K/2K/1K`）；
   - `normalizeImagePriceTierOrDefault` 在 `NormalizeOpenAIImageQualityOrEmpty` 之后识别 `"8K"`；
   - `getDefaultImagePrice` 增加 `if imageSize == ImageBillingSize8K { return basePrice * 6 }`。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_|TestClassifyImageBillingTier|TestResolveImageBillingSize|TestExtractImageSize_InvalidSize|TestGetRequestTierPrice|TestAccountOpenAIImageSizeTiers|TestOpenAIImageSizeTierUnsupported"
```
Expected: 全部 `PASS`。

---

### Task 3: 多图层 / SVG / 思考图计数器、首包图像头探测与 `extractGeminiUsage` 累加

**Files:**
- Modify: `backend/internal/service/gemini_image_billing_fork.go`
- Modify: `backend/internal/service/gemini_image_output_accounting.go:1-135`
- Modify: `backend/internal/service/gemini_messages_compat_service.go:3254-3272,4541-4558`
- Modify: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`

**Interfaces:**
- Consumes: `detectOpenAIImageResultSize`（`openai_image_dimensions.go:18`）、`isGeminiInlineImageMIMEType`、`ExtractGeminiImageInputSize`（Task 2）。
- Produces:
  - `detectImageDimensionsFromRawJSONBase64(rawJSONString string) (string, bool)`（供 Task 3 与 Task 5 共用）
  - `observedGeminiImageOutputSizes(c *gin.Context) []string`（供 Task 5 `ForwardNative` 调用）
  - 重构后的 `geminiImageOutputCounter`、`observeGeminiImageOutputs`、`observedGeminiImageOutputs`、`countGeminiImageOutputs`

- [ ] **Step 1: 编写失败单测（追加到 `gemini_nb3_8k_multilayer_fork_test.go`）**

编写以下用例（含 Review Focus #1、#2、#3）：
- `TestGeminiNB3_DetectImageDimensionsFromRawJSONBase64`：真实 PNG（1024×1024、2336×1752、8192×8192 头）、JPEG、WebP、**含 `\/` JSON 转义的 base64 前缀（Review Focus #1）** 均精确解出 `"WxH"`；截断伪 base64（如 `geminiTestPNG`）返回 `("", false)` 不 panic。
- `TestGeminiNB3_ImageOutputCounter_ThoughtAndSVGAndLayers`：
  - `[thought PNG, thought PNG, final PNG]` → `count = 1`，`sizes` 仅含终图尺寸；
  - `[thought PNG]`（无终图）→ `count = 0`；
  - 6 栅格图层（1 JPEG + 5 RGBA PNG，均为 2336×1752）→ `count = 6`，`len(sizes) == 6`；
  - `SVG_LAYERING`：`[svg, png]` → `1`；`[png]` → `1`；纯 `[svg]` → `1`；**`[thought PNG (1024x1024), final SVG]` → `1` 且 `len(sizes) == 0`（Review Focus #3）**。
- `TestGeminiNB3_ImageOutputCounter_StreamShapesAndDuplicateImages`：
  - 单 chunk SSE（6 张）→ `6`；
  - 增量式 SSE（chunk 1 吐图 A、chunk 2 吐图 B、chunk 3 纯文本）→ `2`；
  - 累积式 SSE（chunk 1 吐图 A、chunk 2 吐图 A+B）→ `2`；
  - **同 chunk 内两张字节完全相同的图（Review Focus #2）**：单 chunk 2 张相同图 → `2`；累积式再发一次相同 chunk → 仍为 `2`（绝非 1 也绝非 4）。
- `TestGeminiNB3_ExtractGeminiUsage_MultipleImageEntriesAndExplicitZero`：
  - `candidatesTokensDetails` 含 2 条 `modality:"IMAGE"`（`1120 + 1120`）→ `ImageOutputTokens == 2240`；
  - 仅含 `modality:"IMAGE", tokenCount:0`（无其他计数字段）→ 返回非 nil `&ClaudeUsage{ImageOutputTokens: 0}`；
  - `modality:"IMAGE"` 缺少 `tokenCount` 且无其他字段 → 返回 `nil`。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/hzbang/Desktop/project/sub2api/backend && GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_(DetectImage|ImageOutputCounter|ExtractGeminiUsage)"`
Expected: FAIL。

- [ ] **Step 3: 实现计数器、首包图像头探测与 `extractGeminiUsage` 累加**

1. `backend/internal/service/gemini_image_billing_fork.go`：
   - 实现 `isGeminiSVGImageMIMEType(mimeType string) bool`（去掉 `;...` 参数后小写 trim 等于 `"image/svg+xml"`）；
   - 实现 `hasNonWhitespaceJSONStringContent(res gjson.Result) bool`（零大字符串分配：短串 `<=256` 直接 trim，长串扫描 `res.Raw[1:len(res.Raw)-1]` 找首个非空白字节早退）；
   - 实现 `geminiImageFingerprint`（采样原始 JSON 内容头/中/尾各 512B 的 SHA-256 + `(kind, mimeType, rawLen)`；`fileData` 哈希 URI）；
   - 实现 `detectImageDimensionsFromRawJSONBase64(rawJSONString string) (string, bool)`：剥外层引号，截取前 `min(len, maxHeaderBase64Chars)`（对齐 `1 MiB` 解码上限，约 `1.4 MiB`），扫描并仅对前缀做轻量 JSON 转义反转义（`\/` 等），向 4 字节对齐后调用 `detectOpenAIImageResultSize(prefix)`；
   - 实现 multiset-max 计数与 `rasterOrder` 维度缓存。
2. `backend/internal/service/gemini_image_output_accounting.go`：
   - `geminiImageOutputCounter` 升级为持 `rasterCounts` / `svgCounts` / `rasterDims` / `rasterOrder`；
   - `observeGeminiImageOutputs` 跳过 `part.Get("thought").Bool() == true`，支持 `inlineData`/`inline_data`/`fileData`/`file_data` 与 `mimeType`/`mime_type`（兼容带 `;charset=...` 参数的 MIME，先按 `;` 截断再判）；
   - `observedGeminiImageOutputs` 按栅格优先返回 `rasterTotal > 0 ? rasterTotal : svgTotal`；
   - 新增 `observedGeminiImageOutputSizes(c *gin.Context) []string`；
   - `countGeminiImageOutputs(payload []byte) int` 复用同一观测逻辑；
   - **严禁改动 `isImageGenerationModel` 与 `resolveGeminiImageCount` 的启发式语义**。
3. `backend/internal/service/gemini_messages_compat_service.go`：
   - L3254-3272（`extractGeminiUsage`）：累加所有 `modality == "IMAGE"` 的 `tokenCount` 并维护 `hasImageTokens bool`；
   - L4541-4558（`extractImageInputSize`）：委托 `ExtractGeminiImageInputSize(body)`。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_|TestCountGeminiImageOutputs|TestResolveGeminiImageCount|TestExtractGeminiUsage|TestIsImageGenerationModel"
```
Expected: 全部 `PASS`（特别确认 `gemini_image_output_accounting_test.go:264` 保持绿）。

---

### Task 4: 混合档位逐档求和计费（`/v1beta/models` 与 Gemini `/v1/images/*` 双链路）

**Files:**
- Modify: `backend/internal/service/gemini_image_billing_fork.go`
- Modify: `backend/internal/service/gateway_usage_billing.go:1309-1394`
- Modify: `backend/internal/service/openai_gateway_usage.go:885-1002`
- Modify: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`

**Interfaces:**
- Consumes: `ImageBillingSize8K`, `ImageBillingSizeMixed`, `ClassifyGeminiImageBillingTier`, `NormalizeGeminiImageBillingTierOrDefault`（Task 2）。
- Produces:
  - `geminiMixedImageTierCounts(resultImageCount int, inputSize string, breakdown map[string]int) ([]geminiTierCount, bool)`（返回按 `1K/2K/4K/8K` 白名单展开且总张数严格等于 `resultImageCount` 的档位计数列表；异常 `breakdownSum > resultImageCount` 返回 `ok = false` 退回最高档）
  - 升级后的 `GatewayService.calculateImageCost`、`OpenAIGatewayService.calculateOpenAIImageCost`、`resolveOpenAIGroupImageBillingDecision`

- [ ] **Step 1: 编写失败单测（追加到 `gemini_nb3_8k_multilayer_fork_test.go`）**

覆盖以下场景：
- `TestGeminiNB3_GatewayCalculateImageCost_8KAndMixedAndTokenMode`：
  - 单档 8K（1 张 / 2 张）、同档 6×2K 按 `count × tierPrice` 结算；
  - 混合档（`ImageSizeByPixelArea: true, ImageSize: "mixed", ImageCount: 2, ImageSizeBreakdown: {"2K": 1, "4K": 1}`）→ `price(2K) + price(4K)`；
  - 渠道 `BillingModePerRequest` 遇混合档 → 返回 `CostBreakdown.BillingMode == "per_request"`（不降级为 `"image"`）；
  - 混合档含未探测像素剩余张数（`ImageCount: 3, ImageInputSize: "4K", Breakdown: {"2K": 1, "8K": 1}`）→ `price(2K) + price(8K) + price(4K)`，总张数 = 3；
  - `breakdown` 中混入 `"image_cache_read_tokens": 999` → 被白名单忽略，绝不参与计费；
  - 分组配平铺 `ImagePrice1K/2K/4K` + 渠道配 `8K`：单张 8K 走渠道 8K；混合 `{2K: 1, 8K: 1}` 中 2K 走分组价、8K 走渠道价；
  - 渠道 `BillingModeToken` 且 `ImageCountBilling == false` 遇混合档 → 仅计一次 token 费（绝不双倍扣费）；开启 `ImageCountBilling == true` → 逐档按张结算。
- `TestGeminiNB3_OpenAIGatewayCalculateImageCost_GeminiMixedAndOpenAIUntouched`：
  - Gemini 透传结果（`ImageSizeByPixelArea: true`）：单张 `8K` 按渠道 8K 结算；混合 `{"2K": 1, "4K": 1}` 按 `price(2K) + price(4K)` 结算、`BillingMode` 保留、且 `resolveOpenAIGroupImageBillingDecision` 返回 `SizeTier == "mixed"` 与 `BillingTier == "mixed"`（不折叠成 `"2K"`）；
  - OpenAI 结果（`ImageSizeByPixelArea: false`）：混合 `{"2K": 1, "4K": 1}` 行为与改前 100% 一致（仍按最高档 × 张数）。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/hzbang/Desktop/project/sub2api/backend && GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_(GatewayCalculateImageCost|OpenAIGatewayCalculateImageCost)"`
Expected: FAIL。

- [ ] **Step 3: 实现混合档位逐档求和与 `billing_tier="mixed"` 保留**

1. `backend/internal/service/gemini_image_billing_fork.go`：实现 `geminiMixedImageTierCounts`（仅白名单 `1K/2K/4K/8K`，`breakdownSum > count` 返回 `false`；`rem := count - breakdownSum > 0` 归入 `ClassifyGeminiImageBillingTier(inputSize)` 或 `breakdown` 最高档）与 `highestImageTierInBreakdown`。
2. `backend/internal/service/gateway_usage_billing.go:1309-1394`：
   - 拆出单档辅助闭包 `calcSingleTier(tier string, count int) *CostBreakdown`（严格保留原顺序：`PricingSourceGroup (PerRequest/Image)` → `apiKeyHasConfiguredImagePrice` → `PricingSourceChannel (PerRequest/Image)` → `CalculateImageCost`）；
   - `result.ImageSizeByPixelArea && result.ImageSize == ImageBillingSizeMixed && len(result.ImageSizeBreakdown) > 1` 时：先按设计 §5.2.4 处理 `BillingModeToken && !forcePerImage` 防双倍扣费前置短路，再调用 `geminiMixedImageTierCounts` 累加 `TotalCost`/`ActualCost` 并保留首个非空子项 `BillingMode`（默认 `"image"`）；
   - 非混合路径当 `result.ImageSizeByPixelArea` 时用 `NormalizeGeminiImageBillingTierOrDefault`，否则保持 `NormalizeImageBillingTierOrDefault`。
3. `backend/internal/service/openai_gateway_usage.go:885-1002`：
   - `resolveOpenAIGroupImageBillingDecision`：当 `result != nil && result.ImageSizeByPixelArea` 时，若 `result.ImageSize == ImageBillingSizeMixed` 直接保留 `"mixed"`，否则走 `NormalizeGeminiImageBillingTierOrDefault`；
   - `calculateOpenAIImageCost`：当 `result != nil && result.ImageSizeByPixelArea && result.ImageSize == ImageBillingSizeMixed && len(result.ImageSizeBreakdown) > 1` 时，在循环前执行一次 `apiKeyWithFreshGroupMediaPricing`（`!isOpenAIGroupImageQualityBillingEnabled`），再逐档累加并保留首个非空子项 `BillingMode`；
   - `result == nil || !result.ImageSizeByPixelArea` 保持原逻辑逐字节不变。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_|TestOpenAIGatewayServiceRecordUsage_|TestGatewayServiceCalculateRecordUsageCost_"
```
Expected: 全部 `PASS`。

---

### Task 5: `ForwardNative`、`ForwardGeminiImagesPassthrough`、`collectGeminiSSEObserved` 与大包性能/错误处理加固

**Files:**
- Modify: `backend/internal/service/gemini_image_billing_fork.go`
- Modify: `backend/internal/service/gemini_images_passthrough.go:23-25,168-186`
- Modify: `backend/internal/service/gemini_messages_compat_service.go:1611-1637,2685-2845,2950,3032-3092`
- Modify: `backend/internal/service/openai_images_url_return.go:146-158`
- Modify: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`

**Interfaces:**
- Consumes: Task 2（`NormalizeGeminiImageBillingTierOrDefault`, `ApplyForwardImageBillingResolution`, `ApplyOpenAIImageBillingResolution`）、Task 3（`observedGeminiImageOutputSizes`, `detectImageDimensionsFromRawJSONBase64`）。
- Produces:
  - `geminiImageModelsNamedWithoutImage` 包含 `"gemini-nano-banana-3"`
  - `ForwardNative` 返回前已落定 `ImageSize` / `ImageSizeSource` / `ImageSizeBreakdown` / `ImageSizeByPixelArea: true`
  - `ForwardGeminiImagesPassthrough` 返回前已在 `rewriteOpenAIImagesToStorageURL` 之前探测 `b64_json` 像素（回落 JSON `size`），并已落定 `ImageSize` / `ImageSizeSource` / `ImageSizeBreakdown` / `ImageSizeByPixelArea: true`
  - `collectGeminiSSEObserved` 快路径与跨 chunk 增量多图合并路径

- [ ] **Step 1: 编写失败单测（追加到 `gemini_nb3_8k_multilayer_fork_test.go`）**

编写以下用例：
- `TestGeminiNB3_ModelAllowlistIncludesNanoBanana3`：`IsGeminiImagesPassthroughModel("gemini-nano-banana-3") == true`，且 `IsGeminiImageGenerationModel("gemini-nano-banana-3") == false`（不碰旧判据）。
- `TestGeminiNB3_ForwardNative_8KAndMultiLayerAndTooLargeGoogleError`：
  - 非流式返回 6 张 2336×1752 PNG → `result.ImageCount == 6`, `result.ImageSize == "2K"`, `result.ImageSizeSource == "output"`, `result.ImageSizeBreakdown == {"2K": 6}`, `result.ImageSizeByPixelArea == true`；
  - 流式单 chunk 返回 1 张 8192×8192 PNG（`imageSize="8K"`）→ `result.ImageCount == 1`, `result.ImageSize == "8K"`, `result.ImageSizeSource == "output"`；
  - 省略 `imageSize` 返回 1 张 1024×1024 PNG → `result.ImageSize == "1K"`, `result.ImageSizeSource == "output"`；
  - 非流式响应体超 `UpstreamResponseReadMaxBytes` → HTTP 502 且响应体为 Google 错误信封 `{"error":{"code":502,"message":"Upstream response too large","status":"UNAVAILABLE"}}`（而非 OpenAI 错误格式）。
- `TestGeminiNB3_ForwardNative_StreamClientDisconnectCountsDeliveredImages`：流式增量下发 2 张图后客户端在第 2 张送达后断开（`clientDisconnect && !streamFinished`，第 3 张未送达）→ `result.ImageCount == 2`（仅计已送达张数）。
- `TestGeminiNB3_ForwardGeminiImagesPassthrough_8KMixedAndURLReturnOrder`：
  - 上游返回 `{"size":"8K","data":[{"b64_json":"<8192x8192 PNG>"}]}` → `ImageSize == "8K"`, `ImageSizeSource == "output"`, `ImageSizeByPixelArea == true`；
  - 上游返回 `{"size":"4K","data":[{"b64_json":"<2336x1752 PNG>"},{"b64_json":"<4672x3504 PNG>"}]}`（即使同时开启 `ImageReturnURL` 将 `b64_json` 改写为 `url`）→ `ImageSize == "mixed"`, `ImageSizeBreakdown == {"2K": 1, "4K": 1}`；
  - 上游返回截断伪 `b64_json` + 根 `"size":"8K"` → 回落到根 `"size"`，`ImageSize == "8K"`, `ImageSizeSource == "output"`。
- `TestGeminiNB3_CollectGeminiSSEObserved_MultiChunkMediaVsFastPath`：
  - 增量式多图 SSE（chunk 1 含 `thought: true` PNG、chunk 2 含 PNG 1、chunk 3 含 PNG 2、chunk 4 含空 parts + `finishReason: "STOP"` + `usageMetadata`）→ 聚合 JSON 保留全部 3 张 part（含 `thought: true`）、`finishReason == "STOP"`、无图片重复，且 `observeGeminiImageOutputs` 计 `2`；
  - 单 chunk SSE（`gemini-go` 形态，单块含 2 张 PNG）→ 走快路径，聚合 JSON 恰好 2 张 PNG 无重复；
  - 纯文本 SSE 末块 `finishReason: "PROHIBITED_CONTENT"` → 与上游 `TestCollectGeminiSSEObserved_SeesTerminalChunkEvenWhenAggregateDropsIt` 行为完全一致。
- `TestGeminiNB3_URLReturnZeroCopyLengthEquivalence`：普通 base64 与含 `\/` 转义 base64 在边界 `limit-1 / limit / limit+1` 下与原 `len(String())` 判定完全等价。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/hzbang/Desktop/project/sub2api/backend && GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_(ModelAllowlist|ForwardNative|ForwardGeminiImagesPassthrough|CollectGeminiSSEObserved|URLReturnZeroCopy)"`
Expected: FAIL。

- [ ] **Step 3: 实施各处代码改动**

1. `backend/internal/service/gemini_images_passthrough.go`：
   - L23-25：`geminiImageModelsNamedWithoutImage` 新增 `"gemini-nano-banana-3": {}`；
   - L168-186：改为调用 `s.handleGeminiImagesNonStreamingResponse(ctx, resp, c, account, parsed)`（定义于 `gemini_image_billing_fork.go`，在 `rewriteOpenAIImagesToStorageURL` 前运行 `collectGeminiImagesPassthroughOutputSizes(body)`：优先 `detectImageDimensionsFromRawJSONBase64`，回落 `data[i].size` / 根 `"size"`；其余行为与 `handleOpenAIImagesNonStreamingResponse` 逐字节一致）；结果设置 `ImageSize: NormalizeGeminiImageBillingTierOrDefault(parsed.Size)`, `ImageSizeByPixelArea: true`，返回前调用 `ApplyOpenAIImageBillingResolution(result)`。
2. `backend/internal/service/gemini_messages_compat_service.go`：
   - L1611-1637（`ForwardNative`）：使用 `NormalizeGeminiImageBillingTierOrDefault(imageInputSize)`，填充 `ImageOutputSizes: observedGeminiImageOutputSizes(c)` 与 `ImageSizeByPixelArea: true`，返回前调用 `ApplyForwardImageBillingResolution(result)`；
   - L2685-2845（`collectGeminiSSEObserved`）：改用 `reader.ReadLine()`；快路径（`!needsMediaPartMerge`）逐字节复用既有 `mergeCollectedTextParts(pickGeminiCollectResult(last, lastWithParts), collectedTextParts)`；仅 `needsMediaPartMerge == true` 时走 `mergeCollectedGeminiMediaParts` 从零重建 `parts`（保留 `thought: true` 图给客户端、不把 `thought` 文本混入正文、补齐 `last` 的 `finishReason`/`safetyRatings`/`usageMetadata`/`modelVersion`）；
   - L2950（`handleNativeNonStreamingResponse`）：1 参 `TooLargeWriter` 改为 `func(c *gin.Context) { _ = s.writeGoogleError(c, http.StatusBadGateway, "Upstream response too large") }`；
   - L3032-3092（`handleNativeStreamingResponse`）：改用 `reader.ReadLine()` 直接写 `[]byte` 与零拷贝切片。
3. `backend/internal/service/openai_images_url_return.go:146-158`：改为零拷贝 `b64.Raw` 长度读取（不含 `\` 时用 `max(int64(len(b64.Raw))-2, 0)`，含 `\` 时退回 `int64(len(b64.String()))`）。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ -run "TestGeminiNB3_|TestCollectGeminiSSEObserved|TestGeminiNative|TestGeminiImagesPassthrough|TestRewriteOpenAIImagesToStorageURL|TestGeminiResponsesFork_"
```
Expected: 全部 `PASS`。

---

### Task 6: 模型白名单下游触点（生图记录/运营报表）、`image_count_billing` Gemini 解锁与在途余额预留防 8K 高估

**Files:**
- Modify: `backend/internal/service/billing_inflight_reservation.go:371-388,576-625`
- Modify: `backend/internal/service/billing_inflight_reservation_fork.go:1-19`
- Modify: `backend/internal/handler/gateway_inflight_reservation_fork.go:20-29`
- Modify: `backend/internal/handler/gemini_v1beta_handler.go:421`
- Modify: `backend/internal/handler/gemini_images.go:149`
- Modify: `backend/internal/service/admin_group.go:558-559,895-897`
- Modify: `backend/internal/service/group_service.go:221-229`
- Modify: `backend/internal/repository/operation_image_report_repo.go:25-36,50-54,331`
- Modify: `backend/internal/repository/operation_image_report_repo_test.go`
- Create: `backend/internal/handler/gemini_nb3_handler_fork_test.go`
- Modify: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`

**Interfaces:**
- Consumes: `ExtractGeminiImageInputSize`, `ClassifyGeminiImageBillingTier`, `LookupRequestTierPrice`, `IsGeminiImagesPassthroughModel`（Task 2、Task 5）。
- Produces:
  - `InflightEstimateRequest.ImageSize string`, `InflightEstimateRequest.ImageAllow8K bool`
  - `inflightPerRequestPrice(resolver *ModelPricingResolver, resolved *ResolvedPricing, req InflightEstimateRequest) float64`
  - `inflightImageEstimateTiers(apiKey *APIKey, requestedQuality, requestedImageSize string, allow8K bool) []string`
  - `admin_group` / `group_service` 对 `PlatformGemini` 放行 `image_count_billing`
  - `operation_image_report_repo` 纳入 `gemini-nano-banana-2.1` 与 `gemini-nano-banana-3`

- [ ] **Step 1: 编写失败单测（service、handler、repository 三处）**

1. `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`：
   - `TestGeminiNB3_InflightEstimate_DefaultAndImageBranches`：
     - 渠道配 `1K=0.04, 2K=0.06, 4K=0.12, 8K=0.35`（`BillingModeImage` 与 `BillingModePerRequest` 均测），分组平铺价全 `nil`：
       - `Kind: InflightEstimateToken, ImageAllow8K: true`（`/v1beta` `default:` 分支）传入 `1K / 2K / 4K / 8K / ""` 分别估算 `0.04 / 0.06 / 0.12 / 0.35 / 0.12`；
       - `Kind: InflightEstimateImage, ImageAllow8K: true`（Gemini `/v1/images/*` 分支）传入 `1K / 2K / 4K / 8K / ""` 分别估算 `0.04 / 0.06 / 0.12 / 0.35 / 0.12`（绝不被内置 `$0.268` 或 `$0.804` 覆盖）；
     - 分组配平铺 `ImagePrice2K = 0.20` + 渠道 `2K=0.06, 8K=0.35`：`ImageSize="2K"` 估算 `0.20`、`ImageSize="8K"` 仍估算 `0.35`；
     - OpenAI `/v1/images/*`（`ImageAllow8K: false`）：渠道 `4K=0.05` 仍取 `max(0.05, defaultImageGenerationPrice*2)`，与改前 100% 一致。
   - `TestGeminiNB3_ImageCountBilling_AllowedForGeminiPlatform`：验证 `AdminService.CreateGroup` / `UpdateGroup` 与 `GroupService.Update` 对 `PlatformGemini` + `AllowImageGeneration: true` 放行 `ImageCountBilling: true`，`AllowImageGeneration: false` 时回落 `false`；`PlatformAnthropic` 仍拒绝。
   - `TestGeminiNB3_ForkHookAnchorsPinned`（源码锚定单测）：读取修改的上游文件，断言核心 hook 行（`ApplyForwardImageBillingResolution`、`ApplyOpenAIImageBillingResolution`、`inflightPerRequestPrice`、`LookupRequestTierPrice`、`gemini_v1beta_handler.go` 双模型名检查等）未被合并覆盖。
2. `backend/internal/handler/gemini_nb3_handler_fork_test.go`（`//go:build unit`）：
   - `TestGeminiNB3_NativeInflightEstimate_AliasAndSnakeCase8KAndRefImage`（**Review Focus #4**）：`requestModel="nb3-custom", mappedModel="gemini-nano-banana-3"` 与反向别名、`generation_config.image_config.image_size = "8k"` + 10MB 参考图 `inlineData` → 断言 `BodyBytes` 已扣减参考图字节、`ImageSize == "8k"`、`ImageAllow8K == true`。
   - `TestGeminiNB3_V1BetaHandler_RecordsNanoBanana21And3WithResolvedImageSize`：断言 `gemini-nano-banana-3`（含别名映射）在 `/v1beta/models` 成功生成 8K 与多图层后，写入 `image_generation_records` 的 `image_count` 与 `image_size`（`"8K"` / `"mixed"`）与 `usage_logs` 一致。
   - `TestGeminiNB3_GeminiImagesHandler_PassesSizeAndAllow8KToInflight`：断言 `handler/gemini_images.go:149` 传 `ImageSize: parsed.Size, ImageAllow8K: true`；同时确认 `handler/inflight_reservation_fork_hooks_unit_test.go` 仍全绿。
3. 在 `backend/internal/repository/operation_image_report_repo_test.go` 追加测试 `TestGeminiNB3_OperationImageReportPredicatesIncludeNanoBanana`，断言 `imageModelPredicate` 与 `geminiModelRestrictionWhere` 的 SQL 包含 `gemini-nano-banana-2.1` 与 `gemini-nano-banana-3` 且引号/占位符正确。

- [ ] **Step 2: 运行测试确认失败**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ ./internal/handler/ ./internal/repository/ -run "TestGeminiNB3_"
```
Expected: FAIL。

- [ ] **Step 3: 实施改动**

1. `backend/internal/service/billing_inflight_reservation.go` & `billing_inflight_reservation_fork.go`：
   - `InflightEstimateRequest` 新增 `ImageSize string`、`ImageAllow8K bool`；
   - 实现 `inflightPerRequestPrice(resolver, resolved, req)` 与更新后的 `inflightImageEstimateTiers(apiKey, requestedQuality, requestedImageSize, allow8K)`；
   - `estimateOne` 的 `case InflightEstimateImage`（L580-589）与 `default:`（L621）均按设计 §5.3.3 接入（`!req.ImageAllow8K` 零变化；`req.ImageAllow8K && perRequestMode && cost > 0` 时仅对 `apiKeyHasConfiguredImagePrice(apiKey, tier)` 为真的档位调用 `CalculateImageCost`）。
2. `backend/internal/handler/gateway_inflight_reservation_fork.go:20-29`：
   - 条件改为 `service.IsGeminiImagesPassthroughModel(requestModel) || service.IsGeminiImagesPassthroughModel(mappedModel)`，命中时同步扣减 `geminiInlineDataBytes(body)` 并设 `req.ImageSize = service.ExtractGeminiImageInputSize(body)`、`req.ImageAllow8K = true`。
3. `backend/internal/handler/gemini_v1beta_handler.go:421`：改为 `if service.IsGeminiImagesPassthroughModel(reqModel) || service.IsGeminiImagesPassthroughModel(modelName)`。
4. `backend/internal/handler/gemini_images.go:149`：`InflightEstimateRequest` 增加 `ImageSize: parsed.Size, ImageAllow8K: true`。
5. `backend/internal/service/admin_group.go:558-559, 895-897` & `group_service.go:221-229`：允许 `PlatformGemini` 开启 `image_count_billing` 并更新 `group_service.go:223` 报错文案。
6. `backend/internal/repository/operation_image_report_repo.go:25-36, 50-54, 331`：更新 `imageModelPredicate` 的 `gemini` 分支，并新增 `geminiModelRestrictionWhere()` 供 `ImageAccountCategoryGemini` 使用。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ ./internal/handler/ ./internal/repository/ -run "TestGeminiNB3_|TestInflight|TestOperationImageReport|TestAdminGroup|TestGroupService"
```
Expected: 全部 `PASS`（包括既有 `TestInflightReservationForkHooksPresent`）。

---

### Task 7: 模型广场 8K 展示（`model_plaza_service.go` + `model_plaza_legacy_handler.go`）

**Files:**
- Modify: `backend/internal/service/model_plaza_service.go:307-348`
- Modify: `backend/internal/handler/model_plaza_legacy_handler.go:69-76,427,482-488,531-544`
- Modify: `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`
- Modify: `backend/internal/handler/gemini_nb3_handler_fork_test.go`

**Interfaces:**
- Consumes: `IsGeminiImagesPassthroughModel`（Task 5）。
- Produces:
  - `modelPlazaLegacyImageTiers.Price8K *float64`（JSON key `"price_8k"`）
  - `resolveExplicitImageTierLegacy(p *service.ChannelModelPricing, tier string) *float64`

- [ ] **Step 1: 编写失败单测（含 Review Focus #5 后端部分）**

1. `backend/internal/service/gemini_nb3_8k_multilayer_fork_test.go`：
   - `TestGeminiNB3_PlazaImageDisplayPricing_CaseInsensitiveAndKeeps8K`：分组配平铺 `1K/2K/4K`、渠道配小写 `"1k"/"8k"` 区间时，`plazaImageDisplayPricing` 保留渠道 `8K` 区间且不把未配 `8K` 的模型拼出 `8K`。
2. `backend/internal/handler/gemini_nb3_handler_fork_test.go`：
   - `TestGeminiNB3_ModelPlazaLegacy_8KStrictExplicitAndZeroPrice`：
     - 渠道显式配 `8K: 0.35` → 返回 `price_8k == 0.35`；
     - 渠道**仅配 `8K: 0.0`（免费档，无 1K/2K/4K/flat 价，Review Focus #5）** → 返回非 nil `price_8k == 0.0`；
     - 渠道仅有 flat `PerRequestPrice = 0.10` 无 `8K` 区间 → `price_8k == nil`（绝不虚报 8K）；
     - `looksLikeImageModelLegacy("gemini-nano-banana-2.1")` 与 `looksLikeImageModelLegacy("gemini-nano-banana-3")` 均为 `true`。

- [ ] **Step 2: 运行测试确认失败**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ ./internal/handler/ -run "TestGeminiNB3_(PlazaImageDisplay|ModelPlazaLegacy)"
```
Expected: FAIL。

- [ ] **Step 3: 实施模型广场后端改动**

1. `backend/internal/service/model_plaza_service.go:307-348`：`channelTierPrice` 改用 `strings.EqualFold(strings.TrimSpace(p.Intervals[i].TierLabel), label)`；循环完 `1K/2K/4K` 后，检查渠道原始 `p.Intervals` 是否存在显式 `8K`（`EqualFold`）且 `PerRequestPrice != nil`，存在则追加进 `clone.Intervals`（不回落 `p.PerRequestPrice`）。
2. `backend/internal/handler/model_plaza_legacy_handler.go`：
   - L69-76：`modelPlazaLegacyImageTiers` 新增 `Price8K *float64 json:"price_8k"`；
   - L427：`looksLikeImageModelLegacy` 增加 `|| service.IsGeminiImagesPassthroughModel(name)`；
   - L482-488：赋值 `Price8K: resolveExplicitImageTierLegacy(p, "8K")`；
   - L531-544 附近新增 `resolveExplicitImageTierLegacy(p *service.ChannelModelPricing, tier string) *float64`（仅查 `p.Intervals` 中 `PerRequestPrice != nil && strings.EqualFold(strings.TrimSpace(iv.TierLabel), tier)`，绝不回落 flat 或 group 价）。

- [ ] **Step 4: 运行单元测试确认新旧全绿**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/service/ ./internal/handler/ -run "TestGeminiNB3_|TestModelPlaza|TestPlaza"
```
Expected: 全部 `PASS`。

---

### Task 8: 前端管理台与用户侧适配

**Files:**
- Modify: `frontend/src/utils/imageUsage.ts:48,121`
- Modify: `frontend/src/components/admin/channel/PricingEntryCard.vue:397`
- Modify: `frontend/src/components/admin/channel/IntervalRow.vue:79`
- Modify: `frontend/src/views/admin/GroupsView.vue:915,2577,5653`
- Modify: `frontend/src/api/modelPlazaLegacy.ts:35-42`
- Modify: `frontend/src/views/user/ModelPlazaView.vue:307-342`
- Create: `frontend/src/utils/__tests__/imageUsage.8k.spec.ts`
- Create: `frontend/src/views/user/__tests__/ModelPlazaView.8k.spec.ts`
- Create: `frontend/src/views/admin/__tests__/GroupsView.geminiCountBilling.spec.ts`

**Interfaces:**
- Consumes: Task 7 JSON 字段 `ModelPlazaImageTiers.price_8k?: number | null`；Task 6 后端 `image_count_billing` 对 `gemini` 平台放行。
- Produces: 管理台 8K 快捷标签与提示、Gemini 分组按张计费开关、用量表 `8K`/`mixed` 展示与明细、模型广场条件 8K 价签。

- [ ] **Step 1: 编写失败前端单测（含 Review Focus #5 前端部分）**

覆盖：
1. `imageUsage.ts`：`formatImageBillingSize({ image_size: '8K' }) === '8K'`、`formatImageBillingTier({ billing_tier: 'mixed', image_size: 'mixed' }) === 'mixed'`、`formatImageSizeBreakdown({ image_size_breakdown: { '2K': 1, '8K': 2, image_cache_read_tokens: 100 } }) === '2K x 1, 8K x 2'`（不渲染 `image_cache_read_tokens`）。
2. `ModelPlazaView`：
   - 有 `price_1k/2k/4k/8k` 时展示 4 个价签含 `'8K'`；
   - 未返回 `price_8k`（`null` / `undefined`）时只展示 `1K/2K/4K`，不展示 `'8K'`；
   - **仅返回 `price_8k: 0`（免费档，无 1K/2K/4K，Review Focus #5）** 时仍进入尺寸分支并展示 `'8K'`。
3. `GroupsView`：`platform === 'gemini'` 且 `allow_image_generation === true` 时 `image_count_billing` 开关可见且提交时不被 `resetDisabledBatchImagePricing` 强制置 `false`；`platform === 'anthropic'` 仍置 `false`。

- [ ] **Step 2: 运行 Vitest 确认失败**

Run: `cd /Users/hzbang/Desktop/project/sub2api/frontend && npx pnpm@9 test:run -- imageUsage.8k ModelPlazaView.8k GroupsView.geminiCountBilling`
Expected: FAIL。

- [ ] **Step 3: 实施前端 6 处文件改动**

1. `frontend/src/utils/imageUsage.ts`：L48 `knownImageBillingSizes` 加入 `'8K'`；L121 白名单扩展为 `['1K', '2K', '4K', '8K']`。
2. `frontend/src/components/admin/channel/PricingEntryCard.vue:397`：`['1K', '2K', '4K', '8K', 'HD']`。
3. `frontend/src/components/admin/channel/IntervalRow.vue:79`：placeholder 改为 `'1K / 2K / 4K / 8K'`。
4. `frontend/src/views/admin/GroupsView.vue:915,2577,5653`：3 处条件允许 `platform === 'gemini'`。
5. `frontend/src/api/modelPlazaLegacy.ts:35-42`：`ModelPlazaImageTiers` 新增 `price_8k?: number | null`。
6. `frontend/src/views/user/ModelPlazaView.vue:307-342`：
   - `hasSize` 同步判断 `tiers.price_8k != null`；
   - 若 `tiers!.price_8k != null` 则追加 `{ label: '8K', price: fold(tiers!.price_8k) }`（保留 `!= null` 窄化以满足 `fold(v: number | null)` 严格类型检查）；
   - `tierBadgeClass` 为 `'8K'` 新增 `border-rose-200 bg-rose-50 text-rose-700 dark:border-rose-900/50 dark:bg-rose-900/20 dark:text-rose-300`。

- [ ] **Step 4: 前端全量校验（lint + typecheck + test:run）**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/frontend
npx pnpm@9 run lint:check && npx pnpm@9 typecheck && npx pnpm@9 test:run
```
Expected: 三项退出码全部为 `0`（无 Unhandled Error，且 `git status` 未冒出 `pnpm-lock.yaml` / `pnpm-workspace.yaml` 污染）。

---

### Task 9: 生产部署配置模板、全量验收与双 Worktree 逐字节回归对比

**Files:**
- Modify: `deploy/production/env.example`
- Modify: `deploy/production/Caddyfile:34-48`

**Interfaces:**
- Produces: 生产环境变量模板与不压生图大 JSON 且不误压 SSE 的 Caddyfile；全套编译/单测/集成/Lint/双 worktree 逐字节零差异验证报告。

- [ ] **Step 1: 更新 `deploy/production/env.example` 与 `deploy/production/Caddyfile`**

1. `deploy/production/env.example`：追加 `GATEWAY_UPSTREAM_RESPONSE_READ_MAX_BYTES=536870912` 与 `GATEWAY_RESPONSE_HEADER_TIMEOUT=1000` 及设计 §5.2.1 注释。
2. `deploy/production/Caddyfile:34-48`：**逐字节保留**既有 `zstd`、`gzip 6`、`minimum_length 256` 与 8 条 `header Content-Type` 白名单（绝不写 `text/*`），仅在其上方新增：
   ```caddyfile
   @compressible {
       not path /v1beta/models/* /v1/images/* /images/generations /images/edits /antigravity/v1beta/models/*
   }
   ```
   并将 `encode {` 改为 `encode @compressible {`。

- [ ] **Step 2: 后端全量构建、检查、单测、集成测试与 golangci-lint**

Run:
```bash
cd /Users/hzbang/Desktop/project/sub2api/backend
GOPROXY=https://goproxy.cn,direct go build ./...
GOPROXY=https://goproxy.cn,direct go vet ./... && go vet -tags unit ./... && go vet -tags integration ./...
gofmt -l ./cmd ./internal ./pkg
GOPROXY=https://goproxy.cn,direct go test -tags unit ./internal/...
TESTCONTAINERS_RYUK_DISABLED=true GOPROXY=https://goproxy.cn,direct go test -tags=integration ./internal/repository/ -run TestMigrations
GOFLAGS=-mod=mod GOPROXY=https://goproxy.cn,direct go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run --timeout=30m ./...
```
Expected: `gofmt -l` 无输出，所有测试与 lint 全绿（注：`channel_monitor` 公网 SSRF 两个子用例若因本机 TUN 假 IP 失败属 `local-tun-dns-breaks-ssrf-tests.md` 已知现象；`TestInflightEstimate_AccountMappingNoDBAndBoundedMemory` 若高负载偶发超 8MB 需单独 `-run` 复测通过）。

- [ ] **Step 3: 双 Worktree 逐字节回归验证（遵守 `image-path-byte-exact.md`）**

在临时目录 `/tmp/nb3_byte_exact` 下，基于基线 `38ef6ae91`（`wt-pre`）与当前修改（`wt-now`，将工作区变更打补丁或导出到临时 worktree）运行同一份端到端回归测试，将**状态码、全部响应头、响应体字节、上游调用序列**导出 JSON 后做 `diff -u`：
- OpenAI `/v1/images/generations` & `/v1/images/edits`（OAuth direct、Responses 桥、二开 codex 端点、API Key、1K/2K/4K、质量计费、账号尺寸路由限制含 `"8K"`/`"8192x8192"`、408/429/Retry-After）；
- Grok `/v1/images/generations`（含 `size="8K"` 与常规尺寸）；
- Gemini `/v1/images/generations` & `/v1/images/edits`（`gemini-3-pro-image-preview`、`gemini-nano-banana-2.1` 既有场景）；
- Gemini `/v1beta/models`（非流式 & 流式 1K/2K/4K 单图、400/408/502 错误透传）。
清理临时 worktree 与临时文件；确认既有场景 **零字节差异**。

- [ ] **Step 4: 汇总结果交用户验收（暂不提交 git，等用户明确指令再 commit）**
