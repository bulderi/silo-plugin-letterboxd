package provider

import (
	"context"
	"errors"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// ApplyEvents changes the Letterboxd watchlist, ratings, and diary.
func (p *Provider) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	sess, fault := p.openSession(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	defer p.films.flush(ctx)

	batch := &writeBatch{
		p:       p,
		session: sess,
		// A host without connection settings sends none, which is the default: off.
		logPlays: req.GetContext().GetConnectionSettings()[SettingLogPlays] == "true",
	}
	events := req.GetEvents()
	results := make([]*pluginv1.WatchSyncApplyResult, 0, len(events))
	var paused *pluginv1.WatchSyncFault
	for _, event := range events {
		if paused == nil && callNearlySpent(ctx) {
			// A diary play can take several throttled requests; the rest waits
			// for the next call rather than failing the whole one.
			paused = newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"Silo's time for this call ran out before this change; it will be retried.")
		}
		if paused != nil {
			results = append(results, applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, paused))
			continue
		}
		result := batch.applyOne(ctx, event)
		p.logger.Info("letterboxd event", "username", sess.username,
			"event", event.GetEventId(), "operation", event.GetOperation().String(),
			"key", event.GetProviderItemKey(), "status", result.GetStatus().String(),
			"reason", result.GetFault().GetSafeMessage())
		if result.GetStatus() == pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY &&
			result.GetFault().GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
			paused = result.GetFault()
		}
		results = append(results, result)
	}
	if len(batch.removed) > 0 {
		if err := p.watchlists.remove(ctx, sess.username, batch.removed); err != nil {
			p.logger.Warn("letterboxd watchlist snapshot not updated; the next read loads more pages", "error", err)
		}
	}
	if paused == nil {
		if batchFault := batch.verifyWritable(ctx); batchFault != nil {
			return &pluginv1.WatchSyncApplyEventsResponse{Fault: batchFault, UpdatedCredentials: sess.updated()}, nil
		}
	}
	if paused == nil && !batch.refused {
		p.keep(sess)
	}
	return &pluginv1.WatchSyncApplyEventsResponse{Results: results, UpdatedCredentials: sess.updated()}, nil
}

// writeBatch holds per-RPC state across events in one ApplyEvents call.
type writeBatch struct {
	*session
	p        *Provider
	logPlays bool
	// wroteOK records that at least one write succeeded with this session, so
	// an individual film refusal needs no extra SessionCanWrite probe.
	wroteOK bool
	// refused records that the site refused a write or authenticated diary read,
	// with refusedSlug carrying the film's slug so CSRF avoids the front page.
	refused     bool
	refusedSlug string
	// removed is the LIDs taken off the watchlist.
	removed []string
}

// write sends one write for a film. A refusal can be about this film or a dead
// cookie; ApplyEvents probes the session afterwards when no write succeeded.
// It can also be about the CSRF cookie a reused client got in an earlier call,
// so the write is then sent once more with a new client. fn must use b.client.
func (b *writeBatch) write(slug string, fn func() error) error {
	err := fn()
	if b.reused && errors.Is(err, letterboxd.ErrSignedOut) && b.p.connect(b.session, b.client.Session()) == nil {
		err = fn()
	}
	if err == nil {
		b.wroteOK = true
		return nil
	}
	if errors.Is(err, letterboxd.ErrSignedOut) {
		return b.noteRefused(slug)
	}
	return err
}

func (b *writeBatch) noteRefused(slug string) error {
	b.refused = true
	if b.refusedSlug == "" && slug != "" {
		b.refusedSlug = slug
	}
	return errWriteRefused
}

// verifyWritable checks whether a refused session still accepts writes when no
// write in the batch succeeded. Only a confirmed dead cookie fails the
// connection; if the check itself fails, the refused films are simply retried.
func (b *writeBatch) verifyWritable(ctx context.Context) *pluginv1.WatchSyncFault {
	if !b.refused || b.wroteOK {
		return nil
	}
	if b.reused {
		if err := b.p.connect(b.session, b.client.Session()); err != nil {
			b.p.logger.Warn("letterboxd cookie check failed", "error", err)
			return nil
		}
	}
	alive, err := b.client.SessionCanWrite(ctx, b.refusedSlug)
	if err != nil {
		b.p.logger.Warn("letterboxd cookie check failed", "error", err)
		return nil
	}
	if !alive {
		b.p.logger.Warn("letterboxd no longer accepts the cookie", "username", b.username)
		return faultFor(errCookieInvalid)
	}
	return nil
}

