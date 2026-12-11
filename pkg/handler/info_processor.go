package handler

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/rule"
	"github.com/gythialy/magnet/pkg/utils"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/panjf2000/ants/v2"
	"golang.org/x/sync/errgroup"
)

const (
	poolSize = 10
	// projectContentSem bounds how many per-project renderings run at once,
	// keeping the fan-out bounded instead of spawning one goroutine per
	// project.
	projectContentSem = 5
)

// ProcessData holds the data for processing
type ProcessData struct {
	UserId       int64
	ProjectRules []*rule.ComplexRule
	AlarmKeyword []string
	Projects     []*Project
	Alarms       []*model.Alarm
	IsForced     bool
}

type InfoProcessor struct {
	ctx          *BotContext
	pool         *ants.PoolWithFunc
	crawler      *Crawler
	urlLocks     *KeyedLock // in-process guard for project URLs
	pushPipeline *PushPipeline
}

func NewInfoProcessor(ctx *BotContext) (*InfoProcessor, error) {
	processor := &InfoProcessor{
		ctx:          ctx,
		crawler:      NewCrawler(ctx),
		urlLocks:     NewKeyedLock(),
		pushPipeline: NewPushPipeline(),
	}

	pool, err := ants.NewPoolWithFunc(poolSize, processor.Handler)
	if err != nil {
		return nil, err
	}
	processor.pool = pool
	return processor, nil
}

func (r *InfoProcessor) Process() {
	projects := r.crawler.Projects()
	for _, data := range r.config() {
		data.Projects = projects
		data.Alarms = r.crawler.Alarms(data.AlarmKeyword, data.UserId)
		data.IsForced = false
		if err := r.pool.Invoke(data); err != nil {
			r.ctx.Logger.Error().Stack().Err(err).Msg("")
		}
	}
}

func (r *InfoProcessor) Get(userId int64) {
	// /retry is administrator-triggered, but the target account still has to be
	// allowed: re-pushing to a revoked user would bypass the same gate the
	// scheduled sweep applies and would hand notices to someone who may no
	// longer use the bot. Check before crawling and before touching the pool,
	// so a rejected request costs one cache lookup and nothing else.
	if backgroundAccessEnforced() && !dal.User.IsAllowed(userId) {
		r.ctx.Logger.Debug().
			Int64("chatId", userId).
			Msg("skip forced push for user without access")
		return
	}

	results := r.crawler.Projects()
	if len(results) == 0 {
		return
	}
	data := r.get(userId)
	data.Projects = results
	data.IsForced = true
	if err := r.pool.Invoke(data); err != nil {
		r.ctx.Logger.Error().Stack().Err(err).Msg("")
	}
}

func (r *InfoProcessor) Release() {
	r.pool.Release()
}

// backgroundAccessEnforced reports whether this database carries the
// access-control schema, i.e. whether a denied IsAllowed decision is an
// authoritative "no" rather than "the access tables do not exist".
//
// Databases created before #412 (and narrow fixtures that migrate only the
// tables they exercise) have no users/settings tables. There was no access
// control to honour in that state, so background work keeps its historical
// behaviour — everyone is served — exactly like access mode "off". Production
// migrations create the schema before the bot starts, so this fallback cannot
// weaken a real deployment.
//
// A missing mode row is not an error (GetSetting reports ok=false), so only a
// driver-level "table does not exist" error selects the fallback. Any other
// read failure keeps enforcement on: a transient database problem must not
// silently open the bot.
func backgroundAccessEnforced() bool {
	_, _, err := dal.GetSetting(model.SettingAccessMode)
	if err == nil {
		return true
	}
	return !isMissingTable(err)
}

// isMissingTable recognises the driver errors that mean the table has never
// been migrated. The match is deliberately narrow: treating any read failure as
// "no schema" would turn a database outage into an open gate.
func isMissingTable(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no such table") ||
		strings.Contains(message, "doesn't exist")
}

func (r *InfoProcessor) config() map[int64]ProcessData {
	ids := dal.Keyword.Ids()
	m := make(map[int64]ProcessData, len(ids))
	enforced := backgroundAccessEnforced()
	skipped := 0
	for _, id := range ids {
		if _, ok := m[id]; ok {
			continue
		}
		// Keywords survive a revoke, so the scheduled sweep must re-check
		// access here instead of trusting the rows. This is the single entry
		// point for unattended pushes: filtering before r.get means a blocked
		// account costs one cached lookup rather than a keyword expansion.
		if enforced && !dal.User.IsAllowed(id) {
			skipped++
			continue
		}
		m[id] = r.get(id)
	}

	// One summary line per run keeps a large deployment observable without
	// logging every filtered user on every cycle.
	if skipped > 0 {
		r.ctx.Logger.Debug().
			Int("skipped", skipped).
			Int("users", len(ids)).
			Msg("skipped users without access")
	}

	return m
}

