package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// codexAPISlotCache enforces the limits it is given and reports who holds a slot.
type codexAPISlotCache struct {
	helperConcurrencyCacheStub
	users, accounts map[string]bool
}

func newCodexAPISlotCache() *codexAPISlotCache {
	return &codexAPISlotCache{helperConcurrencyCacheStub: helperConcurrencyCacheStub{waitAllowed: true}, users: map[string]bool{}, accounts: map[string]bool{}}
}

func (c *codexAPISlotCache) take(held map[string]bool, limit int, id string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(held) >= limit {
		return false, nil
	}
	held[id] = true
	return true, nil
}

func (c *codexAPISlotCache) drop(held map[string]bool, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(held, id)
	return nil
}

func (c *codexAPISlotCache) AcquireUserSlot(_ context.Context, _ int64, limit int, id string) (bool, error) {
	return c.take(c.users, limit, id)
}

func (c *codexAPISlotCache) ReleaseUserSlot(_ context.Context, _ int64, id string) error {
	return c.drop(c.users, id)
}

func (c *codexAPISlotCache) AcquireAccountSlot(_ context.Context, _ int64, limit int, id string) (bool, error) {
	return c.take(c.accounts, limit, id)
}

func (c *codexAPISlotCache) ReleaseAccountSlot(_ context.Context, _ int64, id string) error {
	return c.drop(c.accounts, id)
}

func (c *codexAPISlotCache) held() [2]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return [2]int{len(c.users), len(c.accounts)}
}

func requireCodexAPISlots(t *testing.T, cache *codexAPISlotCache, users, accounts int) {
	t.Helper()
	require.Eventually(t, func() bool { return cache.held() == [2]int{users, accounts} }, 3*time.Second, 5*time.Millisecond, "held slots")
}

