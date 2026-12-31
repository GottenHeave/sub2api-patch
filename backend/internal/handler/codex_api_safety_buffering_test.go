package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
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
		_, _, _ = conn.Read(r.Context())
	}))
	defer upstream.Close()
	store := &codexAPIAnswerStore{}
	router, logs := newCodexAPIOpsFixture(t, store, upstream.URL, nil, newCodexAPISlotCache(), 1)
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
	require.Equal(t, []service.CodexAPISafetyBuffering{
		{AccountID: 2, Model: "gpt-6.2-sol", Transport: "ws", FasterModel: "gpt-6-luna", Expected: true},
		{AccountID: 2, Model: "gpt-6.2-sol", Transport: "ws", Expected: true},
	}, store.recorded())
}
