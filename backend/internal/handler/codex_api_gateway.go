package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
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

// codexAPIErrorBodyLimit bounds how much of an error body is buffered to inspect
// it. A longer body is relayed without being inspected.
const codexAPIErrorBodyLimit = 64 << 10

// The caller's path selects the gateway contract, regardless of client identity.
func codexAPITarget(r *http.Request) string {
	return service.CodexAPITarget(r)
}

// CodexAPIDispatch runs after authentication, before middleware that reads or
// transforms model payloads. A dedicated group enters ordinary routing only to
// reach a backup account, when no Codex API account can take the request.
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
	accounts, backup := service.SplitCodexAPIBackups(accounts)
	target := codexAPITarget(c.Request)
	if target == "" {
		c.Abort()
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Endpoint not supported by Codex API accounts")
		return
	}
	if h.forwardCodexAPI(c, key, accounts, target, backup && codexAPIBackupRoute(c.Request.URL.Path)) {
		// Ordinary scheduling skips Codex API accounts, so it picks a backup. Its
		// eligibility check must not count the request a second time. A socket
		// keeps its context for later turns, which are counted as usual.
		if !service.CodexAPIWebSocketRequest(c.Request) {
			c.Request = c.Request.WithContext(service.WithRPMCounted(c.Request.Context()))
		}
		c.Next()
		return
	}
	c.Abort()
}

