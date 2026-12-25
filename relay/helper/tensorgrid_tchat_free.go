package helper

import "github.com/gin-gonic/gin"

// IsFreeTchatCall reports whether the Tchat broker marked this call as one of
// the user's free messages. Only the broker holds TCHAT tokens (TensorGrid
// reserves the name and never shows the key), so the header means nothing on
// any other token. The broker keeps the quota; the Gateway only prices it.
func IsFreeTchatCall(c *gin.Context) bool {
	return c.GetString("token_name") == "TCHAT" && c.GetHeader("X-Tchat-Free") == "1"
}
