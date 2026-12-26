package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// The caller's path selects the gateway contract, regardless of client identity.
func codexAPITarget(r *http.Request) string {
	return service.CodexAPITarget(r)
}

// CodexAPIDispatch runs after authentication, before middleware that reads or
// transforms model payloads. A dedicated group never enters ordinary routing.
func (h *OpenAIGatewayHandler) CodexAPIDispatch(c *gin.Context) {
	key, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || key.GroupID == nil || key.Group == nil || key.Group.Platform != service.PlatformOpenAI {
		c.Next()
		return
	}
	accounts, dedicated, err := h.gatewayService.CodexAPIGroupAccounts(c.Request.Context(), *key.GroupID)
	if err != nil {
		c.Abort()
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Account group unavailable")
		return
	}
	if !dedicated {
		c.Next()
		return
	}
	c.Abort()
	target := codexAPITarget(c.Request)
	if target == "" {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Endpoint not supported by Codex API accounts")
		return
	}
	h.forwardCodexAPI(c, key, accounts, target)
}

// rejectCodexAPIRequestBodyInspection answers a body that could not be decoded
// for inspection. Exhausted buffering capacity is temporary, so it gets 503 with
// Retry-After like the other gateway routes; a decoded body over the limit gets
// 413; anything else stays 400.
func (h *OpenAIGatewayHandler) rejectCodexAPIRequestBodyInspection(c *gin.Context, key *service.APIKey, target string, wireBytes, decodedBytes, limit int64, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, pkghttputil.ErrRequestBodyMemoryBudget):
		logCodexAPIRequestBodyFailure(c, key, target, "memory_budget", wireBytes, decodedBytes, limit, err)
		c.Header("Retry-After", "1")
		h.errorResponse(c, http.StatusServiceUnavailable, "service_unavailable", "Request body buffering capacity is exhausted; retry later")
	case errors.As(err, &tooLarge) || errors.Is(err, zstd.ErrDecoderSizeExceeded) || (err == nil && decodedBytes > limit):
		logCodexAPIRequestBodyFailure(c, key, target, "decoded_too_large", wireBytes, decodedBytes, limit, err)
		h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", "Decoded request body exceeds the size limit")
	default:
		cause := "decode"
		if c.Request.Context().Err() != nil {
			cause = "canceled"
		}
		logCodexAPIRequestBodyFailure(c, key, target, cause, wireBytes, decodedBytes, limit, err)
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Unable to inspect request body")
	}
}

func logCodexAPIRequestBodyFailure(c *gin.Context, key *service.APIKey, target, cause string, wireBytes, decodedBytes, limit int64, err error) {
	requestLogger(c, "handler.codex_api").Warn("codex_api.request_body_rejected",
		zap.String("cause", cause),
		zap.Int64("api_key_id", key.ID),
		zap.String("target", target),
		zap.String("content_encoding", c.GetHeader("Content-Encoding")),
		zap.Int64("content_length", c.Request.ContentLength),
		zap.Int64("wire_bytes", wireBytes),
		zap.Int64("decoded_bytes", decodedBytes),
		zap.Int64("limit_bytes", limit),
		zap.Error(err))
}

