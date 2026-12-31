package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type codexAPIAnswerStore struct {
	service.OpsRepository
	mu      sync.Mutex
	entries []service.CodexAPISafetyBuffering
}

func (s *codexAPIAnswerStore) InsertCodexAPISafetyBuffering(_ context.Context, entry service.CodexAPISafetyBuffering) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.RequestID = ""
	s.entries = append(s.entries, entry)
	return nil
}

func (s *codexAPIAnswerStore) BatchInsertErrorLogs(context.Context, []*service.OpsInsertErrorLogInput) (int64, error) {
	return 0, nil
}

func (s *codexAPIAnswerStore) recorded() []service.CodexAPISafetyBuffering {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]service.CodexAPISafetyBuffering(nil), s.entries...)
}

func codexAPIAnswerReply(fasterModel string) codexAPIReply {
	reply := codexAPIQueueReply()
	if fasterModel != "" {
		reply.header.Set(service.CodexAPIFasterModelHeader, fasterModel)
	}
	return reply
}

func TestCodexAPIRecordsWhetherAnAnswerNamesAFasterModel(t *testing.T) {
	entry := func(model, fasterModel string, expected bool) []service.CodexAPISafetyBuffering {
		return []service.CodexAPISafetyBuffering{{AccountID: 1, Model: model, Transport: "http", FasterModel: fasterModel, Expected: expected}}
	}
	withoutCodexHeaders := codexAPIAnswerReply("")
	withoutCodexHeaders.header.Del("X-Codex-Turn-State")
	for _, test := range []struct {
		name  string
		model string
		reply codexAPIReply
		want  []service.CodexAPISafetyBuffering
	}{
		{"named", "gpt-6.3-astra", codexAPIAnswerReply("gpt-6-luna"), entry("gpt-6.3-astra", "gpt-6-luna", true)},
		{"missing", "gpt-6.3-astra", codexAPIAnswerReply(""), entry("gpt-6.3-astra", "", true)},
		{"faster model itself", "gpt-6-luna", codexAPIAnswerReply(""), entry("gpt-6-luna", "", false)},
		{"review model", "codex-auto-review", codexAPIAnswerReply(""), entry("codex-auto-review", "", false)},
		{"no Codex header at all", "gpt-6.3-astra", withoutCodexHeaders, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1)
			f.replies[1] = test.reply
			writer, _ := f.serve(t, newCodexAPIResponsesRequest(fmt.Sprintf(`{"model":%q,"stream":true}`, test.model)))
			require.Equal(t, http.StatusOK, writer.Code)
			require.Equal(t, test.want, f.answers.recorded())
		})
	}
}

func TestCodexAPIRecordsWebSocketTurnMetadata(t *testing.T) {
	headers := []string{`{"X-Codex-Safety-Buffering-Faster-Model":"gpt-6-luna"}`, `{"x-models-etag":"1"}`}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for turn, header := range headers {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			for _, frame := range []string{
				`{"type":"codex.response.metadata","headers":` + header + `}`,
				fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d"}}`, turn),
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","usage":{"input_tokens":1,"output_tokens":1}}}`, turn),
			} {
				if err := conn.Write(r.Context(), coderws.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
		// A refused turn: its metadata, then no response.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), coderws.MessageText, []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"1"}}`))
		_ = conn.Close(coderws.StatusInternalError, "")
	}))
	defer upstream.Close()
	store := &codexAPIAnswerStore{}
	router, logs := newCodexAPIOpsFixture(t, store, nil, 1, upstream.URL, nil, newCodexAPISlotCache(), 1)
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer func() { _ = client.CloseNow() }()
	for range headers {
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.2-sol","input":[]}`)))
		for range 3 {
			_, _, err := client.Read(ctx)
			require.NoError(t, err)
		}
		<-logs
	}
	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.2-sol","input":[]}`)))
	for err == nil {
		_, _, err = client.Read(ctx)
	}
	require.Equal(t, []service.CodexAPISafetyBuffering{
		{AccountID: 2, Model: "gpt-6.2-sol", Transport: "ws", FasterModel: "gpt-6-luna", Expected: true},
		{AccountID: 2, Model: "gpt-6.2-sol", Transport: "ws", Expected: true},
	}, store.recorded())
}

type codexAPIDropSettings struct{ service.SettingRepository }

func (codexAPIDropSettings) GetValue(_ context.Context, key string) (string, error) {
	if key == service.SettingKeyCodexAPIDropWithoutFasterModel {
		return "true", nil
	}
	return "", service.ErrSettingNotFound
}

func (codexAPIDropSettings) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (codexAPIDropSettings) Set(context.Context, string, string) error { return nil }

