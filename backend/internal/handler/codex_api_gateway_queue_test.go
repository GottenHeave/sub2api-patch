package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

const (
	codexAPIQueueStream    = `{"model":"gpt-5.1","stream":true}`
	codexAPIQueueCompleted = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n"
)

func codexAPIQueueReply() codexAPIReply {
	return codexAPIReply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Turn-State": {"state"}}, body: codexAPIQueueCompleted}
}

func TestCodexAPIRequestWaitsForFirstFreeAccount(t *testing.T) {
	f := newCodexAPIFailoverFixture(1, 2)
	f.waitAllowed = true
	f.userSeq = []bool{false, false, true}
	router := f.router(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f.freeAt[1], f.freeAt[2] = start.Add(time.Hour), start.Add(21*time.Second)
		f.replies[2] = codexAPIQueueReply()

		writer, rows := f.serveOn(t, router, newCodexAPIResponsesRequest(codexAPIQueueStream))

		require.Equal(t, http.StatusOK, writer.Code)
		require.Equal(t, codexAPIQueueCompleted, writer.Body.String())
		require.Equal(t, "state", writer.Header().Get("X-Codex-Turn-State"))
		require.Equal(t, 1, f.waitDecrementCalls, "the user queue")
		require.Equal(t, []string{"queue 1", "acquire 2", "leave 1", "send 2", "close 2", "release 2"}, f.events)
		require.Less(t, time.Since(start), 21*time.Second+maxBackoff+time.Millisecond)
		require.Empty(t, rows)
		usage := <-f.usage
		require.EqualValues(t, 2, usage.AccountID)
		require.Zero(t, *usage.DurationMs, "waiting is not request duration")
	})
}

func TestCodexAPIBoundRequestWaitsOnlyForItsAccount(t *testing.T) {
	f := newCodexAPIFailoverFixture(1, 2)
	f.resources = codexAPIBoundResourceCache{accountID: 2}
	router := f.router(t)
	synctest.Test(t, func(t *testing.T) {
		f.freeAt[2] = time.Now().Add(5 * time.Second)
		f.replies[2] = codexAPIQueueReply()

		writer, _ := f.serveOn(t, router, newCodexAPIResponsesRequest(`{"model":"gpt-5.1","stream":true,"previous_response_id":"resp_0"}`))

		require.Equal(t, http.StatusOK, writer.Code)
		require.Equal(t, []string{"queue 2", "acquire 2", "leave 2", "send 2", "close 2", "release 2"}, f.events)
	})
}

func TestCodexAPIRefusedRequestWaitsForBusyAccount(t *testing.T) {
	f := newCodexAPIFailoverFixture(1, 2)
	router := f.router(t)
	synctest.Test(t, func(t *testing.T) {
		f.freeAt[2] = time.Now().Add(5 * time.Second)
		f.replies[1] = codexAPIReply{status: http.StatusTooManyRequests, body: codexAPIUsageLimitBody}
		f.replies[2] = codexAPIQueueReply()

		writer, rows := f.serveOn(t, router, newCodexAPIResponsesRequest(codexAPIQueueStream))

		require.Equal(t, codexAPIQueueCompleted, writer.Body.String())
		require.Equal(t, []string{
			"acquire 1", "send 1", "close 1", "release 1",
			"queue 2", "acquire 2", "leave 2", "send 2", "close 2", "release 2",
		}, f.events)
		require.Equal(t, [][]byte{[]byte(codexAPIQueueStream), []byte(codexAPIQueueStream)}, f.sent)
		require.Len(t, rows, 1)
		require.EqualValues(t, 1, *rows[0].AccountID)
	})
}

