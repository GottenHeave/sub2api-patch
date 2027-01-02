package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAccountUsageCodexAPIQueriesGateway(t *testing.T) {
	account := newCodexModelsAPIKeyTestAccount("https://gateway.example/prefix/v1")
	account.Type = AccountTypeCodexAPI
	calls := 0
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, id int64, concurrency int) (*http.Response, error) {
		calls++
		require.Equal(t, account.ID, id)
		require.Equal(t, account.Concurrency, concurrency)
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "https://gateway.example/prefix/backend-api/wham/usage", req.URL.String())
		require.Equal(t, "Bearer sk-upstream", req.Header.Get("X-Codex-Gateway-Authorization"))
		require.NotContains(t, req.Header, "Authorization")
		require.Empty(t, req.Header.Get("ChatGPT-Account-ID"))
		require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
		require.Equal(t, HTTPUpstreamProfileRaw, HTTPUpstreamProfileFromContext(req.Context()))
		deadline, ok := req.Context().Deadline()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(openaiQuotaUpstreamTimeout), deadline, time.Second)
		return ordinaryModelsUpstreamResponse(`{"email":"private@example.com","rate_limit":{"allowed":true,"primary_window":{"used_percent":23,"limit_window_seconds":18000,"reset_after_seconds":3600,"reset_at":1793970000},"secondary_window":null},"additional_rate_limits":[{"limit_name":"Codex Spark","metered_feature":"spark","rate_limit":{"primary_window":{"used_percent":67,"limit_window_seconds":604800,"reset_after_seconds":7200,"reset_at":1793973600}}}]}`), nil
	}})
	svc := ProvideAccountUsageService(codexAPIConnectionTestRepository{account: account}, nil, nil, nil, nil, nil, nil, nil, NewUsageCache(), nil, nil, gateway, nil)
	usage, err := svc.GetUsage(t.Context(), account.ID)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	body, err := json.Marshal(usage)
	require.NoError(t, err)
	quota := gjson.GetBytes(body, "codex_api_quota")
	require.Equal(t, float64(23), quota.Get("rate_limit.primary_window.used_percent").Float())
	require.Equal(t, int64(18000), quota.Get("rate_limit.primary_window.limit_window_seconds").Int())
	require.Equal(t, int64(3600), quota.Get("rate_limit.primary_window.reset_after_seconds").Int())
	require.Equal(t, int64(1793970000), quota.Get("rate_limit.primary_window.reset_at").Int())
	require.False(t, quota.Get("rate_limit.secondary_window").Exists())
	require.Equal(t, float64(67), quota.Get("additional_rate_limits.0.rate_limit.primary_window.used_percent").Float())
	require.Positive(t, quota.Get("fetched_at").Int())
	require.NotContains(t, string(body), "private@example.com")
	require.Nil(t, usage.FiveHour)
	require.Nil(t, usage.SevenDay)

	_, err = gateway.RoundTripCodexAPI(t.Context(), account, httptest.NewRequest(http.MethodGet, "/backend-api/wham/usage", nil), "/backend-api/wham/usage")
	require.Error(t, err, "admin usage must not extend the public forwarding policy")
	require.Equal(t, 1, calls)
}