func (r *InfoProcessor) get(id int64) ProcessData {
	keywords := dal.Keyword.GetByUserIdAndType(id, model.PROJECT)
	rules := make([]*rule.ComplexRule, 0, len(keywords))
	for _, kw := range keywords {
		if cr := rule.NewComplexRule(kw); cr != nil {
			rules = append(rules, cr)
		}
	}
	rule.SortComplexRules(rules)
	return ProcessData{
		UserId:       id,
		ProjectRules: rules,
		AlarmKeyword: dal.Keyword.GetKeywords(id, model.ALARM),
	}
}

// shouldSkipProcessing is the render-time pre-filter for project URLs. It is
// deliberately NOT the authority: its checks (in-process lock + IsUrlExist)
// only avoid spending CPU on rendering something that is already handled or
// in flight. The actual at-most-once guarantee comes from the DB claim
// (InsertIfAbsent) performed later by the PushPipeline — a stale pre-filter
// pass can only waste a render, never cause a duplicate push.
//
// On success (skip=false) the in-process lock is held until the caller
// finishes with the URL (see releaseLock), so a concurrent invocation in the
// same process cannot double-render.
func (r *InfoProcessor) shouldSkipProcessing(userId int64, url string, isForced bool) (skip bool, err error) {
	lockKey := fmt.Sprintf("%d:%s", userId, url)

	// Check if URL is already being processed in this process.
	if !r.urlLocks.TryLock(lockKey) {
		return true, nil // URL is being processed, skip it
	}

	// If not forced, check if URL exists in the database.
	if !isForced {
		exists, err := dal.History.IsUrlExist(userId, url)
		if err != nil {
			r.urlLocks.Unlock(lockKey)
			return false, err
		}
		if exists {
			r.urlLocks.Unlock(lockKey)
			return true, nil // URL already exists in DB, skip it
		}
	}

	return false, nil
}

func (r *InfoProcessor) releaseLock(userId int64, url string) {
	r.urlLocks.Unlock(fmt.Sprintf("%d:%s", userId, url))
}

// contentResult holds the outcome of a single project's message rendering.
type contentResult struct {
	chunks []string
	total  int
}

func (r *InfoProcessor) Handler(i any) {
	pd, ok := i.(ProcessData)
	if !ok {
		return
	}
	// Run the two pipelines concurrently so alarm notifications do not wait
	// behind a large project batch. Both pipelines are safe to run in
	// parallel: the PushPipeline's keyed lock is concurrent-safe, and the two
	// handle sets never share a key (projects carry no Key, the pre-filter
	// lock only guards project URLs).
	var wg sync.WaitGroup
	wg.Go(func() { r.processProjects(pd) })
	wg.Go(func() { r.processAlarms(pd) })
	wg.Wait()
}

// projectPushState 汇聚一个用户一轮 project 推送的共享状态，由 PushPipeline
// 串行消费，因此各字段无需并发保护。
type projectPushState struct {
	userId       int64
	isForced     bool
	now          time.Time
	failed       []string
	filterFailed map[string]*Project
	processedURL []*model.History
}

