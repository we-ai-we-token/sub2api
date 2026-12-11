# Gemini Nano Banana 3：8K 收费档位与多图层/多图返回支持设计

- **日期**：2026-12-11
- **目标仓库**：`sub2api`（`release` 分支，基线 `38ef6ae91`）
- **上游号池契约基线**：`claude_pool-main`（`gemini-go`，已部署至 `core` 的提交 `ed67bd3` 及设计稿 `2026-12-10-nb3-layers-and-task-design.md`）
- **状态**：已完成独立实现审查与对抗审查并收敛修订，待用户批准

---

## 1. 背景与意图（Intent & Why）

Google 于 2026-12-08 正式发布 **Nano Banana 3（`gemini-nano-banana-3`）**，带来两项平台级新能力：

1. **8K 分辨率档位**：`generationConfig.imageConfig.imageSize = "8K"`（官方按**总像素面积 ~63–67 MP** 定义 8K，如 `1:1 = 8192×8192`、`16:9 = 10880×6120`、`8:1 = 22528×2816`；官方单图输出 `11,340` image tokens，标准价 `$0.3402/张`，精确为 `4K` 的 3 倍、`1K` 的 10.125 倍）。
2. **多图层 / 多图返回**：单次响应在 `candidates[0].content.parts[]` 中并行返回多张图片 `Part`，覆盖四种官方模式：
   - 栅格图层拆解（Raster Layer Decomposition，无 `task` 参数、由 prompt 触发，返回不透明底图 + N 张透明 RGBA PNG）；
   - 多目标透明分割（`imageConfig.background = "TRANSPARENT"`，返回多张透明 PNG）；
   - 直接超分（`imageConfig.task = "UPSCALE"`，1–14 张输入图 → 1–14 张放大图，输出按解码后实际档位计费、上限为请求档位）；
   - 分层可编辑 SVG（`imageConfig.task = "SVG_LAYERING"`，正常返回 `[image/svg+xml, image/png]`，其中扁平 PNG 预览官方免费；SVG 拼装失败时退化为单张 `[image/png]`）。

### 生产实测现状（`core` 生产库只读核实，2026-12-10 ~ 12-11）

- **流量结构**：`gemini-nano-banana-3` 上线后已产生 6,794 笔成功调用（`ed67bd3` 前 6,015 + 部署后 779），**99.5%+ 走原生 `/v1beta/models`**（组 33 `aistudio香蕉`，渠道 12 `as香蕉`，账号 5089 → `http://gemini-go:8790`），约 0.4% 走 `/v1/images/*`，0.16% 走 `/v1/chat/completions`（仅 14 笔测试调用）。
- **已暴露的 5 个线上问题**：
  1. **8K 请求被静默降级为 `2K / default`**：线上已观测到 435+14 笔 `imageSize="8K"` 请求（`image_output_tokens = 11340`），因后端不识别 `"8K"` 而落库 `image_size='2K', image_size_source='default'`；且 `usage_logs` 有硬性 DB CHECK 约束 `usage_logs_image_billing_size_check` 仅放行 `('1K','2K','4K','mixed')`，直接写 `'8K'` 会导致 INSERT 失败。
  2. **多图与 SVG 计费缺陷**：`geminiImageOutputCounter` 用单 chunk 最大值（增量流低估为 1）、未跳过 `thought: true` 草稿图、不认识 `image/svg+xml`、且未探测 `/v1beta` 输出像素；同时 `gemini-go` 无法解析 AI Studio 原始用量而 **100% 本地合成 `usageMetadata`**（`[svg, png]` 会被合成 `2 × tier_tokens`），因此不能用 `image_output_tokens` 反推 SVG 张数。
  3. **模型漏纳与统计缺口**：`gemini-nano-banana-3` 未加入 `geminiImageModelsNamedWithoutImage`（导致 `/v1/images/*` 拒收、`/v1/responses` 未被 400 门禁拦下）；`gemini-nano-banana-2.1` 和 `gemini-nano-banana-3` 在 `/v1beta/models` 的数万笔调用在 `image_generation_records` 与运营生图报表中完全缺失。
  4. **分组按张开关锁死平台**：`image_count_billing` 前后端均限制仅 `openai`/`composite` 可开，拒绝 `gemini`。
  5. **8K 多图层大包撞上限**：`gemini-go` 实测单张 8K 为 38–41 MB，2K 6 图层达 88.6 MB（34 MB 图 + 54 MB `thoughtSignature`），多 8K / 9×4K 可达 150–300+ MB；而线上 `sub2api` 的 `GATEWAY_UPSTREAM_RESPONSE_READ_MAX_BYTES` 未配置（默认 **128 MiB**），`GATEWAY_RESPONSE_HEADER_TIMEOUT` 未配置（默认 **600s**），且 Caddy 对所有 JSON 响应开启 `encode`（zstd/gzip）压缩 base64 巨型 JSON。

### 业务目标一句话

让 `sub2api` 在**对既有 OpenAI / Grok / Antigravity / Gemini 既有生图链路保持逐字节不变**的前提下，完整支持 Gemini 的 **8K 分辨率收费档位** 与 **按返回图片张数准确计费的多图层/多图处理**（覆盖 `/v1beta/models` 与 Gemini `/v1/images/*` 透传链路），并与上游 `gemini-go`（`claude_pool-main`）无缝对接。

---

## 2. 目标、非目标与反目标

### 目标（Goals）

1. **8K 档位端到端贯通（严格隔离在 Gemini 链路与定价体系内）**：
   - 数据库 `usage_logs` 放行 `image_size = '8K'`（在线 `NOT VALID` 零全表扫描迁移）。
   - 渠道/分组逐模型按次定价 `intervals`（`tier_label = "8K"`）完整支持 `8K` 识别、大小写无关匹配、缺配安全回退（防误落 `1K` 或 `$0`）、计费、在途预留、模型广场展示与用量明细展示。
   - 遵循 Google 官方像素面积定义区分 Gemini 的 `1K / 2K / 4K / 8K`，避免宽画幅 2K/4K 误升档；覆盖 `/v1beta/models` 与 Gemini `/v1/images/*`（`ForwardGeminiImagesPassthrough`）。
2. **多图层 / 多图返回按张计费（与 OpenAI 生图同口径）**：
   - 计费统计时跳过 `part.thought == true` 思考草稿图（但不从客户端收到的 HTTP 响应体中篡改或剥离 `thought: true`）。
   - 栅格图层拆解 / 多目标分割 / `UPSCALE` 返回 N 张最终图 → `image_count = N`，按每张对应档位计费。
   - `SVG_LAYERING` 正常返回 `[image/svg+xml, image/png]` → 计 **1 张**（对齐 Google 免费 PNG 预览口径及 `claude_pool-main §5.4` 契约）；退化 `[image/png]` → 计 **1 张**；异常纯 `[image/svg+xml]` → 计 **1 张**（堵住 0 计费漏洞）。
   - 支持非流式、单 chunk SSE（`gemini-go` 当前实现）、累积式 SSE、增量式 SSE 四种形态且无重复计费、无漏计；`collectGeminiSSEObserved` 完整保留跨 chunk 图片与 `last` 的 `finishReason`/`usageMetadata`。
   - Gemini 原生 `/v1beta/models` 与 Gemini `/v1/images/*` 响应内多张图若处于不同分辨率档位（如 `UPSCALE` 混合输入），按 `image_size_breakdown` 逐档求和计费，`usage_logs.image_size` 与 `image_generation_records.image_size` 均落 `'mixed'`。
3. **平台与模型覆盖补齐**：
   - `gemini-nano-banana-3` 纳入 `geminiImageModelsNamedWithoutImage`。
   - `image_generation_records`、运营生图报表、`/v1beta` 在途预留参考图 base64 剔除覆盖 `gemini-nano-banana-2.1` 与 `gemini-nano-banana-3`（且同时检查渠道映射前 `reqModel` 与映射后 `modelName`）。
   - 对 `gemini` 平台分组解锁 `image_count_billing` 开关（前后端一致）。
4. **8K / 多图层大包性能与稳定性加固**：
   - 消除计费统计与流式转发中的整包 `data.String()` / `[]byte(payload)` 巨型拷贝。
   - `extractImageInputSize` 改用 `gjson.GetBytes` 并同时兼容 camelCase 与 snake_case。
   - `/v1beta` 响应体超限时返回 Google 错误信封（而非 `openAITooLargeError`）。
   - `openai_images_url_return.go` 改为零拷贝长度预检（不改变阈值语义，仅消除 40–80 MB 整串拷贝）。
   - 更新 `deploy/production/env.example`（`512 MiB` 读取上限、`1000s` 响应头超时）与 `deploy/production/Caddyfile`（保留原压缩配置与 MIME 白名单，仅通过 matcher 排除生图路径）。

### 非目标（Non-Goals）

- **不新增 `groups.image_price_8k` 数据库列与 Ent 字段**（已确定采用方案 A，8K 价格走渠道/分组逐模型 `intervals`）。
- **不新增 `v1beta/interactions` 协议入口**（`gemini-go` 自身不提供该端点，且生产无此流量）。
- **不修改 Gemini `/v1/messages`（Claude 兼容 `Forward`，该链路不向客户端返回图片，且非流式硬编码 8 MiB 读取上限）与 `/v1/chat/completions`（`ForwardAsChatCompletions`，按 `CLAUDE.md` 既有逐字节冻结规则）的生图响应转换与计费口径**（`gemini-nano-banana-3` 加入 `geminiImageModelsNamedWithoutImage` 后自动继承现有 chat legacy hook 与 `/v1/responses` 400 门禁；另注：`forwardClaudeBodyAsOpenAI` 仍按上游 `isImageGenerationModel` 计图，对 `gemini-nano-banana-2.1/3` 返回 `ImageCount=0`，若渠道仅配纯标签媒体区间且未配 `DefaultPerRequestPrice`，chat 路径将走 token 计费或 $0，属已知非目标，且 `gemini-go` 自身不提供 `/v1/chat/completions`）。
- **不扩展 OpenAI/Composite API Key 分组经 `forwardOpenAIImagesAPIKey` 调 `gemini-nano-banana-3` 的 8K 与多图层计费**（`gemini-nano-banana-3` 加入 `geminiImageModelsNamedWithoutImage` 后虽自动放行 `isGeminiCompatibleImageModel`，但保持 `forwardOpenAIImagesAPIKey` 100% 不动以严守 OpenAI 链路零漂移；生产 99.9%+ 流量均落在 Gemini 分组的 `/v1beta/models` 与 `ForwardGeminiImagesPassthrough`）。
- **不修改共享 `ClassifyImageBillingTier` 与 `NormalizeImageBillingTierOrDefault`**（保持 OpenAI / Grok / Antigravity 3 档 100% 逐字节不变）。
- **不修改 `handler/openai_images.go`**（保持 OpenAI `/v1/images/*` 与既有源码锚定单测 100% 不动）。
- **不修改 Gemini Batch 异步生图服务**（生产 `batch_image_jobs` 为 0 行，暂不扩展 8K）。
- **暂不上调 Caddy 的 `1000s` 读写超时**（当前 `gemini-go` 生产预算上限 `IMAGE_GEN_BUDGET_CEILING_S=240s`；待 `gemini-go` 未来调高到 `>600s` 时再同步调整）。
- **不扩展 `channel_account_stats_model_pricing` 的按分辨率分档**（生产该表为 0 行，且调用方未传入 `imageSize`）。

