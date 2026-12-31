package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type codexAPIHandlerUpstream struct {
	service.HTTPUpstream
	do func(*http.Request) (*http.Response, error)
}

func (r *gatewayModelsAccountRepoStub) ListAllWithFilters(ctx context.Context, _, _, _, _ string, groupID int64, _ string) ([]service.Account, error) {
	return r.ListByGroup(ctx, groupID)
}

func (u codexAPIHandlerUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.do(r)
}

func TestCodexAPIModelsUpstreamAndCancellationReleaseSlots(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		t.Run(map[bool]string{false: "upstream error", true: "canceled"}[cancelRequest], func(t *testing.T) {
			groupID := int64(1)
			account := service.Account{ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"base_url": "https://codex.example", "api_key": "upstream-key"}}
			repo := &gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{groupID: {account}}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			upstream := codexAPIHandlerUpstream{do: func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "/backend-api/codex/models", r.URL.Path)
				require.Equal(t, "Bearer upstream-key", r.Header.Get("Authorization"))
				if cancelRequest {
					cancel()
					return nil, r.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Etag": {"native-tag"}}, Body: io.NopCloser(strings.NewReader("upstream catalog denied"))}, nil
			}}
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, &config.Config{RunMode: config.RunModeSimple}, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			cache := &helperConcurrencyCacheStub{userSeq: []bool{true}, accountSeq: []bool{true}}
			h := &OpenAIGatewayHandler{gatewayService: gateway, concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 0)}
			writer := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodGet, "/backend-api/codex/models?client_version=client", nil).WithContext(ctx)
			c.Request.Header.Set("Authorization", "Bearer downstream-key")
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &groupID, Group: &service.Group{Platform: service.PlatformOpenAI}})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 1, Concurrency: 1})
			h.CodexAPIDispatch(c)
			require.Equal(t, 1, calls)
			require.Equal(t, 1, cache.userReleaseCalls)
			require.Equal(t, 1, cache.accountReleaseCalls)
			if !cancelRequest {
				require.Equal(t, http.StatusForbidden, writer.Code)
				require.Equal(t, "upstream catalog denied", writer.Body.String())
				require.Equal(t, "native-tag", writer.Header().Get("ETag"))
			}
		})
	}
}

func TestCodexAPIDispatchGroupBoundary(t *testing.T) {
	for _, test := range []struct {
		name      string
		members   []service.Account
		path      string
		status    int
		continued bool
	}{
		{"ordinary", []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey}}, "/v1/chat/completions", http.StatusNoContent, true},
		{"disabled dedicated unsupported", []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: "disabled"}}, "/v1/chat/completions", http.StatusNotFound, false},
		{"disabled dedicated websocket", []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: "disabled"}}, "/responses", http.StatusNotFound, false},
		{"mixed", []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI}, {Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey}}, "/models", http.StatusServiceUnavailable, false},
		{"disabled models", []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: "disabled"}}, "/models", http.StatusServiceUnavailable, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{1: test.members}}
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, &config.Config{RunMode: config.RunModeSimple}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			cache := &helperConcurrencyCacheStub{userSeq: []bool{true}}
			h := &OpenAIGatewayHandler{gatewayService: gateway, concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 0)}
			engine := gin.New()
			groupID := int64(1)
			engine.Use(func(c *gin.Context) {
				c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &groupID, Group: &service.Group{Platform: service.PlatformOpenAI}})
				c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 1, Concurrency: 1})
			}, h.CodexAPIDispatch)
			continued := false
			engine.GET(test.path, func(c *gin.Context) { continued = true; c.Status(http.StatusNoContent) })
			writer := httptest.NewRecorder()
			engine.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, test.path, nil))
			require.Equal(t, test.status, writer.Code)
			require.Equal(t, test.continued, continued)
			require.Equal(t, cache.userAcquireCalls, cache.userReleaseCalls)
		})
	}
}

func TestCodexAPITarget(t *testing.T) {
	for _, test := range []struct{ method, path, originator, target string }{
		{"POST", "/v1/responses", "", "/v1/responses"},
		{"POST", "/responses", "codex_cli_rs", "/v1/responses"},
		{"POST", "/v1/responses", "codex_cli_rs", "/v1/responses"},
		{"POST", "/backend-api/codex/responses", "", "/backend-api/codex/responses"},
		{"POST", "/backend-api/codex/responses/compact", "", "/v1/responses/compact"},
		{"GET", "/v1/models", "", "/v1/models"},
		{"GET", "/models?client_version=1", "", "/v1/models"},
		{"GET", "/v1/models?client_version=1", "codex_cli_rs", "/v1/models"},
		{"GET", "/backend-api/codex/models", "", "/backend-api/codex/models"},
		{"GET", "/responses", "", ""},
		{"POST", "/v1/chat/completions", "", ""},
		{"POST", "/responses/unknown", "", ""},
	} {
		t.Run(test.method+test.path+test.originator, func(t *testing.T) {
			r := httptest.NewRequest(test.method, test.path, nil)
			r.Header.Set("originator", test.originator)
			r.Header.Set("User-Agent", "codex_cli_rs/1.0")
			require.Equal(t, test.target, codexAPITarget(r))
		})
	}
}

