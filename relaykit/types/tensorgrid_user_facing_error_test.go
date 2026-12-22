package types

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTensorGridUserFacingMessage(t *testing.T) {
	tests := []struct {
		name    string
		message string
		status  int
		code    ErrorCode
		want    string
	}{
		{
			name:    "provider names and links are removed",
			message: "You exceeded your current quota on OpenAI. See https://platform.openai.com/docs/guides/error-codes (request id: abc123)",
			status:  429,
			want:    "You exceeded your current quota on provider. See (request id: abc123)",
		},
		{
			name:    "leading and multi-word names",
			message: "Anthropic API error: Azure OpenAI deployment overloaded",
			status:  529,
			want:    "Provider API error: provider deployment overloaded",
		},
		{
			name:    "speech provider",
			message: "soniox file upload failed",
			status:  500,
			want:    "Provider file upload failed",
		},
		{
			name:    "adjacent names collapse",
			message: "Google Vertex AI rejected the request",
			status:  400,
			want:    "Provider rejected the request",
		},
		{
			name:    "model ids the client sent stay readable",
			message: "model openai/gpt-4o and deepseek-chat are unavailable",
			status:  404,
			want:    "model openai/gpt-4o and deepseek-chat are unavailable",
		},
		{
			name:    "tensorgrid links stay",
			message: "Top up at https://tensorgrid.space/billing",
			status:  402,
			want:    "Top up at https://tensorgrid.space/billing",
		},
		{
			name:    "chinese text falls back to the code message",
			message: "用户额度不足, 剩余额度: 0 (request id: r1)",
			status:  403,
			code:    ErrorCodeInsufficientUserQuota,
			want:    "Insufficient balance. Please top up your account and try again. (request id: r1)",
		},
		{
			name:    "chinese text without a known code falls back to the status",
			message: "当前分组上游负载已饱和，请稍后再试",
			status:  503,
			code:    "upstream_error",
			want:    "The model provider is temporarily unavailable. Please try again.",
		},
		{
			name:    "a message that was only a link keeps a status message",
			message: "https://api.linkapi.ai/v1/images",
			status:  500,
			want:    "The model provider is temporarily unavailable. Please try again.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TensorGridUserFacingMessage(tt.message, tt.status, tt.code))
		})
	}
}

func TestTensorGridScrubsRelayResponses(t *testing.T) {
	upstream := WithOpenAIError(OpenAIError{Message: "OpenRouter: 上游错误", Code: "upstream_error"}, 502)
	assert.Equal(t, "The model provider is temporarily unavailable. Please try again.", upstream.ToOpenAIError().Message)

	claude := WithClaudeError(ClaudeError{Type: "overloaded_error", Message: "Anthropic is overloaded"}, 529)
	assert.Equal(t, "Provider is overloaded", claude.ToClaudeError().Message)
	assert.Equal(t, "Provider is overloaded", claude.ToOpenAIError().Message)

	local := NewError(errors.New("bad response from Groq"), ErrorCodeBadResponse)
	assert.Equal(t, "bad response from provider", local.ToOpenAIError().Message)
}
