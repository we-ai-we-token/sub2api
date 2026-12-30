//go:build unit

package apicompat

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 二开：没有 input_audio 的 Chat 请求跳过找音频的整包扫描（chat_input_audio_fork.go），行为必须与完整扫描相同。

// withFullChatAudioScan 让预判恒为真，即上游原来的完整扫描，当裁判用。
func withFullChatAudioScan(fn func()) {
	saved := chatInputAudioMarkers
	chatInputAudioMarkers = [][]byte{nil}
	defer func() { chatInputAudioMarkers = saved }()
	fn()
}

// chatAudioForkGenerator 随机生成 Chat 请求体。键的大小写、字符转义、part 的种类和顺序总在变；noisy 时再混入重复键、
// 非字符串 content、类型不对的字段，以及出现在别处的 input_audio（正文、键名、大小写不同的 type）。
type chatAudioForkGenerator struct {
	*rand.Rand
	noisy bool
}

func (g *chatAudioForkGenerator) pick(options ...string) string {
	return options[g.Intn(len(options))]
}

func (g *chatAudioForkGenerator) noise(n int) bool { return g.noisy && g.Intn(n) == 0 }

// str 把 s 写成 JSON 字符串，约三分之一的字符串会随机转义其中的字符。
func (g *chatAudioForkGenerator) str(s string) string {
	escape := g.Intn(3) == 0
	var b strings.Builder
	_ = b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\' || escape && g.Intn(3) == 0:
			_, _ = fmt.Fprintf(&b, g.pick(`\u%04x`, `\u%04X`), r)
		default:
			_, _ = b.WriteRune(r)
		}
	}
	_ = b.WriteByte('"')
	return b.String()
}