func TestRelayCodexAPIResponsePreservesUpstream(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
	}{
		{http.StatusOK, ": upstream comment\n\nevent: novel\ndata: {\"namespace\":\"original\"}\n\n"},
		{http.StatusUnprocessableEntity, "{ \"error\": \"upstream decision\", \"extra\": true }"},
	} {
		writer := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(writer)
		response := &http.Response{StatusCode: test.status, Header: http.Header{
			"Etag": {"upstream-tag"}, "Connection": {"X-Hop"}, "X-Hop": {"remove"},
		}, Body: io.NopCloser(strings.NewReader(test.body))}
		require.NoError(t, relayCodexAPIResponse(c, response))
		require.Equal(t, test.status, writer.Code)
		require.Equal(t, test.body, writer.Body.String())
		require.Equal(t, "upstream-tag", writer.Header().Get("ETag"))
		require.Empty(t, writer.Header().Get("X-Hop"))
	}
}

type codexAPIEndpointCase struct {
	method    string
	path      string
	websocket bool
	target    string
}

func TestCodexAPISubscriptionEndpoints(t *testing.T) {
	for _, test := range []codexAPIEndpointCase{
		{"POST", "/v1/images/generations", false, "/v1/images/generations"},
		{"POST", "/codex/images/edits", false, "/backend-api/codex/images/edits"},
		{"POST", "/v1/files", false, "/v1/files"},
		{"POST", "/v1/audio/transcriptions", false, "/v1/audio/transcriptions"},
		{"POST", "/transcribe", false, "/v1/audio/transcriptions"},
		{"POST", "/backend-api/transcribe", false, "/v1/audio/transcriptions"},
		{"POST", "/v1/alpha/search", false, "/v1/alpha/search"},
		{"POST", "/backend-api/codex/memories/trace_summarize", false, "/backend-api/codex/memories/trace_summarize"},
		{"POST", "/codex/guardian", false, "/backend-api/codex/guardian"},
		{"GET", "/codex/guardian-classifier", true, "/backend-api/codex/guardian-classifier"},
		{"GET", "/v1/responses", true, "/v1/responses"},
		{"GET", "/codex/models", false, "/backend-api/codex/models"},
		{"POST", "/codex/responses/compact", false, "/v1/responses/compact"},
		{"POST", "/v1/realtime/calls", false, "/v1/realtime/calls"},
		{"POST", "/backend-api/codex/live", false, "/backend-api/codex/live"},
		{"GET", "/v1/realtime?call_id=call_example", true, "/v1/realtime"},
		{"GET", "/codex/live/call_example", true, "/backend-api/codex/live/call_example"},
		{"GET", "/v1/realtime", true, ""},
		{"GET", "/v1/live", true, ""},
		{"POST", "/v1/live/sessions", false, ""},
		{"GET", "/v1/live/sessions/session_example/attach", true, ""},
		{"POST", "/platform/files", false, ""},
		{"POST", "/auth/oauth/token", false, ""},
		{"GET", "/backend-api/wham/usage", false, ""},
		{"POST", "/codex/alpha/notes/v2/write_file", false, ""},
		{"GET", "/backend-api/ps/plugins/list", false, ""},
		{"GET", "/v1/files/file_example", false, ""},
		{"DELETE", "/v1/files/file_example", false, ""},
		{"POST", "/v1/images/edits/async", false, ""},
		{"POST", "/v1/realtime/client_secrets", false, ""},
	} {
		t.Run(test.method+test.path, func(t *testing.T) {
			r := httptest.NewRequest(test.method, test.path, nil)
			if test.websocket {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
			}
			require.Equal(t, test.target, codexAPITarget(r))
		})
	}
}

func newCodexAPITimingFixture(t *testing.T, baseURL string, upstream service.HTTPUpstream, configure ...func(*config.Config)) (*gin.Engine, <-chan *service.UsageLog) {
	t.Helper()
	return newCodexAPISlotFixture(t, baseURL, upstream, newCodexAPISlotCache(), 1, configure...)
}

// The account always has a concurrency limit of 1.
func newCodexAPISlotFixture(t *testing.T, baseURL string, upstream service.HTTPUpstream, slots service.ConcurrencyCache, userLimit int, configure ...func(*config.Config)) (*gin.Engine, <-chan *service.UsageLog) {
	t.Helper()
	return newCodexAPIOpsFixture(t, nil, nil, 1, baseURL, upstream, slots, userLimit, configure...)
}

func newCodexAPIOpsFixture(t *testing.T, opsRepo service.OpsRepository, settings service.SettingRepository, accountCount int, baseURL string, upstream service.HTTPUpstream, slots service.ConcurrencyCache, userLimit int, configure ...func(*config.Config)) (*gin.Engine, <-chan *service.UsageLog) {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	for _, apply := range configure {
		apply(cfg)
	}
	account := service.Account{ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"base_url": baseURL, "api_key": "test-key"}}
	group := &service.Group{ID: 1, Platform: service.PlatformOpenAI, RateMultiplier: 1}
	accounts := []service.Account{account}
	for id := account.ID + 1; len(accounts) < accountCount; id++ {
		next := account
		next.ID, next.Priority = id, int(id)
		accounts = append(accounts, next)
	}
	repo := &gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{group.ID: accounts}}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	ops := service.NewOpsService(opsRepo, settings, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := &OpenAIGatewayHandler{cfg: cfg, gatewayService: gateway, billingCacheService: billing, opsService: ops, concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(slots), SSEPingFormatComment, 0)}
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	for _, path := range []string{"/v1/responses", "/codex/responses", "/backend-api/codex/responses", "/v1/responses/compact", "/v1/images/generations", "/backend-api/codex/guardian"} {
		router.Any(path, func(c *gin.Context) {
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 1}})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 1, Concurrency: userLimit})
		}, h.CodexAPIDispatch)
	}
	return router, usage.created
}