func TestCodexAPIManualCreditFlow(t *testing.T) {
	account := newCodexModelsAPIKeyTestAccount("https://gateway.example/prefix/v1")
	account.Type = AccountTypeCodexAPI
	denied := false
	empty := false
	resultCode := "reset"
	var calls []string
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		require.Empty(t, req.Header.Get("Authorization"))
		require.Equal(t, "Bearer sk-upstream", req.Header.Get("X-Codex-Gateway-Authorization"))
		require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
		switch req.URL.Path {
		case "/prefix/backend-api/wham/usage":
			return ordinaryModelsUpstreamResponse(`{}`), nil
		case "/prefix/backend-api/wham/rate-limit-reset-credits":
			require.Equal(t, http.MethodGet, req.Method)
			resp := ordinaryModelsUpstreamResponse(`{"available_count":1,"credits":[{"id":"credit-1","expires_at":"2099-01-01T00:00:00Z"}]}`)
			if empty {
				return ordinaryModelsUpstreamResponse(`{"available_count":0,"credits":[]}`), nil
			}
			if denied {
				resp.StatusCode = http.StatusForbidden
			}
			return resp, nil
		default:
			require.Equal(t, "/prefix/backend-api/wham/rate-limit-reset-credits/consume", req.URL.Path)
			require.Equal(t, http.MethodPost, req.Method)
			var body map[string]string
			require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
			require.NotEmpty(t, body["redeem_request_id"])
			require.Equal(t, "credit-1", body["credit_id"])
			return ordinaryModelsUpstreamResponse(`{"windows_reset":2,"code":"` + resultCode + `"}`), nil
		}
	}})
	svc := ProvideOpenAIQuotaService(codexAPIConnectionTestRepository{account: account}, nil, nil, nil, nil, gateway)
	usage, err := svc.QueryUsage(t.Context(), account.ID)
	require.NoError(t, err)
	require.Equal(t, 1, usage.RateLimitResetCredits.AvailableCount)
	require.Len(t, calls, 2)
	result, err := svc.ResetCredit(t.Context(), account.ID)
	require.NoError(t, err)
	require.Equal(t, 2, result.WindowsReset)
	require.Len(t, calls, 4)
	denied = true
	_, err = svc.ResetCredit(t.Context(), account.ID)
	require.ErrorContains(t, err, "403")
	require.Len(t, calls, 5)
	require.Equal(t, "GET /prefix/backend-api/wham/rate-limit-reset-credits", calls[4])
	denied = false
	for _, code := range []string{"nothing_to_reset", "no_credit", "already_redeemed"} {
		resultCode = code
		_, err = svc.ResetCredit(t.Context(), account.ID)
		require.ErrorContains(t, err, code)
	}
	empty = true
	before := len(calls)
	_, err = svc.ResetCredit(t.Context(), account.ID)
	require.ErrorContains(t, err, "no reset credits")
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, codexResetCreditsPath}, {http.MethodPost, codexResetCreditsPath + "/consume"},
	} {
		req := httptest.NewRequest(endpoint.method, endpoint.path, nil)
		_, err := gateway.RoundTripCodexAPI(t.Context(), account, req, endpoint.path)
		require.Error(t, err)
	}
	require.Len(t, calls, before+1)
}

func TestAccountUsageCodexAPIFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		err    error
		want   string
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, body: "private response", want: "HTTP 401"},
		{name: "rate limited", status: http.StatusTooManyRequests, want: "HTTP 429"},
		{name: "redirect", status: http.StatusTemporaryRedirect, want: "HTTP 307"},
		{name: "invalid JSON", status: http.StatusOK, body: "not JSON", want: "invalid Codex API usage response"},
		{name: "oversized", status: http.StatusOK, body: strings.Repeat(" ", (1<<20)+1), want: "invalid Codex API usage response"},
		{name: "transport", err: errors.New("private transport details"), want: "codex API usage request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				resp := ordinaryModelsUpstreamResponse(tc.body)
				resp.StatusCode = tc.status
				return resp, nil
			}})
			account := newCodexModelsAPIKeyTestAccount("https://gateway.example")
			account.Type = AccountTypeCodexAPI
			svc := ProvideAccountUsageService(codexAPIConnectionTestRepository{account: account}, nil, nil, nil, nil, nil, nil, nil, NewUsageCache(), nil, nil, gateway, nil)
			usage, err := svc.GetUsage(context.Background(), account.ID)
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, usage)
			require.NotContains(t, err.Error(), "private")
		})
	}
}

func TestAccountUsageCodexAPIMissingWindows(t *testing.T) {
	for _, body := range []string{`{}`, `{"rate_limit":{"primary_window":null,"secondary_window":null}}`} {
		t.Run(body, func(t *testing.T) {
			gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				return ordinaryModelsUpstreamResponse(body), nil
			}})
			account := newCodexModelsAPIKeyTestAccount("https://gateway.example")
			account.Type = AccountTypeCodexAPI
			svc := ProvideAccountUsageService(codexAPIConnectionTestRepository{account: account}, nil, nil, nil, nil, nil, nil, nil, NewUsageCache(), nil, nil, gateway, nil)
			usage, err := svc.GetUsage(t.Context(), account.ID)
			require.NoError(t, err)
			require.NotNil(t, usage.CodexAPIQuota)
			if usage.CodexAPIQuota.RateLimit != nil {
				require.Nil(t, usage.CodexAPIQuota.RateLimit.PrimaryWindow)
				require.Nil(t, usage.CodexAPIQuota.RateLimit.SecondaryWindow)
			}
			require.Nil(t, usage.FiveHour)
			require.Nil(t, usage.SevenDay)
		})
	}
}

