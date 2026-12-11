package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	webhookDeliveryTimeout  = 30 * time.Second
	webhookStoreRetryWindow = 2 * time.Second
	webhookStoreRetryStep   = 20 * time.Millisecond
)

type webhooker struct {
	ctx             *BotContext
	sem             chan struct{}
	deliveryTimeout time.Duration
}

func newWebhooker(ctx *BotContext) *webhooker {
	return &webhooker{ctx: ctx, sem: make(chan struct{}, webhookMaxWorkers), deliveryTimeout: webhookDeliveryTimeout}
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
	// The callback can race ahead of Store.Set in StartConversion. Blocking
	// this handler for up to the retry window keeps that race from turning
	// into a 404 that loses the converted file; the short wait is cheaper
	// than asking Gotenberg to retry a delivery it considers complete.
	for remaining := webhookStoreRetryWindow; !found && remaining > 0; remaining -= webhookStoreRetryStep {
		time.Sleep(webhookStoreRetryStep)
		req, found = wh.ctx.Store.Get(requestID)
	}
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
	timer := time.NewTimer(wh.deliveryTimeout)
	defer timer.Stop()
	select {
	case wh.sem <- struct{}{}:
		defer func() { <-wh.sem }()
	case <-timer.C:
		// The placeholder has not been touched yet, so try one delete before
		// falling back to the failure edit.
		if err := wh.deletePlaceholderOnce(req.ChatId, req.MessageId); err != nil {
			if editErr := wh.editDeliveryFailure(req); editErr != nil {
				wh.ctx.Logger.Error().Int64("chatId", req.ChatId).Int("messageId", req.MessageId).Int("type", int(req.Type)).
					Err(errors.Join(
						fmt.Errorf("delete placeholder on pool timeout: %w", err),
						fmt.Errorf("edit delivery failure on pool timeout: %w", editErr),
					)).Msg("pool timeout cleanup failed")
			}
		}
		return
	}

	ctx := wh.ctx.context()
	deleted := wh.deletePlaceholderOnce(req.ChatId, req.MessageId) == nil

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
		_ = wh.editDeliveryFailure(req)
		return
	}

	// A delete Telegram refused before the upload may only have been
	// transient; retrying once the file is on its way keeps a successful
	// conversion from leaving the "please wait" message behind.
	if !deleted {
		if err := wh.deletePlaceholder(req.ChatId, req.MessageId); err != nil {
			wh.ctx.Logger.Error().Int64("chatId", req.ChatId).Int("messageId", req.MessageId).Int("type", int(req.Type)).
				Err(err).Msg("placeholder cleanup failed")
		}
	}
}

// editDeliveryFailure swaps the placeholder for the shared failure notice.
// It uses cleanupCtx so the edit gets the same detached 30s window as the
// delivered-placeholder cleanup instead of the shorter submission-failure
// window, while keeping the failure text defined in one place.
func (wh *webhooker) editDeliveryFailure(req model.RequestInfo) error {
	_, label, ok := conversionFormat(req.Type)
	if !ok {
		wh.ctx.Logger.Error().Int("type", int(req.Type)).Msg("edit delivery failure for unknown type")
		label = ""
	}
	return wh.ctx.editConversionFailure(wh.ctx.context(), req.ChatId, req.MessageId, label, conversionCleanupTimeout)
}

// cleanupCtx detaches cleanup from cancellation and gives it the long
// post-delivery window; it is the shared parent for deletes and fallback edits.
func (wh *webhooker) cleanupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(wh.ctx.context()), conversionCleanupTimeout)
}

// deletePlaceholder retries one delete, then edits the placeholder as a
// fallback. It returns the joined failure when both paths are refused.
func (wh *webhooker) deletePlaceholder(chatID int64, messageID int) error {
	if err := wh.deletePlaceholderOnce(chatID, messageID); err != nil {
		if editErr := wh.editPlaceholderText(chatID, messageID, "Converted file sent above."); editErr != nil {
			return errors.Join(err, editErr)
		}
	}
	return nil
}

// editPlaceholderText is the last resort when a delivered placeholder cannot
// be deleted: a short note beats the stale "please wait" text.
func (wh *webhooker) editPlaceholderText(chatID int64, messageID int, text string) error {
	editCtx, cancel := wh.cleanupCtx()
	defer cancel()

	_, err := wh.ctx.Bot.EditMessageText(editCtx, &bot.EditMessageTextParams{
		ChatID:    chatID,
		MessageID: messageID,
		Text:      text,
	})
	return err
}

func (wh *webhooker) deletePlaceholderOnce(chatID int64, messageID int) error {
	deleteCtx, cancel := wh.cleanupCtx()
	defer cancel()

	_, err := wh.ctx.Bot.DeleteMessage(deleteCtx, &bot.DeleteMessageParams{
		ChatID:    chatID,
		MessageID: messageID,
	})
	return err
}