func TestCodexAPIQueueRejections(t *testing.T) {
	for _, test := range []struct {
		name      string
		body      string
		configure func(*codexAPIFailoverFixture)
		waited    time.Duration
		events    []string
	}{
		{"wait ends", `{"model":"gpt-5.1"}`, func(f *codexAPIFailoverFixture) {}, 30 * time.Second, []string{"queue 1", "leave 1"}},
		{"queue is full", codexAPIQueueStream, func(f *codexAPIFailoverFixture) { f.queueFull = true }, 0, nil},
		{"no usable account", codexAPIQueueStream, func(f *codexAPIFailoverFixture) {
			f.accounts[0].Schedulable = false
			f.accounts[1].Extra = map[string]any{"quota_limit": 1.0, "quota_used": 1.0}
		}, 0, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexAPIFailoverFixture(1, 2)
			router := f.router(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				f.freeAt[1], f.freeAt[2] = start.Add(time.Hour), start.Add(time.Hour)
				test.configure(f)

				writer, rows := f.serveOn(t, router, newCodexAPIResponsesRequest(test.body))

				require.Equal(t, test.waited, time.Since(start))
				require.Equal(t, http.StatusServiceUnavailable, writer.Code)
				require.Contains(t, writer.Body.String(), "No available Codex API account")
				require.Equal(t, test.events, f.events)
				require.Len(t, rows, 1)
			})
		})
	}
}

// Codex stops at an HTTP error like this one, but repeats a request whose error
// arrives inside a stream, so waiting must not commit the response.
func TestCodexAPIWaitingKeepsUpstreamErrorStatus(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	router := f.router(t)
	synctest.Test(t, func(t *testing.T) {
		f.freeAt[1] = time.Now().Add(25 * time.Second)
		f.replies[1] = codexAPIReply{status: http.StatusTooManyRequests, header: http.Header{"X-Codex-Primary-Used-Percent": {"100"}}, body: codexAPIUsageLimitBody}

		writer, rows := f.serveOn(t, router, newCodexAPIResponsesRequest(codexAPIQueueStream))

		require.Equal(t, http.StatusTooManyRequests, writer.Code)
		require.Equal(t, codexAPIUsageLimitBody, writer.Body.String())
		require.Equal(t, "100", writer.Header().Get("X-Codex-Primary-Used-Percent"))
		require.Len(t, rows, 1)
		require.EqualValues(t, 1, *rows[0].AccountID)
	})
}

// A waiting request keeps its body, so each body is charged to the budget once.
func TestCodexAPIUnencodedBodyIsBufferedOnce(t *testing.T) {
	f := newCodexAPIFailoverFixture(1)
	f.replies[1] = codexAPIQueueReply()
	ctx, release := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), pkghttputil.NewBodyMemoryBudget(int64(len(codexAPIQueueStream))))
	defer release()

	writer, _ := f.serve(t, newCodexAPIResponsesRequest(codexAPIQueueStream).WithContext(ctx))

	require.Equal(t, http.StatusOK, writer.Code, writer.Body.String())
	require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(ctx, 1), pkghttputil.ErrRequestBodyMemoryBudget)
}

func TestCodexAPIClientLeavingTheQueueIsNotForwarded(t *testing.T) {
	arrived, finish := make(chan struct{}, 4), make(chan struct{})
	upstream := codexAPIHandlerUpstream{do: func(r *http.Request) (*http.Response, error) {
		arrived <- struct{}{}
		<-finish
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(codexAPIQueueCompleted))}, nil
	}}
	cache := newCodexAPISlotCache()
	router, _ := newCodexAPISlotFixture(t, "https://codex.example", upstream, cache, 2, func(cfg *config.Config) {
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 30 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
	})
	server := httptest.NewServer(router)
	defer server.Close()
	post := func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", strings.NewReader(codexAPIQueueStream))
		if err != nil {
			return err
		}
		response, err := server.Client().Do(request)
		if err != nil {
			return err
		}
		defer func() { _ = response.Body.Close() }()
		_, err = io.ReadAll(response.Body)
		return err
	}
	first := make(chan error, 1)
	go func() { first <- post(context.Background()) }()
	<-arrived
	ctx, leave := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() { second <- post(ctx) }()
	requireCodexAPISlots(t, cache, 2, 1)
	leave()
	require.ErrorIs(t, <-second, context.Canceled)
	requireCodexAPISlots(t, cache, 1, 1)
	close(finish)
	require.NoError(t, <-first)
	requireCodexAPISlots(t, cache, 0, 0)
	require.Empty(t, arrived, "the request of a client that left was sent upstream")
}