const codexAPIAstraRequest = `{"model":"gpt-6.3-astra","stream":true}`

func codexAPIUnnamedReply(account string) codexAPIReply {
	reply := codexAPIAnswerReply("")
	reply.header.Set("X-Answered-By", account)
	return reply
}

func codexAPINamedReply(account string) codexAPIReply {
	reply := codexAPIAnswerReply("gpt-6-luna")
	reply.header.Set("X-Answered-By", account)
	return reply
}

func TestCodexAPIDropsAnswersWithoutFasterModel(t *testing.T) {
	refused := codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}
	failed := codexAPIReply{status: http.StatusInternalServerError, body: `{"error":{"message":"boom"}}`}
	for _, test := range []struct {
		name    string
		body    string
		replies map[int64]codexAPIReply
		setup   func(*codexAPIFailoverFixture)
		// accounts is 1 and 2 unless a case needs others.
		accounts []int64
		answer   string
		sent     []string
		dropped  []bool
	}{
		{name: "next account names one", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: codexAPINamedReply("2")},
			answer: "2", sent: []string{"send 1", "send 2"}, dropped: []bool{true, false}},
		{name: "no account names one", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: codexAPIUnnamedReply("2")},
			answer: "2", sent: []string{"send 1", "send 2"}, dropped: []bool{true, false}},
		{name: "the rest has no allowance", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: refused},
			answer: "1", sent: []string{"send 1", "send 2", "send 1"}, dropped: []bool{true, false}},
		{name: "the rest fails", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: failed},
			answer: "1", sent: []string{"send 1", "send 2", "send 1"}, dropped: []bool{true, false}},
		{name: "the rest breaks off", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: {err: errors.New("reset")}},
			answer: "1", sent: []string{"send 1", "send 2", "send 1"}, dropped: []bool{true, false}},
		{name: "the rest is busy", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			setup:  func(f *codexAPIFailoverFixture) { f.full[2] = true },
			answer: "1", sent: []string{"send 1", "send 1"}, dropped: []bool{true, false}},
		{name: "asked again, one fails", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: codexAPIUnnamedReply("2"), 3: refused},
			setup: func(f *codexAPIFailoverFixture) {
				f.onSend = func(id int64) {
					if id == 3 {
						f.replies[1] = failed
					}
				}
			},
			accounts: []int64{1, 2, 3}, answer: "2", sent: []string{"send 1", "send 2", "send 3", "send 1", "send 2"}, dropped: []bool{true, true, false}},
		{name: "asked again, one breaks off", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: codexAPIUnnamedReply("2"), 3: refused},
			setup: func(f *codexAPIFailoverFixture) {
				f.onSend = func(id int64) {
					if id == 3 {
						f.replies[1] = codexAPIReply{err: errors.New("reset")}
					}
				}
			},
			accounts: []int64{1, 2, 3}, answer: "2", sent: []string{"send 1", "send 2", "send 3", "send 1", "send 2"}, dropped: []bool{true, true, false}},
		{name: "asked again refuses, the busy one is still asked", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1"), 2: codexAPINamedReply("2")},
			setup: func(f *codexAPIFailoverFixture) {
				f.full[2] = true
				sends := 0
				f.onSend = func(id int64) {
					if sends++; sends == 2 {
						f.replies[1] = refused
						delete(f.full, 2)
					}
				}
			},
			answer: "2", sent: []string{"send 1", "send 1", "send 2"}, dropped: []bool{true, false}},
		{name: "faster model itself", body: `{"model":"gpt-6-luna","stream":true}`, replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			answer: "1", sent: []string{"send 1"}, dropped: []bool{false}},
		{name: "luna under another name", body: `{"model":"gpt-reserve","stream":true}`, replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			answer: "1", sent: []string{"send 1"}, dropped: []bool{false}},
		{name: "bound to its account", body: `{"model":"gpt-6.3-astra","stream":true,"previous_response_id":"resp_0"}`, replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			setup:  func(f *codexAPIFailoverFixture) { f.resources = codexAPIBoundResourceCache{accountID: 1} },
			answer: "1", sent: []string{"send 1"}, dropped: []bool{false}},
		{name: "no other account", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			setup:  func(f *codexAPIFailoverFixture) { f.accounts = f.accounts[:1] },
			answer: "1", sent: []string{"send 1"}, dropped: []bool{false}},
		{name: "switched off", replies: map[int64]codexAPIReply{1: codexAPIUnnamedReply("1")},
			setup:  func(f *codexAPIFailoverFixture) { f.settings = nil },
			answer: "1", sent: []string{"send 1"}, dropped: []bool{false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			accounts := test.accounts
			if accounts == nil {
				accounts = []int64{1, 2}
			}
			f := newCodexAPIFailoverFixture(accounts...)
			f.settings = codexAPIDropSettings{}
			f.replies = test.replies
			if test.setup != nil {
				test.setup(f)
			}
			body := test.body
			if body == "" {
				body = codexAPIAstraRequest
			}

			writer, _ := f.serve(t, newCodexAPIResponsesRequest(body))

			require.Equal(t, http.StatusOK, writer.Code)
			require.Equal(t, test.answer, writer.Header().Get("X-Answered-By"))
			require.Equal(t, codexAPIQueueCompleted, writer.Body.String(), "nothing of a dropped answer reaches the client")
			var sent []string
			acquired, released := 0, 0
			for _, event := range f.events {
				switch {
				case strings.HasPrefix(event, "send "):
					sent = append(sent, event)
				case strings.HasPrefix(event, "acquire "):
					acquired++
				case strings.HasPrefix(event, "release "):
					released++
				}
				require.NotContains(t, event, "queue", "no waiting for another account while one can answer")
			}
			require.Equal(t, test.sent, sent)
			require.Equal(t, acquired, released)
			var dropped []bool
			for _, entry := range f.answers.recorded() {
				dropped = append(dropped, entry.Dropped)
			}
			require.Equal(t, test.dropped, dropped)
		})
	}
}