func TestCodexAPIRequestBodyLimits(t *testing.T) {
	for _, test := range []struct {
		name       string
		path       string
		size       int
		compressed bool
		status     int
	}{
		{"large public responses", "/v1/responses", (16 << 20) + 1, false, http.StatusUnprocessableEntity},
		{"large native alias", "/codex/responses", (16 << 20) + 1, false, http.StatusUnprocessableEntity},
		{"large native responses", "/backend-api/codex/responses", (16 << 20) + 1, false, http.StatusUnprocessableEntity},
		{"exact wire ceiling", "/v1/responses", 64 << 20, false, http.StatusUnprocessableEntity},
		{"exceeds wire ceiling", "/v1/responses", (64 << 20) + 1, false, http.StatusRequestEntityTooLarge},
		{"exact decoded ceiling", "/backend-api/codex/responses", 64 << 20, true, http.StatusUnprocessableEntity},
		{"exceeds decoded ceiling", "/backend-api/codex/responses", (64 << 20) + 1, true, http.StatusRequestEntityTooLarge},
		{"compact keeps wire ceiling", "/v1/responses/compact", (16 << 20) + 1, false, http.StatusRequestEntityTooLarge},
		{"compact keeps decoded ceiling", "/v1/responses/compact", (16 << 20) + 1, true, http.StatusRequestEntityTooLarge},
		{"images keep wire ceiling", "/v1/images/generations", (16 << 20) + 1, false, http.StatusRequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := bytes.Repeat([]byte{'x'}, test.size)
			copy(body, `{"model":"gpt-5.1","input":"`)
			copy(body[len(body)-2:], `"}`)
			encoding := ""
			if test.compressed {
				encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
				require.NoError(t, err)
				body = encoder.EncodeAll(body, nil)
				require.NoError(t, encoder.Close())
				encoding = "zstd"
			}
			calls := 0
			upstream := codexAPIHandlerUpstream{do: func(request *http.Request) (*http.Response, error) {
				calls++
				forwarded, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				require.True(t, bytes.Equal(body, forwarded), "forwarding must preserve the original wire bytes")
				require.Equal(t, encoding, request.Header.Get("Content-Encoding"))
				return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("fixture upstream"))}, nil
			}}
			router, _ := newCodexAPITimingFixture(t, "https://codex.example", upstream)
			request := httptest.NewRequest(http.MethodPost, test.path, bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Content-Encoding", encoding)
			writer := httptest.NewRecorder()
			router.ServeHTTP(writer, request)
			require.Equal(t, test.status, writer.Code, writer.Body.String())
			if test.status == http.StatusUnprocessableEntity {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
		})
	}
}

func TestCodexAPIRequestBodyInspectionFailures(t *testing.T) {
	jsonBody := func(size int) []byte {
		body := bytes.Repeat([]byte{'x'}, size)
		copy(body, `{"model":"gpt-5.1","input":"`)
		copy(body[len(body)-2:], `"}`)
		return body
	}
	zstdBody := func(body []byte) []byte {
		encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		require.NoError(t, err)
		defer func() { require.NoError(t, encoder.Close()) }()
		return encoder.EncodeAll(body, nil)
	}
	for _, test := range []struct {
		name       string
		path       string
		body       []byte
		encoding   string
		budget     int64
		status     int
		retryAfter string
		message    string
		cause      string
	}{
		{"exhausted buffering budget is retryable", "/backend-api/codex/responses", jsonBody(64 << 10), "", 16 << 10, http.StatusServiceUnavailable, "1", "Request body buffering capacity is exhausted; retry later", "memory_budget"},
		{"decoded body over the limit", "/v1/responses/compact", zstdBody(jsonBody((16 << 20) + 1)), "zstd", 0, http.StatusRequestEntityTooLarge, "", "Decoded request body exceeds the size limit", "decoded_too_large"},
		{"undecodable body", "/backend-api/codex/responses", []byte("not zstd"), "zstd", 0, http.StatusBadRequest, "", "Unable to inspect request body", "decode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
				t.Fatal("a rejected body must not reach the upstream")
				return nil, nil
			}}
			router, _ := newCodexAPITimingFixture(t, "https://codex.example", upstream)
			core, logs := observer.New(zap.WarnLevel)
			ctx := logger.IntoContext(context.Background(), zap.New(core))
			ctx, release := pkghttputil.WithRequestBodyMemoryBudget(ctx, pkghttputil.NewBodyMemoryBudget(test.budget))
			defer release()
			request := httptest.NewRequest(http.MethodPost, test.path, bytes.NewReader(test.body)).WithContext(ctx)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Content-Encoding", test.encoding)
			writer := httptest.NewRecorder()
			router.ServeHTTP(writer, request)

			require.Equal(t, test.status, writer.Code, writer.Body.String())
			require.Equal(t, test.retryAfter, writer.Header().Get("Retry-After"))
			require.Contains(t, writer.Body.String(), test.message)
			entries := logs.FilterMessage("codex_api.request_body_rejected").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			require.Equal(t, test.cause, fields["cause"])
			require.Equal(t, int64(len(test.body)), fields["wire_bytes"])
			require.Equal(t, service.CodexAPIRequestBodyLimit(test.path), fields["limit_bytes"])
		})
	}
}

