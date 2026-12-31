package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// CodexAPIFasterModelHeader names the model the upstream offers as the faster
// one for the model that is answering. A response header over HTTP, an entry of
// the codex.response.metadata event on a WebSocket.
const CodexAPIFasterModelHeader = "x-codex-safety-buffering-faster-model"

// CodexAPIFasterModelExpected reports whether an answer of this model normally
// comes with CodexAPIFasterModelHeader. The luna models are the faster ones,
// gpt-reserve is one of them ("Luna Reserve" in Codex), and the automatic review
// model has none either.
func CodexAPIFasterModelExpected(model string) bool {
	model = strings.ToLower(model)
	return model != "" && model != "codex-auto-review" && model != "gpt-reserve" && !strings.Contains(model, "luna")
}

// CodexAPIFasterModel reads the header of an HTTP answer. known is false when
// the answer carries no Codex header at all, which says nothing about the model:
// some endpoints and older gateways pass none on.
func CodexAPIFasterModel(header http.Header) (value string, known bool) {
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-codex-") {
			return header.Get(CodexAPIFasterModelHeader), true
		}
	}
	return "", false
}

// CodexAPISafetyBuffering is what one upstream answer said.
type CodexAPISafetyBuffering struct {
	AccountID   int64
	Model       string
	Transport   string // "http", "ws", or "ws_http" for a WebSocket turn sent over HTTP
	FasterModel string
	Expected    bool
	Dropped     bool
	RequestID   string
}

// SettingKeyCodexAPIDropWithoutFasterModel set to "true" makes an answer that
// should name a faster model and does not go to another account instead of the
// client. It is read for each such answer, so it takes effect at once.
const SettingKeyCodexAPIDropWithoutFasterModel = "codex_api_drop_without_faster_model"

// DropCodexAPIAnswerWithoutFasterModel reports whether an answer of this model
// that names no faster model is to be dropped.
func (s *OpsService) DropCodexAPIAnswerWithoutFasterModel(ctx context.Context, model string) bool {
	if s == nil || s.settingRepo == nil || !CodexAPIFasterModelExpected(model) {
		return false
	}
	value, err := s.settingRepo.GetValue(ctx, SettingKeyCodexAPIDropWithoutFasterModel)
	return err == nil && value == "true"
}

type codexAPISafetyBufferingStore interface {
	InsertCodexAPISafetyBuffering(context.Context, CodexAPISafetyBuffering) error
}

// RecordCodexAPISafetyBuffering stores one answer for monitoring. It is written
// whether or not error monitoring is on.
func (s *OpsService) RecordCodexAPISafetyBuffering(ctx context.Context, entry CodexAPISafetyBuffering) {
	if s == nil {
		return
	}
	store, ok := s.opsRepo.(codexAPISafetyBufferingStore)
	if !ok {
		return
	}
	if err := store.InsertCodexAPISafetyBuffering(ctx, entry); err != nil {
		logger.L().Warn("codex_api.safety_buffering_record_failed", zap.Int64("account_id", entry.AccountID), zap.Error(err))
	}
}