### 反目标（Anti-Goals — 绝对不能发生的失败模式）

1. **违反既有生图链路逐字节不变（`image-path-byte-exact.md`）**：OpenAI `/v1/images/*`、OpenAI Responses、Grok `/v1/images/*`、Antigravity、以及既有 Gemini 1K/2K/4K 单图路径的客户端可见状态码、响应头、响应体字节、换号/重试语义不得发生任何漂移。
2. **破坏上游不变量与既有单测**：
   - 不得改动 `ClassifyImageBillingTier` / `NormalizeImageBillingTierOrDefault`（守住 `antigravity_image_test.go:125-126` 断言 `NormalizeImageBillingTierOrDefault("8K") == "2K"`、`openai_image_size_routing.go` 不对 `"8K"`/`"8192x8192"` 误拒 400、以及 `grok_media_image_geometry.go` 不对 `"8K"` 误注入 `"resolution": "2k"`）。
   - 不得改动 `openAIImageSizeTierOrder` 长度（`openai_image_size_routing.go:19`）及 `openai_image_size_routing_test.go:22`（断言 `"8K"` 不在 OpenAI 尺寸档中）。
   - 不得把 Gemini 模型加入 `isOpenAIImageGenerationModel`。
   - 不得把 `gemini-nano-banana-2.1` / `gemini-nano-banana-3` 加入上游 `isImageGenerationModel`（`gemini_image_output_accounting_test.go:264` 显式断言 `isImageGenerationModel("gemini-nano-banana-2.1") == false`）。
   - 不得破坏 `TestResolveImageBillingSize`（混合输出取最高档）及 `TestOpenAIGatewayServiceRecordUsage_ChannelMixedOutputImageSizesBillByResolvedSizeAndCount`（OpenAI 混合输出按最高档 × 张数计费）。
3. **8K 高价反向污染 1K/2K/4K 或被默认价反超**：
   - 配置渠道 8K 高价后，不能让 1K/2K/4K 请求的在途余额预留被拉高至 8K 价格；
   - 配置渠道 8K 价（如 `$0.35`）后，在途预留也不能被内置默认价 `getDefaultImagePrice("8K")`（`$0.134 × 6 = $0.804`）反向盖高；
   - 未配置 8K interval 的渠道收到 8K 请求时，绝不能经 `GetRequestTierPriceByContext` 误命中 `1K` 或落入 `$0` 免费扣费。
4. **Caddy 误压缩 SSE**：`Caddyfile` 必须保持原有明确 MIME 白名单，**绝不允许**写出 `header Content-Type text/*`（会匹配 `text/event-stream` 并破坏 `/v1/messages`、`/v1/responses`、`/v1/chat/completions` 等所有 SSE 流式接口）。
5. **表锁事故**：`usage_logs` 约 1 亿行，迁移修改 CHECK 约束禁止触发全表校验扫描（必须使用 `NOT VALID`）。
6. **未配置 8K 价格的模型在模型广场虚报 8K 价格**：模型广场只对显式配置了 `8K` interval 的模型展示 `8K` 价签。
7. **把 `"image_cache_read_tokens"` 渲染为分辨率档位或参与按档求和**：`usage_logs.image_size_breakdown` 中 OpenAI 会混入该非尺寸键，所有遍历逻辑必须严格白名单校验 `{"1K","2K","4K","8K"}`。

---

## 3. 约束条件（Constraints）

1. **上游合并友好性**：本仓库是 `Wei-Shaw/sub2api` 的 fork，需定期合并上游 release tag。新增二开逻辑优先放在独立 `*_fork.go` 与 `*_fork_test.go` 文件中，对上游源文件的改动尽量收敛到单行 hook 或清晰增量块，并配源码锚定测试防止合并时静默丢失。
2. **生产数据库特征**：
   - 所有 3 个 Gemini 分组（12 / 33 / 39）的 `image_price_1k/2k/4k` 均为 `NULL`，100% 依赖 `channel_model_pricing` + `channel_pricing_intervals`。
   - `channel_pricing_intervals.tier_label` 是无枚举约束的 `varchar(50)`，数据库层面已原生支持 `'8K'`。
   - `usage_logs.image_size` 是 `varchar(10)`，已有 `usage_logs_image_billing_size_check` 仅允许 `'1K','2K','4K','mixed'`。
3. **上游号池 `gemini-go`（`claude_pool-main` @ `ed67bd3`）真实行为**：
   - 仅暴露 `/v1beta/models/{model}:{generateContent|streamGenerateContent}`、`/v1/images/generations`、`/v1/images/edits`。
   - 所有 `thought: true` 草稿图均会被 `gemini-go` 剥离，但直连官方 AI Studio / 其他中转时仍可能下发 `thought: true` 草稿图，因此 `sub2api` 仍必须独立跳过 `thought: true` 计费（同时原样透传给客户端）。
   - `gemini-go` 的 `:streamGenerateContent` 将多图全部拼进**单个 SSE `data: <json>\n\n` chunk**（无保活帧）；直连 Google 或其他中转可能分多个增量/累积 SSE chunk 下发。
   - `gemini-go` 的 `SVG_LAYERING` 经 `MergeSVGBlocks` 保留非 thought 的 `image/svg+xml` 与 `image/png`；`usageMetadata` 由 `gemini-go` 本地按 `len(parts)` 合成（`[svg, png]` 会算出 2 倍图片 token）。
   - `gemini-go` 的 `/v1/images/*`（`claude_pool-main/go/internal/httpapi/openai_images.go:713-741`）：当 `nb3_multi_image` 开启时，响应 `data[]` 返回 N 张图，且根字段 `"size"` 始终回显生效档位字符串（`"1K"`/`"2K"`/`"4K"`/`"8K"`，而非原始像素）。
   - `gemini-go` 当前无输出体积上限；单 8K 38–41 MB，2K 6 图层 88.6 MB，多 8K 可达 150–300+ MB。
   - `gemini-go` 当前生产超时参数：`IMAGE_GEN_TOTAL_BUDGET_S=240s`、`UPSTREAM_TIMEOUT_S=180s`、`IMAGE_GEN_BUDGET_CEILING_S=240s`、`WriteTimeout=1020s`；新功能开关（`nb3_multi_image`、`nb3_task`、`nb3_8k_mode`）默认关闭，待 `sub2api` 上线后再灰度开启。

---

## 4. 方案对比与已确认选型（Approaches）

### 4.1 8K 定价数据模型

| 方案 | 做法 | 优点 | 权衡 / 缺点 |
|---|---|---|---|
| **方案 A（已选定）** | **8K 价格只走渠道/分组逐模型 `intervals`（`tier_label="8K"`）**，不给 `groups` 表加 `image_price_8k` 列 | 零 Ent schema 变更、零 `apiKeyAuthSnapshotVersion` 冲突、零 `Group` 副本/测试夹具大面积改动；完全贴合生产 100% 走渠道定价的现状；后续上游合并冲突最小 | 若某分组既配置了分组级 `image_price_1k/2k/4k` 又希望配 `8K`，必须在渠道定价或分组逐模型 `model_pricing` 中配 `8K`（通过 `Group.GetImagePrice("8K") -> nil` 确保不会落进 2K 劫持渠道 8K 价） |
| 方案 B（已放弃） | 在方案 A 基础上，额外给 `groups` 表加 `image_price_8k` 列、Ent schema、分组克隆、鉴权快照、AdminGroup DTO/前端表单与 5 份前端测试夹具 | 支持仅用分组平铺列配置 8K | 生产 3 个 Gemini 分组平铺列全为空，该列零使用；每次上游合并都会在 `ent/schema`、`admin_group.go`、`admin_group_duplicate.go`、`apiKeyAuthSnapshotVersion`、`GroupsView.vue` 等高频文件上引入长期冲突 |

**用户决策**：选定 **方案 A**。

### 4.2 8K 尺寸分类器的隔离边界

| 备选方案 | 做法 | 结果 |
|---|---|---|
| 直接修改共享 `ClassifyImageBillingTier`（已否决） | 在共享分类器里加入 `"8k"` 与 `>= 33MP` | 破坏 3 处非目标链路：(1) 上游 `antigravity_image_test.go:125-126` 断言 `"8K" -> "2K"` 失败；(2) `openai_image_size_routing.go` 在开启 `openai_image_size_tiers` 的账号组里会对 `"8K"`/`"8192x8192"` 突增 HTTP 400；(3) `grok_media_image_geometry.go` 会对 `"8K"` 注入 `"resolution": "2k"` 且 `grok_media.go` 写入 `'8K'` |
| **Gemini 独立 4 档分类器（已选定）** | **共享 `ClassifyImageBillingTier` 与 `NormalizeImageBillingTierOrDefault` 100% 不动（维持 3 档 `1K/2K/4K`）**；新增 `ClassifyGeminiImageBillingTier` / `NormalizeGeminiImageBillingTierOrDefault`（4 档 `1K/2K/4K/8K`，像素走 Google 面积制），仅在 Gemini 原生 `/v1beta` 与 Gemini `/v1/images/*` 透传链路（通过 `ImageSizeByPixelArea: true`）启用 | OpenAI、Grok、Antigravity 与全部上游单测 **100% 零改动、零回归**；Gemini `/v1beta` 与 `/v1/images/*` 两条链路统一按 Google 面积规则识别 `1K/2K/4K/8K` 与 `mixed` |

### 4.3 多图层 / SVG 计费策略