func TestCodexAPIStreamingUsageRecordsFirstToken(t *testing.T) {
	chunks := []string{
		": heartbeat\n\n",
		"data: {\"type\":\"response.created\"}\n\n",
		"event: response.output_text.delta\ndata: {\"delta\":",
		"\"hello\"}\n\n",
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\" again\"}\n\n",
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n",
	}
	upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
		time.Sleep(50 * time.Millisecond)
		reader, writer := io.Pipe()
		go func() {
			defer func() { _ = writer.Close() }()
			for _, chunk := range chunks {
				time.Sleep(100 * time.Millisecond)
				if _, err := io.WriteString(writer, chunk); err != nil {
					return
				}
			}
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	}}
	router, logs := newCodexAPITimingFixture(t, "https://codex.example", upstream)
	synctest.Test(t, func(t *testing.T) {
		writer := httptest.NewRecorder()
		router.ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","stream":true}`)))
		require.Equal(t, http.StatusOK, writer.Code)
		require.Equal(t, strings.Join(chunks, ""), writer.Body.String())
		select {
		case log := <-logs:
			require.NotNil(t, log.FirstTokenMs)
			require.Equal(t, 450, *log.FirstTokenMs)
			require.EqualValues(t, 650, *log.DurationMs)
			require.Equal(t, 12, log.InputTokens)
			require.Equal(t, 3, log.OutputTokens)
		default:
			t.Fatal("stream usage was not recorded")
		}
	})
}

func TestCodexAPIWebSocketUsageRecordsPerTurnTiming(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for turn := range 3 {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			id := fmt.Sprintf("resp_%d", turn)
			frames := []string{fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id)}
			if turn < 2 {
				frames = append(frames, `{"type":"response.output_text.delta","item_id":"msg_1","delta":"hello"}`)
			}
			frames = append(frames, fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"model":"gpt-5.1","usage":{"input_tokens":12,"output_tokens":3}}}`, id))
			for _, frame := range frames {
				time.Sleep(40 * time.Millisecond)
				if err := conn.Write(r.Context(), coderws.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
		_ = conn.Close(coderws.StatusNormalClosure, "complete")
	}))
	defer upstream.Close()
	router, logs := newCodexAPITimingFixture(t, upstream.URL, nil)
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer func() { _ = client.CloseNow() }()
	for turn := range 3 {
		time.Sleep(250 * time.Millisecond)
		start := time.Now()
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1","input":[]}`)))
		frameCount := 3
		if turn == 2 {
			frameCount = 2
		}
		for range frameCount {
			kind, _, err := client.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, coderws.MessageText, kind)
		}
		elapsed := time.Since(start).Milliseconds()
		select {
		case log := <-logs:
			require.NotNil(t, log.DurationMs)
			require.LessOrEqual(t, int64(*log.DurationMs), elapsed, "turn duration includes connection idle time")
			if turn < 2 {
				require.NotNil(t, log.FirstTokenMs)
				require.GreaterOrEqual(t, *log.FirstTokenMs, 80)
				require.Less(t, *log.FirstTokenMs, *log.DurationMs)
			} else {
				require.Nil(t, log.FirstTokenMs, "metadata-only turn must not inherit the preceding token time")
			}
			require.Equal(t, 12, log.InputTokens)
			require.Equal(t, 3, log.OutputTokens)
			// Billing is deduplicated by this id, so every turn needs its own.
			require.Equal(t, fmt.Sprintf("resp_%d", turn), log.RequestID)
		case <-ctx.Done():
			t.Fatal("WebSocket usage was not recorded")
		}
	}
}

const codexAPIUsageLimitBody = `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"team"}}`

type codexAPIReply struct {
	status int
	header http.Header
	body   string
	err    error
}

type codexAPIFailoverBody struct {
	io.Reader
	onClose func()
}

func (b codexAPIFailoverBody) Close() error {
	b.onClose()
	return nil
}

type codexAPIBoundResourceCache struct {
	service.GatewayCache
	accountID int64
}

func (c codexAPIBoundResourceCache) SetSessionAccountID(context.Context, int64, string, int64, time.Duration) error {
	return nil
}

func (c codexAPIBoundResourceCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return c.accountID, nil
}

// codexAPIFailoverFixture is a group of Codex API accounts whose upstream
// replies are scripted per account. events lists, in order, what happened to
// each account's place, request and response body.
type codexAPIFailoverFixture struct {
	helperConcurrencyCacheStub
	events    []string
	full      map[int64]bool
	freeAt    map[int64]time.Time // when a full account gets room again
	queueFull bool
	waiting   int
	broken    map[int64]bool
	replies   map[int64]codexAPIReply
	sent      [][]byte
	queued    []int64
	onSend    func(accountID int64)
	onClose   func(accountID int64)
	accounts  []service.Account
	usage     chan *service.UsageLog
	resources service.GatewayCache
	answers   *codexAPIAnswerStore
	settings  service.SettingRepository
	// backup holds the bodies that reached ordinary routing.
	backup   [][]byte
	onBackup func(*gin.Context)
}

func newCodexAPIFailoverFixture(accountIDs ...int64) *codexAPIFailoverFixture {
	f := &codexAPIFailoverFixture{
		helperConcurrencyCacheStub: helperConcurrencyCacheStub{userSeq: []bool{true}},
		full:                       map[int64]bool{},
		freeAt:                     map[int64]time.Time{},
		broken:                     map[int64]bool{},
		replies:                    map[int64]codexAPIReply{},
		usage:                      make(chan *service.UsageLog, 4),
		answers:                    &codexAPIAnswerStore{},
	}
	for _, id := range accountIDs {
		f.accounts = append(f.accounts, service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeCodexAPI, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: int(id), Credentials: map[string]any{"base_url": "https://codex.example", "api_key": "test-key"}})
	}
	return f
}

func (f *codexAPIFailoverFixture) record(event string, accountID int64) {
	f.events = append(f.events, fmt.Sprintf("%s %d", event, accountID))
}

