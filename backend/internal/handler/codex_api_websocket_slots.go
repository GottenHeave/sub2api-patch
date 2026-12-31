package handler

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// codexAPITurnSlots holds the user and account slots of one Responses WebSocket
// only while it generates. An idle connection holds none.
//
// begin and reject run on the client reader. observe runs on the upstream reader
// before each frame is written to the client, so a client that answers a terminal
// event at once finds the slots already released.
type codexAPITurnSlots struct {
	acquire func(context.Context) (func(), error)

	mu       sync.Mutex
	release  func()
	starting int                 // response.create frames without a response yet
	running  map[string]struct{} // responses created but not finished
	closed   bool
}

func codexAPITurnBasedWebSocket(target string) bool {
	return strings.HasSuffix(target, "/responses")
}

// begin accounts for a response.create. It acquires the slots unless another
// response on this connection already holds them.
func (s *codexAPITurnSlots) begin(ctx context.Context) error {
	s.mu.Lock()
	if s.release != nil {
		s.starting++
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		release()
		return context.Canceled
	}
	s.release = release
	s.starting++
	s.mu.Unlock()
	return nil
}

// reject undoes begin for a response.create that never reached the upstream.
func (s *codexAPITurnSlots) reject() {
	s.mu.Lock()
	s.starting = max(s.starting-1, 0)
	s.unlockAndReleaseIdle()
}

// unlockAndReleaseIdle returns the slots if no response is left. It is called
// with mu held and unlocks it before the release, which talks to Redis.
func (s *codexAPITurnSlots) unlockAndReleaseIdle() {
	var release func()
	if s.starting == 0 && len(s.running) == 0 {
		release, s.release = s.release, nil
	}
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// observe follows the upstream events and releases the slots when the last
// response ends.
func (s *codexAPITurnSlots) observe(payload []byte) {
	event := gjson.GetBytes(payload, "type").String()
	s.mu.Lock()
	switch event {
	case "response.created":
		s.starting = max(s.starting-1, 0)
		if s.running == nil {
			s.running = make(map[string]struct{})
		}
		s.running[gjson.GetBytes(payload, "response.id").String()] = struct{}{}
	case "error":
		// Before response.created an error refuses the request. Later it is
		// followed by the terminal event of the response it belongs to.
		s.starting = max(s.starting-1, 0)
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		id := gjson.GetBytes(payload, "response.id").String()
		if _, ok := s.running[id]; ok {
			delete(s.running, id)
		} else if s.starting > 0 {
			s.starting--
		} else if len(s.running) == 1 {
			clear(s.running)
		}
	default:
		s.mu.Unlock()
		return
	}
	s.unlockAndReleaseIdle()
}

// alone reports whether the turn being started is the only one on the socket.
func (s *codexAPITurnSlots) alone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting == 1 && len(s.running) == 0
}

func (s *codexAPITurnSlots) close() {
	s.mu.Lock()
	s.closed = true
	release := s.release
	s.release = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

type codexAPIClientFrame struct {
	kind    coderws.MessageType
	payload []byte
	err     error
}

// codexAPITurnSlotConn keeps reading the client while a turn waits for its
// slots. That answers pings and notices a client that leaves, whose turn must
// not be sent. Only the relay's client reader uses ReadFrame and beginTurn.
type codexAPITurnSlotConn struct {
	codexAPIWSFrameConn
	slots *codexAPITurnSlots
	ahead chan codexAPIClientFrame
}

func (c *codexAPITurnSlotConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c.ahead == nil {
		return c.codexAPIWSFrameConn.ReadFrame(ctx)
	}
	frame := <-c.ahead
	c.ahead = nil
	return frame.kind, frame.payload, frame.err
}

// beginTurn reads ahead with ctx, which must outlive the turn: canceling a read
// closes the connection.
func (c *codexAPITurnSlotConn) beginTurn(ctx context.Context) error {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ahead := make(chan codexAPIClientFrame, 1)
	c.ahead = ahead
	go func() {
		kind, payload, err := c.codexAPIWSFrameConn.ReadFrame(ctx)
		if err != nil {
			cancel()
		}
		ahead <- codexAPIClientFrame{kind, payload, err}
	}()
	if err := c.slots.begin(waitCtx); err != nil {
		return err
	}
	return waitCtx.Err()
}

// acquireCodexAPITurnSlots waits for both slots like the other WebSocket turns
// do. The connection cannot move to another account, so when the wait ends
// without a slot it is closed with StatusTryAgainLater: the client reconnects
// with its full input and any account can be selected.
func (h *OpenAIGatewayHandler) acquireCodexAPITurnSlots(ctx context.Context, c *gin.Context, client *coderws.Conn, key *service.APIKey, subject middleware2.AuthSubject, account *service.Account) (func(), error) {
	fail := func(slot, busyReason string, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logger.L().Warn("codex_api.websocket_turn_slot_unavailable", zap.String("slot", slot), zap.Int64("api_key_id", key.ID), zap.Int64("account_id", account.ID), zap.Error(err))
		var busy *ConcurrencyError
		if err == nil || errors.As(err, &busy) {
			_ = client.Close(coderws.StatusTryAgainLater, busyReason)
		} else {
			_ = client.Close(coderws.StatusInternalError, "failed to acquire "+slot+" concurrency slot")
		}
		return errors.New("codex API " + slot + " concurrency slot unavailable")
	}
	userRelease, acquired, err := h.acquireOpenAIWSUserSlot(ctx, subject, key.ID)
	if err != nil || !acquired {
		return nil, fail("user", "too many concurrent requests, please retry later", err)
	}
	waitContext := c.Copy()
	waitContext.Request = c.Request.WithContext(ctx)
	accountRelease, err := h.concurrencyHelper.AcquireAccountSlotWithWaitTimeout(waitContext, account.ID, account.Concurrency, openAIWSUserSlotWait, false, nil)
	if err != nil {
		userRelease()
		return nil, fail("account", "account is busy, please retry later", err)
	}
	return func() {
		accountRelease()
		userRelease()
	}, nil
}
