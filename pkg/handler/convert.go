package handler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-telegram/bot"

	"github.com/gythialy/magnet/pkg/constant"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"
)

const (
	// conversionSubmitTimeout bounds the Gotenberg submission. Gotenberg
	// answers a webhook request with 204 as soon as it has accepted the job, so
	// a healthy submission is fast; the bound keeps a wedged Gotenberg from
	// blocking the bot worker (or an HTTP request) for the client's full
	// three-minute timeout.
	conversionSubmitTimeout = 30 * time.Second

	// conversionFailureNoticeTimeout bounds the edit that replaces the
	// placeholder. It is short because it only needs to reach Telegram, and it
	// runs on a detached context so a cancelled caller does not leave the chat
	// staring at a "please wait" message forever.
	conversionFailureNoticeTimeout = 10 * time.Second

	// conversionCleanupTimeout bounds post-delivery placeholder cleanup; it is
	// long because deletes/edits must survive the upload retry window.
	conversionCleanupTimeout = 30 * time.Second
)

// ErrDomainNotAllowed reports a notice URL outside the configured server. Both
// callers turn it into a user-visible rejection, so the text is part of the
// contract rather than a diagnostic.
var ErrDomainNotAllowed = errors.New("URL domain is not allowed")

// StartConversion submits one asynchronous conversion and returns the request
// id the webhook will use to claim the result.
//
// It runs the same steps for the chat commands and the Mini App: enforce the
// notice host allow-list, derive the output file name, post the "please wait"
// placeholder, submit the job to Gotenberg, and record the request. The file
// itself still arrives out of band on POST /pdf/{id}; only the submission is
// synchronous, because the caller must learn whether the job was accepted (and
// the placeholder has to be swapped for a failure notice when it was not).
func (c *BotContext) StartConversion(ctx context.Context, chatID int64, noticeURL string,
	kind model.FileType, replyMessageID int,
) (string, error) {
	extension, label, ok := conversionFormat(kind)
	if !ok {
		return "", fmt.Errorf("unsupported conversion type %d", kind)
	}

	// Only notices from the configured server may be converted: the Mini App
	// hands the URL to Gotenberg and extractFileName fetches it, so this is
	// the one allow-list both entry points share.
	parsedURL, err := utils.ValidateNoticeURL(noticeURL, c.Config.MessageServerUrl)
	if err != nil {
		if errors.Is(err, utils.ErrNoticeURLHost) {
			return "", ErrDomainNotAllowed
		}
		return "", fmt.Errorf("parse notice url: %w", err)
	}

	// One fetch serves both the file name and the login-placeholder check:
	// the page is already being read, so a second request would only double
	// the load on the notice server.
	doc, fetchErr := fetchNoticePage(ctx, parsedURL, c.Config.MessageServerUrl)
	noticeTitle := ""
	fileName := ""
	if fetchErr != nil {
		c.Logger.Error().Stack().Err(fetchErr).Msg("derive conversion file name")
	} else {
		noticeTitle = fileNameFromNoticeTitle(doc, parsedURL)
		fileName = noticeTitle + extension
	}
	// A failed fetch proves nothing about the page, so it stays on the URL
	// path rather than blocking the conversion.
	loginGated := fetchErr == nil && isLoginGatedNoticeBody(noticeBodyText(doc))

	placeholder, err := c.Bot.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: chatID,
		Text:   fmt.Sprintf("Converting URL to %s(%s). Please wait...⌛", label, fileName),
	})
	if err != nil {
		c.Logger.Error().Stack().Err(err).Msg("send conversion placeholder")
		return "", fmt.Errorf("send conversion placeholder: %w", err)
	}

	request := model.RequestInfo{
		ChatId:         chatID,
		MessageId:      placeholder.ID,
		Message:        parsedURL.String(),
		ReplyMessageId: replyMessageID,
		FileName:       fileName,
		Type:           kind,
	}

	// Only a login-gated page takes the HTML path: Gotenberg converting the
	// URL would render the placeholder, while a normal page keeps the exact
	// page the URL conversion already produces.
	htmlContent := ""
	var assets []noticeAsset
	if loginGated {
		htmlContent, assets, _ = c.resolveNoticeHTML(ctx, doc, parsedURL.String())
		if htmlContent == "" {
			c.Logger.Debug().Str("url", parsedURL.String()).Msg("login-gated page not revealed; converting url")
		}
	}

	submitCtx, cancel := context.WithTimeout(ctx, conversionSubmitTimeout)
	defer cancel()

	requestID, err := c.submitConversion(submitCtx, kind, request.Message, htmlContent, assets)
	if err != nil {
		c.Logger.Error().Stack().Err(err).Msg("submit conversion")
		_ = c.editConversionFailure(ctx, chatID, placeholder.ID, label, conversionFailureNoticeTimeout)
		return "", fmt.Errorf("submit conversion: %w", err)
	}

	c.Store.Set(requestID, request, DefaultCacheDuration)
	return requestID, nil
}

// submitConversion asks Gotenberg to convert one notice into the requested
// type. A non-empty htmlContent means the caller already revealed a full
// document for a login-gated page, so the HTML form is used with its
// attached stylesheets; the empty form keeps the historical URL conversion
// untouched. The switch mirrors the two conversion kinds exactly; an
// unknown kind is a programming error rather than a conversion that
// silently never starts.
func (c *BotContext) submitConversion(ctx context.Context, kind model.FileType, noticeURL, htmlContent string, assets []noticeAsset) (string, error) {
	switch kind {
	case model.PDF:
		if htmlContent != "" {
			return c.Gotenberg.HtmlToPDFWithAssets(ctx, htmlContent, assets)
		}
		return c.Gotenberg.URLToPDF(ctx, noticeURL)
	case model.IMG:
		if htmlContent != "" {
			return c.Gotenberg.HtmlToImageWithAssets(ctx, htmlContent, assets)
		}
		return c.Gotenberg.URLToImage(ctx, noticeURL)
	default:
		return "", fmt.Errorf("unsupported conversion type %d", kind)
	}
}

// conversionFormat maps a conversion kind to its file extension and the label
// shown in the placeholder. Keeping the two together stops the command and the
// Mini App from drifting to different wording or file types.
func conversionFormat(kind model.FileType) (extension, label string, ok bool) {
	switch kind {
	case model.PDF:
		return constant.PDFExtension, "PDF", true
	case model.IMG:
		return constant.ImgExtension, "IMG", true
	default:
		return "", "", false
	}
}

// errUnsupportedWebhookType is returned in place of a file when a webhook
// request carries a type the delivery switch does not know.
var errUnsupportedWebhookType = errors.New("unsupported webhook conversion type")

// editConversionFailure replaces the placeholder with the shared failure
// notice on a detached context bounded by timeout. It returns the edit error
// so delivery cleanup can join it with a refused delete; the submission
// caller ignores it, keeping that edit best effort.
func (c *BotContext) editConversionFailure(ctx context.Context, chatID int64, messageID int, label string, timeout time.Duration) error {
	editCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	_, err := c.Bot.EditMessageText(editCtx, &bot.EditMessageTextParams{
		ChatID:    chatID,
		MessageID: messageID,
		Text:      fmt.Sprintf("Converting to %s failed. Please try again later.", label),
	})
	if err != nil {
		c.Logger.Error().Stack().Err(err).Msg("edit conversion failure message")
	}
	return err
}