func (f *codexAPIFailoverFixture) AcquireAccountSlot(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
	if f.broken[accountID] {
		return false, errors.New("slot store unavailable")
	}
	if freeAt, ok := f.freeAt[accountID]; ok && time.Now().Before(freeAt) {
		return false, nil
	}
	if f.full[accountID] {
		if f.waiting == 0 {
			f.record("full", accountID)
		}
		return false, nil
	}
	f.record("acquire", accountID)
	return true, nil
}

func (f *codexAPIFailoverFixture) IncrementAccountWaitCount(_ context.Context, accountID int64, _ int) (bool, error) {
	if f.queueFull {
		return false, nil
	}
	f.waiting++
	f.record("queue", accountID)
	return true, nil
}

func (f *codexAPIFailoverFixture) DecrementAccountWaitCount(_ context.Context, accountID int64) error {
	f.waiting--
	f.record("leave", accountID)
	return nil
}

func (f *codexAPIFailoverFixture) ReleaseAccountSlot(_ context.Context, accountID int64, _ string) error {
	f.record("release", accountID)
	return nil
}

type codexAPIFailoverUpstream struct {
	service.HTTPUpstream
	f *codexAPIFailoverFixture
}

func (u codexAPIFailoverUpstream) Do(r *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	f := u.f
	f.record("send", accountID)
	f.queued = append(f.queued, OpsErrorLogQueueLength())
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		f.sent = append(f.sent, body)
	}
	if f.onSend != nil {
		f.onSend(accountID)
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	reply, ok := f.replies[accountID]
	if !ok {
		return nil, fmt.Errorf("account %d must not be used", accountID)
	}
	if reply.err != nil {
		return nil, reply.err
	}
	return &http.Response{StatusCode: reply.status, Header: reply.header.Clone(), Body: codexAPIFailoverBody{Reader: strings.NewReader(reply.body), onClose: func() {
		f.record("close", accountID)
		if f.onClose != nil {
			f.onClose(accountID)
		}
	}}}, nil
}

// serve runs one request through the error logger and the gateway handler and
// returns the response with the error rows that were queued.
func (f *codexAPIFailoverFixture) serve(t *testing.T, request *http.Request) (*httptest.ResponseRecorder, []*service.OpsInsertErrorLogInput) {
	t.Helper()
	return f.serveOn(t, f.router(t), request)
}

// router is built outside a synctest bubble, since the gateway starts
// goroutines that never end.
func (f *codexAPIFailoverFixture) router(t *testing.T) *gin.Engine {
	t.Helper()
	setupOpsErrorLogTestQueue(t, 8)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 30 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	group := &service.Group{ID: 7, Platform: service.PlatformOpenAI, RateMultiplier: 1}
	repo := &gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{group.ID: f.accounts}}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, &openAIWSUsageHandlerUsageLogRepoStub{created: f.usage}, nil, nil, nil, nil, f.resources, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, codexAPIFailoverUpstream{f: f}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	ops := service.NewOpsService(f.answers, f.settings, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := &OpenAIGatewayHandler{cfg: cfg, gatewayService: gateway, billingCacheService: billing, opsService: ops, concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(f), SSEPingFormatComment, 0)}
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	for _, path := range []string{"/v1/responses", "/v1/alpha/search"} {
		router.Any(path, func(c *gin.Context) {
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 1}})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 1, Concurrency: 1})
		}, h.CodexAPIDispatch, func(c *gin.Context) {
			body, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			f.backup = append(f.backup, body)
			if f.onBackup != nil {
				f.onBackup(c)
			}
			c.Status(http.StatusAccepted)
		})
	}
	return router
}

func (f *codexAPIFailoverFixture) serveOn(t *testing.T, router *gin.Engine, request *http.Request) (*httptest.ResponseRecorder, []*service.OpsInsertErrorLogInput) {
	t.Helper()
	writer := httptest.NewRecorder()
	router.ServeHTTP(writer, request)

	var rows []*service.OpsInsertErrorLogInput
	for len(opsErrorLogQueue) > 0 {
		rows = append(rows, (<-opsErrorLogQueue).entry)
	}
	require.Equal(t, 1, f.userReleaseCalls, "the user's place is released once")
	return writer, rows
}

func newCodexAPIResponsesRequest(body string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func gzipCodexAPIBody(t *testing.T, body string) string {
	t.Helper()
	var wire bytes.Buffer
	encoder := gzip.NewWriter(&wire)
	_, err := encoder.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, encoder.Close())
	return wire.String()
}