| 维度 | 备选方案 | 已选定方案与原因 |
|---|---|---|
| **张数来源** | 用 `usageMetadata.image_output_tokens / tier_tokens` 反推 vs 直接统计响应 `parts[]` | **直接统计响应 `parts[]`**。原因：`gemini-go` 本地按 `len(parts)` 合成 `usageMetadata`，对 `[svg, png]` 会算出 2 倍 token；且直接数 `parts[]` 与 OpenAI 生图「返回多少张算多少张」完全一致 |
| **`SVG_LAYERING` 计费** | 按 `parts` 个数算 2 张 vs 栅格优先（`[svg, png]` 计 1 张，纯 `[svg]` 计 1 张） | **栅格优先**：`rasterTotal > 0 ? rasterTotal : svgTotal`。与 Google 官方（PNG 预览免费）及 `claude_pool-main §5.4` 契约完全对齐，且堵住异常纯 SVG 漏计费 |
| **SSE 流式计数** | 维持单 chunk `max` vs 逐 chunk 累加 vs 基于轻量指纹的 multiset-max | **轻量指纹 multiset-max**：对每个 chunk 内按指纹统计出现次数 `chunkCounts[fp]`，跨 chunk 取 `globalCounts[fp] = max(globalCounts[fp], chunkCounts[fp])`。同时正确处理非流式、单 chunk 流、累积流、增量流以及同 chunk 内两张字节完全相同的图片 |

### 4.4 大包与超时工程加固范围

- **本批纳入**：消除计费/流式巨型字符串拷贝、`gjson` 解析 `imageSize`（camelCase+snake_case）、`/v1beta` 超限 Google 错误信封、`openai_images_url_return.go` 零拷贝长度预检、`env.example` 与 `Caddyfile` 调整。
- **延后处理**：Caddy 1000s 读写超时与 `GATEWAY_DOWNSTREAM_WRITE_TIMEOUT_SECONDS=1000` 暂不动，待 `gemini-go` 预算上限突破 600s 时再联动提升。

---

## 5. 详细设计

### 模块 1：8K 分辨率分级、定价链路与数据库迁移

#### 1.1 数据库迁移（`backend/migrations/253_usage_logs_allow_8k_image_size.sql`）

- 仓库最新迁移为 `252_channel_pricing_ultrafast_multiplier.sql`，新增 `253_usage_logs_allow_8k_image_size.sql`。
- 替换 `usage_logs_image_billing_size_check` 约束，在既有列表 `('1K', '2K', '4K', 'mixed')` 中加入 `'8K'`：
  ```sql
  ALTER TABLE usage_logs DROP CONSTRAINT IF EXISTS usage_logs_image_billing_size_check;
  ALTER TABLE usage_logs
      ADD CONSTRAINT usage_logs_image_billing_size_check
      CHECK (
          image_count <= 0
          OR billing_mode = 'video'
          OR COALESCE(video_count, 0) > 0
          OR (
              image_size IS NOT NULL
              AND image_size IN ('1K', '2K', '4K', '8K', 'mixed')
          )
      ) NOT VALID;
  ```
- **锁安全说明**：必须带 `NOT VALID`，仅拿极短暂元数据锁、不扫描约 1 亿行存量数据，对新写入立即生效。部署时仍按 `CLAUDE.md` 规矩避开 `usage_logs` 上的长查询/备份。
- 同步更新 `backend/internal/repository/migrations_schema_integration_test.go:113-127`，增加 `'8K'` 断言。

#### 1.2 尺寸常量、共享文件最小改动与幂等解析（`backend/internal/service/image_billing_size.go`）

- **100% 保持不动**：`ClassifyImageBillingTier`（L36-70）、`NormalizeImageBillingTierOrDefault`（L72-77）、`ResolveImageBillingSize`（L120-162）**逐字节不变**。
- **仅做最小增量**：
  1. 新增常量：`ImageBillingSize8K = "8K"`、`ImageBillingSizeMixed = "mixed"`。
  2. `imageTierRank`（L267-278）：新增 `case ImageBillingSize8K: return 4`。
  3. `normalizeImageSizeBreakdown`（L280-294）：白名单顺序更新为 `[]string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K}`（仅处理已经存在于 `breakdown` 的键，不影响 1K/2K/4K 输入）。
  4. **`ApplyForwardImageBillingResolution`（L187-208）与 `ApplyOpenAIImageBillingResolution`（L164-185）**：
     - 增加**幂等守卫**：`if strings.TrimSpace(result.ImageSizeSource) != "" { return }`（防止 `ForwardNative` / `ForwardGeminiImagesPassthrough` 与异步 `RecordUsage` 两次调用时，把解析后的 `ImageSize` 错误写回 `ImageInputSize`）。
     - 当 `result.ImageSizeByPixelArea == false`（OpenAI / Grok / 其他路径）：**原逻辑逐字节不变**，调用 `ResolveImageBillingSize`。
     - 当 `result.ImageSizeByPixelArea == true`（Gemini `/v1beta` 与 Gemini `/v1/images/*`）：调用 `resolveGeminiImageBillingSize(inputSize, outputSizes)`（定义于 `gemini_image_billing_fork.go`）。
- 结构体字段增量：
  - `ForwardResult`（`backend/internal/service/gateway_service.go`）与 `OpenAIForwardResult`（`backend/internal/service/openai_gateway_service.go`）各新增 `ImageSizeByPixelArea bool`（不参与 JSON 序列化，仅内存标记）。
  - `backend/internal/handler/composite_pool_attempt_policy.go:414-421` 的适配器同步透传 `ImageSizeByPixelArea: src.ImageSizeByPixelArea`。

#### 1.3 分组价格、渠道价格解析与缺配安全回退

1. **`Group.GetImagePrice`（`backend/internal/service/group.go:188-207`）**：
   - 增加显式 `case ImageBillingSize8K, ImageBillingSizeMixed: return nil`。
   - **关键防线**：避免配置了 `ImagePrice2K` 的分组在遇到 `"8K"` 时落入 `default: return g.ImagePrice2K`，导致 `apiKeyHasConfiguredImagePrice(apiKey, "8K")` 误判为 `true` 而劫持渠道 8K 定价。
2. **`ModelPricingResolver` 大小写无关查找与防纯标签区间误匹配（`backend/internal/service/model_pricing_resolver.go:470-487`）**：
   - 新增 `LookupRequestTierPrice(resolved *ResolvedPricing, tierLabel string) (float64, bool)`：按 `strings.EqualFold(strings.TrimSpace(tier.TierLabel), strings.TrimSpace(tierLabel))` 匹配；命中且 `tier.PerRequestPrice != nil` 时返回 `(*tier.PerRequestPrice, true)`。
   - `GetRequestTierPrice` 委托 `LookupRequestTierPrice`，保留既有签名与返回值（未命中返回 `0`）。
   - 新增 `LookupRequestTierPriceByContext(resolved *ResolvedPricing, totalContextTokens int) (float64, bool)`（并由 `GetRequestTierPriceByContext` 委托）：
     - 在按 `totalContextTokens` 匹配区间时，**跳过纯标签媒体档区间**——即满足 `strings.TrimSpace(iv.TierLabel) != "" && iv.MinTokens == 0 && iv.MaxTokens == nil` 的区间（管理台 `PricingEntryCard.vue:397-410` 保存所有 `1K/2K/4K/8K/HD` 媒体档位时均是此形态）。
     - **保留全部按上下文分档区间**：无论是无标签的 `{MinTokens: 0, MaxTokens: 128000}` / `{MinTokens: 128000, MaxTokens: nil}`，还是带装饰性标签（如 `"≤128K"` / `">128K"` / `"long"`）的上下文区间，均满足 `MinTokens > 0 || MaxTokens != nil || TierLabel == ""`，全部照常命中。
     - **解决的关键 Bug**：当渠道配了 `1K/2K/4K` 但未配 `8K` 时，`/v1beta` 请求因携带 `Tokens`（`totalContext > 0`），原逻辑会误命中第一个媒体区间 `1K` 而把 8K 按 1K 收费（甚至跳过 `DefaultPerRequestPrice`）。
3. **`calculatePerRequestCost`（`backend/internal/service/billing_service.go:2191-2224`）**：
   - 改用 `found bool` 驱动查价顺序（修复显式 `$0` 档被回落覆盖的隐患）：
     1. 若 `input.SizeTier != ""` → `unitPrice, found = input.Resolver.LookupRequestTierPrice(resolved, input.SizeTier)`；
     2. 若 `!found` → `unitPrice, found = input.Resolver.LookupRequestTierPriceByContext(resolved, totalContext)`；
     3. 若 `!found && resolved.DefaultPerRequestPrice > 0` → `unitPrice = resolved.DefaultPerRequestPrice; found = true`；
     4. 若 `!found && strings.EqualFold(strings.TrimSpace(input.SizeTier), ImageBillingSize8K)`（[设计决策]：仅当渠道配置了 `1K/2K/4K` 却漏配 `8K` 且未填默认 `per_request_price` 时触发，防 `$0` 免费漏单）→ 按 `4K → 2K → 1K` 降序调用 `LookupRequestTierPrice` 取最高已配置分辨率档位价；若全未配置则仍返回 `0`。
4. **`normalizeImagePriceTierOrDefault` 与 `getDefaultImagePrice`（`backend/internal/service/billing_service.go:2711-2775`）**：
   - `normalizeImagePriceTierOrDefault`：在 `NormalizeOpenAIImageQualityOrEmpty` 之后、调用 `NormalizeImageBillingTierOrDefault` 之前，增加 `if strings.EqualFold(strings.TrimSpace(tier), ImageBillingSize8K) { return ImageBillingSize8K }`（让显式传入 `"8K"` 的 `CalculateImageCost` 能命中 8K 兜底价，而不影响共享 `NormalizeImageBillingTierOrDefault`）。
   - `getDefaultImagePrice`：增加 `if imageSize == ImageBillingSize8K { return basePrice * 6 }`（[设计决策]：Google 8K 为 4K 的精确 3 倍，此处既有 4K 为 `basePrice * 2`，故 8K 取 `3 × 2 = basePrice * 6` 作为无渠道/无分组配置时的兜底价）。

---

### 模块 2：多图层 / 多图计数、SVG_LAYERING、Gemini 面积分级与混合档位计费

#### 2.1 Gemini 原生像素面积分级（新增 `backend/internal/service/gemini_image_billing_fork.go`）

- 依据 Google 官方 `gemini-nano-banana-3` 全 14 种画幅 × 4 档（及 NB2.1 / 3.1-flash-image）总像素面积规律：
  - `1K`：0.99–1.18 MP（如 `16:9 = 1344×756 = 1.02 MP`）
  - `2K`：3.96–4.72 MP（如 `4:3 = 2336×1752 = 4.09 MP`，实测 `claude_pool-main` 6 图层尺寸）
  - `4K`：15.86–18.87 MP（如 `16:9 = 5440×3060 = 16.65 MP`、`8:1 = 12288×1536 = 18.87 MP`）
  - `8K`：63.44–67.11 MP（如 `1:1 = 8192×8192 = 67.11 MP`、`16:9 = 10880×6120 = 66.59 MP`、`8:1 = 22528×2816 = 63.44 MP`；UHD 8K 为 `7680×4320 = 33.18 MP`）
