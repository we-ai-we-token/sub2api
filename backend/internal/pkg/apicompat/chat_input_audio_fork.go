package apicompat

import (
	"bytes"
	"slices"
)

// 二开：Chat 请求里没有 input_audio 时，跳过上游找音频的整包扫描。只省内存和时间，结果与完整扫描相同。
//
// 上游 v0.2.33（704f9b91a / a41163afd）给 Chat 请求加了音频输入：ChatCompletionsRequest.UnmarshalJSON 每次解析都把
// messages → message → content → part 逐层拆成 RawMessage 找 input_audio 和重复键，转 Responses 时对每条消息再拆
// 一遍。每拆一层就拷贝一份，一个 20MB 的图片请求从累计分配 92MB 涨到 717MB，所有走 Chat 转换的分组都受影响。
//
// 两处扫描都只在某个 part 的 type 解码后恰好等于 "input_audio" 时才有结果，所以先按字节预判，不可能有就跳过。
//
// hook 两处：chat_input_audio.go 的 UnmarshalJSON（调 chatRequestHasAmbiguousAudio 的那一行）；
// chatcompletions_to_responses.go 的 chatCompletionsToResponses（消息循环开头）。
//
// 想放开：前者删掉 chatMayCarryInputAudio(data) &&，后者删掉循环开头的那个 if。

// chatInputAudioMarkers：能解码出 "input_audio" 的 JSON 字符串，原文里必然带着其中之一。要么直接写着字面量，要么
// 有字符写成了转义；这 11 个字符在 0x5f–0x75 之间，转义只能以 \u005 / \u006 / \u007 开头。中文（\u753b）和
// Go 客户端默认转义的 & < >（\u0026 \u003c \u003e）都不沾边，照样走快路径。
var chatInputAudioMarkers = [][]byte{[]byte("input_audio"), []byte(`\u005`), []byte(`\u006`), []byte(`\u007`)}

// chatMayCarryInputAudio 返回 false 时，完整扫描一定找不到音频。
func chatMayCarryInputAudio(raw []byte) bool {
	return slices.ContainsFunc(chatInputAudioMarkers, func(marker []byte) bool { return bytes.Contains(raw, marker) })
}