// codexAPIBackupRoute reports whether ordinary routing serves this path too.
func codexAPIBackupRoute(path string) bool {
	if strings.HasPrefix(path, "/codex/") {
		return false
	}
	native := strings.HasPrefix(path, "/backend-api/codex/")
	switch strings.TrimPrefix(strings.TrimPrefix(path, "/backend-api/codex"), "/v1") {
	case "/responses", "/responses/compact", "/alpha/search":
		return true
	case "/images/generations", "/images/edits":
		return !native
	}
	return false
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

// forwardCodexAPI answers the request with one of the accounts. It returns true,
// having written nothing, when none can take it and backup allows handing it on.
func (h *OpenAIGatewayHandler) forwardCodexAPI(c *gin.Context, key *service.APIKey, accounts []service.Account, target string, backup bool) (useBackup bool) {
	ctx := c.Request.Context()
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "User context not found")
		return
	}
	start := time.Now()
	var err error
	var raw, body []byte
	var imageRequest bool
	requestModel := c.Query("model")
	if c.Request.Method == http.MethodPost {
		bodyLimit := service.CodexAPIRequestBodyLimit(target)
		raw, err = io.ReadAll(io.LimitReader(c.Request.Body, bodyLimit+1))
		if err != nil || int64(len(raw)) > bodyLimit {
			cause := "wire_too_large"
			if err != nil {
				cause = "read"
			}
			logCodexAPIRequestBodyFailure(c, key, target, cause, int64(len(raw)), 0, bodyLimit, err)
			h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", "Unable to read request body")
			return
		}
		// The original wire representation is retained while the request waits and
		// runs, so it counts towards the buffering budget. Decode only an
		// inspection copy; an unencoded body needs none.
		// A backup reads and charges the body again, so with one in reserve these
		// charges end with this function.
		bodyCtx := ctx
		if backup {
			var releaseBody func()
			bodyCtx, releaseBody = pkghttputil.WithRequestBodyMemoryScope(ctx)
			defer releaseBody()
		}
		err = pkghttputil.ReserveRequestBodyMemory(bodyCtx, int64(len(raw)))
		if err == nil {
			body = raw
			if encoding := strings.TrimSpace(c.GetHeader("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
				inspection := c.Request.Clone(bodyCtx)
				inspection.Body = io.NopCloser(bytes.NewReader(raw))
				body, err = pkghttputil.ReadRequestBodyWithPrealloc(inspection)
			}
		}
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
			imageRequest = true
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
	// No heartbeats are sent while the request waits for its slots. They would
	// commit a success status, and Codex repeats a request whose upstream error
	// arrives inside a stream. Waiting does not count as request duration.
	waitStart := time.Now()
	webSocket := service.CodexAPIWebSocketRequest(c.Request)
	var userRelease func()
	var acquired bool
	if webSocket {
		userRelease, acquired, err = h.concurrencyHelper.TryAcquireUserSlot(ctx, subject.UserID, subject.Concurrency)
		if err != nil || !acquired {
			h.errorResponse(c, http.StatusTooManyRequests, "rate_limit_error", "User concurrency limit reached")
			return
		}
	} else {
		userRelease, acquired = h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, new(bool), requestLogger(c, "handler.codex_api"))
		if !acquired {
			return
		}
	}
	start = start.Add(time.Since(waitStart))
	userRelease = sync.OnceFunc(userRelease)
	defer userRelease()
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	if c.Request.Method == http.MethodPost || webSocket {
		if err := h.billingCacheService.CheckBillingEligibility(ctx, key.User, key, key.Group, subscription, service.QuotaPlatform(ctx, key)); err != nil {
			status, code, message, _ := billingErrorDetails(err)
			h.errorResponse(c, status, code, message)
			return
		}
	}
	// The buffered body is sent from the start to every account that is tried.
	rewind := func() {
		if c.Request.Method == http.MethodPost {
			c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		}
	}
	pinnedAccount, err := h.gatewayService.CodexAPIResourceAccount(ctx, key, body, service.CodexAPICallID(c.Request))
	if err != nil {
		// A backup's responses and files are not recorded here.
		if backup && errors.Is(err, service.ErrCodexAPIResourceUnknown) {
			rewind()
			return true
		}
		h.errorResponse(c, http.StatusConflict, "invalid_request_error", "Codex API resource unavailable for this key")
		return
	}
	// Accounts tied for first place share the sessions. Other endpoints and image
	// generation stay with the account listed first.
	if strings.HasSuffix(target, "/responses") || strings.HasSuffix(target, "/responses/compact") {
		session := service.ExtractClientSessionID(c)
		if session == "" {
			session = gjson.GetBytes(body, "prompt_cache_key").String()
		}
		if !imageRequest {
			accounts = service.SpreadCodexAPIAccounts(accounts, *key.GroupID, session)
		}
	}
	// Another account can take over only if the request is not bound to one and
	// its body, if any, was buffered and can be sent again.
	canFailOver := pinnedAccount == 0 && (c.Request.Method == http.MethodPost || c.Request.ContentLength == 0)
	var candidates []*service.Account
	for i := range accounts {
		candidate := &accounts[i]
		if (pinnedAccount == 0 || candidate.ID == pinnedAccount) && candidate.IsSchedulable() && !candidate.IsQuotaExceeded() {
			candidates = append(candidates, candidate)
		}
	}
	backup = backup && pinnedAccount == 0
	var account, refusedAccount *service.Account
	var response, refusal *http.Response
	var refusalBody []byte
	unreachable := false
	drop := func(gone *service.Account) {
		candidates = slices.DeleteFunc(candidates, func(a *service.Account) bool { return a == gone })
	}
	// Accounts whose answer named no faster model and was not relayed. When no
	// other account gives a better one, they are asked again and believed.
	var unnamed []*service.Account
	askedAgain := false
	// Whether an error of the account just tried still leaves one to ask.
	another := func() bool { return len(unnamed) > 0 || askedAgain && len(candidates) > 1 }
	for {
		if len(candidates) == 0 {
			if len(unnamed) == 0 {
				break
			}
			candidates, unnamed, askedAgain = unnamed, nil, true
		}
		waitStart = time.Now()
		// Another account is not waited for while one that answered is free to
		// be asked again.
		candidate, release, err := h.acquireCodexAPIAccountSlot(c, key, candidates, len(unnamed) == 0)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if len(unnamed) > 0 {
				// The busy ones are waited for after those that answered.
				unnamed, candidates = append(unnamed, candidates...), nil
				continue
			}
			// Not an account that refused the request before.
			c.Set(opsAccountIDKey, int64(0))
			message := "Account concurrency unavailable"
			var busy *ConcurrencyError
			var queueFull *WaitQueueFullError
			if errors.As(err, &busy) || errors.As(err, &queueFull) {
				// Waiting did not help. A WebSocket handshake does not wait, and
				// its client falls back to HTTP, which does.
				if backup && !webSocket {
					rewind()
					return true
				}
				message = "No available Codex API account"
			}
			// Codex retries a 503, unlike a 429.
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", message)
			return
		}
		start = start.Add(time.Since(waitStart))
		// Released early on failover and by an idle WebSocket, otherwise when the
		// request ends.
		release = sync.OnceFunc(release)
		defer release()
		setOpsSelectedAccount(c, candidate.ID, candidate.Platform)
		service.SetOpsUpstreamEndpoint(c, target)
		var errorBody []byte
		if webSocket {
			var handshake *http.Response
			handshake, errorBody, err = h.forwardCodexAPIWebSocket(c, key, subject, candidate, target, start, canFailOver, len(candidates) > 1, func() {
				release()
				userRelease()
			})
			if handshake == nil && err == nil {
				return
			}
			response = handshake
		} else {
			rewind()
			response, err = h.gatewayService.RoundTripCodexAPI(ctx, candidate, c.Request, target)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if canFailOver && codexAPIUnreachable(err) {
				logger.L().Warn("codex_api.account_unreachable", zap.Int64("account_id", candidate.ID), zap.Error(err))
				release()
				drop(candidate)
				unreachable = true
				continue
			}
			service.AppendCodexAPIUpstreamError(c, candidate, 0, nil, err.Error())
			if another() {
				release()
				drop(candidate)
				continue
			}
			h.errorResponse(c, http.StatusBadGateway, "api_error", "Codex API request failed")
			return
		}
		responseBody := response.Body
		closeResponse := sync.OnceFunc(func() {
			if err := responseBody.Close(); err != nil {
				logger.L().Warn("codex_api.response_body_close_failed", zap.Int64("account_id", candidate.ID), zap.Error(err))
			}
		})
		defer closeResponse()
		if !webSocket && response.StatusCode >= http.StatusBadRequest {
			errorBody = readCodexAPIErrorBody(ctx, response)
		}
		if canFailOver && codexAPIRefused(response.StatusCode, errorBody) {
			closeResponse()
			release()
			if refusal == nil || codexAPIReturnsSooner(errorBody, refusalBody) {
				refusal, refusedAccount, refusalBody = response, candidate, errorBody
			}
			if ctx.Err() != nil {
				break
			}
			drop(candidate)
			if len(candidates) > 0 || len(unnamed) > 0 || backup {
				h.enqueueCodexAPIFailoverOpsEntry(c, key, candidate.ID, target, requestModel, response.StatusCode, errorBody)
			}
			continue
		}
		// Whatever else goes wrong while looking for a better answer, the client
		// still gets one.
		if another() && response.StatusCode >= http.StatusBadRequest {
			service.AppendCodexAPIUpstreamError(c, candidate, response.StatusCode, errorBody, "")
			closeResponse()
			release()
			drop(candidate)
			continue
		}
		if !webSocket && response.StatusCode >= 200 && response.StatusCode < 300 && codexAPIAnswersModel(target) {
			if fasterModel, known := service.CodexAPIFasterModel(response.Header); known {
				// Without another account to try, this answer is the one to give.
				dropped := fasterModel == "" && canFailOver && !askedAgain && len(candidates) > 1 &&
					h.opsService.DropCodexAPIAnswerWithoutFasterModel(ctx, requestModel)
				h.recordCodexAPISafetyBuffering(c, candidate.ID, requestModel, "http", fasterModel, dropped)
				if dropped {
					closeResponse()
					release()
					unnamed = append(unnamed, candidate)
					drop(candidate)
					continue
				}
			}
		}
		account = candidate
		if response.StatusCode >= http.StatusBadRequest {
			service.AppendCodexAPIUpstreamError(c, account, response.StatusCode, errorBody, "")
		}
		break
	}
	if account == nil {
		if backup && ctx.Err() == nil {
			rewind()
			return true
		}
		if refusal != nil {
			setOpsSelectedAccount(c, refusedAccount.ID, refusedAccount.Platform)
			service.SetOpsUpstreamEndpoint(c, target)
			service.AppendCodexAPIUpstreamError(c, refusedAccount, refusal.StatusCode, refusalBody, "")
			_ = relayCodexAPIResponse(c, refusal)
			return
		}
		if unreachable {
			h.errorResponse(c, http.StatusBadGateway, "api_error", "Codex API request failed")
			return
		}
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "No available Codex API account")
		return
	}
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
	// A failure inside a stream arrives after the success status. The error
	// logger only keeps the start of a large event, so record it from here.
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if events := observer.Failures(); len(events) > 0 && h.recordCodexAPIStreamFailure(c, key, account, target, requestModel, 0, events...) {
			c.Set(opsDedicatedErrorRecordedKey, true)
		}
	}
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
	return
}

