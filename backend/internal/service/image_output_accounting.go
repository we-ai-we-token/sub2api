package service

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/tidwall/gjson"
)

type openAIImageOutputCounter struct {
	seen         map[string]struct{}
	seenSizes    map[string]string
	seenOrder    []string
	dataSizes    []string
	count        int
	maxDataCount int

	legacyPartialFilter bool // 二开：/v1/images 流式出口按合并前的判据过滤部分图，见 openai_images_output_count_fork.go
}

func newOpenAIImageOutputCounter() *openAIImageOutputCounter {
	return &openAIImageOutputCounter{
		seen:      make(map[string]struct{}),
		seenSizes: make(map[string]string),
	}
}

func (c *openAIImageOutputCounter) Count() int {
	if c == nil {
		return 0
	}
	if c.maxDataCount > c.count {
		return c.maxDataCount
	}
	return c.count
}

func (c *openAIImageOutputCounter) Sizes() []string {
	if c == nil {
		return nil
	}
	sizes := make([]string, 0, len(c.seenOrder)+len(c.dataSizes))
	for _, key := range c.seenOrder {
		if size := strings.TrimSpace(c.seenSizes[key]); size != "" {
			sizes = append(sizes, size)
		}
	}
	if len(sizes) == 0 && len(c.dataSizes) > 0 {
		sizes = append(sizes, c.dataSizes...)
	}
	if len(sizes) == 0 {
		return nil
	}
	return sizes
}

func (c *openAIImageOutputCounter) AddJSONResponse(body []byte) {
	if c == nil || len(body) == 0 || !gjson.ValidBytes(body) {
		return
	}
	root := gjson.ParseBytes(body)
	c.addDataArray(root.Get("data"))
	c.addOutputArray(root.Get("output"))
	c.addOutputArray(root.Get("response.output"))
	c.addRootSizeFallback(root)
}

func (c *openAIImageOutputCounter) AddSSEData(data []byte) {
	if c == nil || len(data) == 0 || strings.TrimSpace(string(data)) == "[DONE]" || !gjson.ValidBytes(data) {
		return
	}
	root := gjson.ParseBytes(data)
	c.addDataArray(root.Get("data"))
	eventType := strings.TrimSpace(root.Get("type").String())
	switch eventType {
	case "response.output_item.done":
		c.addImageOutputItem(root.Get("item"))
	case "response.completed", "response.done":
		c.addOutputArray(root.Get("response.output"))
	case "image_generation.completed", "image_edit.completed":
		if item := root.Get("item"); item.Exists() {
			c.addImageOutputItem(item)
			c.addRootSizeFallback(root)
			return
		}
		if output := root.Get("output"); output.Exists() {
			c.addImageOutputItem(output)
			c.addRootSizeFallback(root)
			return
		}
		c.addImageOutputItem(root)
	}
	c.addRootSizeFallback(root)
}

func (c *openAIImageOutputCounter) AddSSEBody(body string) {
	if c == nil || strings.TrimSpace(body) == "" {
		return
	}
	forEachOpenAISSEDataPayload(body, c.AddSSEData)
}

func (c *openAIImageOutputCounter) addDataArray(data gjson.Result) {
	if !data.IsArray() {
		return
	}
	items := data.Array()
	imageCount := 0
	sizes := make([]string, 0, len(items))
	for _, item := range items {
		if !item.IsObject() {
			continue
		}
		hasImageOutput := strings.TrimSpace(item.Get("url").String()) != "" ||
			strings.TrimSpace(item.Get("b64_json").String()) != ""
		if !hasImageOutput {
			continue
		}
		imageCount++
		if size := strings.TrimSpace(item.Get("size").String()); size != "" {
			sizes = append(sizes, size)
		}
	}
	if imageCount > c.maxDataCount {
		c.maxDataCount = imageCount
	}
	if len(sizes) > 0 {
		c.dataSizes = sizes
	}
}

func (c *openAIImageOutputCounter) addOutputArray(output gjson.Result) {
	if !output.IsArray() {
		return
	}
	output.ForEach(func(_, item gjson.Result) bool {
		c.addImageOutputItem(item)
		return true
	})
}

