package openai

import (
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaskPooledModelNamesThePoolNotTheUpstream(t *testing.T) {
	require.NoError(t, setting.UpdateModelRetryTimesByJSONString(`{"TensorGrid-Free": 13}`))
	t.Cleanup(func() { _ = setting.UpdateModelRetryTimesByJSONString(`{}`) })
	pooled := &relaycommon.RelayInfo{OriginModelName: "TensorGrid-Free"}
	paid := &relaycommon.RelayInfo{OriginModelName: "gpt-paid"}

	chunk := `{"id":"x","model":"openai/gpt-oss-120b","choices":[]}`
	assert.Equal(t, `{"id":"x","model":"TensorGrid-Free","choices":[]}`, maskPooledModel(pooled, chunk))
	assert.Equal(t, chunk, maskPooledModel(paid, chunk))
	assert.Equal(t, "[DONE]", maskPooledModel(pooled, "[DONE]"))
}