func TestCodexAPIAllowanceErrorFailsOverToNextUsableAccount(t *testing.T) {
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n"
	for _, test := range []struct {
		name     string
		encoding string
		refusal  string
	}{
		{"error type", "", codexAPIUsageLimitBody},
		{"error code", "", `{"error":{"type":"invalid_request_error","code":"insufficient_quota","message":"No quota"}}`},
		{"compressed error", "gzip", codexAPIUsageLimitBody},
		{"sign-in allowance", "", `{"error":{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded","message":"Limit reached"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2, 3, 4, 5)
			f.accounts[1].Schedulable = false
			f.accounts[2].Extra = map[string]any{"quota_limit": 1.0, "quota_used": 1.0}
			f.full[4] = true
			refusal := test.refusal
			header := http.Header{"X-First-Account": {"1"}}
			if test.encoding != "" {
				refusal = gzipCodexAPIBody(t, refusal)
				header.Set("Content-Encoding", test.encoding)
			}
			f.replies[1] = codexAPIReply{status: http.StatusTooManyRequests, header: header, body: refusal}
			f.replies[5] = codexAPIReply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: completed}
			wire := gzipCodexAPIBody(t, `{"model":"gpt-5.1","stream":true,"input":"hello"}`)
			request := newCodexAPIResponsesRequest(wire)
			request.Header.Set("Content-Encoding", "gzip")

			writer, rows := f.serve(t, request)

			require.Equal(t, http.StatusOK, writer.Code)
			require.Equal(t, completed, writer.Body.String())
			require.Empty(t, writer.Header().Get("X-First-Account"))
			require.Empty(t, writer.Header().Get("Content-Encoding"))
			require.Equal(t, [][]byte{[]byte(wire), []byte(wire)}, f.sent)
			require.Equal(t, []string{
				"acquire 1", "send 1", "close 1", "release 1",
				"full 4",
				"acquire 5", "send 5", "close 5", "release 5",
			}, f.events)

			require.Len(t, f.usage, 1)
			usage := <-f.usage
			require.EqualValues(t, 5, usage.AccountID)
			require.Equal(t, 12, usage.InputTokens)

			require.Equal(t, []int64{0, 1}, f.queued, "the error row must be queued before the second attempt")
			require.Len(t, rows, 1)
			require.EqualValues(t, 1, *rows[0].AccountID)
			require.EqualValues(t, 7, *rows[0].GroupID)
			require.Equal(t, http.StatusOK, rows[0].StatusCode)
			require.Equal(t, http.StatusTooManyRequests, *rows[0].UpstreamStatusCode)
			require.JSONEq(t, test.refusal, rows[0].ErrorBody)
		})
	}
}

func TestCodexAPIIneligibleAccountFailsOverToNextAccount(t *testing.T) {
	f := newCodexAPIFailoverFixture(1, 2)
	f.replies[1] = codexAPIReply{status: http.StatusForbidden, body: `{"error":{"code":"subscription_sharing_user_not_eligible","message":"The ChatGPT user is not eligible for subscription sharing.","type":"invalid_request_error"}}`}
	f.replies[2] = codexAPIQueueReply()

	writer, rows := f.serve(t, newCodexAPIResponsesRequest(codexAPIQueueStream))

	require.Equal(t, http.StatusOK, writer.Code)
	require.Equal(t, codexAPIQueueCompleted, writer.Body.String())
	require.Equal(t, []string{"acquire 1", "send 1", "close 1", "release 1", "acquire 2", "send 2", "close 2", "release 2"}, f.events)
	require.Len(t, rows, 1)
	require.EqualValues(t, 1, *rows[0].AccountID)
	require.Equal(t, http.StatusForbidden, *rows[0].UpstreamStatusCode)
}

func TestCodexAPIAllowanceErrorWithoutServingAccount(t *testing.T) {
	first := codexAPIReply{status: http.StatusTooManyRequests, header: http.Header{"Content-Type": {"application/json"}, "X-Codex-Primary-Used-Percent": {"100"}}, body: codexAPIUsageLimitBody}
	second := codexAPIReply{status: http.StatusTooManyRequests, header: http.Header{"X-Second": {"1"}}, body: `{"error":{"type":"usage_not_included"}}`}
	for _, test := range []struct {
		name      string
		configure func(*codexAPIFailoverFixture)
		want      codexAPIReply
		events    []string
		failovers int
	}{
		{"every account refuses", func(f *codexAPIFailoverFixture) {
			f.replies[2], f.replies[3] = second, second
		}, first, []string{"acquire 2", "send 2", "close 2", "release 2", "acquire 3", "send 3", "close 3", "release 3"}, 2},
		{"remaining accounts stay full", func(f *codexAPIFailoverFixture) {
			f.full[2], f.full[3] = true, true
		}, codexAPIReply{status: http.StatusServiceUnavailable, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}, body: `{"error":{"message":"No available Codex API account","type":"api_error"}}`}, []string{"full 2", "full 3", "queue 2", "leave 2"}, 1},
		{"place lookup fails", func(f *codexAPIFailoverFixture) {
			f.broken[2] = true
		}, codexAPIReply{status: http.StatusServiceUnavailable, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}, body: `{"error":{"message":"Account concurrency unavailable","type":"api_error"}}`}, nil, 1},
		{"next account answers another error", func(f *codexAPIFailoverFixture) {
			f.replies[2] = codexAPIReply{status: http.StatusBadRequest, body: `{"error":{"type":"invalid_request_error"}}`}
		}, codexAPIReply{status: http.StatusBadRequest, body: `{"error":{"type":"invalid_request_error"}}`}, []string{"acquire 2", "send 2", "close 2", "release 2"}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2, 3)
			f.replies[1] = first
			test.configure(f)
			router := f.router(t)
			synctest.Test(t, func(t *testing.T) {
				writer, rows := f.serveOn(t, router, newCodexAPIResponsesRequest(`{"model":"gpt-5.1"}`))

				require.Equal(t, test.want.status, writer.Code)
				require.Equal(t, test.want.body, writer.Body.String())
				for _, name := range []string{"Content-Type", "X-Codex-Primary-Used-Percent", "X-Second"} {
					require.Equal(t, test.want.header.Get(name), writer.Header().Get(name), name)
				}
				require.Equal(t, append([]string{"acquire 1", "send 1", "close 1", "release 1"}, test.events...), f.events)
				require.Empty(t, f.usage)
				require.Len(t, rows, test.failovers+1, "one row per failover and one for the error the client received")
				require.Equal(t, test.want.status, rows[len(rows)-1].StatusCode)
				if test.want.status == http.StatusServiceUnavailable {
					require.Nil(t, rows[1].AccountID, "the account that refused is not the busy one")
				}
			})
		})
	}
}

func TestCodexAPIOtherOutcomesStayOnFirstAccount(t *testing.T) {
	long := `{"error":{"type":"usage_limit_reached","message":"` + strings.Repeat("x", codexAPIErrorBodyLimit) + `"}}`
	for _, test := range []struct {
		name  string
		body  string
		bound bool
		reply codexAPIReply
	}{
		{name: "ordinary rate limit", reply: codexAPIReply{status: http.StatusTooManyRequests, body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"not usage_limit_reached"}}`}},
		{name: "429 too long to classify", reply: codexAPIReply{status: http.StatusTooManyRequests, body: long}},
		{name: "payment required for another reason", reply: codexAPIReply{status: http.StatusPaymentRequired, body: `{"detail":{"code":"other"}}`}},
		{name: "forbidden for another reason", reply: codexAPIReply{status: http.StatusForbidden, body: `{"error":{"type":"invalid_request_error","code":"other","message":"Forbidden"}}`}},
		{name: "server error", reply: codexAPIReply{status: http.StatusServiceUnavailable, body: codexAPIUsageLimitBody}},
		{name: "transport error", reply: codexAPIReply{err: errors.New("connection reset")}},
		{name: "allowance error inside a stream", reply: codexAPIReply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\"}}}\n\n"}},
		{name: "request bound to the account", body: `{"model":"gpt-5.1","previous_response_id":"resp_1"}`, bound: true, reply: codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2)
			f.replies[1] = test.reply
			if test.bound {
				f.resources = codexAPIBoundResourceCache{accountID: 1}
			}
			body := test.body
			if body == "" {
				body = `{"model":"gpt-5.1"}`
			}

			writer, rows := f.serve(t, newCodexAPIResponsesRequest(body))

			if test.reply.err != nil {
				require.Equal(t, http.StatusBadGateway, writer.Code)
				require.Equal(t, []string{"acquire 1", "send 1", "release 1"}, f.events)
			} else {
				require.Equal(t, test.reply.status, writer.Code)
				require.Equal(t, test.reply.body, writer.Body.String())
				require.Equal(t, []string{"acquire 1", "send 1", "close 1", "release 1"}, f.events)
			}
			require.Len(t, rows, 1, "only the error the client received is recorded")
		})
	}
}