- 定义独立函数 `ClassifyGeminiImageBillingTier(size string) (string, bool)` 与 `NormalizeGeminiImageBillingTierOrDefault(size string) string`：
  - 字符串标签（大小写无关）：`"1k" -> "1K"`、`"2k" -> "2K"`、`"4k" -> "4K"`、`"8k" -> "8K"`。
  - `WxH` 像素尺寸按面积 `area := int64(width) * int64(height)` 分档：
    - `area <= 2_000_000` → `"1K"`
    - `area <= 8_500_000` → `"2K"`
    - `area < 33_000_000` → `"4K"`
    - `area >= 33_000_000` → `"8K"`
  - 验证全部 56 组 Google 官方 NB3 画幅×档位及 NB2.1/3.1-flash-image 画幅×档位，100% 精确命中。

#### 2.2 `geminiImageOutputCounter` 重构（`gemini_image_output_accounting.go` + `gemini_image_billing_fork.go`）

改造 `geminiImageOutputCounter` 以同时支持：跳过思考草稿图计费、SVG 特殊计数、非流/单 chunk 流/累积流/增量流/同图重影去重、零整串拷贝、以及首包级图像头维度探测：

1. **Part 过滤与分类**：
   - 遍历 `candidates[].content.parts[]`（使用 `gjson.GetBytes`，禁止 `json.Unmarshal`）。
   - **跳过思考草稿图（仅计费层）**：若 `part.Get("thought").Bool()` 为 `true`，直接跳过（不计入栅格、不计入 SVG、不探测像素；不影响返回给客户端的响应体）。
   - 检查 `inlineData` / `inline_data` 与 `fileData` / `file_data`（每个 `part` 最多计一次，保持 `TestCountGeminiImageOutputs/"a part is counted once"` 语义）：
     - `mimeType`（兼容 `mime_type`）去掉 `;...` 参数后小写 trim：
       - 栅格：`image/gif`、`image/jpeg`、`image/png`、`image/webp`（复用 `isGeminiInlineImageMIMEType`）。
       - 矢量：`image/svg+xml`（新增 `isGeminiSVGImageMIMEType`）。
     - **非空校验（零大字符串分配）**：对 `data`（或 `fileUri`/`file_uri`），仅检查 `res.Type == gjson.String`；对短串 `len(res.Raw) <= 256` 可直接 `strings.TrimSpace(res.String()) != ""`，长串直接扫描 `res.Raw[1:len(res.Raw)-1]` 找首个非空白字节即早退。
2. **轻量内容指纹（O(1) CPU + 零堆拷贝）**：
   - `inlineData`：基于原始 JSON 字符串内容（去掉外层引号后的字节窗口）计算哈希，仅采样 **头 512B + 中 512B + 尾 512B**（总长度 ≤ 1536B 时直接哈希全文），并与 `(kind, mimeType, len(rawContent))` 组合成固定大小结构体键 `geminiImageFingerprint`。
   - `fileData`：基于 `(kind, mimeType, hash(fileUri))`。
3. **跨 chunk multiset-max 计数**：
   - 每次 `observeGeminiImageOutputs(c, payload)` 在当前 `payload` 内计算局部多重集 `chunkRaster[fp]++`、`chunkSVG[fp]++`。
   - 合并到请求级计数器：
     - 若 `chunkRaster[fp] > counter.rasterCounts[fp]`，更新 `counter.rasterCounts[fp] = chunkRaster[fp]`（仅当 `fp` 首次出现且为 `inlineData` 时，做一次图像头维度探测并缓存 `counter.rasterDims[fp]`）。
     - `chunkSVG` 同理更新 `counter.svgCounts[fp]`。
   - 保留按首次出现顺序的 `rasterOrder []geminiImageFingerprint`，保证 `ImageOutputSizes` 顺序确定性（决定 `ImageOutputSize` 展示首张图尺寸）。
4. **最终计费张数（`observedGeminiImageOutputs(c)`）**：
   - `rasterTotal := sum(counter.rasterCounts)`
   - `svgTotal := sum(counter.svgCounts)`
   - 若 `rasterTotal > 0` → 返回 `rasterTotal`（`[svg, png]` → `1`；6 栅格图层 → `6`；`[png]` → `1`）。
   - 否则若 `svgTotal > 0` → 返回 `svgTotal`（纯 `[svg]` → `1`）。
   - 否则返回 `0`。
   - **独立无状态函数 `countGeminiImageOutputs(payload []byte)`**：复用同一套单次观测逻辑，保证与流式计数器口径完全一致。
5. **图像头维度探测（无全量 base64 拷贝）**：
   - 新增辅助函数 `detectImageDimensionsFromRawJSONBase64(rawJSONString string) (string, bool)`：
     - 去掉首尾引号后，仅截取前 `min(len, maxHeaderBase64Chars)`（对齐 `openai_image_dimensions.go` 的 `1 MiB` 解码上限，约 `1.4 MiB` base64 字符，向 4 字节对齐；若前缀含 JSON 转义如 `\/` 则轻量反斜杠反转义），喂给 `image.DecodeConfig`（复用 PNG/JPEG/GIF/WebP 解码器）。
     - 若输入是单测里的截断伪 PNG（如 `geminiTestPNG = "iVBORw0KGgoAAAANSUhEUg=="`），解码失败返回 `("", false)`，不报错、不阻塞，自然回落到 `inputSize` / `default`。
   - 输出列表 `observedGeminiImageOutputSizes(c) []string`：仅当 `rasterTotal > 0` 时，按 `rasterOrder` 为每个已探测到合法 `"WxH"` 的指纹展开 `counter.rasterCounts[fp]` 次。

#### 2.3 双链路接线：`ForwardNative`（`/v1beta/models`）与 `ForwardGeminiImagesPassthrough`（`/v1/images/*`）

1. **`ExtractGeminiImageInputSize`（`gemini_image_billing_fork.go` + `gemini_messages_compat_service.go:4541-4558`）**：
   - 使用 `gjson.GetBytes` 依次查找 `generationConfig.imageConfig.imageSize`、`generationConfig.image_config.image_size`、`generation_config.image_config.image_size`、`generation_config.imageConfig.imageSize`（零 `json.Unmarshal`，消除参考图 base64 场景下的巨型反序列化）。
   - `s.extractImageInputSize(body)` 直接委托 `ExtractGeminiImageInputSize(body)`。
2. **`ForwardNative`（`gemini_messages_compat_service.go:1611-1637`）**：
   - `imageInputSize := s.extractImageInputSize(body)`
   - `imageSize := NormalizeGeminiImageBillingTierOrDefault(imageInputSize)`（现在 `"8K"` → `"8K"`）
   - `imageCount := resolveGeminiImageCount(c, originalModel, mappedModel)`（保持不把 `nano-banana-2.1/3` 放进 `isImageGenerationModel` 启发式兜底：有图按图算，0 图不按图扣费）
   - `imageOutputSizes := observedGeminiImageOutputSizes(c)`
   - 构造 `result := &ForwardResult{..., ImageSize: imageSize, ImageInputSize: imageInputSize, ImageOutputSizes: imageOutputSizes, ImageSizeByPixelArea: true}`。
   - **返回前即刻调用 `ApplyForwardImageBillingResolution(result)`**：确保 `gemini_v1beta_handler.go:863` 同步调用 `imageGenRecord.noteSuccessNative(result)` 时拿到与 `usage_logs` 完全一致的最终 `ImageSize`（如 `"8K"`、`"1K"`、`"mixed"`）；随后异步 `RecordUsage` 再次调用 `ApplyForwardImageBillingResolution(result)` 因幂等守卫为空操作。
3. **`ForwardGeminiImagesPassthrough`（`backend/internal/service/gemini_images_passthrough.go:168-186`）**：
   - 注意既有共享函数 `handleOpenAIImagesNonStreamingResponse`（`openai_images.go:1123-1149`）在 L1137 先执行 `rewriteOpenAIImagesToStorageURL`，随后在 L1148 调 `collectOpenAIResponseImageOutputSizesFromJSONBytes` 仅读 JSON `data[i].size` / 根 `"size"` 而不解码 `b64_json` 像素。为保持 OpenAI 共享路径 100% 不动，同时让 Gemini `/v1/images/*` 完整支持真实像素与 `UPSCALE` 多档混合：
     - 在 `gemini_image_billing_fork.go` 中为 `ForwardGeminiImagesPassthrough` 拆出专属响应处理 `handleGeminiImagesNonStreamingResponse`（保持与 `handleOpenAIImagesNonStreamingResponse` 相同的 `ReadUpstreamResponseBody` / `backfillOpenAIImagesB64JSON` / `rewriteOpenAIImagesToStorageURL` / 写头与 `c.Data` 行为），但在 **`rewriteOpenAIImagesToStorageURL` 之前**，对原始响应 JSON 执行 `collectGeminiImagesPassthroughOutputSizes(body)`：逐项对 `data[i].b64_json` 用 `detectImageDimensionsFromRawJSONBase64` 探测真实 `"WxH"`，若无合法图片头（如 URL 项或单测截断伪 base64）则回落到 `data[i].size` 或根字段 `"size"`（如 `gemini-go` 回显的 `"8K"`）。
   - 构造 `result := &OpenAIForwardResult{..., ImageSize: NormalizeGeminiImageBillingTierOrDefault(parsed.Size), ImageInputSize: parsed.Size, ImageOutputSizes: outputSizes, ImageSizeByPixelArea: true}`。
   - **返回前即刻调用 `ApplyOpenAIImageBillingResolution(result)`**：
     - 探测到的每张图真实像素（或回落的 `"8K"` 标签）经 `resolveGeminiImageBillingSize` 按 Google 面积规则归档（`2336×1752` 归 `2K` 而非 `4K`，`8192×8192` / `"8K"` 归 `8K`，多档混合归 `"mixed"`）；
     - 同时确保 `gemini_images.go:306` 的 `imageGenRecord.noteSuccess(result)` 拿到最终 `ImageSize`，随后异步 `RecordUsage` 因幂等守卫跳过。
