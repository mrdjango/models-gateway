package service

import (
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// tensorgridErrorLogContent is the error log text a log owner reads, scrubbed like the relay
// response (see relaykit/types/tensorgrid_user_facing_error.go); admins keep the original.
func tensorgridErrorLogContent(err *types.NewAPIError, other *model.LogOther, upstreamURLs ...string) string {
	raw := err.MaskSensitiveErrorWithStatusCode(upstreamURLs...)
	content := types.TensorGridUserFacingMessage(raw, err.StatusCode, err.GetErrorCode())
	if content != raw {
		other.SetAdmin("tensorgrid_raw_error", raw)
	}
	return content
}
