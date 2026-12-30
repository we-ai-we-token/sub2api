package service

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：注入 token 数存在整个请求共用的 gin.Context 里，每次转发尝试都必须从零开始记。
// 这里在同一个请求上下文里依次用多个账号转发，钉住「扣的是最后成功那次自己注入的量，没注入就一个都不扣」。

type forkSynthOutcome struct {
	sent       [][]byte
	clientBody string
	result     *OpenAIForwardResult
	log        *UsageLog
}

// runForkSynthAttempts 依次用 accounts 转发同一个请求：前面的都回 500 触发换号，最后一个成功并记账。
func runForkSynthAttempts(t *testing.T, path, model, body string, accounts ...*Account) forkSynthOutcome {
	t.Helper()
	var responses []*http.Response
	for range accounts[1:] {
		responses = append(responses, forkSynthErrorResponse(http.StatusInternalServerError, `{"error":{"type":"server_error","message":"boom"}}`))
	}
	env := newForkSynthEnv(true, append(responses, forkSynthOKResponse(model))...)
	c, rec := forkSynthContext(path, body)
	last := len(accounts) - 1
	for _, account := range accounts[:last] {
		_, err := env.forward(c, account, body)
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.Zero(t, rec.Body.Len(), "失败的那次不该已经写出响应")
	}
	result, err := env.forward(c, accounts[last], body)
	require.NoError(t, err)
	require.Len(t, env.upstream.bodies, len(accounts))
	return forkSynthOutcome{sent: env.upstream.bodies, clientBody: rec.Body.String(), result: result, log: env.record(t, accounts[last], result)}
}

// forkSynthInjectedTokens 数出站请求体里那份默认提示词的 token（老模型在 instructions，6.2 / 6.3 在 developer 消息）。
func forkSynthInjectedTokens(sent []byte) int {
	prompt := gjson.GetBytes(sent, "instructions").String()
	if prompt == "" {
		prompt = strings.Join(forkSynthDeveloperTexts(sent), "")
	}
	return countOpenAISynthInstructionsTokens(gjson.GetBytes(sent, "model").String(), prompt)
}

func forkSynthBody(model string, stream bool) string {
	return fmt.Sprintf(`{"model":%q,"stream":%v,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, model, stream)
}

var forkSynthSwitchModels = []string{"gpt-5.2", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.3-astra"}

// OAuth（注入）失败后换到不注入的账号：客户端 usage 与计费都和一开始就用那个账号一样。
func TestOpenAISynthCount_SwitchToNonInjectingAccount(t *testing.T) {
	passthrough := func() *Account {
		account := forkSynthOAuthAccount()
		account.ID = 3
		account.Extra["openai_passthrough"] = true
		return account
	}
	for _, tc := range []struct {
		name, path string
		last       func() *Account
	}{
		{"responses 换到 API Key", "/v1/responses", forkSynthAPIKeyAccount},
		{"responses 换到 OAuth 透传", "/v1/responses", passthrough},
		{"chat 换到 API Key", "/v1/chat/completions", forkSynthAPIKeyAccount},
	} {
		for _, model := range forkSynthSwitchModels {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", tc.name, model, stream), func(t *testing.T) {
					body := forkSynthBody(model, stream)
					direct := runForkSynthAttempts(t, tc.path, model, body, tc.last())
					switched := runForkSynthAttempts(t, tc.path, model, body, forkSynthOAuthAccount(), tc.last())

					require.Greater(t, forkSynthInjectedTokens(switched.sent[0]), 1000, "第一个账号应当注入过，否则这条用例没意义")
					require.Zero(t, forkSynthInjectedTokens(switched.sent[1]), "最后一个账号没有注入")
					requireForkSynthUntouched(t, switched.clientBody, switched.result, switched.log)
					require.Positive(t, direct.log.ActualCost)
					require.Equal(t, direct.log.ActualCost, switched.log.ActualCost, "换过号不该影响收费")
				})
			}
		}
	}
}

// OAuth 换到另一个 OAuth：两边映射到不同模型、注入量不同，只扣最后成功那次的量。
func TestOpenAISynthCount_SwitchToAnotherOAuthDeductsLastAttempt(t *testing.T) {
	mapped := func(id int64, target string) *Account {
		account := forkSynthOAuthAccount()
		account.ID = id
		account.Credentials["model_mapping"] = map[string]any{"gpt-5.2": target}
		return account
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, pair := range [][2]string{{"gpt-5.2", "gpt-6.2-astra"}, {"gpt-6.3-astra", "gpt-5.2"}, {"gpt-6.2-sol", "gpt-6.3-astra"}, {"gpt-6.1-sol", "gpt-5.2"}} {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s→%s/stream=%v", path, pair[0], pair[1], stream), func(t *testing.T) {
					got := runForkSynthAttempts(t, path, pair[1], forkSynthBody("gpt-5.2", stream), mapped(1, pair[0]), mapped(2, pair[1]))
					first, last := forkSynthInjectedTokens(got.sent[0]), forkSynthInjectedTokens(got.sent[1])
					require.Greater(t, first, 1000)
					require.Greater(t, last, 1000)
					require.NotEqual(t, first, last, "两次注入量相同就分不出扣的是哪一次")
					require.Equal(t, last, got.result.SynthInstructionsTokens)
					requireForkSynthDeducted(t, last, got.clientBody, got.log)
				})
			}
		}
	}
}

// 同一个账号整次重来：照常只扣一次。
func TestOpenAISynthCount_SameAccountRetryUnaffected(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, model := range forkSynthSwitchModels {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", path, model, stream), func(t *testing.T) {
					account := forkSynthOAuthAccount()
					got := runForkSynthAttempts(t, path, model, forkSynthBody(model, stream), account, account)
					n := forkSynthInjectedTokens(got.sent[1])
					require.Greater(t, n, 1000)
					require.Equal(t, n, got.result.SynthInstructionsTokens)
					requireForkSynthDeducted(t, n, got.clientBody, got.log)
				})
			}
		}
	}
}

// 三个转发入口都要先清零。/v1/messages 目前没有地方读这个数，只能直接看上下文。
func TestOpenAISynthCount_EveryEntryStartsFromZero(t *testing.T) {
	const model = "gpt-5.2"
	for path, body := range map[string]string{
		"/v1/responses":        forkSynthBody(model, false),
		"/v1/chat/completions": forkSynthBody(model, false),
		"/v1/messages":         `{"model":"` + model + `","stream":false,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		t.Run(path, func(t *testing.T) {
			env := newForkSynthEnv(true, forkSynthOKResponse(model))
			c, _ := forkSynthContext(path, body)
			setOpenAISynthInstructionsTokens(c, 4321)
			_, err := env.forward(c, forkSynthAPIKeyAccount(), body)
			require.NoError(t, err)
			require.Zero(t, openAISynthInstructionsTokensFromContext(c))
		})
	}
}
