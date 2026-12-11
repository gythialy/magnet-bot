package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gythialy/magnet/pkg/config"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"
	"github.com/rs/zerolog"
)

func newTestWebhooker() *webhooker {
	nopLogger := zerolog.Nop()
	return newWebhooker(&BotContext{
		Logger: &utils.Logger{Logger: &nopLogger},
		Config: &config.ServiceConfig{PDF: &config.PDFServiceConfig{}},
		Store:  NewStore[model.RequestInfo](),
	})
}

// TestWebhookRouting pins the route pattern: the request id is a path value and
// an unknown id is rejected before the body is read.
func TestWebhookRouting(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pdf/{id}", newTestWebhooker().WebhookHandler)

	t.Run("unknown request id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pdf/unknown", strings.NewReader("payload"))
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
	})

	t.Run("wrong method", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pdf/unknown", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("token mismatch", func(t *testing.T) {
		wh := newTestWebhooker()
		wh.ctx.Config.PDF.WebhookToken = "secret"
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pdf/unknown", strings.NewReader("payload"))
		wh.WebhookHandler(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
		}
	})
}

// TestWebhookDeliverSuccess pins the happy path: the placeholder is deleted
// and the converted file is sent for both kinds.
func TestWebhookDeliverSuccess(t *testing.T) {
	tests := []struct {
		name     string
		kind     model.FileType
		method   string
		fileName string
	}{
		{name: "pdf", kind: model.PDF, method: "sendDocument", fileName: "notice.pdf"},
		{name: "img", kind: model.IMG, method: "sendPhoto", fileName: "notice.png"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telegram := newFakeTelegram(t)
			gotenberg := newFakeGotenberg(t)
			botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
			webhooker := newWebhooker(botContext)

			webhooker.deliver(model.RequestInfo{
				ChatId:         testConversionChatID,
				MessageId:      testConversionMessageID,
				Message:        "https://notice.example/42",
				FileName:       tt.fileName,
				Type:           tt.kind,
				ReplyMessageId: testConversionReplyID,
			}, []byte("converted-bytes"))

			deletes := telegram.ofMethod("deleteMessage")
			if len(deletes) != 1 {
				t.Fatalf("deleteMessage calls = %d, want 1 on a clean delivery", len(deletes))
			}
			if got := deletes[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
				t.Errorf("delete chat_id = %q, want %d", got, testConversionChatID)
			}
			if got := deletes[0].form.Get("message_id"); got != fmt.Sprint(testConversionMessageID) {
				t.Errorf("delete message_id = %q, want %d", got, testConversionMessageID)
			}

			sent := telegram.ofMethod(tt.method)
			if len(sent) != 1 {
				t.Fatalf("%s calls = %d, want 1", tt.method, len(sent))
			}
			if got := sent[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
				t.Errorf("send chat_id = %q, want %d", got, testConversionChatID)
			}
			if edits := telegram.ofMethod("editMessageText"); len(edits) != 0 {
				t.Fatalf("editMessageText calls = %d, want 0 on success", len(edits))
			}
		})
	}
}

// TestWebhookDeliverRetriesDeleteAfterSend proves a delete Telegram refused
// before the upload is retried once the file is on its way, so a successful
// conversion never leaves the placeholder behind.
func TestWebhookDeliverRetriesDeleteAfterSend(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failFirstForMethod("deleteMessage")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) < 2 {
		t.Fatalf("deleteMessage calls = %d, want at least 2 (initial attempt plus retry)", len(deletes))
	}
	if sent := telegram.ofMethod("sendPhoto"); len(sent) != 1 {
		t.Fatalf("sendPhoto calls = %d, want 1", len(sent))
	}
	if edits := telegram.ofMethod("editMessageText"); len(edits) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 when the retry deletes the placeholder", len(edits))
	}
}