4. **`resolveGeminiImageBillingSize(inputSize string, outputSizes []string)`（`gemini_image_billing_fork.go`）**：
   - 用 `ClassifyGeminiImageBillingTier` 分类每个 `outputSize`，构建 `breakdown`（键限于 `1K/2K/4K/8K`）。
   - 若 `len(breakdown) == 1`：`BillingSize` 为唯一档位，`Source = "output"`。
   - 若 `len(breakdown) > 1`（如 `UPSCALE` 混合返回 1×2K + 1×4K）：`BillingSize = ImageBillingSizeMixed`（`"mixed"`），`Source = "output"`。
   - 若 `len(breakdown) == 0`（如 SVG-only、`fileData` URI、或无合法图片头）：按 `ClassifyGeminiImageBillingTier(inputSize)` 回落至 `Source = "input"`，否则 `"2K"` / `Source = "default"`。
   - **[重要口径说明 — 列出供用户确认]**：当客户端在 `/v1beta/models` 上**省略 `imageSize`** 且上游返回真实 `1024×1024`（1K）图像时，此前因未探测输出像素而落 `2K / default`，启用像素探测后将按实际输出落 **`1K / output`**（与 Google 官方默认 1K 以及 OpenAI `/v1/images/*`「output 优先于 default」完全一致；生产渠道 12 当前未分档价格不变，开启 1K/2K/4K/8K 分档后可避免对未传尺寸的 1K 图多收 2K 费；客户端收到的 HTTP 响应字节零变化）。

#### 2.4 混合档位逐档求和计费（`gateway_usage_billing.go` + `openai_gateway_usage.go` + `gemini_image_billing_fork.go`）

1. **`GatewayService.calculateImageCost`（`gateway_usage_billing.go:1309-1394`）**：
   - `sizeTier`：当 `result.ImageSizeByPixelArea` 时，若 `result.ImageSize == ImageBillingSizeMixed` 保持 `ImageBillingSizeMixed`，否则用 `NormalizeGeminiImageBillingTierOrDefault(result.ImageSize)`；非 `ImageSizeByPixelArea` 保持 `NormalizeImageBillingTierOrDefault(result.ImageSize)`。
   - **混合档位逐档求和**：仅当 `result.ImageSizeByPixelArea && result.ImageSize == ImageBillingSizeMixed && len(result.ImageSizeBreakdown) > 1` 时触发：
     - 严格只遍历合法分辨率键白名单 `[]string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K}`（绝不碰 `"image_cache_read_tokens"` 等非尺寸键）。
     - **token 模式前置短路（防双倍计费 + 明确平铺价优先级）**：若 `resolved != nil && resolved.Source == PricingSourceChannel && resolved.Mode == BillingModeToken && !forcePerImage`（防御性兜底——正常经 `calculateRecordUsageCost` L1095-1100 已前置短路），仅当 `breakdown` 中出现的**每一个**档位均配了分组平铺价（`apiKeyHasConfiguredImagePrice(apiKey, t) == true`）时才按分组平铺逐档求和；否则直接走既有单次 token 计费返回，绝不进入逐档循环把整次请求 token 重复计费 N 次。
     - 记 `breakdownSum = Σ count_t`：
       - 若 `breakdownSum > result.ImageCount`（防异常人工构造数据超扣）：退回按 `breakdown` 中最高档 × `result.ImageCount`。
       - 若 `breakdownSum <= result.ImageCount`：对每个 `count_t > 0` 的档位 `t`，调用与非混合路径完全一致的单档计价顺序（`PricingSourceGroup (PerRequest/Image)` → 分组平铺价若该档已配（8K 返回 nil）→ `PricingSourceChannel (PerRequest/Image)` → `CalculateImageCost` 默认兜底价）计算 `sub := cost(t, count_t)` 并累加 `TotalCost` / `ActualCost`；若存在未探测到像素的剩余张数 `rem := result.ImageCount - breakdownSum > 0`（如 1 张 `inlineData` PNG + 1 张 `fileData` URI），剩余 `rem` 张按回退档位（优先 `ClassifyGeminiImageBillingTier(result.ImageInputSize)`，否则 `breakdown` 中最高档）计价并累加。
     - **保留 `BillingMode`**：取首个非空子项的 `sub.BillingMode` 赋给合并结果的 `CostBreakdown.BillingMode`（确保渠道配为 `billing_mode="per_request"` 时 `usage_logs.billing_mode` 仍落 `"per_request"`，不被静默降级成 `"image"`）；全为空时默认 `string(BillingModeImage)`。
     - 守住不变量：**总计费张数严格等于 `result.ImageCount`**。
   - 单档（含单张及同分辨率多图层如 6×2K / 2×8K）：完全沿用既有单档路径（`unitPrice(sizeTier) × result.ImageCount`），与 OpenAI 生图完全一致。
2. **`OpenAIGatewayService.calculateOpenAIImageCost` 与 `resolveOpenAIGroupImageBillingDecision`（`openai_gateway_usage.go:885-1002`）**：
   - 当 `result != nil && result.ImageSizeByPixelArea`（仅 Gemini `/v1/images/*` 透传链路）：
     - `resolveOpenAIGroupImageBillingDecision`：若 `result.ImageSize == ImageBillingSizeMixed`，直接保留 `SizeTier = ImageBillingSizeMixed`、`BillingTier = ImageBillingSizeMixed`（绝不经 `NormalizeGeminiImageBillingTierOrDefault` 折叠成 `"2K"`，避免 `usage_logs.billing_tier` 错写 `"2K"` 与 `image_size="mixed"` 矛盾；前端 `imageUsage.ts:86` 的 `knownImageBillingSizes` 已包含 `'mixed'`，管理台 `UsageTable.vue` 自动展示为 `mixed`）；否则使用 `NormalizeGeminiImageBillingTierOrDefault(result.ImageSize)`（支持 `"8K"`）。
     - 在 `calculateOpenAIImageCost` 中，若 `result.ImageSize == ImageBillingSizeMixed && len(result.ImageSizeBreakdown) > 1`：进入逐档求和前先按 `!isOpenAIGroupImageQualityBillingEnabled(apiKey)` 执行一次 `apiKey = s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey)` 刷新分组价，再复用同一套逐档求和规则（只遍历 `1K/2K/4K/8K` 白名单、保留首个非空子项 `BillingMode`、总张数严格等于 `result.ImageCount`）。
   - 当 `result == nil || !result.ImageSizeByPixelArea`（所有 OpenAI / Grok `/v1/images/*`）：**100% 原逻辑不动**，守住 `TestOpenAIGatewayServiceRecordUsage_ChannelMixedOutputImageSizesBillByResolvedSizeAndCount`。
3. **`extractGeminiUsage`（`gemini_messages_compat_service.go:3254-3272`）**：
   - 遍历 `candidatesTokensDetails` 时，累加所有 `modality == "IMAGE"` 条目的 `tokenCount`（去掉 `return false` 早停），并用显式 `hasImageTokens bool` 标记是否存在至少一条有效数值（当 `detail.Get("tokenCount").Type != gjson.Null` 时置 `hasImageTokens = true`），从而保持「显式 `0` 仍视为有效 usage、缺失（`gjson.Null`）才返回 `nil`」的既有契约。

#### 2.5 `collectGeminiSSEObserved` 修复（`gemini_messages_compat_service.go:2685-2845`）

- 当前问题：
  1. `lastWithParts = parsed` 覆盖前一个 chunk，增量 SSE 若先吐图片 part 后吐文本/另一张图片/finishReason chunk，早期图片 part 都会丢失；
  2. `mergeCollectedTextParts` 在 `len(textParts) == 0` 时直接返回，纯图片流永远无法合并；
  3. `reader.ReadLineString()` + `[]byte(payload)` 对 100–300 MB chunk 会产生额外整包堆拷贝。
- 修复方式（**严格划分快路径与增量多图路径，零破坏既有纯文本与单 chunk SSE 行为**）：
  1. 改为 `reader.ReadLine()`（直接操作 `[]byte`，减少大包字符串拷贝）。
  2. 在读取每个 chunk 时，除保留既有 `last`、`lastWithParts`、`collectedTextParts` 之外，同步用轻量指纹（键含 `(thought, kind, mimeType, hash)`）按 multiset-max 收集跨 chunk 的媒体 part（`inlineData`/`inline_data`/`fileData`/`file_data`），并标记 `needsMediaPartMerge bool`（仅当媒体 part 实际跨越了多个不同 chunk、或早期 chunk 出现过而 `lastWithParts` 中未包含该媒体 part 时为 `true`）。
  3. **快路径（`!needsMediaPartMerge`——覆盖全部纯文本流、单 chunk SSE 如 `gemini-go`、以及不含跨 chunk 丢图的流）**：
     - 原封不动执行既有 `attachGeminiGroundingMetadata(mergeCollectedTextParts(pickGeminiCollectResult(last, lastWithParts), collectedTextParts), grounding.Raw())`。
     - **保证**：
       - 上游 `TestCollectGeminiSSEObserved_SeesTerminalChunkEvenWhenAggregateDropsIt`（`gemini_native_response_signal_test.go:502-525`，断言纯文本流末块空 parts 的 `finishReason="PROHIBITED_CONTENT"` 不合并进聚合结果）**100% 保持绿**；
       - 单 chunk `gemini-go` SSE 绝不会发生图片被复制双倍计费；
       - `Forward`（`/v1/messages`）与 `forwardClaudeBodyAsOpenAI`（`/v1/chat/completions`）的纯文本 / `thought` 文本 / `functionCall` 行为 **100% 逐字节不变**。
  4. **增量多图合并路径（仅当 `needsMediaPartMerge == true`）**：
     - 由专用函数 `mergeCollectedGeminiMediaParts(base, last, collectedTextParts, mediaParts)` **从零重建** `candidates[0].content.parts`（替换而非叠加 `base.existingParts`，根绝重复）：
       - 保留 `lastWithParts` 中非媒体且非普通重复文本的 part（如 `functionCall`、非重复文本），文本部分按需合并（且不把 `thought: true` 思考文本误覆盖进正文）；
       - 追加全部去重后的 `mediaParts`（**原样保留 `thought: true` 草稿图 part** 给客户端 HTTP 响应，跳过思考图计费仅发生在 `observeGeminiImageOutputs` 中）；
       - 仅当 `base` 缺少 `candidates[0].finishReason` / 顶层 `usageMetadata` 而 `last` 携带时，从 `last` 补齐 `finishReason` / `safetyRatings` / `usageMetadata` / `modelVersion`（确保增量流末块空 parts 时元数据不丢失）。

---

### 模块 3：模型白名单、分组开关、在途预留与报表/广场

#### 3.1 模型白名单与下游触点

1. **`backend/internal/service/gemini_images_passthrough.go:23-25`**：
   ```go
   var geminiImageModelsNamedWithoutImage = map[string]struct{}{
       "gemini-nano-banana-2.1": {},
       "gemini-nano-banana-3":   {},
   }
   ```
   自动解锁：
   - `/v1/images/generations` & `/v1/images/edits` 准入（`validateCompatibleImagesModel` / `isGeminiCompatibleImageModel` / `ForwardGeminiImagesPassthrough`）；
   - `GeminiImageGenerationDenied` 生图权限门禁；
   - `/v1/responses` 的 400 生图模型门禁（`gemini_responses_compat_max_tokens_fork.go`）；
   - `/v1/chat/completions` 的生图模型 legacy 保护（`gemini_chat_completions_max_tokens_fork.go`）。