func TestAccountUsageCodexAPIShowsStoredEstimate(t *testing.T) {
	account := newCodexModelsAPIKeyTestAccount("https://gateway.example/v1")
	account.Type = AccountTypeCodexAPI
	account.Extra = map[string]any{"codex_api_quota_estimate": map[string]any{
		"fetched_at": float64(1793966400),
		"additional_rate_limits": []any{map[string]any{
			"limit_name": "estimate",
			"rate_limit": map[string]any{"primary_window": map[string]any{"used_percent": float64(19), "limit_window_seconds": float64(18000)}},
		}},
	}}
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}})
	svc := ProvideAccountUsageService(codexAPIConnectionTestRepository{account: account}, nil, nil, nil, nil, nil, nil, nil, NewUsageCache(), nil, nil, gateway, nil)
	usage, err := svc.GetUsage(t.Context(), account.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1793966400), usage.CodexAPIQuota.FetchedAt)
	require.Equal(t, float64(19), usage.CodexAPIQuota.AdditionalRateLimits[0].RateLimit.PrimaryWindow.UsedPercent)
}

func TestAccountUsageCodexAPIWindowStats(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fiveReset, weeklyReset := now.Add(time.Hour), now.Add(48*time.Hour)
	fiveHourStart, weeklyStart := fiveReset.Add(-5*time.Hour), weeklyReset.Add(-7*24*time.Hour)
	window := func(percent, seconds int, reset time.Time) map[string]any {
		return map[string]any{"used_percent": percent, "limit_window_seconds": seconds, "reset_at": reset.Unix()}
	}
	for _, tc := range []struct {
		name       string
		upstream   map[string]any // nil: the gateway cannot read the quota
		estimate   map[string]any
		fiveStart  time.Time // zero: the last 5 hours
		usd        map[string]any
		wantFailed bool
	}{
		{
			name: "upstream windows",
			upstream: map[string]any{
				"rate_limit": map[string]any{"primary_window": window(23, 18000, fiveReset), "secondary_window": window(40, 604800, weeklyReset)},
				// Another meter's windows do not move the account's.
				"additional_rate_limits": []any{map[string]any{"limit_name": "Spark", "metered_feature": "spark",
					"rate_limit": map[string]any{"primary_window": window(1, 18000, fiveReset.Add(time.Hour))}}},
			},
			fiveStart: fiveHourStart,
			// Stored dollars are shown beside a quota the gateway could read.
			usd: map[string]any{"604800": map[string]any{"spent_usd": 2.5, "budget_usd": 40, "start_unconfirmed": true}},
		},
		{
			name: "weekly estimate only",
			estimate: map[string]any{"fetched_at": now.Unix(), "additional_rate_limits": []any{map[string]any{
				"limit_name": "estimate", "rate_limit": map[string]any{"primary_window": window(10, 604800, weeklyReset)},
			}}},
		},
		{name: "no quota at all", wantFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				body, err := json.Marshal(tc.upstream)
				resp := ordinaryModelsUpstreamResponse(string(body))
				if tc.upstream == nil {
					resp.StatusCode = http.StatusUnauthorized
				}
				return resp, err
			}})
			account := newCodexModelsAPIKeyTestAccount("https://gateway.example")
			account.Type = AccountTypeCodexAPI
			if tc.estimate != nil {
				account.Extra = map[string]any{"codex_api_quota_estimate": tc.estimate}
			}
			if tc.usd != nil {
				account.Extra = map[string]any{"codex_api_quota_usd": tc.usd}
			}
			repo := &windowCostRepo{}
			svc := ProvideAccountUsageService(codexAPIConnectionTestRepository{account: account}, repo, nil, nil, nil, nil, nil, nil, NewUsageCache(), nil, nil, gateway, nil)
			started := time.Now()
			usage, err := svc.GetUsage(t.Context(), account.ID)
			require.NoError(t, err)
			require.Len(t, repo.starts, 2)
			if tc.fiveStart.IsZero() {
				require.WithinDuration(t, started.Add(-5*time.Hour), repo.starts[0], time.Second)
			} else {
				require.True(t, tc.fiveStart.Equal(repo.starts[0]))
			}
			if tc.wantFailed {
				require.Contains(t, usage.Error, "HTTP 401")
				require.True(t, usage.NeedsReauth)
				require.Nil(t, usage.CodexAPIQuota)
				require.WithinDuration(t, started.Add(-7*24*time.Hour), repo.starts[1], time.Second)
			} else {
				require.Empty(t, usage.Error)
				require.True(t, weeklyStart.Equal(repo.starts[1]))
			}
			require.True(t, usage.FiveHour.UtilizationUnknown)
			require.Equal(t, 1.0, usage.FiveHour.WindowStats.Cost)
			require.Equal(t, 2.0, usage.SevenDay.WindowStats.Cost)
			require.Nil(t, usage.FiveHour.EstimatedQuota)
			if tc.usd != nil {
				require.Equal(t, &EstimatedQuota{SpentUSD: 2.5, BudgetUSD: 40, StartUnconfirmed: true}, usage.SevenDay.EstimatedQuota)
			} else {
				require.Nil(t, usage.SevenDay.EstimatedQuota)
			}
		})
	}
}
