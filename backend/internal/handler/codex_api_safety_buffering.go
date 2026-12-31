package handler

import (
	"context"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// codexAPIAnswersModel reports whether this endpoint returns a model's answer.
// Compaction is left out: the upstream sends no Codex header with it.
func codexAPIAnswersModel(target string) bool {
	return strings.HasSuffix(target, "/responses")
}

// recordCodexAPISafetyBuffering stores whether an answer named a faster model.
func (h *OpenAIGatewayHandler) recordCodexAPISafetyBuffering(c *gin.Context, accountID int64, model, transport, fasterModel string, dropped bool) {
	if h.opsService == nil || model == "" {
		return
	}
	ctx := c.Request.Context()
	entry := service.CodexAPISafetyBuffering{
		AccountID:   accountID,
		Model:       model,
		Transport:   transport,
		FasterModel: fasterModel,
		Expected:    service.CodexAPIFasterModelExpected(model),
		Dropped:     dropped,
	}
	entry.RequestID, _ = ctx.Value(ctxkey.RequestID).(string)
	h.submitUsageRecordTask(ctx, func(recordCtx context.Context) {
		h.opsService.RecordCodexAPISafetyBuffering(recordCtx, entry)
	})
}

// codexAPIMetadataFasterModel reads a codex.response.metadata event, which is
// how a WebSocket turn gets the headers of its answer.
func codexAPIMetadataFasterModel(payload []byte) (value string, known bool) {
	if gjson.GetBytes(payload, "type").String() != "codex.response.metadata" {
		return "", false
	}
	headers := gjson.GetBytes(payload, "headers")
	if !headers.IsObject() {
		return "", false
	}
	headers.ForEach(func(name, header gjson.Result) bool {
		if !strings.EqualFold(name.String(), service.CodexAPIFasterModelHeader) {
			return true
		}
		value = header.String()
		return false
	})
	return value, true
}
