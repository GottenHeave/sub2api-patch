package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func (s *AccountUsageService) getCodexAPIUsage(ctx context.Context, account *Account) (*UsageInfo, error) {
	payload, err := s.openaiGatewayService.codexAPIUsage(ctx, account)
	if err != nil {
		payload = codexAPIQuotaEstimate(account)
	}
	usage := &UsageInfo{}
	if payload != nil {
		fetchedAt := time.Unix(payload.FetchedAt, 0)
		payload.Credits = nil
		usage.UpdatedAt = &fetchedAt
		usage.CodexAPIQuota = payload
	} else if s.usageLogRepo == nil {
		return nil, err
	} else {
		usage.Error = batchUsageErrorMessage(err)
		// A rejected login still reads as one to channel monitors.
		usage.NeedsReauth = isCredentialErrorMessage(usage.Error)
	}
	s.addCodexAPIWindowStats(ctx, account, usage)
	return usage, nil
}

// addCodexAPIWindowStats fills the 5 hour and weekly windows with what
// usage_logs recorded for this account, starting where the quota's window of
// that length started, or that long ago if its reset time is not known. Used
// percentages and reset times stay in CodexAPIQuota. A window also gets the
// quota in USD an outside job estimated for it, whether or not the quota could
// be read.
func (s *AccountUsageService) addCodexAPIWindowStats(ctx context.Context, account *Account, usage *UsageInfo) {
	if s.usageLogRepo == nil {
		return
	}
	limit, fetchedAt := codexAPIAccountLimit(usage.CodexAPIQuota)
	estimated := codexAPIEstimatedQuotas(account)
	now := time.Now()
	for _, window := range []struct {
		target   **UsageProgress
		duration time.Duration
	}{
		{&usage.FiveHour, 5 * time.Hour},
		{&usage.SevenDay, 7 * 24 * time.Hour},
	} {
		var reset UsageProgress
		for _, quota := range []*OpenAIRateLimitWindow{limit.PrimaryWindow, limit.SecondaryWindow} {
			if quota == nil || time.Duration(quota.LimitWindowSeconds)*time.Second != window.duration {
				continue
			}
			resetAt := quota.ResetAt
			if resetAt <= 0 && quota.ResetAfterSeconds > 0 {
				resetAt = fetchedAt + quota.ResetAfterSeconds
			}
			if resetAt > 0 {
				at := time.Unix(resetAt, 0)
				reset.ResetsAt = &at
			}
		}
		stats, err := s.usageLogRepo.GetAccountWindowStats(ctx, account.ID, codexWindowStatsStart(&reset, window.duration, now))
		if err != nil {
			log.Printf("Failed to get window stats for account %d: %v", account.ID, err)
			continue
		}
		*window.target = &UsageProgress{
			UtilizationUnknown: true,
			WindowStats:        windowStatsFromAccountStats(stats),
			EstimatedQuota:     estimated[int64(window.duration/time.Second)],
		}
	}
}

// codexAPIAccountLimit returns the account's own rate limit: the upstream's, or
// the stored estimate, which is an additional limit without a metered feature.
func codexAPIAccountLimit(quota *OpenAIQuotaUsage) (OpenAIRateLimit, int64) {
	if quota == nil {
		return OpenAIRateLimit{}, 0
	}
	if quota.RateLimit != nil {
		return *quota.RateLimit, quota.FetchedAt
	}
	for _, additional := range quota.AdditionalRateLimits {
		if additional.MeteredFeature == "" && additional.RateLimit != nil {
			return *additional.RateLimit, quota.FetchedAt
		}
	}
	return OpenAIRateLimit{}, quota.FetchedAt
}

// codexAPIEstimatedQuotas returns the account's estimated quota in USD, which an
// outside job stores by window length in seconds.
func codexAPIEstimatedQuotas(account *Account) map[int64]*EstimatedQuota {
	data, err := json.Marshal(account.Extra["codex_api_quota_usd"])
	if err != nil {
		return nil
	}
	var quotas map[int64]*EstimatedQuota
	if err := json.Unmarshal(data, &quotas); err != nil {
		return nil
	}
	return quotas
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