func (b *writeBatch) applyOne(ctx context.Context, event *pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyResult {
	op := event.GetOperation()
	switch op {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST,
		pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST,
		pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING,
		pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING,
		pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
	default:
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync handles the watchlist, ratings, and diary.")
	}
	if event.GetMedia().GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE {
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync handles movies only.")
	}
	switch op {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST:
		return b.applyWatchlist(ctx, event, true)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST:
		return b.applyWatchlist(ctx, event, false)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING:
		rating := int(event.GetRating())
		if rating < 1 || rating > 10 {
			return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
				"A rating must be from 1 to 10.")
		}
		return b.applyRating(ctx, event, rating)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING:
		return b.applyRating(ctx, event, 0)
	default: // MARK_WATCHED
		return b.applyPlay(ctx, event)
	}
}

// resolveMovie resolves the event's target film and handles missing/TV outcomes.
// When allowMissing is true (REMOVE_RATING), a missing or TV title is a
// harmless NO_CHANGE instead of a rejection.
func (b *writeBatch) resolveMovie(ctx context.Context, event *pluginv1.WatchSyncEvent, allowMissing bool) (writeTarget, *pluginv1.WatchSyncApplyResult) {
	target, err := b.p.films.resolveTarget(ctx, b.client, event.GetProviderItemKey(), event.GetMedia().GetExternalIds())
	if err != nil {
		return writeTarget{}, b.writeResult(event, target, err, allowMissing)
	}
	if target.tv {
		if allowMissing {
			return writeTarget{}, applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
		}
		return writeTarget{}, rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT,
			"Letterboxd lists this title as TV, not a movie.")
	}
	return target, nil
}

func (b *writeBatch) applyWatchlist(ctx context.Context, event *pluginv1.WatchSyncEvent, in bool) *pluginv1.WatchSyncApplyResult {
	target, early := b.resolveMovie(ctx, event, false)
	if early != nil {
		return early
	}
	err := b.write(target.slug, func() error { return b.client.SetInWatchlist(ctx, target.lid, target.slug, in) })
	if err == nil && !in {
		b.removed = append(b.removed, target.lid)
	}
	return b.writeResult(event, target, err, false)
}

// applyRating updates any recent plain diary entry logged by the plugin first,
// then sets or clears the film's rating on Letterboxd.
func (b *writeBatch) applyRating(ctx context.Context, event *pluginv1.WatchSyncEvent, rating int) *pluginv1.WatchSyncApplyResult {
	removal := rating == 0
	target, early := b.resolveMovie(ctx, event, removal)
	if early != nil {
		return early
	}
	err := b.syncDiaryRating(ctx, target, rating)
	if err == nil {
		err = b.write(target.slug, func() error { return b.client.SetRating(ctx, target.lid, target.slug, rating) })
	}
	return b.writeResult(event, target, err, removal)
}

// applyPlay exports a completed Silo play as a diary entry dated in the
// plugin's time zone, marked as a rewatch and given the member's non-derived
// rating the way the site's own Log form does.
func (b *writeBatch) applyPlay(ctx context.Context, event *pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyResult {
	if event.GetOccurredAt() == nil {
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"The play has no time to date the diary entry with.")
	}
	if !b.logPlays {
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	watchedAt := event.GetOccurredAt().AsTime()
	start, err := b.p.accounts.diaryStart(ctx, b.username)
	if err != nil {
		b.p.logger.Warn("letterboxd diary start unavailable", "error", err)
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"The plugin could not read its saved state; the play will be retried."))
	}
	if watchedAt.Before(start.Add(-diaryGrace)) {
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	target, early := b.resolveMovie(ctx, event, false)
	if early != nil {
		return early
	}

	day := watchedAt.In(b.p.location)
	exists, err := b.client.DiaryHasFilm(ctx, b.username, target.lid, day)
	switch {
	case errors.Is(err, letterboxd.ErrNotFound):
		// The day's page is missing, not the film: retry rather than reject the play.
		return b.writeResult(event, target, errDiaryRead, false)
	case errors.Is(err, letterboxd.ErrForbidden):
		// A refused diary day page may mean the cookie died; verify after the batch.
		return b.writeResult(event, target, b.noteRefused(target.slug), false)
	case err != nil:
		return b.writeResult(event, target, err, false)
	case exists:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}

	relation, err := b.filmRelation(ctx, target)
	if err != nil {
		return b.writeResult(event, target, err, false)
	}
	rewatch := relation.IsRewatch(day)

	var entry letterboxd.LogEntry
	err = b.write(target.slug, func() error {
		var logErr error
		entry, logErr = b.client.LogFilm(ctx, target.lid, target.slug, day, rewatch, relation.Rating)
		return logErr
	})
	if err != nil {
		return b.writeResult(event, target, err, false)
	}
	if entry.ID == "" {
		b.p.accounts.dropFilmEntries(ctx, b.username, target.lid)
		b.p.logger.Warn("letterboxd took the diary entry but its answer could not be read; a later Silo rating will not reach it", "lid", target.lid)
	} else if recordErr := b.p.accounts.addEntry(ctx, b.username, loggedEntry{
		LID: target.lid, ID: entry.ID, Logged: b.p.now().Unix(), Updated: entry.Updated,
	}); recordErr != nil {
		b.p.logger.Warn("letterboxd diary entry logged but not recorded; a later Silo rating will not reach it", "error", recordErr)
	}
	return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
}