// TestWebhookDeliverPersistentDeleteFailureEditsPlaceholder proves that when
// both deletes are refused the placeholder is edited to a short note instead
// of keeping the stale "please wait" text.
func TestWebhookDeliverPersistentDeleteFailureEditsPlaceholder(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failForMethod("deleteMessage")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.pdf",
		Type:           model.PDF,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) < 2 {
		t.Fatalf("deleteMessage calls = %d, want at least 2 (initial attempt plus retry)", len(deletes))
	}
	if sent := telegram.ofMethod("sendDocument"); len(sent) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1", len(sent))
	}
	edits := telegram.ofMethod("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 fallback note", len(edits))
	}
	if got := edits[0].form.Get("text"); got != "Converted file sent above." {
		t.Fatalf("fallback text = %q, want %q", got, "Converted file sent above.")
	}
	if got := edits[0].form.Get("message_id"); got != fmt.Sprint(testConversionMessageID) {
		t.Fatalf("fallback edit message_id = %q, want %d", got, testConversionMessageID)
	}
	if got := edits[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
		t.Fatalf("fallback edit chat_id = %q, want %d", got, testConversionChatID)
	}
}

// TestWebhookDeliverSendFailureEditsPlaceholder proves a rejected upload swaps
// the placeholder for the shared failure notice instead of stranding it.
func TestWebhookDeliverSendFailureEditsPlaceholder(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failForMethod("sendPhoto")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	edits := telegram.ofMethod("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 failure notice", len(edits))
	}
	const wantText = "Converting to IMG failed. Please try again later."
	if got := edits[0].form.Get("text"); got != wantText {
		t.Fatalf("failure text = %q, want %q", got, wantText)
	}
	if got := edits[0].form.Get("message_id"); got != fmt.Sprint(testConversionMessageID) {
		t.Fatalf("failure edit message_id = %q, want %d", got, testConversionMessageID)
	}
	if got := edits[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
		t.Fatalf("failure edit chat_id = %q, want %d", got, testConversionChatID)
	}
}

// TestWebhookDeliverDeleteAndEditFailureDoesNotPanic proves the last-resort
// joined-error log path is reached when Telegram refuses both deletes and
// the fallback edit.
func TestWebhookDeliverDeleteAndEditFailureDoesNotPanic(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failForMethod("deleteMessage")
	telegram.failForMethod("editMessageText")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) < 2 {
		t.Fatalf("deleteMessage calls = %d, want at least 2", len(deletes))
	}
	if edits := telegram.ofMethod("editMessageText"); len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 fallback attempt", len(edits))
	}
}

// TestWebhookHandlerStoreMissRetriesUntilSet proves a callback racing ahead
// of Store.Set is waited out briefly instead of being answered 404.
func TestWebhookHandlerStoreMissRetriesUntilSet(t *testing.T) {
	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	botContext.Config.PDF = &config.PDFServiceConfig{}
	webhooker := newWebhooker(botContext)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pdf/{id}", webhooker.WebhookHandler)

	const requestID = "race-before-set"
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pdf/"+requestID, strings.NewReader("converted-bytes"))
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("webhook status = %d, want %d", rec.Code, http.StatusOK)
		}
	}()

	// The handler polls the store, so a Set inside the retry window is seen.
	time.Sleep(100 * time.Millisecond)
	botContext.Store.Set(requestID, model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, time.Minute)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook handler did not return after the store was populated")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sent := telegram.ofMethod("sendPhoto"); len(sent) == 1 {
			if got := sent[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
				t.Fatalf("sendPhoto chat_id = %q, want %d", got, testConversionChatID)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("deliver did not send after the store miss retry")
}

// TestWebhookDeliverWaitsForWorker proves a full pool queues the delivery
// instead of dropping it: once a slot frees up the file is still sent.
func TestWebhookDeliverWaitsForWorker(t *testing.T) {
	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	for range webhookMaxWorkers {
		webhooker.sem <- struct{}{}
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		for range webhookMaxWorkers {
			<-webhooker.sem
		}
	}()

	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.pdf",
		Type:           model.PDF,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if sent := telegram.ofMethod("sendDocument"); len(sent) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1 after a worker freed up", len(sent))
	}
	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) == 0 {
		t.Fatal("deleteMessage calls = 0, want the queued delivery to clean up")
	}
}

// TestWebhookDeliverPoolTimeoutDeletesPlaceholder proves a delivery that
// waited out a full pool still removes the placeholder when the first delete
// succeeds: there is no converted file to announce, so no edit follows.
func TestWebhookDeliverPoolTimeoutDeletesPlaceholder(t *testing.T) {
	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)
	webhooker.deliveryTimeout = time.Millisecond

	for range webhookMaxWorkers {
		webhooker.sem <- struct{}{}
	}
	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.pdf",
		Type:           model.PDF,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	deletes := telegram.ofMethod("deleteMessage")
	if len(deletes) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 on pool timeout", len(deletes))
	}
	if got := deletes[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
		t.Errorf("delete chat_id = %q, want %d", got, testConversionChatID)
	}
	if got := deletes[0].form.Get("message_id"); got != fmt.Sprint(testConversionMessageID) {
		t.Errorf("delete message_id = %q, want %d", got, testConversionMessageID)
	}
	if edits := telegram.ofMethod("editMessageText"); len(edits) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 when the timeout delete succeeds", len(edits))
	}
}