// codexAPIUnnamedSocket answers one turn without naming a faster model.
func codexAPIUnnamedSocket(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		for _, frame := range []string{
			`{"type":"codex.response.metadata","headers":{"x-models-etag":"1"}}`,
			`{"type":"response.created","response":{"id":"resp_0"}}`,
		} {
			if err := conn.Write(r.Context(), coderws.MessageText, []byte(frame)); err != nil {
				return
			}
		}
		_, _, _ = conn.Read(r.Context())
	}))
}

func TestCodexAPIWebSocketSendsTurnWithoutFasterModelOverHTTP(t *testing.T) {
	for _, test := range []struct {
		name     string
		agent    string
		accounts int
		dropped  bool
	}{
		{"Codex", "codex_cli_rs/0.180.0", 2, true},
		{"another client", "python-websockets", 2, false},
		{"no other account", "codex_cli_rs/0.180.0", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := codexAPIUnnamedSocket(t)
			defer upstream.Close()
			store := &codexAPIAnswerStore{}
			router, _ := newCodexAPIOpsFixture(t, store, codexAPIDropSettings{}, test.accounts, upstream.URL, nil, newCodexAPISlotCache(), 1)
			server := httptest.NewServer(router)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", &coderws.DialOptions{HTTPHeader: http.Header{"User-Agent": {test.agent}}})
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":[]}`)))
			_, frame, err := client.Read(ctx)
			if test.dropped {
				require.Equal(t, coderws.StatusMessageTooBig, coderws.CloseStatus(err), "Codex repeats the turn over HTTP on this code")
			} else {
				require.NoError(t, err)
				require.Equal(t, "codex.response.metadata", gjson.GetBytes(frame, "type").String())
				_, _, err = client.Read(ctx)
				require.NoError(t, err)
			}
			recorded := store.recorded()
			require.Len(t, recorded, 1)
			require.Equal(t, test.dropped, recorded[0].Dropped)
		})
	}
}

func TestCodexAPIWebSocketBridgedTurnWithoutFasterModelIsSentOverHTTP(t *testing.T) {
	native := codexAPIUnnamedSocket(t)
	defer native.Close()
	upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Turn-State": {"state"}}, Body: io.NopCloser(strings.NewReader(codexAPIQueueCompleted))}, nil
	}}
	store := &codexAPIAnswerStore{}
	router, _ := newCodexAPIOpsFixture(t, store, codexAPIDropSettings{}, 2, native.URL, upstream, newCodexAPISlotCache(), 1, func(cfg *config.Config) {
		cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
		cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", &coderws.DialOptions{HTTPHeader: http.Header{"User-Agent": {"codex_cli_rs/0.180.0"}}})
	require.NoError(t, err)
	defer func() { _ = client.CloseNow() }()
	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":[]}`)))
	_, _, err = client.Read(ctx)
	require.Equal(t, coderws.StatusMessageTooBig, coderws.CloseStatus(err))
	require.Equal(t, []service.CodexAPISafetyBuffering{{AccountID: 2, Model: "gpt-6.3-astra", Transport: "ws_http", Expected: true, Dropped: true}}, store.recorded())
}
