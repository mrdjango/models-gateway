package types

// TensorGrid fork: the error text a client of the gateway reads names no upstream provider and is
// never Chinese. Kept in its own file so upstream syncs only meet the one-line hooks:
//   - relaykit/types/error.go: the last line before `return result` in ToOpenAIError and ToClaudeError
//   - service/relay_error.go: the content argument of model.RecordErrorLog (tensorgridErrorLogContent)
//   - controller/relay.go: respondTaskError
// Admins keep the unscrubbed text in the error log's admin info (tensorgrid_raw_error).

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// tensorgridProviderNames are company, product and relay names that identify where a request was
// served. Model families (Claude, GPT, Gemini, Qwen...) are not providers: the client chose them.
var tensorgridProviderNames = []string{
	"OpenAI", "Azure OpenAI", "Azure", "Microsoft", "ChatGPT", "Codex",
	"Anthropic", "Claude Code",
	"Google", "Google Cloud", "Vertex AI", "Vertex", "Gemini API", "Generative Language API", "AI Studio", "Antigravity",
	"AWS", "Amazon", "Amazon Bedrock", "Bedrock",
	"OpenRouter", "DeepSeek", "Groq", "NVIDIA", "Mistral AI", "Mistral", "Cohere", "xAI",
	"Moonshot", "Zhipu", "BigModel", "Alibaba", "Alibaba Cloud", "Aliyun", "DashScope", "Bailian",
	"Volcengine", "Volcano Engine", "ByteDance", "Baidu", "Qianfan", "Tencent", "MiniMax", "Kuaishou", "Kling",
	"SiliconFlow", "Cerebras", "SambaNova", "Hugging Face", "HuggingFace", "Together AI", "Fireworks AI",
	"Perplexity AI", "Cloudflare", "Workers AI", "ElevenLabs", "Soniox", "Suno", "Ideogram", "Black Forest Labs", "fal.ai",
	"Jina", "Ollama", "Coze", "Dify",
	"APIMart", "LinkAPI", "iCreat", "Nodexi", "CLIProxyAPI", "CLIProxy", "cli-proxy-api", "agent-cli-to-api",
}

var (
	tensorgridProviderPattern = func() *regexp.Regexp {
		names := slices.Clone(tensorgridProviderNames)
		// Longest first: Go's alternation is leftmost-first, so "Azure OpenAI" must win over "Azure".
		slices.SortFunc(names, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
		for i, name := range names {
			names[i] = regexp.QuoteMeta(name)
		}
		return regexp.MustCompile(`(?i)\b(?:` + strings.Join(names, "|") + `)\b`)
	}()
	tensorgridURLPattern       = regexp.MustCompile(`(?i)https?://[^\s"'<>()\[\]]+`)
	tensorgridRequestIDPattern = regexp.MustCompile(`\s*\(request id: [^)]*\)\s*$`)
	tensorgridRepeatedProvider = regexp.MustCompile(`(?i)\bprovider(?:\s+provider\b)+`)
	tensorgridExtraSpaces      = regexp.MustCompile(`[ \t]{2,}`)
)

// tensorgridMessagesByCode answers the gateway's own failures that a status alone would misstate,
// when their text arrived in Chinese.
var tensorgridMessagesByCode = map[ErrorCode]string{
	ErrorCodeInsufficientUserQuota:      "Insufficient balance. Please top up your account and try again.",
	ErrorCodePreConsumeTokenQuotaFailed: "Insufficient balance. Please top up your account and try again.",
	ErrorCodeGetChannelFailed:           "No upstream is available for this model right now. Please try again later.",
	ErrorCodeModelNotFound:              "The requested model is not available.",
	ErrorCodeSensitiveWordsDetected:     "The request was blocked by content moderation.",
	ErrorCodePromptBlocked:              "The request was blocked by content moderation.",
	ErrorCodeAccessDenied:               "Access denied.",
}

// TensorGridUserFacingMessage returns message as a gateway client may read it: provider names
// become "provider", links other than TensorGrid's are dropped, and a message with Chinese text is
// replaced by an English one chosen by code, then status. The request id suffix is kept.
func TensorGridUserFacingMessage(message string, statusCode int, code ErrorCode) string {
	requestID := ""
	if loc := tensorgridRequestIDPattern.FindStringIndex(message); loc != nil {
		requestID = " " + strings.TrimSpace(message[loc[0]:])
		message = message[:loc[0]]
	}

	if strings.ContainsFunc(message, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		english, ok := tensorgridMessagesByCode[code]
		if !ok {
			english = tensorgridMessageForStatus(statusCode)
		}
		return english + requestID
	}

	message = tensorgridURLPattern.ReplaceAllStringFunc(message, func(link string) string {
		if strings.Contains(strings.ToLower(link), "tensorgrid.space") {
			return link
		}
		return ""
	})

	var b strings.Builder
	last := 0
	for _, loc := range tensorgridProviderPattern.FindAllStringIndex(message, -1) {
		start, end := loc[0], loc[1]
		// A name joined to an identifier ("openai/gpt-4o", "deepseek-chat") is a model id the client sent.
		if (start > 0 && strings.ContainsRune("/-_", rune(message[start-1]))) ||
			(end < len(message) && strings.ContainsRune("/-_", rune(message[end]))) {
			continue
		}
		b.WriteString(message[last:start])
		if strings.TrimSpace(message[:start]) == "" {
			b.WriteString("Provider")
		} else {
			b.WriteString("provider")
		}
		last = end
	}
	b.WriteString(message[last:])

	message = tensorgridRepeatedProvider.ReplaceAllStringFunc(b.String(), func(s string) string { return s[:len("provider")] })
	message = strings.TrimSpace(tensorgridExtraSpaces.ReplaceAllString(message, " "))
	if message == "" {
		message = tensorgridMessageForStatus(statusCode)
	}
	return message + requestID
}

func tensorgridMessageForStatus(statusCode int) string {
	switch {
	case statusCode == 400:
		return "The request was rejected as invalid."
	case statusCode == 401 || statusCode == 403:
		return "The request was not authorized."
	case statusCode == 404:
		return "The requested model or resource was not found."
	case statusCode == 413:
		return "The request is too large."
	case statusCode == 429:
		return "Too many requests. Please try again shortly."
	case statusCode == 408 || statusCode == 504 || statusCode == 524:
		return "The model provider timed out. Please try again."
	case statusCode >= 500:
		return "The model provider is temporarily unavailable. Please try again."
	default:
		return "The model provider returned an error."
	}
}