func TestCodexAPIFailoverStopsWhenClientLeaves(t *testing.T) {
	for _, test := range []struct {
		name      string
		configure func(*codexAPIFailoverFixture, context.CancelFunc)
		events    []string
	}{
		{"after the refusal", func(f *codexAPIFailoverFixture, cancel context.CancelFunc) {
			f.onClose = func(int64) { cancel() }
		}, []string{"acquire 1", "send 1", "close 1", "release 1"}},
		{"during the second attempt", func(f *codexAPIFailoverFixture, cancel context.CancelFunc) {
			f.onSend = func(accountID int64) {
				if accountID == 2 {
					cancel()
				}
			}
		}, []string{"acquire 1", "send 1", "close 1", "release 1", "acquire 2", "send 2", "release 2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newCodexAPIFailoverFixture(1, 2)
			f.replies[1] = codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}
			test.configure(f, cancel)

			f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1"}`).WithContext(ctx))

			require.Equal(t, test.events, f.events)
			require.Empty(t, f.usage)
		})
	}
}

func TestCodexAPITiedAccountsShareSessions(t *testing.T) {
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n"
	for _, test := range []struct {
		name    string
		path    string
		session string
		account int64
	}{
		{"conversation", "/v1/responses", "session-2", 2},
		{"another conversation", "/v1/responses", "session-1", 1},
		{"other endpoint", "/v1/alpha/search", "session-2", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2)
			f.accounts[0].Priority, f.accounts[1].Priority = 1, 1
			f.replies[test.account] = codexAPIReply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: completed}

			request := newCodexAPIResponsesRequest(`{"model":"gpt-5.1","prompt_cache_key":"` + test.session + `"}`)
			request.URL.Path = test.path
			f.serve(t, request)

			require.NotEmpty(t, f.events)
			require.Equal(t, fmt.Sprintf("acquire %d", test.account), f.events[0])
		})
	}
}

var codexAPIBackupAccount = service.Account{ID: 9, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true}

func TestCodexAPIBackupTakesOverWhenNoAccountCanServe(t *testing.T) {
	refusal := codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}
	completed := codexAPIReply{status: http.StatusOK, body: "{}"}
	for _, test := range []struct {
		name      string
		configure func(*codexAPIFailoverFixture)
		takesOver bool
		recorded  []int64
	}{
		{"both used up", func(f *codexAPIFailoverFixture) { f.replies[1], f.replies[2] = refusal, refusal }, true, []int64{1, 2}},
		{"queue is full", func(f *codexAPIFailoverFixture) { f.full[1], f.full[2], f.queueFull = true, true, true }, true, nil},
		{"both off", func(f *codexAPIFailoverFixture) { f.accounts[0].Schedulable, f.accounts[1].Schedulable = false, false }, true, nil},
		{"logins rejected", func(f *codexAPIFailoverFixture) {
			f.replies[1] = codexAPIReply{status: http.StatusUnauthorized, body: "denied"}
			f.replies[2] = codexAPIReply{status: http.StatusPaymentRequired, body: `{"detail":{"code":"deactivated_workspace"}}`}
		}, true, []int64{1, 2}},
		{"gateways unreachable", func(f *codexAPIFailoverFixture) {
			down := codexAPIReply{err: &net.OpError{Op: "dial", Err: errors.New("no such host")}}
			f.replies[1], f.replies[2] = down, down
		}, true, nil},
		{"one account can serve", func(f *codexAPIFailoverFixture) { f.replies[1], f.replies[2] = refusal, completed }, false, []int64{1}},
		{"backup off", func(f *codexAPIFailoverFixture) {
			f.full[1], f.full[2], f.queueFull = true, true, true
			f.accounts[2].Schedulable = false
		}, false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2)
			f.accounts = append(f.accounts, codexAPIBackupAccount)
			test.configure(f)
			const body = `{"model":"gpt-5.1","input":"hello"}`

			writer, rows := f.serve(t, newCodexAPIResponsesRequest(body))

			if test.takesOver {
				require.Equal(t, http.StatusAccepted, writer.Code)
				require.Equal(t, [][]byte{[]byte(body)}, f.backup)
			} else {
				require.Empty(t, f.backup)
			}
			var recorded []int64
			for _, row := range rows {
				if row.StatusCode == http.StatusOK {
					recorded = append(recorded, *row.AccountID)
				}
			}
			require.Equal(t, test.recorded, recorded)
		})
	}
}