// processProjects handles the project-notice pipeline for one user: filter by
// keyword rules, render matched content, then push each URL through the
// PushPipeline skeleton. The DB primary key (user_id, url) acts as a
// distributed lock: only the invocation that actually inserts the history row
// may send, so concurrent runs — even multiple bot instances — can never push
// the same project twice. A fully failed send rolls the claim back so the
// next run retries. The forced path (/retry) bypasses the claim on purpose.
func (r *InfoProcessor) processProjects(pd ProcessData) {
	historyDao := dal.History
	projects := NewProjects(r.ctx, pd.Projects, pd.ProjectRules).Filter()
	logger := r.ctx.Logger
	st := &projectPushState{
		userId:       pd.UserId,
		isForced:     pd.IsForced,
		now:          time.Now(),
		failed:       []string{"failed:"},
		filterFailed: make(map[string]*Project),
	}

	// Filter out URLs that were already processed or are being processed by
	// another worker, so we only render new content.
	var pending []*Project
	for _, project := range projects {
		shouldSkip, err := r.shouldSkipProcessing(st.userId, project.Pageurl, pd.IsForced)
		if err != nil {
			logger.Error().Stack().Err(err).Msg("check url processing failed")
			continue
		}
		if shouldSkip {
			logger.Debug().Msgf("URL %s is already processed or being processed, skipping", project.ShortTitle)
			continue
		}
		pending = append(pending, project)
	}

	// Rendering is CPU heavy, so render the pending projects concurrently
	// with a bounded fan-out instead of blocking on each project in turn.
	results := make([]contentResult, len(pending))
	var g errgroup.Group
	g.SetLimit(projectContentSem)
	for i, pj := range pending {
		g.Go(func() error {
			chunks, total := r.ToMessage(pj)
			results[i] = contentResult{chunks: chunks, total: total}
			return nil
		})
	}
	_ = g.Wait()

	// Handles carry no Key: the pre-filter lock already covers the whole
	// render+send lifecycle.
	handles := make([]ClaimHandle, 0, len(pending))
	var delivered []*Project
	for j, project := range pending {
		logger.Debug().Msgf("split content to %d parts", results[j].total)
		pageURL := project.Pageurl
		chunks := results[j].chunks
		total := results[j].total

		handles = append(handles, ClaimHandle{
			Claim: func() (bool, error) {
				if st.isForced {
					return true, nil // forced path re-pushes without claiming
				}
				return historyDao.InsertIfAbsent(&model.History{
					UserID:        st.userId,
					URL:           pageURL,
					Title:         project.ShortTitle,
					UpdatedAt:     st.now,
					HasTenderCode: btoi(project.HasTenderCode),
				})
			},
			Send: func() error {
				if err := r.sendProject(st, project, chunks, total); err != nil {
					return err
				}
				// Run is serial, so appending here needs no lock. Only a notice
				// that actually reached the user counts towards the keyword.
				delivered = append(delivered, project)
				return nil
			},
			Rollback: func() error {
				if st.isForced {
					return nil
				}
				return historyDao.Remove(st.userId, pageURL)
			},
		})
	}
	r.pushPipeline.Run(handles)
	r.recordKeywordMatches(delivered)
	r.warmDeliveredContent(delivered)

	// The pre-filter lock was held from shouldSkipProcessing through the
	// pipeline run; release every claimed URL now so a failed project (whose
	// history row was rolled back) can be retried by a later run instead of
	// being permanently skipped by the in-process lock.
	for _, project := range pending {
		r.releaseLock(st.userId, project.Pageurl)
	}

	if len(st.failed) > 1 {
		if _, err := r.ctx.Bot.SendMessage(r.ctx.context(), &bot.SendMessageParams{
			ChatID:    st.userId,
			Text:      strings.Join(st.failed, "\n"),
			ParseMode: models.ParseModeHTML,
		}); err != nil {
			logger.Error().Stack().Err(err).Msg("")
		} else {
			// The failure summary reached the user, so persist the failed
			// URLs to avoid re-pushing them on every run. Their claims (if
			// any) were already rolled back when the first chunk failed.
			for _, v := range st.filterFailed {
				if _, err := historyDao.InsertIfAbsent(&model.History{
					UserID:        st.userId,
					URL:           v.Pageurl,
					Title:         v.ShortTitle,
					HasTenderCode: btoi(v.HasTenderCode),
					UpdatedAt:     st.now,
				}); err != nil {
					logger.Error().Stack().Err(err).Msg("")
				}
			}
		}
	}

	if len(st.processedURL) > 0 {
		if err := historyDao.Insert(st.processedURL); err != nil {
			logger.Error().Stack().Err(err).Msg("")
		}
	}
}

// sendProject sends a project's chunked message, collecting failures for the
// summary. It returns an error only when the very first chunk failed (nothing
// was delivered) or the context was cancelled, which makes the PushPipeline
// roll back the claim so the next run can retry.
func (r *InfoProcessor) sendProject(st *projectPushState, project *Project, chunks []string, total int) error {
	// A notice whose table is too complex to flatten is delivered as one
	// message: the original page as a PDF with the rendered body as its caption.
	// Telegram caps a caption at 1024 units, so a longer body is cut there; the
	// attachment carries the complete page anyway.
	if project.HasComplexTable && r.ctx.Gotenberg != nil {
		return r.sendProjectAttachment(st, project, chunks, total)
	}

	lastMessageID, err := r.sendChunks(st, project, chunks)
	if err != nil {
		return err
	}
	if lastMessageID != 0 {
		r.persistForcedHistory(st, project, total)
	}
	return nil
}