func (g *chatAudioForkGenerator) field(name, value string) string {
	switch g.Intn(6) {
	case 0:
		name = strings.ToUpper(name)
	case 1:
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	return g.str(name) + ":" + value
}

func (g *chatAudioForkGenerator) object(fields ...string) string {
	if g.noise(4) {
		fields = append(fields, fields[g.Intn(len(fields))])
	}
	g.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	return "{" + strings.Join(fields, ",") + "}"
}

func (g *chatAudioForkGenerator) part() string {
	if g.noise(10) {
		return g.pick(`null`, `7`, `[]`, `{}`, g.str("input_audio"), `[`+g.str("input_audio")+`]`)
	}
	valid := map[string]func() string{
		"text": func() string { return g.str(g.pick("画一只猫", "a <b> & c", "say input_audio")) },
		"image_url": func() string {
			return g.object(g.field("url", g.str("https://a.test/i?x=1&y=2")), g.field("detail", g.str("high")))
		},
		"file": func() string {
			return g.object(g.field("file_data", g.str("data:application/pdf;base64,cGRm")), g.field("filename", g.str("a.pdf")))
		},
		"input_audio": func() string {
			return g.object(g.field("data", g.str("YXVkaW8=")), g.field("format", g.str(g.pick("wav", "mp3"))))
		},
	}
	name := g.pick("text", "text", "image_url", "file", "input_audio")
	partType, value := g.str(name), valid[name]()
	if g.noise(6) {
		partType = g.pick("null", "7", g.str("INPUT_AUDIO"), g.str("input_audio "), g.str("unknown"), `{"type":"input_audio"}`)
	}
	if g.noise(6) {
		value = g.pick("null", "7", g.str("input_audio"), `{"data":"","format":"pcm16"}`)
	}
	fields := []string{g.field("type", partType), g.field(name, value)}
	if g.noise(4) {
		extra := g.pick("text", "image_url", "file", "input_audio")
		fields = append(fields, g.field(extra, valid[extra]()))
	}
	if g.noise(6) {
		fields = append(fields, g.field("type", g.str(g.pick("text", "input_audio"))))
	}
	return g.object(fields...)
}

func (g *chatAudioForkGenerator) content() string {
	if g.noise(6) {
		return g.pick("null", "7", "true", `{"type":"input_audio"}`)
	}
	if g.Intn(4) == 0 {
		return g.str(g.pick("hello", "input_audio", "画一只猫 é"))
	}
	parts := make([]string, 1+g.Intn(3))
	for i := range parts {
		parts[i] = g.part()
	}
	return "[" + strings.Join(parts, g.pick(",", " ,\n")) + "]"
}

func (g *chatAudioForkGenerator) messages() string {
	out := make([]string, g.Intn(3))
	for i := range out {
		role := "user"
		if g.noise(3) {
			role = g.pick("system", "assistant", "tool")
		}
		fields := []string{g.field("role", g.str(role)), g.field("content", g.content())}
		if g.noise(5) {
			fields = append(fields, g.field("content", g.content()))
		}
		out[i] = g.object(fields...)
	}
	return g.field("messages", "["+strings.Join(out, ",")+"]")
}

func (g *chatAudioForkGenerator) request() string {
	g.noisy = g.Intn(2) == 0
	fields := []string{`"model":"gemini-3.1-pro-high"`, g.messages()}
	if g.noise(5) {
		fields = append(fields, g.messages())
	}
	if g.noise(5) {
		fields = append(fields, `"metadata":{"type":`+g.str("input_audio")+`}`)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

type chatAudioForkOutcome struct {
	parseErr   string
	ambiguous  bool
	converted  [2]*ResponsesRequest
	convertErr [2]string
}

func chatAudioForkRun(body []byte) chatAudioForkOutcome {
	var out chatAudioForkOutcome
	var request ChatCompletionsRequest
	if err := json.Unmarshal(body, &request); err != nil {
		out.parseErr = err.Error()
		return out
	}
	out.ambiguous = request.ambiguousInputAudio
	for i, convert := range []func(*ChatCompletionsRequest) (*ResponsesRequest, error){ChatCompletionsToResponses, ChatCompletionsToResponsesForGemini} {
		converted, err := convert(&request)
		out.converted[i] = converted
		if err != nil {
			out.convertErr[i] = err.Error()
		}
	}
	return out
}

func TestChatInputAudioFork_MatchesFullScan(t *testing.T) {
	g := &chatAudioForkGenerator{Rand: rand.New(rand.NewSource(1))}
	var skipped, accepted, rejected, ambiguous, escapedOnly int
	for range 20000 {
		body := g.request()
		got := chatAudioForkRun([]byte(body))
		var want chatAudioForkOutcome
		withFullChatAudioScan(func() { want = chatAudioForkRun([]byte(body)) })
		if !reflect.DeepEqual(want, got) {
			require.Equal(t, want, got, body)
		}

		switch {
		case !chatMayCarryInputAudio([]byte(body)):
			skipped++
		case want.ambiguous:
			ambiguous++
		case strings.Contains(want.convertErr[1], "input_audio"):
			rejected++
		case want.converted[1] != nil && len(want.converted[1].chatInputAudio) > 0:
			accepted++
			if !strings.Contains(body, "input_audio") {
				escapedOnly++
			}
		}
	}
	// 随机数据要覆盖到每一类，比对才有意义。
	t.Logf("skipped=%d accepted=%d (only escaped=%d) rejected=%d ambiguous=%d", skipped, accepted, escapedOnly, rejected, ambiguous)
	for name, count := range map[string]int{"skipped": skipped, "accepted": accepted, "escapedOnly": escapedOnly, "rejected": rejected, "ambiguous": ambiguous} {
		require.Greater(t, count, 50, name)
	}
}

func TestChatInputAudioFork_Precheck(t *testing.T) {
	// input_audio 的每个字符单独写成转义，都要走完整扫描。
	for i, r := range "input_audio" {
		for _, format := range []string{`\u%04x`, `\u%04X`} {
			raw := "input_audio"[:i] + fmt.Sprintf(format, r) + "input_audio"[i+1:]
			var decoded string
			require.NoError(t, json.Unmarshal([]byte(`"`+raw+`"`), &decoded))
			require.Equal(t, "input_audio", decoded)
			require.True(t, chatMayCarryInputAudio([]byte(raw)), raw)
		}
	}
	require.True(t, chatMayCarryInputAudio([]byte(`[{"type":"input_audio"}]`)))
	for _, raw := range []string{
		``, `null`, `[]`,
		`[{"type":"INPUT_AUDIO"}]`,
		`[{"type":"text","text":"画一只猫\n"}]`,
		`[{"type":"text","text":"\u753b\u4e00\u53ea\u732b"}]`,
		`[{"type":"text","text":"a \u0026 b \u003cc\u003e \u00e9"}]`,
		`[{"type":"image_url","image_url":{"url":"data:image\/png;base64,iVBORw0KGgoAAAANSUhEUg"}}]`,
	} {
		require.False(t, chatMayCarryInputAudio([]byte(raw)), raw)
	}
}

// 解析和转换两处各自都要跳过扫描：4MB 图片请求的分配量不到完整扫描的一半。
func TestChatInputAudioFork_SkipsScanForImages(t *testing.T) {
	body := []byte(`{"model":"gemini-3-pro-image-preview","messages":[{"role":"user","content":[{"type":"text","text":"画一只猫"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("QUJD", 1<<20) + `"}}]}]}`)
	allocated := func(fn func()) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	var parsed ChatCompletionsRequest
	require.NoError(t, json.Unmarshal(body, &parsed))
	for name, fn := range map[string]func(){
		"parse":   func() { var r ChatCompletionsRequest; require.NoError(t, json.Unmarshal(body, &r)) },
		"convert": func() { _, err := ChatCompletionsToResponsesForGemini(&parsed); require.NoError(t, err) },
	} {
		got, full := allocated(fn), uint64(0)
		withFullChatAudioScan(func() { full = allocated(fn) })
		t.Logf("%s: %d MB, full scan %d MB", name, got>>20, full>>20)
		require.Less(t, got, full/2, name)
	}
}

func TestChatInputAudioForkHookLines(t *testing.T) {
	for file, line := range map[string]string{
		"chat_input_audio.go":             "request.ambiguousInputAudio = chatMayCarryInputAudio(data) && chatRequestHasAmbiguousAudio(data)",
		"chatcompletions_to_responses.go": "for index, message := range converted.Messages {\n\t\tif !chatMayCarryInputAudio(message.Content) {",
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(src), line), "%s: %s", file, line)
	}
}