func TestCodexAPIBusyAccountsAreWaitedForBeforeTheBackup(t *testing.T) {
	for _, freed := range []bool{true, false} {
		f := newCodexAPIFailoverFixture(1)
		f.accounts = append(f.accounts, codexAPIBackupAccount)
		f.replies[1] = codexAPIReply{status: http.StatusOK, body: "{}"}
		router := f.router(t)
		synctest.Test(t, func(t *testing.T) {
			wait := time.Minute
			if freed {
				wait = 5 * time.Second
			}
			f.freeAt[1] = time.Now().Add(wait)
			writer, _ := f.serveOn(t, router, newCodexAPIResponsesRequest(`{"model":"gpt-5.1"}`))

			if freed {
				require.Equal(t, http.StatusOK, writer.Code)
				require.Empty(t, f.backup)
			} else {
				require.Equal(t, http.StatusAccepted, writer.Code)
				require.Len(t, f.backup, 1)
			}
		})
	}
}

func TestCodexAPIBackupDoesNotTakeABoundRequest(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	f.accounts = append(f.accounts, codexAPIBackupAccount)
	f.resources = codexAPIBoundResourceCache{accountID: 1}
	f.full[1], f.queueFull = true, true

	writer, _ := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","previous_response_id":"resp_1"}`))

	require.Equal(t, http.StatusServiceUnavailable, writer.Code)
	require.Empty(t, f.backup)
}

func TestCodexAPIBackupRoute(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/responses/compact", "/backend-api/codex/responses", "/v1/alpha/search", "/images/edits"} {
		require.True(t, codexAPIBackupRoute(path), path)
	}
	for _, path := range []string{"/codex/responses", "/v1/files", "/backend-api/codex/images/edits", "/backend-api/codex/memories/trace_summarize", "/v1/realtime/calls"} {
		require.False(t, codexAPIBackupRoute(path), path)
	}
}

func TestCodexAPIWebSocketRefusedHandshakeReachesBackup(t *testing.T) {
	var handshakes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handshakes.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(codexAPIUsageLimitBody))
	}))
	defer upstream.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, baseURL := range []string{upstream.URL, closed.URL} {
		f := newCodexAPIFailoverFixture(1)
		f.accounts[0].Credentials["base_url"] = baseURL
		f.accounts = append(f.accounts, codexAPIBackupAccount)
		request := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", "websocket")

		writer, _ := f.serve(t, request)

		require.Equal(t, http.StatusAccepted, writer.Code, baseURL)
		require.Equal(t, []string{"acquire 1", "release 1"}, f.events)
	}
	require.EqualValues(t, 1, handshakes.Load())
}

func TestCodexAPIBackupIsNotChargedTwiceForTheBody(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	f.accounts = append(f.accounts, codexAPIBackupAccount)
	f.accounts[0].Schedulable = false
	const body = `{"model":"gpt-5.1"}`
	request := newCodexAPIResponsesRequest(body)
	ctx, release := pkghttputil.WithRequestBodyMemoryBudget(request.Context(), pkghttputil.NewBodyMemoryBudget(int64(len(body))))
	defer release()
	var backupErr error
	router := f.router(t)
	f.onBackup = func(c *gin.Context) {
		backupErr = pkghttputil.ReserveRequestBodyMemory(c.Request.Context(), int64(len(body)))
	}

	writer, _ := f.serveOn(t, router, request.WithContext(ctx))

	require.Equal(t, http.StatusAccepted, writer.Code)
	require.NoError(t, backupErr, "the whole budget is free for ordinary routing")
}

func TestCodexAPIRefusedByEveryAccountRelaysTheEarliestReset(t *testing.T) {
	refused := func(body string) codexAPIReply {
		return codexAPIReply{status: http.StatusTooManyRequests, body: body}
	}
	const unsupported = `{"error":{"type":"insufficient_quota","message":"not on this account"}}`
	const later = `{"error":{"type":"usage_limit_reached","resets_in_seconds":7200}}`
	const sooner = `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`
	f := newCodexAPIFailoverFixture(1, 2, 3, 4)
	f.replies[1], f.replies[2], f.replies[3], f.replies[4] = refused(unsupported), refused(later), refused(sooner), refused(unsupported)

	writer, _ := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1"}`))

	require.Equal(t, http.StatusTooManyRequests, writer.Code)
	require.Equal(t, sooner, writer.Body.String())
}