func isPartialOpenAIImageOutputItem(item gjson.Result, itemType string) bool {
	if strings.Contains(strings.ToLower(itemType), "partial_image") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(item.Get("status").String())) {
	case "partial_image", "in_progress":
		return true
	case "generating":
		// 二开：成品条目可能停在 status=generating、却已带着 result（上游 f2ca16577 / 2b5944fd6 就是为它加的归一化）。
		// 流式链路先经 normalizeCompletedImageGenerationStatus 改成 completed 再计数；/v1/responses 非流式直接数
		// 上游原文，不认它就会漏计张数、按文本收费。带 result 的按成品计，用例见 image_output_accounting_fork_test.go。
		if strings.TrimSpace(item.Get("result").String()) == "" {
			return true
		}
	}
	return item.Get("partial_image_b64").Exists() || item.Get("partial_image_index").Exists()
}

func (c *openAIImageOutputCounter) addImageOutputItem(item gjson.Result) {
	if !item.Exists() || !item.IsObject() {
		return
	}
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "" && itemType != "image_generation_call" && itemType != "image_generation.completed" && itemType != "image_edit.completed" {
		return
	}
	if c.skipsPartialImageOutputItem(item, itemType) { // 二开：/v1/images 流式出口保持合并前判据，见 openai_images_output_count_fork.go
		return
	}
	result := strings.TrimSpace(item.Get("result").String())
	if result == "" {
		result = strings.TrimSpace(item.Get("b64_json").String())
	}
	if result == "" {
		result = strings.TrimSpace(item.Get("url").String())
	}
	if result == "" {
		return
	}
	key := strings.TrimSpace(item.Get("id").String())
	if key == "" {
		key = strings.TrimSpace(item.Get("call_id").String())
	}
	if key == "" {
		key = hashOpenAIImageOutputResult(result)
	}
	if key == "" {
		return
	}
	size := strings.TrimSpace(item.Get("size").String())
	if _, exists := c.seen[key]; exists {
		if size != "" && strings.TrimSpace(c.seenSizes[key]) == "" {
			c.seenSizes[key] = size
		}
		return
	}
	c.seen[key] = struct{}{}
	c.seenOrder = append(c.seenOrder, key)
	if size != "" {
		c.seenSizes[key] = size
	}
	c.count++
}

func (c *openAIImageOutputCounter) addRootSizeFallback(root gjson.Result) {
	if c == nil || c.Count() <= 0 || c.hasAnySize() {
		return
	}
	size := firstGJSONTrimmedString(root, "size", "response.size", "tools.0.size", "response.tools.0.size")
	if size == "" {
		return
	}
	count := c.Count()
	c.dataSizes = make([]string, 0, count)
	for range count {
		c.dataSizes = append(c.dataSizes, size)
	}
}

func (c *openAIImageOutputCounter) hasAnySize() bool {
	if c == nil {
		return false
	}
	for _, size := range c.seenSizes {
		if strings.TrimSpace(size) != "" {
			return true
		}
	}
	for _, size := range c.dataSizes {
		if strings.TrimSpace(size) != "" {
			return true
		}
	}
	return false
}

func firstGJSONTrimmedString(root gjson.Result, paths ...string) string {
	for _, path := range paths {
		if value := strings.TrimSpace(root.Get(path).String()); value != "" {
			return value
		}
	}
	return ""
}

func hashOpenAIImageOutputResult(result string) string {
	result = strings.TrimSpace(result)
	if result == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(result))
	return hex.EncodeToString(sum[:])
}

func countOpenAIResponseImageOutputsFromJSONBytes(body []byte) int {
	counter := newOpenAIImageOutputCounter()
	counter.AddJSONResponse(body)
	return counter.Count()
}

func collectOpenAIResponseImageOutputSizesFromJSONBytes(body []byte) []string {
	counter := newOpenAIImageOutputCounter()
	counter.AddJSONResponse(body)
	return counter.Sizes()
}

func countOpenAIImageOutputsFromSSEBody(body string) int {
	counter := newOpenAIImageOutputCounter()
	counter.AddSSEBody(body)
	return counter.Count()
}

func collectOpenAIImageOutputSizesFromSSEBody(body string) []string {
	counter := newOpenAIImageOutputCounter()
	counter.AddSSEBody(body)
	return counter.Sizes()
}

func applyOpenAIImageOutputsToResult(result *OpenAIForwardResult, counter *openAIImageOutputCounter) {
	if result == nil || counter == nil {
		return
	}
	if imageCount := counter.Count(); imageCount > 0 {
		result.ImageCount = imageCount
		result.ImageOutputSizes = counter.Sizes()
	}
}
