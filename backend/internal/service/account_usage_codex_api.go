package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func (s *AccountUsageService) getCodexAPIUsage(ctx context.Context, account *Account) (*UsageInfo, error) {
	payload, err := s.openaiGatewayService.codexAPIUsage(ctx, account)
	if err != nil {
		if payload = codexAPIQuotaEstimate(account); payload == nil {
			return nil, err
		}
	}
	now := time.Unix(payload.FetchedAt, 0)
	payload.Credits = nil
	return &UsageInfo{
		UpdatedAt:     &now,
		CodexAPIQuota: payload,
	}, nil
}

// codexAPIQuotaEstimate is the quota an outside job stored for an account whose
// gateway cannot read it (no Codex login), in the shape of the gateway's answer.
func codexAPIQuotaEstimate(account *Account) *OpenAIQuotaUsage {
	data, err := json.Marshal(account.Extra["codex_api_quota_estimate"])
	if err != nil {
		return nil
	}
	var estimate OpenAIQuotaUsage
	if err := json.Unmarshal(data, &estimate); err != nil || estimate.FetchedAt == 0 {
		return nil
	}
	return &OpenAIQuotaUsage{
		RateLimit:            estimate.RateLimit,
		AdditionalRateLimits: estimate.AdditionalRateLimits,
		FetchedAt:            estimate.FetchedAt,
	}
}

const codexResetCreditsPath = "/backend-api/wham/rate-limit-reset-credits"

func (gateway *OpenAIGatewayService) codexAPIQuotaRequest(ctx context.Context, account *Account, method, path string, data []byte) ([]byte, error) {
	if gateway == nil || gateway.httpUpstream == nil {
		return nil, fmt.Errorf("codex API usage service is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	incoming, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req, err := gateway.buildCodexAPIUpstreamRequest(ctx, account, incoming, incoming.URL.Path)
	if err != nil {
		return nil, fmt.Errorf("invalid Codex API usage configuration")
	}
	req.Header.Set("X-Codex-Gateway-Authorization", req.Header.Get("Authorization"))
	req.Header.Del("Authorization")
	if len(data) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	proxyURL := ""
	if account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := gateway.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return nil, fmt.Errorf("codex API usage request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden {
		return nil, infraerrors.New(http.StatusForbidden, "CODEX_GATEWAY_QUOTA_FORBIDDEN", "Codex gateway denied quota access (HTTP 403); check permission for restricted account endpoints")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("codex API usage returned HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, fmt.Errorf("invalid Codex API usage response")
	}
	return body, nil
}

func (gateway *OpenAIGatewayService) codexAPIUsage(ctx context.Context, account *Account) (*OpenAIQuotaUsage, error) {
	body, err := gateway.codexAPIQuotaRequest(ctx, account, http.MethodGet, "/backend-api/wham/usage", nil)
	if err != nil {
		return nil, err
	}
	var payload OpenAIQuotaUsage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid Codex API usage response")
	}
	return &OpenAIQuotaUsage{
		RateLimit:            payload.RateLimit,
		AdditionalRateLimits: payload.AdditionalRateLimits,
		Credits:              payload.Credits,
		FetchedAt:            time.Now().Unix(),
	}, nil
}

func (gateway *OpenAIGatewayService) codexAPIResetDetails(ctx context.Context, account *Account) (*openAIRateLimitResetCreditDetails, error) {
	body, err := gateway.codexAPIQuotaRequest(ctx, account, http.MethodGet, codexResetCreditsPath, nil)
	if err != nil {
		return nil, err
	}
	details, err := parseOpenAIRateLimitResetCreditDetails(body)
	if err != nil || (details.AvailableCount == nil && !details.CreditListPresent) {
		return nil, fmt.Errorf("invalid Codex API reset credits response")
	}
	return &details, nil
}

func (gateway *OpenAIGatewayService) resetCodexAPICredit(ctx context.Context, account *Account, redeemID string) (*OpenAIQuotaResetResult, error) {
	details, err := gateway.codexAPIResetDetails(ctx, account)
	if err != nil {
		return nil, err
	}
	if details.availableCount() == 0 {
		return nil, infraerrors.New(http.StatusConflict, "CODEX_NO_RESET_CREDIT", "no reset credits available")
	}
	params := map[string]string{"redeem_request_id": redeemID}
	if id := earliestOpenAIResetCreditID(details); id != "" {
		params["credit_id"] = id
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	body, err := gateway.codexAPIQuotaRequest(ctx, account, http.MethodPost, codexResetCreditsPath+"/consume", data)
	if err != nil {
		return nil, err
	}
	var result OpenAIQuotaResetResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("invalid Codex API reset response; check remaining credits")
	}
	switch result.Code {
	case "reset":
		return &OpenAIQuotaResetResult{Code: result.Code, WindowsReset: result.WindowsReset}, nil
	case "no_credit", "nothing_to_reset", "already_redeemed":
		return nil, infraerrors.Newf(http.StatusConflict, "CODEX_RESET_NOT_APPLIED", "Codex gateway did not apply a new reset: %s", result.Code)
	default:
		return nil, fmt.Errorf("unknown Codex API reset result; check remaining credits")
	}
}