// TestWebhookDeliverPoolTimeoutDeleteFailureEditsPlaceholder proves the
// timeout path falls back to the failure notice when its delete is refused.
func TestWebhookDeliverPoolTimeoutDeleteFailureEditsPlaceholder(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failForMethod("deleteMessage")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)
	webhooker.deliveryTimeout = time.Millisecond

	for range webhookMaxWorkers {
		webhooker.sem <- struct{}{}
	}
	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 on pool timeout", len(deletes))
	}
	edits := telegram.ofMethod("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 failure notice", len(edits))
	}
	const wantText = "Converting to IMG failed. Please try again later."
	if got := edits[0].form.Get("text"); got != wantText {
		t.Fatalf("failure text = %q, want %q", got, wantText)
	}
	if got := edits[0].form.Get("message_id"); got != fmt.Sprint(testConversionMessageID) {
		t.Fatalf("failure edit message_id = %q, want %d", got, testConversionMessageID)
	}
	if got := edits[0].form.Get("chat_id"); got != fmt.Sprint(testConversionChatID) {
		t.Fatalf("failure edit chat_id = %q, want %d", got, testConversionChatID)
	}
}

// TestWebhookDeliverDeleteAndEditFailureDoesNotPanicAfterPoolTimeout proves
// the timeout path joins a refused delete and a refused failure edit in its
// log instead of panicking.
func TestWebhookDeliverTimeoutDeleteAndEditFailureDoesNotPanic(t *testing.T) {
	telegram := newFakeTelegram(t)
	telegram.failForMethod("deleteMessage")
	telegram.failForMethod("editMessageText")
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)
	webhooker.deliveryTimeout = time.Millisecond

	for range webhookMaxWorkers {
		webhooker.sem <- struct{}{}
	}
	webhooker.deliver(model.RequestInfo{
		ChatId:         testConversionChatID,
		MessageId:      testConversionMessageID,
		Message:        "https://notice.example/42",
		FileName:       "notice.png",
		Type:           model.IMG,
		ReplyMessageId: testConversionReplyID,
	}, []byte("converted-bytes"))

	if deletes := telegram.ofMethod("deleteMessage"); len(deletes) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 on pool timeout", len(deletes))
	}
	if edits := telegram.ofMethod("editMessageText"); len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 failure edit attempt", len(edits))
	}
}

// TestWebhookDeliverWaitsWhileFull proves a delivery queues behind a full
// pool instead of being dropped: nothing is sent or edited while it waits,
// and releasing one slot lets it deliver.
func TestWebhookDeliverWaitsWhileFull(t *testing.T) {
	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	webhooker := newWebhooker(botContext)

	for range webhookMaxWorkers {
		webhooker.sem <- struct{}{}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		webhooker.deliver(model.RequestInfo{
			ChatId:         testConversionChatID,
			MessageId:      testConversionMessageID,
			Message:        "https://notice.example/42",
			FileName:       "notice.png",
			Type:           model.IMG,
			ReplyMessageId: testConversionReplyID,
		}, []byte("converted-bytes"))
	}()

	select {
	case <-done:
		t.Fatal("deliver returned while the pool was still full")
	case <-time.After(150 * time.Millisecond):
	}
	if sent := telegram.ofMethod("sendPhoto"); len(sent) != 0 {
		t.Fatalf("sendPhoto calls = %d while queued, want 0", len(sent))
	}
	if edits := telegram.ofMethod("editMessageText"); len(edits) != 0 {
		t.Fatalf("editMessageText calls = %d while queued, want 0", len(edits))
	}

	<-webhooker.sem
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deliver did not finish after a worker freed up")
	}
	if sent := telegram.ofMethod("sendPhoto"); len(sent) != 1 {
		t.Fatalf("sendPhoto calls = %d, want 1 after a worker freed up", len(sent))
	}
}