func (h *OpenAIGatewayHandler) forwardCodexAPI(c *gin.Context, key *service.APIKey, accounts []service.Account, target string) {
	ctx := c.Request.Context()
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "User context not found")
		return
	}
	start := time.Now()
	userRelease, acquired, err := h.concurrencyHelper.TryAcquireUserSlot(ctx, subject.UserID, subject.Concurrency)
	if err != nil || !acquired {
		h.errorResponse(c, http.StatusTooManyRequests, "rate_limit_error", "User concurrency limit reached")
		return
	}
	defer userRelease()
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	if c.Request.Method == http.MethodPost || service.CodexAPIWebSocketRequest(c.Request) {
		if err := h.billingCacheService.CheckBillingEligibility(ctx, key.User, key, key.Group, subscription, service.QuotaPlatform(ctx, key)); err != nil {
			status, code, message, _ := billingErrorDetails(err)
			h.errorResponse(c, status, code, message)
			return
		}
	}
	var body []byte
	requestModel := c.Query("model")
	if c.Request.Method == http.MethodPost {
		bodyLimit := service.CodexAPIRequestBodyLimit(target)
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, bodyLimit+1))
		if err != nil || int64(len(raw)) > bodyLimit {
			cause := "wire_too_large"
			if err != nil {
				cause = "read"
			}
			logCodexAPIRequestBodyFailure(c, key, target, cause, int64(len(raw)), 0, bodyLimit, err)
			h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", "Unable to read request body")
			return
		}
		// Decode only an inspection copy; retain the original wire representation.
		inspection := c.Request.Clone(ctx)
		inspection.Body = io.NopCloser(bytes.NewReader(raw))
		body, err = pkghttputil.ReadRequestBodyWithPrealloc(inspection)
		if err != nil || int64(len(body)) > bodyLimit {
			h.rejectCodexAPIRequestBodyInspection(c, key, target, int64(len(raw)), int64(len(body)), bodyLimit, err)
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		inspected, err := service.InspectCodexAPIRequest(target, c.GetHeader("Content-Type"), body)
		if err != nil {
			logCodexAPIRequestBodyFailure(c, key, target, "invalid", int64(len(raw)), int64(len(body)), bodyLimit, err)
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Unable to inspect request body")
			return
		}
		body, requestModel = inspected.Body, inspected.Model
		model := requestModel
		if h.rejectIfCyberSessionBlocked(c, key, body, model, cyberBlockFormatResponses) {
			return
		}
		if decision := h.checkSecurityAudit(c, requestLogger(c, "handler.codex_api"), key, subject, inspected.Protocol, model, body); decision != nil && !decision.AllowNextStage {
			h.openAISecurityAuditError(c, decision)
			return
		}
		imageEndpoint := target
		if strings.Contains(target, "/images/") {
			imageEndpoint = "/v1/images/" + target[strings.LastIndex(target, "/")+1:]
		}
		if service.IsExplicitImageGenerationIntent(imageEndpoint, model, body) {
			if !service.GroupAllowsImageGeneration(key.Group) {
				h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
				return
			}
			release, acquired := h.acquireImageGenerationSlot(c, false)
			if !acquired {
				return
			}
			if release != nil {
				defer release()
			}
		}
	}
	pinnedAccount, err := h.gatewayService.CodexAPIResourceAccount(ctx, key, body, service.CodexAPICallID(c.Request))
	if err != nil {
		h.errorResponse(c, http.StatusConflict, "invalid_request_error", "Codex API resource unavailable for this key")
		return
	}
	var account *service.Account
	for i := range accounts {
		candidate := &accounts[i]
		if pinnedAccount != 0 && candidate.ID != pinnedAccount {
			continue
		}
		if !candidate.IsSchedulable() || candidate.IsQuotaExceeded() {
			continue
		}
		release, acquired, err := h.concurrencyHelper.TryAcquireAccountSlot(ctx, candidate.ID, candidate.Concurrency)
		if err != nil {
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Account concurrency unavailable")
			return
		}
		if acquired {
			defer release()
			account = candidate
			break
		}
	}
	if account == nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "No available Codex API account")
		return
	}
	if service.CodexAPIWebSocketRequest(c.Request) {
		h.forwardCodexAPIWebSocket(c, key, subject, account, target, start)
		return
	}
	response, err := h.gatewayService.RoundTripCodexAPI(ctx, account, c.Request, target)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		h.errorResponse(c, http.StatusBadGateway, "api_error", "Codex API request failed")
		return
	}
	responseBody := response.Body
	defer func() {
		if err := responseBody.Close(); err != nil {
			logger.L().Warn("codex_api.response_body_close_failed", zap.Int64("account_id", account.ID), zap.Error(err))
		}
	}()
	if response.StatusCode >= 200 && response.StatusCode < 300 && (strings.HasSuffix(target, "/realtime/calls") || strings.HasSuffix(target, "/live")) {
		callID, parseErr := service.OpenAIRealtimeCallIDFromLocation(response.Header.Get("Location"))
		if parseErr != nil || h.gatewayService.BindCodexAPIResource(ctx, key, callID, account.ID) != nil {
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Unable to retain Codex API call ownership")
			return
		}
	}
	observer := h.gatewayService.NewCodexAPIUsageObserver(ctx, response.Header.Get("Content-Type"), response.Header.Get("Content-Encoding"), start)
	if strings.HasSuffix(target, "/responses") && response.StatusCode >= 200 && response.StatusCode < 300 {
		observer.OnResource(func(id string) {
			if err := h.gatewayService.BindCodexAPIResource(ctx, key, id, account.ID); err != nil {
				logger.L().Warn("codex_api.resource_binding_failed", zap.Int64("account_id", account.ID), zap.Error(err))
			}
		})
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 && strings.HasSuffix(target, "/files") {
		data, readErr := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
		if readErr != nil || len(data) > 8<<20 {
			h.errorResponse(c, http.StatusBadGateway, "api_error", "Unable to inspect Codex API file response")
			return
		}
		_, _ = observer.Write(data)
		id := observer.ResourceID()
		if id == "" || h.gatewayService.BindCodexAPIResource(ctx, key, id, account.ID) != nil {
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Unable to retain Codex API file ownership")
			return
		}
		response.Body = io.NopCloser(bytes.NewReader(data))
	}
	response.Body = codexAPIObservedBody{Reader: io.TeeReader(response.Body, observer), Closer: response.Body}
	relayErr := relayCodexAPIResponse(c, response)
	if c.Request.Method != http.MethodPost || response.StatusCode < 200 || response.StatusCode >= 300 {
		return
	}
	result, observed := observer.ResultForEndpoint(target, relayErr == nil)
	if !observed {
		logger.L().Warn("codex_api.usage_unavailable", zap.Int64("account_id", account.ID))
		return
	}
	result.Model = requestModel
	h.recordCodexAPIUsage(c, key, account, target, body, response.Header, start, relayErr != nil, result)
}

