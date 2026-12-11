package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/gythialy/magnet/pkg/model"
)

const (
	webhookMaxBodyBytes = 20 << 20 // 20MB, matching Telegram document upload limit
	webhookMaxWorkers   = 10
	// webhookDeliveryTimeout bounds how long a queued delivery waits for a
	// free worker; beyond it the placeholder is edited instead of dropped.
	webhookDeliveryTimeout = 30 * time.Second
)

type webhooker struct {
	ctx *BotContext
	sem chan struct{}
}

func newWebhooker(ctx *BotContext) *webhooker {
	return &webhooker{ctx: ctx, sem: make(chan struct{}, webhookMaxWorkers)}
}

// WebhookHandler receives the converted file of one conversion request. The
// request id is the {id} path wildcard, so an unknown id is rejected before
// its body is read.
func (wh *webhooker) WebhookHandler(w http.ResponseWriter, r *http.Request) {
	if token := wh.ctx.Config.PDF.WebhookToken; token != "" && r.URL.Query().Get("token") != token {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	requestID := r.PathValue("id")
	req, found := wh.ctx.Store.Get(requestID)
	if !found {
		wh.ctx.Logger.Error().Str("requestId", requestID).Msg("Chat ID not found for request")
		http.Error(w, "Chat ID not found", http.StatusNotFound)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, webhookMaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		wh.ctx.Logger.Error().Stack().Err(err).Msg("")
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}

	go wh.deliver(req, body)
	w.WriteHeader(http.StatusOK)
}

// deliver replaces the "please wait" message with the converted file.
func (wh *webhooker) deliver(req model.RequestInfo, data []byte) {
	// Queue instead of dropping: a full pool is a busy machine, not a dead
	// conversion, and the placeholder must not outlive a file that arrived.
	timer := time.NewTimer(webhookDeliveryTimeout)
	defer timer.Stop()
	select {
	case wh.sem <- struct{}{}:
		defer func() { <-wh.sem }()
	case <-timer.C:
		wh.ctx.Logger.Error().Int64("chatId", req.ChatId).Int("type", int(req.Type)).
			Msg("webhook worker pool full, giving up delivery")
		wh.editDeliveryFailure(req)
		return
	}

	ctx := wh.ctx.context()
	deleted := wh.deletePlaceholder(ctx, req.ChatId, req.MessageId)

	// Telegram rejects reply_parameters carrying message_id 0, and a
	// conversion started from the Mini App has no command message to answer.
	// Sending no reply at all is the only valid shape for that case; sending
	// one anyway would make Telegram reject the upload and lose the file.
	var replyParameters *models.ReplyParameters
	if req.ReplyMessageId > 0 {
		replyParameters = &models.ReplyParameters{MessageID: req.ReplyMessageId}
	}

	var sendErr error
	switch req.Type {
	case model.PDF:
		_, sendErr = wh.ctx.Bot.SendDocument(ctx, &bot.SendDocumentParams{
			ChatID: req.ChatId,
			Document: &models.InputFileUpload{
				Filename: req.FileName,
				Data:     bytes.NewReader(data),
			},
			Caption:         req.Message,
			ReplyParameters: replyParameters,
		})
	case model.IMG:
		_, sendErr = wh.ctx.Bot.SendPhoto(ctx, &bot.SendPhotoParams{
			ChatID: req.ChatId,
			Photo: &models.InputFileUpload{
				Filename: req.FileName,
				Data:     bytes.NewReader(data),
			},
			Caption:         req.Message,
			ReplyParameters: replyParameters,
		})
	default:
		sendErr = errUnsupportedWebhookType
	}

	if sendErr != nil {
		wh.ctx.Logger.Error().Stack().Err(sendErr).Msg("send converted file")
		wh.editDeliveryFailure(req)
		return
	}

	// A delete Telegram refused before the upload may only have been
	// transient; retrying once the file is on its way keeps a successful
	// conversion from leaving the "please wait" message behind.
	if !deleted && !wh.deletePlaceholder(ctx, req.ChatId, req.MessageId) {
		wh.ctx.Logger.Error().Int64("chatId", req.ChatId).Int("messageId", req.MessageId).
			Msg("delete placeholder message failed twice")
		wh.editPlaceholderText(req.ChatId, req.MessageId, "Converted file sent above.")
	}
}

// editDeliveryFailure swaps the placeholder for the shared failure notice.
func (wh *webhooker) editDeliveryFailure(req model.RequestInfo) {
	_, label, ok := conversionFormat(req.Type)
	if !ok {
		wh.ctx.Logger.Error().Int("type", int(req.Type)).Msg("edit delivery failure for unknown type")
		label = ""
	}
	wh.ctx.editConversionFailure(wh.ctx.context(), req.ChatId, req.MessageId, label)
}

// editPlaceholderText is the last resort when a delivered placeholder cannot
// be deleted: a short note beats the stale "please wait" text.
func (wh *webhooker) editPlaceholderText(chatID int64, messageID int, text string) {
	editCtx, cancel := context.WithTimeout(context.WithoutCancel(wh.ctx.context()), conversionFailureNoticeTimeout)
	defer cancel()

	if _, err := wh.ctx.Bot.EditMessageText(editCtx, &bot.EditMessageTextParams{
		ChatID:    chatID,
		MessageID: messageID,
		Text:      text,
	}); err != nil {
		wh.ctx.Logger.Error().Stack().Err(err).Msg("edit delivered placeholder")
	}
}

// deletePlaceholder removes the placeholder on a detached context so a
// cancelled caller cannot swallow the cleanup.
func (wh *webhooker) deletePlaceholder(ctx context.Context, chatID int64, messageID int) bool {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), conversionFailureNoticeTimeout)
	defer cancel()

	if _, err := wh.ctx.Bot.DeleteMessage(deleteCtx, &bot.DeleteMessageParams{
		ChatID:    chatID,
		MessageID: messageID,
	}); err != nil {
		wh.ctx.Logger.Error().Stack().Err(err).Msg("delete placeholder message")
		return false
	}
	return true
}
