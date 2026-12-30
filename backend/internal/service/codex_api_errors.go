package service

import "github.com/gin-gonic/gin"

// AppendCodexAPIUpstreamError attributes the failure the client is about to
// receive to the account's upstream in ops records. status is zero and body is
// empty when the upstream gave no response; message then describes why.
func AppendCodexAPIUpstreamError(c *gin.Context, account *Account, status int, body []byte, message string) {
	kind := "request_error"
	if status > 0 {
		kind = "http_error"
	}
	if extracted := extractOpenAISSEErrorMessage(body); extracted != "" {
		message = extracted
	}
	proxyID, proxyName := opsUpstreamProxyAttribution(account)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		ProxyID: proxyID, ProxyName: proxyName,
		UpstreamStatusCode: status, Kind: kind, Message: message, Detail: string(body),
	})
}