func (h *OpenAIGatewayHandler) recordCodexAPIUsage(c *gin.Context, key *service.APIKey, account *service.Account, target string, body []byte, headers http.Header, start time.Time, disconnected bool, result *service.OpenAIForwardResult) {
	ctx := c.Request.Context()
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	if tier := gjson.GetBytes(body, "service_tier"); tier.Type == gjson.String {
		value := tier.String()
		result.ServiceTier = &value
	}
	if effort := gjson.GetBytes(body, "reasoning.effort"); effort.Type == gjson.String {
		value := effort.String()
		result.ReasoningEffort = &value
		result.RequestedReasoningEffort = &value
	}
	result.Duration = time.Since(start)
	result.ClientDisconnect = disconnected
	result.UpstreamEndpoint = target
	result.UpstreamHeaders = headers.Clone()
	result.Stream = service.CodexAPIWebSocketRequest(c.Request) || strings.Contains(headers.Get("Content-Type"), "text/event-stream")
	result.OpenAIWSMode = service.CodexAPIWebSocketRequest(c.Request)
	quotaPlatform := service.QuotaPlatform(ctx, key)
	inbound := GetInboundEndpoint(c)
	userAgent := c.Request.UserAgent()
	clientIP := ip.GetClientIP(c)
	sessionID := service.ExtractClientSessionID(c)
	payloadHash := service.HashUsageRequestPayload(body)
	h.submitOpenAIUsageRecordTask(ctx, result, func(recordCtx context.Context) {
		if err := h.gatewayService.RecordUsage(recordCtx, &service.OpenAIRecordUsageInput{
			Result: result, APIKey: key, User: key.User, Account: account,
			Subscription: subscription, InboundEndpoint: inbound, UpstreamEndpoint: target,
			APIKeyService: h.apiKeyService, QuotaPlatform: quotaPlatform, UserAgent: userAgent,
			PricingAt: start,
			IPAddress: clientIP, SessionID: sessionID, RequestPayloadHash: payloadHash,
		}); err != nil {
			logger.L().Error("codex_api.record_usage_failed", zap.Int64("account_id", account.ID), zap.Error(err))
		}
	})
}

type codexAPIObservedBody struct {
	io.Reader
	io.Closer
}

func relayCodexAPIResponse(c *gin.Context, response *http.Response) error {
	headers := response.Header.Clone()
	service.StripCodexAPIHopHeaders(headers)
	for name, values := range headers {
		c.Writer.Header()[name] = values
	}
	c.Status(response.StatusCode)
	c.Writer.WriteHeaderNow()
	buffer := make([]byte, 32*1024)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if _, writeErr := c.Writer.Write(buffer[:n]); writeErr != nil {
				return writeErr
			}
			c.Writer.Flush()
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