// sendChunks delivers the rendered body, one message per chunk, and returns the
// id of the last delivered message (0 when nothing was sent).
func (r *InfoProcessor) sendChunks(st *projectPushState, project *Project, chunks []string) (int, error) {
	logger := r.ctx.Logger
	ctx := r.ctx.context()
	pageURL := project.Pageurl
	title := project.Title
	shortTitle := project.ShortTitle

	isSuccessful := false
	lastMessageID := 0
	for idx, chunk := range chunks {
		if sent, errSend := r.ctx.Bot.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:    st.userId,
			Text:      chunk,
			ParseMode: models.ParseModeHTML,
		}); errSend != nil {
			if !isSuccessful {
				if _, ok := st.filterFailed[pageURL]; !ok {
					st.filterFailed[pageURL] = project
					st.failed = append(st.failed, fmt.Sprintf("%d. <b>[%s]</b> <a href=\"%s\">%s</a>",
						len(st.failed), project.Keyword, pageURL, title))
				}
			}
			logger.Error().Stack().Err(errSend).Msgf("content: %s", chunk)
			if idx == 0 {
				return 0, errSend // nothing delivered → pipeline rolls back
			}
		} else {
			isSuccessful = true
			lastMessageID = sent.ID
			logger.Info().Msgf("notify: %s[%s]-%d", shortTitle, project.OpenTenderCode, idx)
		}
		if idx == len(chunks)-1 {
			break
		}
		select {
		case <-ctx.Done():
			return lastMessageID, ctx.Err()
		case <-time.After(chunkSendInterval):
		}
	}

	return lastMessageID, nil
}

// recordKeywordMatches records the (keyword, notice) pairs of the notices that
// were delivered and bumps the keyword counter for the pairs that are new.
//
// A keyword's counter is therefore the number of distinct related notices that
// actually reached the user: a re-crawled window, a forced re-push and a failed
// send cannot inflate it.
//
// A failure is logged and ignored: statistics must never affect delivery.
func (r *InfoProcessor) recordKeywordMatches(projects []*Project) {
	logger := r.ctx.Logger
	counters := make(map[int32]int32)
	for _, project := range projects {
		for _, keyID := range project.keywordIDs {
			fresh, err := dal.MarkKeywordMatch(keyID, project.Pageurl)
			if err != nil {
				logger.Error().Stack().Err(err).
					Int32("keyId", keyID).
					Str("url", project.Pageurl).
					Msg("record keyword match")
				continue
			}
			if fresh {
				counters[keyID]++
			}
		}
	}

	for keyID, counter := range counters {
		if err := dal.Keyword.UpdateCounter(keyID, counter); err != nil {
			logger.Error().Stack().Err(err).
				Int32("keyId", keyID).
				Int32("counter", counter).
				Msg("failed to update counter")
			continue
		}
		logger.Debug().
			Int32("keyId", keyID).
			Int32("counter", counter).
			Msg("counter updated successfully")
	}
}

// fetchAttachmentPDF converts one complex-table notice. A normal page keeps
// the URL conversion; a login-gated page is revealed from its own fetched
// markup (the API body already in hand is only a fallback when the page
// carries none) and submitted as HTML with its stylesheets attached, so
// the attachment matches a plain URL conversion. A failed page fetch keeps
// the historical URL conversion.
func (r *InfoProcessor) fetchAttachmentPDF(ctx context.Context, project *Project) ([]byte, error) {
	if body := r.ctx.loginGatedNoticeBody(project.Pageurl, project.Content, project.RawContent); body != "" {
		if parsed, parseErr := utils.ValidateNoticeURL(project.Pageurl, r.ctx.Config.MessageServerUrl); parseErr == nil {
			if doc, err := fetchNoticePage(ctx, parsed, r.ctx.Config.MessageServerUrl); err == nil {
				if pageHTML, assets, ok := revealLoginGatedPageHTML(ctx, doc, body, project.Pageurl, r.ctx.baseURL(), r.ctx.Logger); ok {
					return r.ctx.Gotenberg.FetchHTMLToPDFWithAssets(ctx, pageHTML, assets)
				}
			} else {
				r.ctx.Logger.Debug().Err(err).Str("url", project.Pageurl).Msg("fetch notice page for attachment failed; converting url")
			}
		}
		r.ctx.Logger.Debug().Str("url", project.Pageurl).Msg("no revealed page for attachment; converting url")
	}
	return r.ctx.Gotenberg.FetchPDF(ctx, project.Pageurl)
}