2. **`/v1beta` 生图记录（`backend/internal/handler/gemini_v1beta_handler.go:421`）**：
   - 将 `if service.IsGeminiImageGenerationModel(modelName)` 改为：
     `if service.IsGeminiImagesPassthroughModel(reqModel) || service.IsGeminiImagesPassthroughModel(modelName)`。
   - 同时检查渠道映射前后的两个模型名（避免渠道把 `gemini-nano-banana-3` 映射到自定义别名后漏记），配合 `ForwardNative` 返回前已执行的 `ApplyForwardImageBillingResolution(result)`，让 `imageGenRecord.noteSuccessNative(result)` 准确落库 `image_count` 与最终 `image_size`。
3. **运营生图报表（`backend/internal/repository/operation_image_report_repo.go:25-36, 50-54, 331`）**：
   - `imageModelPredicate` 的 `gemini` 分支扩展为：
     ```sql
     (%s = 'gemini' AND (%s ILIKE 'gemini-%%image%%' OR LOWER(%s) IN ('gemini-nano-banana-2.1', 'gemini-nano-banana-3')))
     ```
   - `ListImageAccountConcurrency` 的 `ImageAccountCategoryGemini` 分支：因既有 `modelRestrictionWhere(likePattern)` 仅支持单个 `ILIKE` 模式，新增独立谓词辅助函数 `geminiModelRestrictionWhere()` 放行 `k ILIKE 'gemini-%image%' OR LOWER(k) IN ('gemini-nano-banana-2.1', 'gemini-nano-banana-3')`。
4. **原生在途预留参考图剥离（`backend/internal/handler/gateway_inflight_reservation_fork.go:20-29`）**：
   - 将 `if service.IsGeminiImageGenerationModel(mappedModel)` 改为 `if service.IsGeminiImagesPassthroughModel(requestModel) || service.IsGeminiImagesPassthroughModel(mappedModel)`，避免 `gemini-nano-banana-2.1/3`（含渠道映射别名）带大图参考图时输入 token 估算被 base64 撑爆。

#### 3.2 `image_count_billing` 对 `gemini` 平台解锁

- 后端 3 处校验同步加入 `PlatformGemini`：
  - `backend/internal/service/admin_group.go:558-559`（`CreateGroup`）：允许 `PlatformComposite || PlatformOpenAI || PlatformGemini`
  - `backend/internal/service/admin_group.go:895-897`（`UpdateGroup`）：同上
  - `backend/internal/service/group_service.go:221-229`（`Update`）：同上（并更新报错文案）；`group_service.go:109-114`（`Create` 固定创建 Anthropic 分组，维持拒绝）
- 前端 `GroupsView.vue` 同步解锁（见模块 4）。
- **计费交互核实**：`ForwardNative` 已设置 `ImageEndpoint: imageCount > 0`，`ForwardGeminiImagesPassthrough` 已设置 `ImageEndpoint: true`。当渠道定价为 `billing_mode=image`（生产现状）时，无论开关开闭均按 `imageCount × 档位价` 结算；当管理员将某 Gemini 渠道配置为 `billing_mode=token` 且需要强制按张结算时，开启该开关即可生效，与 OpenAI 行为完全一致。

#### 3.3 在途余额预留防 8K 高估（`billing_inflight_reservation.go` + `billing_inflight_reservation_fork.go` + `gateway_inflight_reservation_fork.go`）

- 问题（三处都要覆盖）：
  1. `/v1beta/models` 入口的 `geminiNativeInflightEstimate` 构造的是 `req.Kind = InflightEstimateToken`（`gateway_inflight_reservation_fork.go:20-29`），在 `estimateOne` 中走 **`default:` 分支（L615-625）**，而不是 `case InflightEstimateImage`！若只改 `InflightEstimateImage` 而漏掉 `default:` 的 L621，99.5%+ 原生流量仍会调 `maxPerRequestPrice(resolved)` 全部按 8K 价冻结；
  2. 在 `case InflightEstimateImage`（L578-592，供 Gemini `/v1/images/*` 走）中，即便 `perRequestMode` 精准算出了渠道 8K 价 `$0.35`，紧跟其后的 `CalculateImageCost` 循环仍会拿内置默认价（`$0.134 × 6 = $0.804`）和 `cost` 取 `max`，把 `$0.35` 反向拉高到 `$0.804`（且注意 `imagePriceConfigFromAPIKey(apiKey)` 在 `apiKey.Group != nil` 时恒返回非 nil 结构体，绝不能用 `!= nil` 判断分组是否配了平铺价，必须逐档用 `apiKeyHasConfiguredImagePrice(apiKey, tier)` 判断！）；
  3. OpenAI `/v1/images/*` 的估算值必须 100% 逐字节保持原样（不可在 `perRequestMode && cost > 0` 时对 OpenAI 跳过 `CalculateImageCost`）。
- 设计（最小 hook，逻辑放 `billing_inflight_reservation_fork.go`；**不动 `handler/openai_images.go`**）：
  1. `InflightEstimateRequest` 新增两个字段（紧跟既有二开字段 `ImageQuality`）：
     - `ImageSize string`
     - `ImageAllow8K bool`（显式隔离开关：仅 Gemini `/v1beta` 与 Gemini `/v1/images/*` 置 `true`；为 `false` 时 `estimateOne` **100% 走原逻辑**，保证 OpenAI / Grok / Anthropic 在途预留零变化！）
  2. 仅两处 Gemini 入口填充这两个字段：
     - `geminiNativeInflightEstimate`（`handler/gateway_inflight_reservation_fork.go:20-29`）：当 `service.IsGeminiImagesPassthroughModel(requestModel) || service.IsGeminiImagesPassthroughModel(mappedModel)` 时，设置 `req.ImageSize = service.ExtractGeminiImageInputSize(body)` 且 `req.ImageAllow8K = true`；
     - `handler/gemini_images.go:149`：`reserveInflightBalance` 传入 `ImageSize: parsed.Size, ImageAllow8K: true`。
     - `handler/openai_images.go` **完全不动**（同时保持 `handler/inflight_reservation_fork_hooks_unit_test.go:19-29` 的正则锚点零变动）。
  3. 新增 fork 函数 `inflightPerRequestPrice(resolver *ModelPricingResolver, resolved *ResolvedPricing, req InflightEstimateRequest) float64`：
     - 当 `!req.ImageAllow8K`：直接返回 `maxPerRequestPrice(resolved)`（OpenAI / 其他平台零改动）。
     - 当 `req.ImageAllow8K` 且 `resolved.Mode == BillingModeImage || (resolved.Mode == BillingModePerRequest && hasImageSizeTierLabels(resolved))`：
       - 若 `req.ImageSize != ""` 且 `tier, ok := ClassifyGeminiImageBillingTier(req.ImageSize)` 命中：优先取 `resolver.LookupRequestTierPrice(resolved, tier)`；未命中取 `resolved.DefaultPerRequestPrice`（若 `> 0`）；若 `tier == "8K"` 且仍未命中则按 `4K→2K→1K` 取最高已配置档位，否则取 `maxPerRequestPriceExcluding8K(resolved)`。
       - 若 `req.ImageSize == ""`：取除 `"8K"` 之外所有档位与 `DefaultPerRequestPrice` 的最大值（省略 `imageSize` 不会触发 8K 出图）。
     - 其余非图片按次模式：返回 `maxPerRequestPrice(resolved)`。
  4. 在 `estimateOne` 两处接入（覆盖全部 Gemini 入口）：
     - **`default:` 分支（L621，覆盖 `/v1beta/models` 99.5%+ 流量）**：将 `maxPerRequestPrice(resolved)` 替换为 `inflightPerRequestPrice(d.resolver, resolved, req)`。
     - **`case InflightEstimateImage` 分支（L578-592，覆盖 Gemini `/v1/images/*`）**：
       - L580 将 `maxPerRequestPrice(resolved)` 替换为 `inflightPerRequestPrice(d.resolver, resolved, req)`；
       - L582-589 遍历 `inflightImageEstimateTiers(apiKey, req.ImageQuality, req.ImageSize, req.ImageAllow8K)` 时：
         - 若 `!req.ImageAllow8K`（OpenAI / 其他）：照旧对每档调用 `d.billing.CalculateImageCost`（100% 保持原样）；
         - 若 `req.ImageAllow8K`（Gemini `/v1/images/*`）：若 `perRequestMode && cost > 0`，**仅对 `apiKeyHasConfiguredImagePrice(apiKey, tier) == true` 的档位**调用 `CalculateImageCost` 取 `max`（确保分组显式配了平铺价的档位按平铺价预留，但绝不让内置默认价 `$0.268` / `$0.804` 反向覆盖已命中的渠道/分组逐模型按次价 `$0.04` / `$0.35`！）；若 `!perRequestMode || cost <= 0`，正常遍历 `CalculateImageCost`（无渠道配置时仍受 8K 6× 默认价兜底）。
       - `inflightImageEstimateTiers`：仅当 `req.ImageAllow8K && !isOpenAIGroupImageQualityBillingEnabled(apiKey)` 且 `ClassifyGeminiImageBillingTier(req.ImageSize) == "8K"` 时返回 `[]string{ImageBillingSize8K}`；其余情况保持返回 `["1K","2K","4K"]`（质量模式保持原样）。
  5. **已知权衡**：
     - 多图层预留：请求入口无法预知模型生成图层数（1–14），`/v1beta` 先按 1 张请求档位预留，响应后按实际返回 N 张精确结算。
     - 显式 `$0` 档位仍维持既有 `validCost(0) == false` 行为（不影响默认 `FailClosedOnUnpriced=false` 配置）。

#### 3.4 模型广场展示（`model_plaza_service.go` + `model_plaza_legacy_handler.go`）

1. **`plazaImageDisplayPricing`（`backend/internal/service/model_plaza_service.go:307-348`）**：
   - 将 `channelTierPrice` 的匹配统一改为 `strings.EqualFold(strings.TrimSpace(p.Intervals[i].TierLabel), label)`（同时修复既有 `1K/2K/4K` 大小写敏感问题）。
   - 当分组设置了平铺 `ImagePrice1K/2K/4K` 时，保留原 `1K/2K/4K` 合成逻辑，并**额外检查渠道原始 `p.Intervals` 中是否存在显式 `8K`（大小写无关）区间**；若存在且 `PerRequestPrice != nil`，将其追加进 `clone.Intervals`（不回落到 `p.PerRequestPrice`），避免 8K 档被清空。