// acquireCodexAPIAccountSlot takes a slot on the first candidate that has one.
// When all are busy and mayWait is set, an HTTP request waits with the limits of
// the other gateway routes for whichever slot frees first. A WebSocket handshake
// does not wait: it holds its slot only until it is connected and each turn then
// waits.
func (h *OpenAIGatewayHandler) acquireCodexAPIAccountSlot(c *gin.Context, key *service.APIKey, candidates []*service.Account, mayWait bool) (*service.Account, func(), error) {
	ctx := c.Request.Context()
	var selected *service.Account
	acquire := func(ctx context.Context) (*service.AcquireResult, error) {
		for _, candidate := range candidates {
			release, acquired, err := h.concurrencyHelper.TryAcquireAccountSlot(ctx, candidate.ID, candidate.Concurrency)
			if err != nil {
				return nil, err
			}
			if acquired {
				selected = candidate
				return &service.AcquireResult{Acquired: true, ReleaseFunc: release}, nil
			}
		}
		return &service.AcquireResult{}, nil
	}
	result, err := acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	if result.Acquired {
		return selected, result.ReleaseFunc, nil
	}
	if !mayWait || service.CodexAPIWebSocketRequest(c.Request) {
		return nil, nil, &ConcurrencyError{SlotType: "account"}
	}
	// The queue is counted on the account that is first in line.
	queue, limits := candidates[0].ID, h.cfg.Gateway.Scheduling
	started := time.Now()
	canWait, err := h.concurrencyHelper.IncrementAccountWaitCount(ctx, queue, limits.FallbackMaxWaiting)
	if err != nil {
		return nil, nil, err
	}
	var release func()
	if canWait {
		defer h.concurrencyHelper.DecrementAccountWaitCount(ctx, queue)
		release, err = h.concurrencyHelper.pollSlotWithPingTimeout(c, "account", acquire, limits.FallbackWaitTimeout, false, nil, false)
	} else {
		err = &WaitQueueFullError{SlotType: "account"}
	}
	fields := []zap.Field{zap.Int64("api_key_id", key.ID), zap.Int64("queue_account_id", queue), zap.Duration("waited", time.Since(started))}
	if err != nil {
		requestLogger(c, "handler.codex_api").Warn("codex_api.account_slot_unavailable", append(fields, zap.Error(err))...)
		return nil, nil, err
	}
	requestLogger(c, "handler.codex_api").Info("codex_api.account_slot_waited", append(fields, zap.Int64("account_id", selected.ID))...)
	return selected, release, nil
}