// sendProjectAttachment delivers a complex-table notice as a single message:
// the original page as a PDF plus the rendered body as its caption.
//
// The body is still worth sending when either step fails, so it falls back to
// the chunked text and hands the attachment to the background retrier.
func (r *InfoProcessor) sendProjectAttachment(st *projectPushState, project *Project, chunks []string, total int) error {
	logger := r.ctx.Logger
	ctx := r.ctx.context()

	data, err := r.fetchAttachmentPDF(ctx, project)
	if err == nil {
		_, err = r.ctx.Bot.SendDocument(ctx, &bot.SendDocumentParams{
			ChatID: st.userId,
			Document: &models.InputFileUpload{
				Filename: attachmentName(project),
				Data:     bytes.NewReader(data),
			},
			Caption:   attachmentCaption(chunks),
			ParseMode: models.ParseModeHTML,
		})
		if err == nil {
			logger.Info().Msgf("notify: %s[%s]-attachment", project.ShortTitle, project.OpenTenderCode)
			r.persistForcedHistory(st, project, total)
			return nil
		}
	}

	logger.Error().Stack().Err(err).
		Int64("chatId", st.userId).
		Str("code", project.OpenTenderCode).
		Str("url", project.Pageurl).
		Msg("send project attachment")

	lastMessageID, sendErr := r.sendChunks(st, project, chunks)
	if sendErr != nil {
		return sendErr
	}
	if lastMessageID != 0 {
		r.enqueuePendingPDF(st.userId, lastMessageID, project)
		r.persistForcedHistory(st, project, total)
	}
	return nil
}

// persistForcedHistory records a forced re-push, which bypasses the claim and
// therefore has to persist its own history row.
func (r *InfoProcessor) persistForcedHistory(st *projectPushState, project *Project, total int) {
	if total == 0 || !st.isForced {
		return
	}
	st.processedURL = append(st.processedURL, &model.History{
		UserID:        st.userId,
		URL:           project.Pageurl,
		Title:         project.ShortTitle,
		UpdatedAt:     st.now,
		HasTenderCode: btoi(project.HasTenderCode),
	})
}

// attachmentCaption renders the first chunk as the PDF caption.
//
// Telegram accepts at most 1024 UTF-16 units in a caption, so a body that fits
// is used whole and a longer one is cut at that budget with an ellipsis; the
// attachment holds the complete page either way.
func attachmentCaption(chunks []string) string {
	if len(chunks) == 0 {
		return ""
	}
	body := strings.TrimSpace(chunks[0])
	if visibleUnits(body) <= maxCaptionUnits {
		return body
	}
	return truncateHTML(body, maxCaptionUnits) + "…"
}

// enqueuePendingPDF records a failed attachment so the background retrier can
// deliver it once the converter is reachable again. Without a Gotenberg client
// there is nothing to retry with, so the row is not written.
func (r *InfoProcessor) enqueuePendingPDF(userID int64, replyTo int, project *Project) {
	if r.ctx.Gotenberg == nil {
		return
	}

	now := time.Now()
	err := dal.EnqueueAttachment(&model.PendingAttachment{
		UserID:        userID,
		URL:           project.Pageurl,
		ReplyTo:       replyTo,
		Title:         project.Title,
		TenderCode:    project.OpenTenderCode,
		NextAttemptAt: now.Add(attachmentBackoff[0]),
		CreatedAt:     now,
	})
	if err != nil {
		r.ctx.Logger.Error().Stack().Err(err).
			Int64("chatId", userID).
			Str("url", project.Pageurl).
			Msg("queue pending attachment")
	}
}

// attachmentName builds a safe file name for the attached notice.
func attachmentName(project *Project) string {
	return attachmentFilename(project.OpenTenderCode, project.Title)
}

// attachmentFilename sanitises the notice's tender code — or its title when the
// code is missing — into a name Telegram accepts.
func attachmentFilename(tenderCode, title string) string {
	name := strings.TrimSpace(tenderCode)
	if name == "" {
		name = strings.TrimSpace(title)
	}
	if name == "" {
		name = "notice"
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\r', '\t':
			return '-'
		}
		return r
	}, name)
	if utf16Len(name) > 60 {
		name = string([]rune(name)[:60])
	}
	return name + ".pdf"
}

