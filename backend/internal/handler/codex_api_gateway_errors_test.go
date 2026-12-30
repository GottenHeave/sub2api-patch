package handler

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

const codexAPIRefusalBody = `{"error":{"type":"invalid_request_error","code":"subscription_sharing_unsupported_capability","message":"Unsupported input","param":"input"}}`

func requireCodexAPIUpstreamRow(t *testing.T, row *service.OpsInsertErrorLogInput, accountID int64) {
	t.Helper()
	require.NotNil(t, row.AccountID)
	require.Equal(t, accountID, *row.AccountID)
	require.Equal(t, "upstream", row.ErrorPhase)
	require.Equal(t, "provider", row.ErrorOwner)
	require.Equal(t, "upstream_http", row.ErrorSource)
	require.False(t, row.IsBusinessLimited)
}

func codexAPIUpstreamDetail(row *service.OpsInsertErrorLogInput) string {
	var all strings.Builder
	for _, value := range []*string{row.UpstreamErrorDetail, row.UpstreamErrorsJSON} {
		if value != nil {
			_, _ = all.WriteString(*value)
		}
	}
	return all.String()
}

func TestCodexAPIUpstreamHTTPErrorsAreAttributed(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		encoding string
		body     string
	}{
		{"refused request", http.StatusBadRequest, "", codexAPIRefusalBody},
		{"compressed", http.StatusBadRequest, "gzip", codexAPIRefusalBody},
		{"gateway rate limit", http.StatusTooManyRequests, "", `{"error":{"code":"route_rate_limit_exceeded","message":"Unsupported input"}}`},
		{"server error", http.StatusBadGateway, "", `{"error":{"message":"Unsupported input"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1)
			body, header := test.body, http.Header{"Content-Type": {"application/json"}}
			if test.encoding != "" {
				body = gzipCodexAPIBody(t, body)
				header.Set("Content-Encoding", test.encoding)
			}
			f.replies[1] = codexAPIReply{status: test.status, header: header, body: body}

			writer, rows := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","input":"hello"}`))

			require.Equal(t, test.status, writer.Code)
			require.Equal(t, body, writer.Body.String())
			require.Len(t, rows, 1)
			requireCodexAPIUpstreamRow(t, rows[0], 1)
			require.Equal(t, test.status, rows[0].StatusCode)
			require.Equal(t, test.status, *rows[0].UpstreamStatusCode)
			require.Equal(t, "Unsupported input", *rows[0].UpstreamErrorMessage)
			require.Contains(t, codexAPIUpstreamDetail(rows[0]), "Unsupported input")
		})
	}
}

func TestCodexAPIUnreachableUpstreamIsAttributed(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	f.replies[1] = codexAPIReply{err: errors.New("dial tcp: connection refused")}

	writer, rows := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","input":"hello"}`))

	require.Equal(t, http.StatusBadGateway, writer.Code)
	require.Len(t, rows, 1)
	requireCodexAPIUpstreamRow(t, rows[0], 1)
	require.Nil(t, rows[0].UpstreamStatusCode)
	require.Contains(t, *rows[0].UpstreamErrorMessage, "connection refused")
}

func TestCodexAPIRelayedRefusalNamesItsAccount(t *testing.T) {
	f := newCodexAPIFailoverFixture(1, 2)
	f.replies[1] = codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}
	f.replies[2] = codexAPIReply{status: http.StatusTooManyRequests, body: `{"error":{"type":"usage_not_included"}}`}

	writer, rows := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","input":"hello"}`))

	require.Equal(t, codexAPIUsageLimitBody, writer.Body.String())
	require.Len(t, rows, 2)
	require.Equal(t, http.StatusOK, rows[0].StatusCode)
	requireCodexAPIUpstreamRow(t, rows[1], 1)
	require.Equal(t, http.StatusTooManyRequests, rows[1].StatusCode)
}

func TestCodexAPIStreamFailuresAreRecordedOnce(t *testing.T) {
	// Longer than what the error logger keeps of one event.
	padding := strings.Repeat("x", 64<<10)
	failed := `{"type":"response.failed","response":{"instructions":"` + padding + `","error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request blocked."}}}`
	bare := `{"error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request blocked."}}`
	for _, test := range []struct{ name, stream string }{
		{"response.failed", "event: response.failed\ndata: " + failed + "\n\n"},
		{"error then response.failed", "event: error\ndata: " + bare + "\n\nevent: response.failed\ndata: " + failed + "\n\n"},
		{"error named only on the event line", "event: error\ndata: " + bare + "\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1)
			f.replies[1] = codexAPIReply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: test.stream}

			writer, rows := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","stream":true,"input":"hello"}`))

			require.Equal(t, http.StatusOK, writer.Code)
			require.Equal(t, test.stream, writer.Body.String())
			require.Empty(t, f.usage)
			require.Len(t, rows, 1)
			requireCodexAPIUpstreamRow(t, rows[0], 1)
			require.Equal(t, http.StatusForbidden, rows[0].StatusCode)
			require.Equal(t, "Request blocked.", rows[0].ErrorMessage)
			require.Equal(t, "Request blocked.", *rows[0].UpstreamErrorMessage)
			require.Contains(t, rows[0].ErrorBody, "cyber_policy")
			require.NotContains(t, rows[0].ErrorBody, "xxxx")
		})
	}
}