// filmRelation asks what the site's Log form asks before it shows: the
// member's earliest entry for the film (rewatch) and the member's non-derived
// rating. An unreadable answer or refusal logs without either; a rate limit or
// challenge retries the play.
func (b *writeBatch) filmRelation(ctx context.Context, target writeTarget) (letterboxd.Relation, error) {
	uid, err := b.p.films.ensureUID(ctx, b.client, target)
	if err != nil {
		return letterboxd.Relation{}, err
	}
	if uid == "" {
		b.p.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating: no film uid", "lid", target.lid)
		return letterboxd.Relation{}, nil
	}
	relation, err := b.client.FilmRelation(ctx, uid)
	switch {
	case err == nil:
		return relation, nil
	case errors.Is(err, letterboxd.ErrNotFound), errors.Is(err, letterboxd.ErrUnexpectedPage), errors.Is(err, letterboxd.ErrForbidden):
		b.p.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating", "lid", target.lid, "error", err)
		return letterboxd.Relation{}, nil
	default:
		return letterboxd.Relation{}, err
	}
}

// syncDiaryRating puts a Silo rating on the newest plain diary entry the
// plugin logged within diaryEntryWindow. An entry edited by the member is
// forgotten immediately so subsequent ratings stop re-fetching it.
func (b *writeBatch) syncDiaryRating(ctx context.Context, target writeTarget, rating int) error {
	if !b.logPlays {
		return nil
	}
	record, found, err := b.p.accounts.newestEntry(ctx, b.username, target.lid)
	if err != nil {
		b.p.logger.Warn("letterboxd logged diary entries unavailable; the rating is not put on them", "error", err)
		return nil
	}
	if !found {
		return nil
	}
	entry, err := b.client.GetLogEntry(ctx, record.ID)
	switch {
	case errors.Is(err, letterboxd.ErrNotFound):
		b.p.accounts.dropFilmEntries(ctx, b.username, target.lid)
		return nil
	case errors.Is(err, letterboxd.ErrForbidden):
		return b.noteRefused(target.slug)
	case err != nil:
		return err
	}
	if entry.Updated != record.Updated || !entry.Plain() || entry.FilmLID != target.lid {
		b.p.logger.Info("letterboxd diary entry changed since the plugin logged it; the rating is not put on it",
			"entry", record.ID, "lid", target.lid)
		b.p.accounts.dropFilmEntries(ctx, b.username, target.lid)
		return nil
	}
	if entry.Rating == rating {
		return nil
	}
	var updated letterboxd.LogEntry
	err = b.write(target.slug, func() error {
		var setErr error
		updated, setErr = b.client.SetLogEntryRating(ctx, entry, rating)
		return setErr
	})
	if errors.Is(err, letterboxd.ErrNotFound) {
		b.p.accounts.dropFilmEntries(ctx, b.username, target.lid)
		return nil
	}
	if err != nil {
		return err
	}
	record.Updated = updated.Updated
	if err := b.p.accounts.replaceEntry(ctx, b.username, record); err != nil {
		b.p.logger.Warn("letterboxd diary entry rated but not recorded", "error", err)
	}
	return nil
}

func (b *writeBatch) writeResult(event *pluginv1.WatchSyncEvent, target writeTarget, err error, allowMissing bool) *pluginv1.WatchSyncApplyResult {
	switch {
	case err == nil:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
	case errors.Is(err, letterboxd.ErrNotFound) && allowMissing:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	case errors.Is(err, letterboxd.ErrNotFound):
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, "This movie is not on Letterboxd.")
	case errors.Is(err, errWriteRefused):
		b.p.logger.Warn("letterboxd refused a change", "lid", target.lid, "operation", event.GetOperation().String())
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err))
	default:
		b.p.logger.Warn("letterboxd write failed", "error", err)
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err))
	}
}

// callNearlySpent reports whether less than deadlineHeadroom is left before
// the host's deadline for this call, too little to start another change.
func callNearlySpent(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < deadlineHeadroom
}

func applyResult(event *pluginv1.WatchSyncEvent, status pluginv1.WatchSyncApplyStatus, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{EventId: event.GetEventId(), Status: status, Fault: fault}
}

func rejected(event *pluginv1.WatchSyncEvent, code pluginv1.WatchSyncFaultCode, message string) *pluginv1.WatchSyncApplyResult {
	return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, newFault(code, message))
}