// readCodexAPIErrorBody returns the decoded body of an error response, or nil if
// it cannot be inspected. The response can be relayed unchanged in both cases;
// after a success its body no longer depends on the upstream connection.
func readCodexAPIErrorBody(ctx context.Context, response *http.Response) []byte {
	upstream := response.Body
	wire, err := io.ReadAll(io.LimitReader(upstream, codexAPIErrorBodyLimit+1))
	if err != nil || len(wire) > codexAPIErrorBodyLimit {
		response.Body = codexAPIObservedBody{Reader: io.MultiReader(bytes.NewReader(wire), upstream), Closer: upstream}
		return nil
	}
	response.Body = io.NopCloser(bytes.NewReader(wire))
	inspection := (&http.Request{
		Header: http.Header{"Content-Encoding": response.Header.Values("Content-Encoding")},
		Body:   io.NopCloser(bytes.NewReader(wire)),
	}).WithContext(ctx)
	body, err := pkghttputil.ReadRequestBodyWithPrealloc(inspection)
	if err != nil {
		return nil
	}
	return body
}

// codexAPIUnreachable reports that no connection was made, so the request was not
// sent and another account can take it.
func codexAPIUnreachable(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// codexAPIRefused reports whether the upstream refused the request because its
// account cannot serve: no allowance left, or a login it no longer accepts.
func codexAPIRefused(status int, body []byte) bool {
	var fields []string
	var codes []string
	switch status {
	case http.StatusUnauthorized:
		return true
	case http.StatusPaymentRequired:
		fields, codes = []string{"detail.code", "error.code"}, []string{"deactivated_workspace"}
	case http.StatusForbidden:
		// Sign in with ChatGPT, when the account may not be used this way.
		fields, codes = []string{"error.code"}, []string{"subscription_sharing_user_not_eligible"}
	case http.StatusTooManyRequests:
		fields, codes = []string{"error.type", "error.code"}, []string{"usage_limit_reached", "usage_not_included", "insufficient_quota", "credit_balance_exhausted", "subscription_sharing_usage_limit_exceeded"}
	}
	for _, field := range fields {
		if slices.Contains(codes, gjson.GetBytes(body, field).String()) {
			return true
		}
	}
	return false
}

// codexAPIReturnsSooner reports whether a refusal says its allowance comes back,
// and earlier than the other one says, if that one says it at all. When every
// account refuses, the client gets that one and can tell when to try again.
func codexAPIReturnsSooner(body, other []byte) bool {
	seconds := gjson.GetBytes(body, "error.resets_in_seconds").Int()
	kept := gjson.GetBytes(other, "error.resets_in_seconds").Int()
	return seconds > 0 && (kept <= 0 || seconds < kept)
}

// enqueueCodexAPIFailoverOpsEntry records a refusal that the client does not see
// because another account takes over. It is queued before the next attempt, since
// that attempt's stream can run for minutes.
func (h *OpenAIGatewayHandler) enqueueCodexAPIFailoverOpsEntry(c *gin.Context, key *service.APIKey, accountID int64, target, model string, upstreamStatus int, errorBody []byte) {
	entry := newCodexAPIOpsEntry(c, key, accountID, target, model)
	entry.ErrorType = "upstream_error"
	entry.Severity = classifyOpsSeverity(entry.ErrorType, upstreamStatus)
	entry.StatusCode = http.StatusOK
	entry.ErrorMessage = "Account has no allowance left; request continues on another account"
	if upstreamStatus != http.StatusTooManyRequests {
		entry.ErrorMessage = "Account login rejected; request continues on another account"
	}
	entry.ErrorBody = string(errorBody)
	entry.UpstreamStatusCode = &upstreamStatus
	if message := gjson.GetBytes(errorBody, "error.message").String(); message != "" {
		entry.UpstreamErrorMessage = &message
	}
	enqueueOpsErrorLog(h.opsService, entry)
}

// recordCodexAPIStreamFailure records error events that the upstream sent after
// a success status, in an SSE stream or on a WebSocket. status is the upstream's
// HTTP status if it gave one, else zero and it is inferred from the events. It
// reports whether an entry was queued.
func (h *OpenAIGatewayHandler) recordCodexAPIStreamFailure(c *gin.Context, key *service.APIKey, account *service.Account, target, model string, status int, events ...[]byte) bool {
	ctx := c.Request.Context()
	if h.opsService == nil || !h.opsService.IsMonitoringEnabled(ctx) {
		return false
	}
	failure, ok := parseCodexAPIFailure(events...)
	if !ok || shouldSkipOpsErrorLog(ctx, h.opsService, failure.Message, failure.Message, c.Request.URL.Path) {
		return false
	}
	if status == 0 {
		status = inferStreamFailureStatus(c, failure)
	}
	failure.ErrorType = normalizeOpsErrorType(failure.ErrorType, failure.Code)
	body, err := json.Marshal(gin.H{"error": gin.H{"type": failure.ErrorType, "code": failure.Code, "message": failure.Message}})
	if err != nil {
		return false
	}
	detail := string(body)
	entry := newCodexAPIOpsEntry(c, key, account.ID, target, model)
	entry.Stream = true
	entry.ErrorType = failure.ErrorType
	entry.Severity = classifyOpsSeverity(failure.ErrorType, status)
	entry.StatusCode = status
	entry.ErrorMessage = failure.Message
	entry.ErrorBody = detail
	entry.UpstreamStatusCode = &status
	entry.UpstreamErrorMessage = &failure.Message
	entry.UpstreamErrorDetail = &detail
	enqueueOpsErrorLog(h.opsService, entry)
	return true
}

// parseCodexAPIFailure reads event payloads; response.failed wins over error.
func parseCodexAPIFailure(events ...[]byte) (parsedOpsError, bool) {
	var frames bytes.Buffer
	for _, event := range events {
		_, _ = frames.WriteString("data: ")
		if err := json.Compact(&frames, event); err != nil {
			return parsedOpsError{}, false
		}
		_, _ = frames.WriteString("\n\n")
	}
	return parseOpsSSEFailure(frames.Bytes())
}

// newCodexAPIOpsEntry fills what an ops entry about an upstream failure takes
// from the request.
func newCodexAPIOpsEntry(c *gin.Context, key *service.APIKey, accountID int64, target, model string) *service.OpsInsertErrorLogInput {
	ctx := c.Request.Context()
	entry := &service.OpsInsertErrorLogInput{
		APIKeyID:         &key.ID,
		APIKeyPrefix:     keyPrefix(key.Key, 8),
		GroupID:          key.GroupID,
		AccountID:        &accountID,
		Platform:         key.Group.Platform,
		Model:            model,
		RequestedModel:   model,
		RequestPath:      c.Request.URL.Path,
		InboundEndpoint:  GetInboundEndpoint(c),
		UpstreamEndpoint: target,
		UserAgent:        c.GetHeader("User-Agent"),
		ErrorPhase:       "upstream",
		ErrorSource:      "upstream_http",
		ErrorOwner:       "provider",
		CreatedAt:        time.Now(),
	}
	entry.RequestID, _ = ctx.Value(ctxkey.RequestID).(string)
	entry.ClientRequestID, _ = ctx.Value(ctxkey.ClientRequestID).(string)
	if key.User != nil {
		entry.UserID = &key.User.ID
	}
	if clientIP := strings.TrimSpace(ip.GetClientIP(c)); clientIP != "" {
		entry.ClientIP = &clientIP
	}
	return entry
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