2. **`backend/internal/handler/model_plaza_legacy_handler.go:69-76, 427, 482-488, 531-544`**：
   - `looksLikeImageModelLegacy`（L427）：额外判断 `service.IsGeminiImagesPassthroughModel(name)`，让 `gemini-nano-banana-2.1` / `gemini-nano-banana-3` 在任何定价模式下都能被识别为生图模型。
   - `modelPlazaLegacyImageTiers`（L69-76）新增字段 `Price8K *float64 json:"price_8k"`。
   - **严格条件展示**：`Price8K`（L482-488）仅通过新增辅助函数 `resolveExplicitImageTierLegacy(p, "8K")`（邻近 `resolveImageTierLegacy` L531-544）获取——只在渠道 `p.Intervals` 显式存在 `TierLabel` 匹配 `"8K"`（大小写无关）且 `PerRequestPrice != nil` 时返回非空指针，**绝不回落到 flat `PerRequestPrice` 或 `Group.GetImagePrice`**。未配置 8K 档的模型（如 `gpt-image-2`、`gemini-3-pro-image`、`gemini-nano-banana-2.1`）`price_8k` 恒为 `null`。

---

### 模块 4：前端管理台与用户侧适配

| 文件 | 改动点 |
|---|---|
| `frontend/src/utils/imageUsage.ts` | 1. `knownImageBillingSizes`（L48）加入 `'8K'`：`new Set(['1K', '2K', '4K', '8K', 'mixed'])`，防止用量页将 `8K` 误标为「历史未标准化」。<br>2. `formatImageSizeBreakdown`（L121）白名单扩展为 `['1K', '2K', '4K', '8K']`（保持严格白名单，绝不渲染 `image_cache_read_tokens`）。 |
| `frontend/src/components/admin/channel/PricingEntryCard.vue` | `addMediaTier()`（L397）的默认标签数组改为 `['1K', '2K', '4K', '8K', 'HD']`，方便运营人员点击添加档位时直接出现 `8K`。 |
| `frontend/src/components/admin/channel/IntervalRow.vue` | 输入框 placeholder（L79）由 `'1K / 2K / 4K'` 改为 `'1K / 2K / 4K / 8K'`。 |
| `frontend/src/views/admin/GroupsView.vue` | 3 处（L915 创建表单、L2577 编辑表单、L5653 `resetDisabledBatchImagePricing`）将 `platform === 'composite' \|\| platform === 'openai'` 扩展为允许 `platform === 'gemini'`，与后端校验完全一致。 |
| `frontend/src/api/modelPlazaLegacy.ts` | `ModelPlazaImageTiers`（L35-42）新增 `price_8k?: number \| null`。 |
| `frontend/src/views/user/ModelPlazaView.vue` | 1. `perRequestTiers()`（L307-315）：`hasSize` 同步判断 `tiers.price_8k != null`；仅当 `tiers.price_8k != null` 时追加 `{ label: '8K', price: fold(tiers.price_8k) }`。<br>2. `tierBadgeClass()`（L328-342）：为 `'8K'` 新增独立样式（如 `border-rose-200 bg-rose-50 text-rose-700 dark:border-rose-900/50 dark:bg-rose-900/20 dark:text-rose-300`）。 |
| `frontend/src/components/admin/usage/UsageTable.vue` | [设计决策] 无需大改：`formatImageBillingSize` 与 `formatImageSizeBreakdown` 改完后自动展示 `8K`、`mixed` 与 `2K x 1, 4K x 1` 明细；`imageUnitPrice` 在混合档位下展示均价（`actual_cost / image_count`），配合明细列可读。 |

---

### 模块 5：大包性能、错误处理与生产部署配置加固

#### 5.1 后端代码加固

1. **流式透传零巨型拷贝（`backend/internal/service/gemini_messages_compat_service.go:3032-3092`）**：
   - `handleNativeStreamingResponse` 将 `reader.ReadLineString()` + `[]byte(payload)` 改为 `reader.ReadLine()`（直接操作 `[]byte`）：
     - 非 OAuth 透传直接 `c.Writer.Write(line)`，且 `rawBytes` 取自 `bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))` 零拷贝子切片；
     - OAuth 路径仅对解包结果写出 `[]byte("data: ")` + `rawToWrite` + `[]byte("\n\n")`。
     - 消除每个 100–300 MB 单 chunk SSE 响应额外产生的 100–300 MB 堆拷贝。
2. **`/v1beta` 响应体超限错误信封修正（`backend/internal/service/gemini_messages_compat_service.go:2950`）**：
   - `TooLargeWriter`（`upstream_response_limit.go:45`）的签名为单参数 `func(c *gin.Context)`。
   - 将 `ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)` 的回调改为：
     ```go
     func(c *gin.Context) {
         _ = s.writeGoogleError(c, http.StatusBadGateway, "Upstream response too large")
     }
     ```
     与 `/v1beta` 协议契约一致（仅在超过读取上限的错误分支触发，不影响任何正常 200 响应）。
3. **生图返回 URL 零拷贝体积预检（`backend/internal/service/openai_images_url_return.go:146-158`）**：
   - 将 `int64(len(item.Get("b64_json").String())) > limit` 改为零拷贝长度读取：当 `b64 := item.Get("b64_json"); b64.Type == gjson.String` 且 `b64.Raw` 不含反斜杠转义时，直接使用 `max(int64(len(b64.Raw))-2, 0)`（含转义时再退回 `int64(len(b64.String()))`）。
   - **严守逐字节不变**：阈值判定语义与改前 100% 等价（不会改变任何 OpenAI 请求是否改写 URL 的边界），同时完全消除对 40–80 MB base64 的无谓堆分配拷贝。（若未来需对 8K 开启 `image_return_url`，可通过对象存储配置调大 `MaxImageBytes`。）

#### 5.2 生产部署配置模板（`deploy/production/`）

1. **`deploy/production/env.example`**：新增两项带详细中文注释的配置：
   ```dotenv
   # 上游非流式响应体读取上限（默认 128 MiB）。
   # Nano Banana 3 单张 8K 约 40 MB、多图层（含 thoughtSignature）可达 150-300+ MB，
   # 对齐流式单行上限（gateway.max_line_size 默认 500 MiB）设为 512 MiB。
   GATEWAY_UPSTREAM_RESPONSE_READ_MAX_BYTES=536870912

   # 上游响应头等待超时（默认 600s；非流式与单 chunk 流在出图完成前不会返回响应头）。
   # 对齐 core Caddy 1000s 与下游写超时 1000s，避免未来 gemini-go 预算放宽到 >600s 时被提前掐断。
   GATEWAY_RESPONSE_HEADER_TIMEOUT=1000
   ```
   （注：与 `CLAUDE.md` 中 WS 阈值规则相同，`env.example` 只是模板，部署前需手工同步至 `core` 的 `/opt/sub2api/compose/.env.production`。）
2. **`deploy/production/Caddyfile`**：
   - 现有 `Caddyfile:34-48` 使用 `zstd`、`gzip 6`、`minimum_length 256` 与精确的 8 项 MIME 白名单（刻意排除 `text/event-stream`）。
   - **完整保留既有 `encode` 内部配置与精确 MIME 白名单一字不改**，仅在其上方加命名 matcher 排除全部生图与 Gemini 原生路径（含根路径别名 `/images/generations`、`/images/edits` 与 `/antigravity/v1beta/models/*`）：
     ```caddyfile
     @compressible {
         not path /v1beta/models/* /v1/images/* /images/generations /images/edits /antigravity/v1beta/models/*
     }
     encode @compressible {
         zstd
         gzip 6
         minimum_length 256
         match {
             header Content-Type text/html*
             header Content-Type text/plain*
             header Content-Type text/css*
             header Content-Type application/json*
             header Content-Type application/javascript*
             header Content-Type application/xml*
             header Content-Type application/rss+xml*
             header Content-Type image/svg+xml*
         }
     }
     ```
   - 说明：`/v1beta/models/*` 的文本流量走 SSE（本就不在白名单中），极少量非流式文本响应略增带宽，换取 8K 多图层大 JSON 零 Caddy 压缩 CPU 与内存峰值，同时保证其他所有 SSE 端点绝不受影响（[设计决策]）。

---

## 6. 已明确标注的设计决策（Calls Made）与口径说明

以下细节在既有业务方向下由设计阶段敲定，请审阅确认：

1. **8K 分类器严格隔离在 Gemini 链路内**：共享 `ClassifyImageBillingTier` 与 `NormalizeImageBillingTierOrDefault` 保持 3 档不动，8K 与 Google 面积分级仅通过 `ClassifyGeminiImageBillingTier` 生效于 Gemini `/v1beta/models` 与 Gemini `/v1/images/*` 透传链路，确保 OpenAI 尺寸路由、Grok 几何映射、Antigravity 及全部上游单测 100% 零改动。
2. **`/v1beta/models` 省略 `imageSize` 时的档位归属**：启用像素头探测后，未传 `imageSize` 且上游实际返回 `1024×1024`（1K）图像时，落库由原先的 `2K / default` 变为更准确的 **`1K / output`**（客户端 HTTP 响应字节零变化；生产渠道 12 当前无分档故价格不变，开启 1K/2K/4K/8K 分档后可避免对 1K 默认图收 2K 费）。
3. **渠道漏配 `8K` 且未填 `per_request_price` 时的防零元回退**：先走 `DefaultPerRequestPrice`（若 `>0`）；若 `DefaultPerRequestPrice == 0` 则按 `4K → 2K → 1K` 取最高已配置档位，既不误落 `1K` 也不免费漏单。
4. **`getDefaultImagePrice("8K")` 兜底倍率**：取 `basePrice * 6`（= 既有 4K `2×` 的 3 倍，对齐 Google 官方 8K = 3×4K 的比例；仅无渠道且无分组配置时生效）。
5. **多图层在途余额预留按 1 张请求档位冻结**：入口无法预知模型生成图层数，先按 1 张请求档位预留，响应后按实际返回 N 张精确结算。
6. **Caddy 压缩排除粒度**：保留既有 `gzip 6` / `minimum_length 256` / 精确 MIME 白名单不变，按路径排除 `/v1beta/models/*`、`/v1/images/*`、`/images/generations`、`/images/edits`、`/antigravity/v1beta/models/*`。
7. **纯 `[image/svg+xml]` 异常响应计 1 张**：正常 `[svg, png]` 按栅格计 1 张，极端异常仅回 `[svg]` 时按 `svgTotal` 计 1 张，防止 0 计费漏洞。

---

## 7. 验证与测试策略

### 7.1 后端单元测试（`-tags unit`）

