package relay

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A free Tchat message costs nothing whatever group serves it, and reaches the
// model even when the wallet is empty. Every other call from the same empty
// wallet is still refused.
func TestPrepareRequestBillingFreeTchatCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.UserSubscription{}))
	user := &model.User{Username: "empty-wallet", Group: "default", Quota: 0}
	require.NoError(t, database.Create(user).Error)

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	savedModelRatio := ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedModelRatio))
	})
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":    `{"tiered-model":"tiered_expr"}`,
		"billing_setting.billing_expr":    `{"tiered-model":"tier(\"base\", p * 1000 + c * 5000)"}`,
		"group_ratio_setting.group_ratio": `{"default":1,"fallback":4}`,
	}))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"classic-model":500}`))

	cases := []struct {
		name  string
		model string
		token string
		mark  string
		free  bool
	}{
		{"marked tiered model", "tiered-model", "TCHAT", "1", true},
		{"marked classic model", "classic-model", "TCHAT", "1", true},
		{"unmarked Tchat call", "tiered-model", "TCHAT", "", false},
		{"mark forged on an API key", "tiered-model", "my key", "1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Request.Header.Set("X-Tchat-Free", tc.mark)
			c.Set("token_name", tc.token)
			info := &relaycommon.RelayInfo{
				UserId: user.Id, OriginModelName: tc.model, UserGroup: "default", UsingGroup: "default",
				Request: &dto.GeneralOpenAIRequest{Model: tc.model},
			}

			apiErr := PrepareRequestBilling(c, info)
			if !tc.free {
				require.NotNil(t, apiErr)
				assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
				return
			}
			require.Nil(t, apiErr)
			assert.Nil(t, info.Billing)

			// A retry in a dearer auto group must not turn the call into a paid one.
			c.Set("auto_group", "fallback")
			info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)
			assert.Equal(t, "fallback", info.UsingGroup)
			assert.Zero(t, info.PriceData.GroupRatioInfo.GroupRatio)
			require.Nil(t, service.PrepareTieredBillingForSelectedGroup(c, info))
			assert.Nil(t, info.Billing)
		})
	}
}