func TestCodexAPIOwnRefusalsStayUnattributed(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	f.accounts[0].Schedulable = false

	writer, rows := f.serve(t, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","input":"hello"}`))

	require.Equal(t, http.StatusServiceUnavailable, writer.Code)
	require.Len(t, rows, 1)
	require.Nil(t, rows[0].AccountID)
	require.Equal(t, "platform", rows[0].ErrorOwner)
	require.Nil(t, rows[0].UpstreamStatusCode)
}

func nextCodexAPIOpsRow(t *testing.T) *service.OpsInsertErrorLogInput {
	t.Helper()
	select {
	case job := <-opsErrorLogQueue:
		return job.entry
	case <-time.After(3 * time.Second):
		t.Fatal("no error row was queued")
		return nil
	}
}

// codexAPIFailingServer answers each turn with the next script, over the native
// WebSocket or, when the gateway bridges to HTTP, with an HTTP response.
func codexAPIFailingServer(t *testing.T, bridge bool, status int, scripts ...[]string) string {
	t.Helper()
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for _, script := range scripts {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			for _, event := range script {
				_ = conn.Write(r.Context(), coderws.MessageText, []byte(event))
			}
		}
		_, _, _ = conn.Read(r.Context())
	}))
	var requests atomic.Int64
	upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
		script := scripts[requests.Add(1)-1]
		body, contentType := strings.Join(script, ""), "application/json"
		if status == http.StatusOK {
			body, contentType = "data: "+strings.Join(script, "\n\ndata: ")+"\n\n", "text/event-stream"
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	router, _ := newCodexAPISlotFixture(t, native.URL, upstream, newCodexAPISlotCache(), 1, func(cfg *config.Config) {
		if bridge {
			cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
			cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
		}
	})
	server := httptest.NewServer(router)
	t.Cleanup(func() {
		server.Close()
		native.Close()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func TestCodexAPIWebSocketFailuresAreRecordedPerTurn(t *testing.T) {
	const bare = `{"type":"error","error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request blocked."}}`
	const created = `{"type":"response.created","response":{"id":"resp_1"}}`
	const failed = `{"type":"response.failed","response":{"id":"resp_1","model":"gpt-5.1","error":{"code":"cyber_policy","message":"Request blocked."}}}`
	for name, bridge := range map[string]bool{"native": false, "http bridge": true} {
		t.Run(name, func(t *testing.T) {
			setupOpsErrorLogTestQueue(t, 8)
			script := []string{created, bare, failed}
			url := codexAPIFailingServer(t, bridge, http.StatusOK, script, script)
			client := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
			for range 2 {
				writeOpenAIWSUserSlotTestMessage(t, client, codexAPISlotTurn)
				for _, event := range []string{"response.created", "error", "response.failed"} {
					requireCodexAPISlotEvent(t, client, event)
				}
				row := nextCodexAPIOpsRow(t)
				requireCodexAPIUpstreamRow(t, row, 2)
				require.Equal(t, http.StatusForbidden, row.StatusCode)
				require.Equal(t, "Request blocked.", row.ErrorMessage)
				require.Contains(t, row.ErrorBody, "cyber_policy")
				require.Empty(t, opsErrorLogQueue, "one row per failed turn")
			}
		})
	}
}

func TestCodexAPIWebSocketBridgeRefusalKeepsUpstreamStatusAndCode(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 8)
	url := codexAPIFailingServer(t, true, http.StatusBadRequest, []string{codexAPIRefusalBody})
	client := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
	writeOpenAIWSUserSlotTestMessage(t, client, codexAPISlotTurn)
	payload, err := readOpenAIWSUserSlotTestEvent(client)
	require.NoError(t, err)
	// The client still gets the bridge's own event.
	require.JSONEq(t, `{"type":"error","sequence_number":0,"status":400,"error":{"type":"upstream_error","message":"Unsupported input"}}`, string(payload))
	row := nextCodexAPIOpsRow(t)
	requireCodexAPIUpstreamRow(t, row, 2)
	require.Equal(t, http.StatusBadRequest, *row.UpstreamStatusCode)
	require.Contains(t, row.ErrorBody, "subscription_sharing_unsupported_capability")
}

func TestCodexAPIWebSocketHandshakeRefusalIsAttributed(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 8)
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, codexAPIRefusalBody)
	}))
	t.Cleanup(native.Close)
	router, _ := newCodexAPISlotFixture(t, native.URL, codexAPIHandlerUpstream{}, newCodexAPISlotCache(), 1)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	ctx := t.Context()
	_, response, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, response.StatusCode)
	row := nextCodexAPIOpsRow(t)
	requireCodexAPIUpstreamRow(t, row, 2)
	require.Equal(t, http.StatusBadRequest, *row.UpstreamStatusCode)
	require.Equal(t, "Unsupported input", *row.UpstreamErrorMessage)
}