新增独立测试文件 `gemini_nb3_8k_multilayer_fork_test.go`（service）与 `gemini_nb3_handler_fork_test.go`（handler），覆盖：
1. **8K 尺寸分类与隔离矩阵**：
   - 共享 `ClassifyImageBillingTier` / `NormalizeImageBillingTierOrDefault`：全部既有断言不变，且 `"8K"` 仍返回 `("", false)` / `"2K"`（OpenAI 尺寸路由、Grok、Antigravity 零回归）。
   - Gemini `ClassifyGeminiImageBillingTier`：全 14 种画幅 × 4 档（56 组 Google 官方像素尺寸）逐一断言精确命中，特别包含 `1344x756 -> 1K`、`2336x1752 -> 2K`、`5632x704 -> 2K`、`11264x1408 -> 4K`、`22528x2816 -> 8K`、`7680x4320 -> 8K` 及大小写 `"8k"/"8K"`。
2. **多图层 / SVG / 思考图计数矩阵**：
   - 跳过 `thought: true` 草稿图计费（含 2 张 thought + 1 张终图 → `1`；仅有 thought 无终图 → `0`）。
   - 栅格 6 图层（1 JPEG + 5 RGBA PNG）→ `6`，`breakdown = {"2K": 6}`。
   - `SVG_LAYERING`：`[svg, png]` → `1`；`[png]` → `1`；纯 `[svg]` → `1`；`[thought png, svg, png]` → `1`。
   - 四种传输形态：非流式、单 chunk SSE、累积式 SSE（重复发同一张图及两张同内容图）、增量式 SSE（图 1 在 chunk 1、图 2 在 chunk 2）全部精确计数。
   - `collectGeminiSSEObserved`：增量式多图 SSE 分片发 `[thought img]`、`[img1]`、`[img2]`、`[finishReason + usageMetadata]` 后，聚合 HTTP 响应保留全部 part（含 `thought`）与 `finishReason`/`usageMetadata` 且无图片重复，计费观测精确为 `2`；单 chunk SSE（`gemini-go`）走快路径无重复；纯文本 SSE 末块 `PROHIBITED_CONTENT` 保持既有 `TestCollectGeminiSSEObserved_SeesTerminalChunkEvenWhenAggregateDropsIt` 语义不变。
   - `extractGeminiUsage`：多条 `IMAGE` 模态明细求和，且显式 `0` 与缺失（`null`）语义不混淆。
   - 客户端中途断开（`clientDisconnect && !streamFinished`）：仅计已送达的图数。
   - `ExtractGeminiImageInputSize`：camelCase / snake_case / 混合嵌套大小写均正确提取 `"8K"`。
3. **计费矩阵**：
   - `/v1beta/models` 与 Gemini `/v1/images/*` 两条链路：单张 8K、多图层 6×2K、多图层 2×8K、混合 `UPSCALE`（1×2K + 1×4K → `image_size="mixed"`, 费用 = `price(2K) + price(4K)`；`/v1/images/*` 下 `billing_tier` 同为 `"mixed"` 而非 `"2K"`；`billing_mode="per_request"` 在混合档位下不降级为 `"image"`）、1 张 PNG + 1 张 `fileData`（无像素）补齐剩余张数；`/v1/images/*` 开启 `image_return_url` 时仍在改写 URL 前准确探测出 `b64_json` 像素；`image_generation_records.image_size` 与 `usage_logs.image_size` 一致；重复调用 `Apply*ImageBillingResolution` 幂等不变。
   - 渠道配了 `1K/2K/4K` 但未配 `8K`：带 `Tokens` 的 `/v1beta` 请求**绝不**误落 `1K`；有 `DefaultPerRequestPrice` 时落默认价，无默认价时落 `4K` 而非 `$0`。
   - 渠道 `BillingModeToken` 且未开 `image_count_billing` 遇混合尺寸：只计一次 token 费，绝不双倍扣费；开启 `image_count_billing` 后按返回张数逐档结算。
   - 分组配置了 `ImagePrice1K/2K/4K` + 渠道配置了 `8K`：`Group.GetImagePrice("8K") == nil`，准确命中渠道 `8K` 价。
   - 显式 `$0` 档位不被回落覆盖；无任何配置时 `getDefaultImagePrice("8K") == basePrice * 6`。
   - `image_count_billing` 对 `gemini` 平台创建/更新放行。
4. **在途预留矩阵**：
   - 渠道配了 `1K=0.04, 2K=0.06, 4K=0.12, 8K=0.35`（`BillingModeImage` 与 `BillingModePerRequest` 均测）：`/v1beta`（`InflightEstimateToken` → `default:` 分支）与 Gemini `/v1/images/*`（`InflightEstimateImage` 分支）发 `1K/2K/4K/8K/省略` 分别预留 `0.04/0.06/0.12/0.35/0.12`（既不被 8K 拉高 1K/2K/4K，也不被默认 `$0.268` / `$0.804` 拉高渠道价）；分组仅配平铺 `ImagePrice2K=0.20` 时 2K 预留 `0.20` 而 8K 仍保持渠道 `$0.35`；OpenAI `/v1/images/*`（`ImageAllow8K=false`）估算值与改前逐字节一致；`gemini-nano-banana-2.1/3`（含渠道映射别名）带 10MB 参考图时 `BodyBytes` 正确剥离 base64。
5. **模型广场 / 模型白名单 / 错误信封 / URL 预检**：
   - `model_plaza_legacy_handler`：配了 `8K` 的模型返回 `price_8k`，未配 `8K`（哪怕有 flat `per_request_price`）的模型 `price_8k == nil`；`looksLikeImageModelLegacy` 识别 `gemini-nano-banana-2.1/3`；`plazaImageDisplayPricing` 大小写无关匹配且在分组有 1K/2K/4K 时保留渠道 `8K`。
   - `/v1beta` 响应超 `UpstreamResponseReadMaxBytes` 返回 Google JSON 错误信封而非 OpenAI 错误信封。
   - `openai_images_url_return.go` 零拷贝长度校验与原 `len(String())` 判定结果完全等价（含普通 base64 与含 `\/` 转义 base64）。
   - 源码锚定测试：钉住新增的 hook 调用点，防后续上游合并静默丢失。

### 7.2 集成测试与全量检查

- `go build ./... && go vet ./... && go vet -tags unit ./... && go vet -tags integration ./...`
- `gofmt -l ./cmd ./internal ./pkg` 无输出
- `go test -tags unit ./internal/...` 全绿
- `TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration ./internal/repository/ -run TestMigrations`（验证 `253_usage_logs_allow_8k_image_size.sql` 及 `usage_logs` 写入 `'8K'` / `'mixed'` 通过）
- `golangci-lint` 按 `CLAUDE.md` 版本（`@v2.14.0`）全量通过
- 前端：`npx pnpm@9 run lint:check && npx pnpm@9 typecheck && npx pnpm@9 test:run` 全绿（含 `imageUsage`、`GroupsView`、`ModelPlazaView` 相关单测）

### 7.3 双 Worktree 逐字节回归验证（遵守 `image-path-byte-exact.md`）

在合并/提交前，基于修改前基线提交（`38ef6ae91`）与修改后工作树分别起只读 worktree，运行同一份端到端回归套件，逐字节对比**状态码、全部响应头、响应体、上游调用序列**：
- OpenAI `/v1/images/generations` & `/v1/images/edits`（OAuth direct、Responses 桥、二开 codex 端点、API Key、1K/2K/4K、质量计费、尺寸路由账号限制、408/429/Retry-After）；
- Grok `/v1/images/generations`（含 `size="8K"` 与常规尺寸）；
- Gemini `/v1/images/generations` & `/v1/images/edits`（`gemini-3-pro-image-preview`、`gemini-nano-banana-2.1`）；
- Gemini `/v1beta/models`（非流式 & 流式 1K/2K/4K 单图、400/408/502 错误透传）。
目标：所有既有场景客户端可见输出 **零字节差异**。

---

## 8. 上线前置步骤与灰度顺序

上线必须严格按以下顺序执行，避免 8K 写入撞约束或大包撞限制：

1. **前置配置同步（`core` 服务器）**：
   - 在 `/opt/sub2api/compose/.env.production` 新增：
     - `GATEWAY_UPSTREAM_RESPONSE_READ_MAX_BYTES=536870912`
     - `GATEWAY_RESPONSE_HEADER_TIMEOUT=1000`
   - 同步更新生产 `Caddyfile`（保留原 `encode` 内部配置与 MIME 白名单，仅增加 `@compressible` matcher 排除生图路径）并 `caddy reload`。
2. **发布 `sub2api` 新镜像**：
   - 启动时自动执行迁移 `253_usage_logs_allow_8k_image_size.sql`（`NOT VALID`，毫秒级完成；避开 `usage_logs` 备份/长查询窗口）。
   - 验证点：日志无迁移报错；既有 1K/2K/4K 请求正常计费与落库；已有 `8K` 请求开始正常落库 `image_size='8K'`。
3. **后台配置定价（管理台 → 渠道 12 `as香蕉` → `gemini-nano-banana-3`）**：
   - 为 `gemini-nano-banana-3` 配置 `intervals`：`1K`、`2K`、`4K`、`8K` 各自单价（按需保留合理默认 `per_request_price`）。
   - 检查模型广场：`gemini-nano-banana-3` 显示 `1K / 2K / 4K / 8K` 四档价格，其他模型不出现 `8K`。
4. **开启上游 `gemini-go`（`claude_pool-main`）动态开关灰度**：
   - 先开 `image_gen.nb3_8k_mode`（小流量验证单张 8K 端到端链路、耗时、内存与 `usage_logs` 扣费）；
   - 再开 `image_gen.nb3_multi_image = true`（验证 6 图层拆解返回全部图层、`image_count = 6`、总价 = `6 × 档位价`）；
   - 最后按需开 `image_gen.nb3_task = upscale` / `all`（验证 `UPSCALE` 多图与 `SVG_LAYERING` 返回 `[svg, png]` 计 1 张）。
5. **回滚预案**：
   - 若上游多图层/8K 出现异常，优先在 `gemini-go` 侧即时关闭 dynconf 开关（秒级止损，无需重启 `sub2api`）；
   - 迁移 253 仅放宽 CHECK 约束，向后兼容旧版 `sub2api` 镜像，可直接回滚容器镜像而无需回滚数据库。

---

## 9. 留给实现阶段决定的细节（Left to the Builder）

- 新增 `_fork.go` 文件的内部辅助函数命名与拆分粒度（只需保持对上游文件的改动收敛且有源码锚定测试）。
- 前端单元测试文件组织方式（复用现有 `*.spec.ts` 或新增独立 spec）。
- 轻量指纹的哈希具体实现细节（如 `crypto/sha256` 或 `hash/fnv`，只需满足 O(1) 采样头/中/尾各 512B、低碰撞率且无大内存分配）。
- `detectImageDimensionsFromRawJSONBase64` 处理转义字符时的缓冲复用策略（如 `sync.Pool` 或局部固定切片）。