// newCodexAPISlotServer runs a gateway whose turns start on arrival and finish
// only when a value is sent to finish. Each arriving turn is reported on turns.
func newCodexAPISlotServer(t *testing.T, bridge bool, userLimit int) (url string, cache *codexAPISlotCache, turns, finish chan struct{}) {
	t.Helper()
	turns, finish = make(chan struct{}, 8), make(chan struct{})
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			_ = conn.Write(r.Context(), coderws.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_1"}}`))
			turns <- struct{}{}
			<-finish
			_ = conn.Write(r.Context(), coderws.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[]}}`))
		}
	}))
	upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
			turns <- struct{}{}
			<-finish
			_, _ = io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n")
			_ = writer.Close()
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	}}
	cache = newCodexAPISlotCache()
	router, _ := newCodexAPISlotFixture(t, native.URL, upstream, cache, userLimit, func(cfg *config.Config) {
		if bridge {
			cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
			cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
		}
	})
	server := httptest.NewServer(router)
	t.Cleanup(func() {
		close(finish)
		server.Close()
		native.Close()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http"), cache, turns, finish
}

const codexAPISlotTurn = `{"type":"response.create","model":"gpt-5.1","input":[]}`

func requireCodexAPISlotEvent(t *testing.T, conn *coderws.Conn, event string) {
	t.Helper()
	payload, err := readOpenAIWSUserSlotTestEvent(conn)
	require.NoError(t, err)
	require.Equal(t, event, gjson.GetBytes(payload, "type").String(), string(payload))
}

func TestCodexAPIWebSocketHoldsSlotsOnlyDuringTurns(t *testing.T) {
	for name, bridge := range map[string]bool{"native": false, "http bridge": true} {
		// The user limit of 1 makes the second connection wait for the user
		// slot, 2 for the account slot.
		for _, userLimit := range []int{1, 2} {
			t.Run(name+map[int]string{1: " user", 2: " account"}[userLimit], func(t *testing.T) {
				url, cache, turns, finish := newCodexAPISlotServer(t, bridge, userLimit)
				first := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
				requireCodexAPISlots(t, cache, 0, 0)
				second := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
				requireCodexAPISlots(t, cache, 0, 0)

				for range 2 {
					writeOpenAIWSUserSlotTestMessage(t, first, codexAPISlotTurn)
					requireCodexAPISlotEvent(t, first, "response.created")
					<-turns
					require.Equal(t, [2]int{1, 1}, cache.held())

					writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
					requireCodexAPISlots(t, cache, userLimit, 1)
					select {
					case <-turns:
						t.Fatal("a turn without a slot reached the upstream")
					case <-time.After(150 * time.Millisecond):
					}

					finish <- struct{}{}
					requireCodexAPISlotEvent(t, first, "response.completed")
					requireCodexAPISlotEvent(t, second, "response.created")
					<-turns
					require.Equal(t, [2]int{1, 1}, cache.held())
					finish <- struct{}{}
					requireCodexAPISlotEvent(t, second, "response.completed")
					require.Equal(t, [2]int{0, 0}, cache.held(), "slots must be free before the client sees the end of the turn")
				}
			})
		}
	}
}

func TestCodexAPIWebSocketClosesWhenTurnSlotWaitTimesOut(t *testing.T) {
	previousWait := openAIWSUserSlotWait
	openAIWSUserSlotWait = 200 * time.Millisecond
	t.Cleanup(func() { openAIWSUserSlotWait = previousWait })
	for userLimit, reason := range map[int]string{1: "too many concurrent requests", 2: "account is busy"} {
		t.Run(reason, func(t *testing.T) {
			url, cache, turns, finish := newCodexAPISlotServer(t, false, userLimit)
			first := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
			requireCodexAPISlots(t, cache, 0, 0)
			second := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
			requireCodexAPISlots(t, cache, 0, 0)
			writeOpenAIWSUserSlotTestMessage(t, first, codexAPISlotTurn)
			requireCodexAPISlotEvent(t, first, "response.created")
			<-turns
			writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
			_, err := readOpenAIWSUserSlotTestEvent(second)
			require.Equal(t, coderws.StatusTryAgainLater, coderws.CloseStatus(err), "got %v", err)
			require.ErrorContains(t, err, reason)
			require.Empty(t, turns)
			requireCodexAPISlots(t, cache, 1, 1)
			finish <- struct{}{}
			requireCodexAPISlotEvent(t, first, "response.completed")
		})
	}
}

func TestCodexAPIWebSocketReleasesSlotsWithoutTerminalEvent(t *testing.T) {
	t.Run("client leaves during a turn", func(t *testing.T) {
		url, cache, turns, _ := newCodexAPISlotServer(t, false, 1)
		client := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
		requireCodexAPISlots(t, cache, 0, 0)
		writeOpenAIWSUserSlotTestMessage(t, client, codexAPISlotTurn)
		<-turns
		require.Equal(t, [2]int{1, 1}, cache.held())
		_ = client.CloseNow()
		requireCodexAPISlots(t, cache, 0, 0)
	})
	t.Run("turn rejected locally", func(t *testing.T) {
		url, cache, _, _ := newCodexAPISlotServer(t, true, 1)
		client := dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
		requireCodexAPISlots(t, cache, 0, 0)
		writeOpenAIWSUserSlotTestMessage(t, client, `{"type":"response.create","model":"gpt-5.1","generate":false,"input":[]}`)
		requireCodexAPISlotEvent(t, client, "error")
		require.Equal(t, [2]int{0, 0}, cache.held())
	})
}

// startCodexAPISlotContention leaves the only account slot with a running turn
// of the first connection. The second connection is open and idle.
func startCodexAPISlotContention(t *testing.T, bridge bool) (first, second *coderws.Conn, cache *codexAPISlotCache, turns, finish chan struct{}) {
	t.Helper()
	url, cache, turns, finish := newCodexAPISlotServer(t, bridge, 2)
	first = dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
	requireCodexAPISlots(t, cache, 0, 0)
	second = dialOpenAIWSUserSlotTestClient(t, url+"/v1/responses")
	requireCodexAPISlots(t, cache, 0, 0)
	writeOpenAIWSUserSlotTestMessage(t, first, codexAPISlotTurn)
	requireCodexAPISlotEvent(t, first, "response.created")
	<-turns
	return first, second, cache, turns, finish
}

func TestCodexAPIWebSocketSlotWaitIsNotIdleTime(t *testing.T) {
	previous := codexAPIWebSocketIdleTimeout
	// Longer than the wait below including the slot polling interval, shorter than
	// the time since the second connection opened.
	codexAPIWebSocketIdleTimeout = 4 * time.Second
	t.Cleanup(func() { codexAPIWebSocketIdleTimeout = previous })
	first, second, _, turns, finish := startCodexAPISlotContention(t, false)
	time.Sleep(3 * time.Second)
	// Keeps the first connection active; the provider ignores it until later.
	writeOpenAIWSUserSlotTestMessage(t, first, `{"type":"response.cancel"}`)
	writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
	time.Sleep(1500 * time.Millisecond)
	finish <- struct{}{}
	requireCodexAPISlotEvent(t, first, "response.completed")
	requireCodexAPISlotEvent(t, second, "response.created")
	<-turns
}

func TestCodexAPIWebSocketDropsTurnOfDepartedClient(t *testing.T) {
	first, second, cache, turns, finish := startCodexAPISlotContention(t, false)
	writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
	requireCodexAPISlots(t, cache, 2, 1)
	_ = second.CloseNow()
	requireCodexAPISlots(t, cache, 1, 1)
	finish <- struct{}{}
	requireCodexAPISlotEvent(t, first, "response.completed")
	select {
	case <-turns:
		t.Fatal("the turn of a departed client reached the upstream")
	case <-time.After(300 * time.Millisecond):
	}
	require.Equal(t, [2]int{0, 0}, cache.held())
}

func TestCodexAPIWebSocketAnswersClientWhileTurnWaits(t *testing.T) {
	first, second, cache, turns, finish := startCodexAPISlotContention(t, false)
	writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
	requireCodexAPISlots(t, cache, 2, 1)
	ponged := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ponged <- second.Ping(ctx)
	}()
	// The client reads the pong while it waits for its first event.
	created := make(chan []byte, 1)
	go func() {
		event, _ := readOpenAIWSUserSlotTestEvent(second)
		created <- event
	}()
	require.NoError(t, <-ponged)
	// A frame sent during the wait follows the turn instead of being lost.
	writeOpenAIWSUserSlotTestMessage(t, second, codexAPISlotTurn)
	finish <- struct{}{}
	requireCodexAPISlotEvent(t, first, "response.completed")
	require.Equal(t, "response.created", gjson.GetBytes(<-created, "type").String())
	<-turns
	finish <- struct{}{}
	requireCodexAPISlotEvent(t, second, "response.completed")
	requireCodexAPISlotEvent(t, second, "response.created")
	<-turns
}

func TestCodexAPIWebSocketRefusedEventKeepsStartingTurn(t *testing.T) {
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
		_ = conn.CloseNow()
	}))
	defer native.Close()
	started, respond := make(chan struct{}), make(chan struct{})
	upstream := codexAPIHandlerUpstream{do: func(*http.Request) (*http.Response, error) {
		close(started)
		<-respond
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"))}, nil
	}}
	cache := newCodexAPISlotCache()
	router, _ := newCodexAPISlotFixture(t, native.URL, upstream, cache, 1, func(cfg *config.Config) {
		cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
		cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
	})
	server := httptest.NewServer(router)
	defer server.Close()
	client := dialOpenAIWSUserSlotTestClient(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses")
	requireCodexAPISlots(t, cache, 0, 0)
	writeOpenAIWSUserSlotTestMessage(t, client, codexAPISlotTurn)
	<-started
	writeOpenAIWSUserSlotTestMessage(t, client, `{"type":"session.update"}`)
	requireCodexAPISlotEvent(t, client, "error")
	require.Equal(t, [2]int{1, 1}, cache.held())
	close(respond)
	requireCodexAPISlotEvent(t, client, "response.completed")
	require.Equal(t, [2]int{0, 0}, cache.held())
}

func TestCodexAPINonResponsesWebSocketKeepsSlots(t *testing.T) {
	url, cache, turns, finish := newCodexAPISlotServer(t, false, 1)
	client := dialOpenAIWSUserSlotTestClient(t, url+"/backend-api/codex/guardian")
	require.Equal(t, [2]int{1, 1}, cache.held())
	writeOpenAIWSUserSlotTestMessage(t, client, codexAPISlotTurn)
	requireCodexAPISlotEvent(t, client, "response.created")
	<-turns
	finish <- struct{}{}
	requireCodexAPISlotEvent(t, client, "response.completed")
	require.Equal(t, [2]int{1, 1}, cache.held())
	_ = client.CloseNow()
	requireCodexAPISlots(t, cache, 0, 0)
}

func TestCodexAPITurnSlotsFollowOverlappingResponses(t *testing.T) {
	held, acquired := 0, 0
	slots := &codexAPITurnSlots{acquire: func(context.Context) (func(), error) {
		held++
		acquired++
		return func() { held-- }, nil
	}}
	step := func(want int, event string) {
		t.Helper()
		switch event {
		case "create":
			require.NoError(t, slots.begin(t.Context()))
		case "reject":
			slots.reject()
		default:
			slots.observe([]byte(event))
		}
		require.Equal(t, want, held, event)
	}
	step(0, `{"type":"error"}`)
	step(1, "create")
	step(1, `{"type":"response.created","response":{"id":"a"}}`)
	step(1, "create")
	step(1, `{"type":"response.created","response":{"id":"b"}}`)
	step(1, `{"type":"error","response_id":"a"}`)
	step(1, `{"type":"response.failed","response":{"id":"a"}}`)
	step(1, `{"type":"response.output_text.delta","delta":"x"}`)
	step(1, "create")
	step(1, "reject")
	step(0, `{"type":"response.completed","response":{"id":"b"}}`)
	step(0, `{"type":"response.completed","response":{"id":"b"}}`)
	step(1, "create")
	step(0, `{"type":"response.failed","response":{"id":"c"}}`)
	step(1, "create")
	step(0, `{"type":"error","error":{"code":"previous_response_not_found"}}`)
	require.Equal(t, 3, acquired)

	step(1, "create")
	slots.close()
	require.Zero(t, held)
	require.ErrorIs(t, slots.begin(t.Context()), context.Canceled)
	require.Zero(t, held, "slots acquired after the connection ended must be returned")
}