// truncateCaption keeps a document caption inside Telegram's 1024-unit limit.
func truncateCaption(title string) string {
	if utf16Len(title) <= maxCaptionUnits {
		return title
	}
	runes := []rune(title)
	for len(runes) > 0 && utf16Len(string(runes)) > maxCaptionUnits {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// processAlarms handles the alarm-notice pipeline for one user: dedupe alarms
// per run, then push each new alarm through the PushPipeline skeleton. The DB
// primary key (user_id, credit_code) acts as a distributed lock: only the
// invocation that actually inserts the row may send, so concurrent runs —
// even multiple bot instances sharing the same DB — can never push the same
// alarm twice. claimAlarm also keeps re-crawls of an already pushed punishment
// idempotent. A failed send rolls the claim back so the next run retries.
func (r *InfoProcessor) processAlarms(pd ProcessData) {
	userId := pd.UserId
	processedAlarms := make(map[string]struct{}, len(pd.Alarms))

	handles := make([]ClaimHandle, 0, len(pd.Alarms))
	for _, alarm := range pd.Alarms {
		alarmKey := fmt.Sprintf("%d:%s", userId, alarm.CreditCode)

		// Crawler already dedupes by credit code; keep the per-run map as a
		// cheap second line of defence.
		if _, exists := processedAlarms[alarmKey]; exists {
			continue
		}
		processedAlarms[alarmKey] = struct{}{}
		alarm.UserID = userId

		handles = append(handles, ClaimHandle{
			Key: alarmKey, // in-process guard, owned by the pipeline
			Claim: func() (bool, error) {
				return r.claimAlarm(alarm)
			},
			Send: func() error {
				return r.sendAlarm(alarm)
			},
			Rollback: func() error {
				return dal.Alarm.Remove(userId, alarm.CreditCode)
			},
		})
	}
	r.pushPipeline.Run(handles)
}

// claimAlarm decides whether this run may push the alarm. The (user_id,
// credit_code) row is the claim, and the decision is taken on the punishment's
// identity instead of on its end date alone:
//
//   - same business id: this punishment was already pushed, skip. Re-crawling a
//     notice must never send it again, not even after its end date passes (the
//     expired row stays in the table until /clean, and the crawler may still
//     offer the notice around the boundary).
//   - a different punishment that is still in force: keep the existing claim.
//   - a different punishment whose predecessor expired: replace the row and
//     push the new one once.
//
// Returns whether this call actually claimed the alarm.
func (r *InfoProcessor) claimAlarm(alarm *model.Alarm) (bool, error) {
	logger := r.ctx.Logger
	userId := alarm.UserID

	existing, err := dal.Alarm.GetByUserAndCode(userId, alarm.CreditCode)
	if err != nil {
		logger.Error().Stack().Err(err).Msg("load alarm claim")
		return false, err
	}
	if existing != nil {
		if existing.BusinessID == alarm.BusinessID {
			return false, nil
		}
		if dal.AlarmInForce(existing, time.Now()) {
			return false, nil
		}
		if rErr := dal.Alarm.Remove(userId, alarm.CreditCode); rErr != nil {
			logger.Error().Stack().Err(rErr).Msg("remove stale alarm")
			return false, rErr
		}
	}

	inserted, err := dal.Alarm.InsertIfAbsent(alarm)
	if err != nil {
		logger.Error().Stack().Err(err).Msg("claim alarm")
		return false, err
	}
	return inserted, nil
}

// sendAlarm renders and sends a single alarm message.
func (r *InfoProcessor) sendAlarm(alarm *model.Alarm) error {
	logger := r.ctx.Logger
	msg, err := alarm.ToMessage()
	if err != nil {
		logger.Error().Stack().Err(err).Msg("alarm to msg")
		return err
	}
	if _, msgErr := r.ctx.Bot.SendMessage(r.ctx.context(), &bot.SendMessageParams{
		ChatID:    alarm.UserID,
		Text:      msg,
		ParseMode: models.ParseModeHTML,
	}); msgErr != nil {
		logger.Error().Stack().Err(msgErr).Msg("send alarm")
		return msgErr
	}
	return nil
}

// ToMessage renders one project into Telegram-sized message chunks. Content is
// already sanitised for Telegram's HTML parse mode by the crawler.
func (r *InfoProcessor) ToMessage(project *Project) ([]string, int) {
	return project.SplitMessage()
}

func btoi(b bool) int32 {
	if b {
		return 1
	}
	return 0
}
