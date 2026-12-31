package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

var codexAPIWebSocketIdleTimeout = 5 * time.Minute

type codexAPIWSFrameConn struct {
	conn *coderws.Conn
}

func (c codexAPIWSFrameConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	return c.conn.Read(ctx)
}

func (c codexAPIWSFrameConn) WriteFrame(ctx context.Context, kind coderws.MessageType, body []byte) error {
	return c.conn.Write(ctx, kind, body)
}

func (c codexAPIWSFrameConn) Close() error { return c.conn.CloseNow() }

// forwardCodexAPIWebSocket serves the socket through the account. With
// canFailOver, a handshake the account refuses or cannot be reached for is
// returned unanswered: the refusal and its decoded body, or the dial error.
// othersAvailable says that another account could take a turn over.
func (h *OpenAIGatewayHandler) forwardCodexAPIWebSocket(c *gin.Context, key *service.APIKey, subject middleware2.AuthSubject, account *service.Account, target string, start time.Time, canFailOver, othersAvailable bool, releaseSlots func()) (refusal *http.Response, refusalBody []byte, unreachable error) {
	ctx := c.Request.Context()
	maxIngress := 0
	if h.cfg != nil {
		maxIngress = h.cfg.Gateway.OpenAIWS.MaxIngressConnectionsPerAPIKey
	}
	lease, acquired, err := h.concurrencyHelper.AcquireOpenAIWSIngressLease(ctx, key.ID, maxIngress)
	if err != nil || !acquired {
		h.errorResponse(c, http.StatusTooManyRequests, "rate_limit_error", "WebSocket ingress capacity unavailable")
		return
	}
	if lease != nil {
		defer lease.Release()
		ctx = lease.Context()
	}
	upstream, response, err := h.gatewayService.DialCodexAPI(ctx, account, c.Request, target)
	if err != nil {
		if response != nil && response.Body != nil {
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode >= http.StatusBadRequest {
				errorBody := readCodexAPIErrorBody(ctx, response)
				if canFailOver && codexAPIRefused(response.StatusCode, errorBody) {
					return response, errorBody, nil
				}
				service.AppendCodexAPIUpstreamError(c, account, response.StatusCode, errorBody, "")
			}
			_ = relayCodexAPIResponse(c, response)
		} else if ctx.Err() == nil {
			if canFailOver && codexAPIUnreachable(err) {
				return nil, nil, err
			}
			service.AppendCodexAPIUpstreamError(c, account, 0, nil, err.Error())
			h.errorResponse(c, http.StatusBadGateway, "api_error", "Codex API WebSocket connection failed")
		}
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	headers := response.Header.Clone()
	service.StripCodexAPIHopHeaders(headers)
	for name, values := range headers {
		if !strings.HasPrefix(strings.ToLower(name), "sec-websocket-") && !strings.EqualFold(name, "Content-Length") {
			c.Writer.Header()[name] = values
		}
	}
	protocols := []string(nil)
	if protocol := upstream.Subprotocol(); protocol != "" {
		protocols = []string{protocol}
	}
	client, err := coderws.Accept(c.Writer, c.Request, &coderws.AcceptOptions{Subprotocols: protocols})
	if err != nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	client.SetReadLimit(min(service.ResolveOpenAIWSClientReadLimitBytes(h.cfg), service.CodexAPIRequestBodyLimit(target)))
	setOpenAIClientTransportWS(c)
	readContext := c.Copy()
	recordContext := c.Copy()
	var imageRelease func()
	var imageMu sync.Mutex
	imageClosed := false
	defer func() {
		imageMu.Lock()
		defer imageMu.Unlock()
		imageClosed = true
		if imageRelease != nil {
			imageRelease()
		}
	}()
	clientConn := openaiwsv2.FrameConn(codexAPIWSFrameConn{client})
	var turnSlots *codexAPITurnSlots
	var beforeTurnWrite func(context.Context) error
	var onTurnRejected func()
	if codexAPITurnBasedWebSocket(target) {
		// The handshake slots selected an account with room. From here on each
		// turn takes its own.
		releaseSlots()
		turnSlots = &codexAPITurnSlots{acquire: func(turnCtx context.Context) (func(), error) {
			return h.acquireCodexAPITurnSlots(turnCtx, readContext, client, key, subject, account)
		}}
		defer turnSlots.close()
		turnConn := &codexAPITurnSlotConn{codexAPIWSFrameConn: codexAPIWSFrameConn{client}, slots: turnSlots}
		clientConn, beforeTurnWrite, onTurnRejected = turnConn, turnConn.beginTurn, turnSlots.reject
	}
	lastBilledID := ""
	var completedTurn openaiwsv2.RelayTurnResult
	transport := h.gatewayService.CodexAPIWebSocketTransport(ctx, codexAPIWSFrameConn{upstream}, account, c.Request, target)
	defer func() { _ = transport.Close() }()
	answers := codexAPIAnswersModel(target)
	// The turn whose answer has not said yet whether it names a faster model.
	var turnMu sync.Mutex
	turnModel := ""
	// What the metadata of the open turn said, until its response starts. A
	// refused turn gets metadata too, but never a response.
	var turnNamed *string
	startTurn := func(frame []byte) {
		if !answers || gjson.GetBytes(frame, "type").String() != "response.create" {
			return
		}
		turnMu.Lock()
		defer turnMu.Unlock()
		turnModel, turnNamed = gjson.GetBytes(frame, "model").String(), nil
		// A warm-up generates nothing, so there is no answer to judge.
		if generate := gjson.GetBytes(frame, "generate"); generate.Exists() && !generate.Bool() {
			turnModel = ""
		}
	}
	// takeTurn returns the model of the open turn once.
	takeTurn := func() string {
		turnMu.Lock()
		defer turnMu.Unlock()
		model := turnModel
		turnModel = ""
		return model
	}
	// A turn is dropped by closing the socket with the code Codex answers by
	// sending the turn again over HTTP, where another account can take it. Other
	// clients would only lose their connection.
	canDrop := canFailOver && othersAvailable && turnSlots != nil && openai.IsCodexOfficialClientRequest(c.Request.UserAgent())
	sendOverHTTP := coderws.CloseError{Code: coderws.StatusMessageTooBig, Reason: "send this turn over HTTP"}
	// dropTurn reports whether to drop the open turn's answer, which is possible
	// only while the client has seen none of it, and records a dropped one.
	dropTurn := func(transport, fasterModel string, unseen bool) bool {
		turnMu.Lock()
		model := turnModel
		turnMu.Unlock()
		if fasterModel != "" || !canDrop || !unseen || !turnSlots.alone() || !h.opsService.DropCodexAPIAnswerWithoutFasterModel(ctx, model) {
			return false
		}
		h.recordCodexAPISafetyBuffering(recordContext, account.ID, takeTurn(), transport, fasterModel, true)
		return true
	}
	if bridge, ok := transport.(interface {
		OnHTTPAnswer(func(http.Header) error)
	}); ok && answers {
		bridge.OnHTTPAnswer(func(header http.Header) error {
			fasterModel, known := service.CodexAPIFasterModel(header)
			if !known {
				return nil
			}
			if dropTurn("ws_http", fasterModel, true) {
				return sendOverHTTP
			}
			h.recordCodexAPISafetyBuffering(recordContext, account.ID, takeTurn(), "ws_http", fasterModel, false)
			return nil
		})
	}
	refusals, _ := transport.(interface{ HTTPRefusal() (int, []byte) })
	// A bare error is often repeated by the response.failed of the same turn.
	bareError := ""
	recordFailure := func(payload []byte) {
		event := gjson.GetBytes(payload, "type").String()
		if event == "response.created" {
			bareError = ""
		}
		if event != "error" && event != "response.failed" {
			return
		}
		failure, ok := parseCodexAPIFailure(payload)
		if !ok {
			return
		}
		repeated := event == "response.failed" && failure.Message == bareError
		bareError = ""
		if repeated {
			return
		}
		if event == "error" {
			bareError = failure.Message
		}
		status := 0
		if refusals != nil {
			if refusedStatus, refusedBody := refusals.HTTPRefusal(); refusedStatus > 0 {
				status = refusedStatus
				// The upstream's own body still has its error code.
				if gjson.GetBytes(refusedBody, "error").IsObject() {
					payload, _ = sjson.SetBytes(refusedBody, "type", "error")
				}
			}
		}
		model := gjson.GetBytes(payload, "response.model").String()
		h.recordCodexAPIStreamFailure(recordContext, key, account, target, model, status, payload)
	}
	_, _ = openaiwsv2.Relay(ctx, clientConn, transport, nil, openaiwsv2.RelayOptions{
		FirstMessageSent: true,
		IdleTimeout:      codexAPIWebSocketIdleTimeout,
		BeforeTurnWrite:  beforeTurnWrite,
		OnTurnRejected:   onTurnRejected,
		ReadClientFrame: func(frameCtx context.Context, conn openaiwsv2.FrameConn) (coderws.MessageType, []byte, error) {
			kind, payload, err := conn.ReadFrame(frameCtx)
			if err != nil {
				return kind, payload, err
			}
			inspection := c.Request.Clone(frameCtx)
			inspection.Body = io.NopCloser(bytes.NewReader(payload))
			body, err := pkghttputil.ReadRequestBodyWithPrealloc(inspection)
			if err != nil || int64(len(body)) > service.CodexAPIRequestBodyLimit(target) {
				_ = client.Close(coderws.StatusPolicyViolation, "Unable to inspect request frame")
				return kind, nil, fmt.Errorf("unable to inspect Codex API frame")
			}
			model := gjson.GetBytes(body, "model").String()
			if model == "" {
				model = gjson.GetBytes(body, "session.model").String()
			}
			if h.findBlockedCyberSessionForAPIKey(readContext, key, body) != "" {
				writeCyberSessionBlockedWSError(frameCtx, client)
				_ = client.Close(coderws.StatusPolicyViolation, "session blocked by cyber-security policy")
				return kind, nil, fmt.Errorf("blocked Codex API session")
			}
			if decision := h.checkSecurityAuditStage(readContext, requestLogger(readContext, "handler.codex_api.websocket"), key, subject, service.CodexAPIInspectionProtocol(target), model, body, "subsequent_turn"); decision != nil && !decision.AllowNextStage {
				writeSecurityAuditWSError(frameCtx, client, decision)
				_ = client.Close(securityAuditWSCloseStatus(decision), securityAuditWSCloseReason(decision))
				return kind, nil, fmt.Errorf("codex API frame rejected by security audit")
			}
			resourceAccount, err := h.gatewayService.CodexAPIResourceAccount(frameCtx, key, body, "")
			if err != nil || resourceAccount != 0 && resourceAccount != account.ID {
				_ = client.Close(coderws.StatusPolicyViolation, "Resource unavailable on this connection")
				return kind, nil, fmt.Errorf("codex API frame resource identity mismatch")
			}
			if service.IsExplicitImageGenerationIntent("/v1/responses", model, body) {
				if !service.GroupAllowsImageGeneration(key.Group) {
					_ = client.Close(coderws.StatusPolicyViolation, service.ImageGenerationPermissionMessage())
					return kind, nil, fmt.Errorf("codex API image permission denied")
				}
				imageMu.Lock()
				defer imageMu.Unlock()
				if imageClosed {
					return kind, nil, context.Canceled
				}
				if imageRelease == nil && h.cfg != nil && h.imageLimiter != nil {
					cfg := h.cfg.Gateway.ImageConcurrency
					release, acquired := h.imageLimiter.TryAcquire(cfg.Enabled, cfg.MaxConcurrentRequests)
					if !acquired {
						_ = client.Close(coderws.StatusTryAgainLater, "Image concurrency limit reached")
						return kind, nil, fmt.Errorf("codex API image concurrency full")
					}
					imageRelease = release
				}
			}
			startTurn(body)
			return kind, payload, nil
		},
		OnTurnComplete: func(turn openaiwsv2.RelayTurnResult) {
			completedTurn = turn
		},
		BeforeWriteClient: func(_ coderws.MessageType, payload []byte, wroteDownstream bool) error {
			fasterModel, known := codexAPIMetadataFasterModel(payload)
			if !known || !answers {
				return nil
			}
			if dropTurn("ws", fasterModel, !wroteDownstream) {
				return sendOverHTTP
			}
			turnMu.Lock()
			turnNamed = &fasterModel
			turnMu.Unlock()
			return nil
		},
		BeforeClientWrite: func(_ coderws.MessageType, payload []byte) {
			if turnSlots != nil {
				turnSlots.observe(payload)
			}
			recordFailure(payload)
			if gjson.GetBytes(payload, "type").String() == "response.created" {
				turnMu.Lock()
				named := turnNamed
				turnNamed = nil
				turnMu.Unlock()
				if named != nil {
					h.recordCodexAPISafetyBuffering(recordContext, account.ID, takeTurn(), "ws", *named, false)
				}
			}
			switch gjson.GetBytes(payload, "type").String() {
			case "response.completed", "response.done", "response.incomplete":
			default:
				return
			}
			observer := service.NewCodexAPIUsageObserver("application/json", "")
			_, _ = observer.Write(payload)
			result, observed := observer.Result()
			if id := observer.ResourceID(); id != "" {
				if err := h.gatewayService.BindCodexAPIResource(ctx, key, id, account.ID); err != nil {
					logger.L().Warn("codex_api.resource_binding_failed", zap.Error(err))
				}
			}
			if !observed || result.ResponseID != "" && result.ResponseID == lastBilledID {
				return
			}
			lastBilledID = result.ResponseID
			// Without its own id a turn is billed under the connection's request
			// id, which every turn on the socket shares.
			result.RequestID = result.ResponseID
			result.UpstreamTerminalEvent = gjson.GetBytes(payload, "type").String()
			result.Model = result.UpstreamResponseModel
			turnStart := start
			if completedTurn.RequestID == result.ResponseID && !completedTurn.StartedAt.IsZero() {
				turnStart = completedTurn.StartedAt
				result.FirstTokenMs = completedTurn.FirstTokenMs
			}
			h.recordCodexAPIUsage(recordContext, key, account, target, nil, response.Header, turnStart, false, result)
		},
		BeforeRelayCancel: func(exit openaiwsv2.RelayExit) {
			var closeError coderws.CloseError
			if errors.As(exit.Err, &closeError) {
				_ = client.Close(closeError.Code, closeError.Reason)
			}
		},
	})
	return
}
