package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// SettingLogPlays is the connection setting that turns diary logging on.
	// Silo turns watched export on for every connection by default, and a
	// diary entry is public and cannot be removed by the plugin, so the
	// plugin logs plays only when the profile switches this on.
	SettingLogPlays = "log_plays_in_diary"

	// accountsKey is the instance-state key holding what the plugin keeps per
	// Letterboxd account, outside the connection's credentials so connecting
	// again with a new cookie keeps it.
	accountsKey = "accounts"

	// diaryGrace is how long before the recorded start a play still counts as
	// new. The start is recorded when the first play reaches the plugin, which
	// is after that play finished, so without it the play that started the
	// export would never be logged; a day also covers a film finished just
	// before the export was turned on.
	diaryGrace = 24 * time.Hour

	// diaryEntryWindow is how long after logging an entry a Silo rating is
	// still put on it. Later ratings change the film's rating only, as rating
	// a film on the site does.
	diaryEntryWindow = 7 * 24 * time.Hour

	// maxLoggedEntries bounds the entries kept per account.
	maxLoggedEntries = 200
)

var (
	// errWriteRefused is a write the site refused while the account looks
	// fine, so only this change failed.
	errWriteRefused = errors.New("letterboxd refused the change")
	// errDiaryRead is a day's diary page that answered 404.
	errDiaryRead = errors.New("letterboxd diary day page was not found")
)

// accountState is what the plugin keeps for one Letterboxd account.
type accountState struct {
	// DiaryStart is when the plugin first saw a play to log, in Unix seconds.
	// Silo queues every play in a profile's history when watched export is
	// turned on; plays from more than diaryGrace before this are not logged,
	// so the export does not flood the diary with old entries.
	DiaryStart int64 `json:"s,omitempty"`
	// Entries are the diary entries the plugin logged in the last
	// diaryEntryWindow, so a rating given in Silo after watching can be put
	// on the entry.
	Entries []loggedEntry `json:"e,omitempty"`
}

// loggedEntry is a diary entry the plugin logged.
type loggedEntry struct {
	LID string `json:"l"` // the film
	ID  string `json:"i"` // the entry
	// Logged is when the plugin logged it, in Unix seconds.
	Logged int64 `json:"t"`
	// Updated is the entry's whenUpdated after the plugin's last write; a
	// different value means someone else changed the entry since.
	Updated string `json:"u"`
}

// writeBatch is one ApplyEvents call's inputs.
type writeBatch struct {
	username string
	client   *letterboxd.Client
	logPlays bool
	events   []*pluginv1.WatchSyncEvent
}

// eventApplier owns Silo-to-Letterboxd writes: batch deadline and rate-limit
// pausing, per-operation execution (watchlist, ratings, opt-in diary plays),
// post-batch cookie verification after refusals, and persisted diary state.
type eventApplier struct {
	store    StateStore
	now      func() time.Time
	location *time.Location
	logger   hclog.Logger
	films    *filmCatalog

	mu       sync.Mutex
	accounts map[string]accountState
	loaded   bool
}

func newEventApplier(store StateStore, films *filmCatalog, location *time.Location, now func() time.Time, logger hclog.Logger) *eventApplier {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	return &eventApplier{
		store:    store,
		now:      now,
		location: location,
		logger:   logger,
		films:    films,
		accounts: map[string]accountState{},
	}
}

// applyBatch applies a batch of events to Letterboxd. It returns either
// per-event results or a connection-level fault when a refusal probe confirms
// the session cookie is dead.
func (a *eventApplier) applyBatch(ctx context.Context, batch writeBatch) ([]*pluginv1.WatchSyncApplyResult, *pluginv1.WatchSyncFault) {
	a.films.load(ctx)
	defer a.films.flush(ctx)

	run := &writeRun{
		applier:  a,
		username: batch.username,
		client:   batch.client,
		logPlays: batch.logPlays,
	}
	results := make([]*pluginv1.WatchSyncApplyResult, 0, len(batch.events))
	var paused *pluginv1.WatchSyncFault
	for _, event := range batch.events {
		if paused == nil && callNearlySpent(ctx) {
			// A diary play can take several throttled requests; the rest
			// waits for the next call rather than failing the whole one.
			paused = newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"Silo's time for this call ran out before this change; it will be retried.")
		}
		if paused != nil {
			results = append(results, applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, paused))
			continue
		}
		result := run.applyOne(ctx, event)
		a.logger.Info("letterboxd event", "username", batch.username,
			"event", event.GetEventId(), "operation", event.GetOperation().String(),
			"key", event.GetProviderItemKey(), "status", result.GetStatus().String(),
			"reason", result.GetFault().GetSafeMessage())
		if result.GetStatus() == pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY &&
			result.GetFault().GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
			paused = result.GetFault()
		}
		results = append(results, result)
	}
	if paused == nil {
		if fault := run.verifyWritable(ctx); fault != nil {
			return nil, fault
		}
	}
	return results, nil
}

// writeRun holds per-batch state across events in one ApplyEvents call.
type writeRun struct {
	applier  *eventApplier
	username string
	client   *letterboxd.Client
	logPlays bool
	// refused records that the site refused a write or authenticated diary read.
	refused bool
}

// write sends one write for a film. A refusal can be about this film or a dead
// cookie; the plugin cannot sign in to tell the two apart, so applyBatch
// verifies the cookie afterwards via verifyWritable.
func (r *writeRun) write(fn func() error) error {
	err := fn()
	if errors.Is(err, letterboxd.ErrSignedOut) {
		return r.noteRefused()
	}
	return err
}

// noteRefused marks the batch as having seen a refusal that may indicate a
// dead cookie and returns errWriteRefused.
func (r *writeRun) noteRefused() error {
	r.refused = true
	return errWriteRefused
}

// verifyWritable checks whether a refused session still accepts writes. Only a
// confirmed dead cookie fails the connection; if the check itself fails, the
// refused films are simply retried.
func (r *writeRun) verifyWritable(ctx context.Context) *pluginv1.WatchSyncFault {
	if !r.refused {
		return nil
	}
	alive, err := r.client.SessionCanWrite(ctx)
	if err != nil {
		r.applier.logger.Warn("letterboxd cookie check failed", "error", err)
		return nil
	}
	if !alive {
		r.applier.logger.Warn("letterboxd no longer accepts the cookie", "username", r.username)
		return faultFor(errCookieInvalid)
	}
	return nil
}

func (r *writeRun) applyOne(ctx context.Context, event *pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyResult {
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
		return r.applyWatchlist(ctx, event, true)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST:
		return r.applyWatchlist(ctx, event, false)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING:
		rating := int(event.GetRating())
		if rating < 1 || rating > 10 {
			return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
				"A rating must be from 1 to 10.")
		}
		return r.applyRating(ctx, event, rating)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING:
		return r.applyRating(ctx, event, 0)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
		return r.applyPlay(ctx, event)
	default:
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync handles the watchlist, ratings, and diary.")
	}
}

// resolveMovie resolves the event's target film and handles missing/TV outcomes.
// When allowMissing is true (REMOVE_RATING), a missing or TV title is a
// harmless NO_CHANGE instead of a rejection.
func (r *writeRun) resolveMovie(ctx context.Context, event *pluginv1.WatchSyncEvent, allowMissing bool) (writeTarget, *pluginv1.WatchSyncApplyResult) {
	target, err := r.applier.films.resolveTarget(ctx, r.client, event.GetProviderItemKey(), event.GetMedia().GetExternalIds())
	if err != nil {
		return writeTarget{}, r.writeResult(event, target, err, allowMissing)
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

func (r *writeRun) applyWatchlist(ctx context.Context, event *pluginv1.WatchSyncEvent, in bool) *pluginv1.WatchSyncApplyResult {
	target, early := r.resolveMovie(ctx, event, false)
	if early != nil {
		return early
	}
	err := r.write(func() error { return r.client.SetInWatchlist(ctx, target.lid, target.slug, in) })
	return r.writeResult(event, target, err, false)
}

// applyRating updates any recent plain diary entry logged by the plugin first,
// then sets or clears the film's rating on Letterboxd.
func (r *writeRun) applyRating(ctx context.Context, event *pluginv1.WatchSyncEvent, rating int) *pluginv1.WatchSyncApplyResult {
	removal := rating == 0
	target, early := r.resolveMovie(ctx, event, removal)
	if early != nil {
		return early
	}
	err := r.syncDiaryRating(ctx, target.lid, rating)
	if err == nil {
		err = r.write(func() error { return r.client.SetRating(ctx, target.lid, target.slug, rating) })
	}
	return r.writeResult(event, target, err, removal)
}

// applyPlay exports a completed Silo play as a diary entry dated in the
// plugin's time zone, marked as a rewatch and given the member's non-derived
// rating the way the site's own Log form does.
func (r *writeRun) applyPlay(ctx context.Context, event *pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyResult {
	if event.GetOccurredAt() == nil {
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"The play has no time to date the diary entry with.")
	}
	if !r.logPlays {
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	watchedAt := event.GetOccurredAt().AsTime()
	start, err := r.applier.diaryStart(ctx, r.username)
	if err != nil {
		r.applier.logger.Warn("letterboxd diary start unavailable", "error", err)
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"The plugin could not read its saved state; the play will be retried."))
	}
	if watchedAt.Before(start.Add(-diaryGrace)) {
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	target, early := r.resolveMovie(ctx, event, false)
	if early != nil {
		return early
	}

	day := watchedAt.In(r.applier.location)
	exists, err := r.client.DiaryHasFilm(ctx, r.username, target.lid, day)
	switch {
	case errors.Is(err, letterboxd.ErrNotFound):
		// The day's page is missing, not the film: retry rather than reject the play.
		return r.writeResult(event, target, errDiaryRead, false)
	case errors.Is(err, letterboxd.ErrForbidden):
		// A refused diary day page may mean the cookie died; verify after the batch.
		return r.writeResult(event, target, r.noteRefused(), false)
	case err != nil:
		return r.writeResult(event, target, err, false)
	case exists:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}

	relation, err := r.filmRelation(ctx, target)
	if err != nil {
		return r.writeResult(event, target, err, false)
	}
	rewatch := relation.IsRewatch(day)

	var entry letterboxd.LogEntry
	err = r.write(func() error {
		var logErr error
		entry, logErr = r.client.LogFilm(ctx, target.lid, target.slug, day, rewatch, relation.Rating)
		return logErr
	})
	if err != nil {
		return r.writeResult(event, target, err, false)
	}
	if entry.ID == "" {
		r.applier.logger.Warn("letterboxd took the diary entry but its answer could not be read; a later Silo rating will not reach it", "lid", target.lid)
	} else if recordErr := r.applier.addEntry(ctx, r.username, loggedEntry{
		LID: target.lid, ID: entry.ID, Logged: r.applier.now().Unix(), Updated: entry.Updated,
	}); recordErr != nil {
		r.applier.logger.Warn("letterboxd diary entry logged but not recorded; a later Silo rating will not reach it", "error", recordErr)
	}
	return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
}

// filmRelation asks what the site's Log form asks before it shows: the
// member's earliest entry for the film, which decides "rewatch", and the
// member's rating, which the new entry takes. An answer the plugin cannot
// read, or a refusal, logs the play without either rather than holding it
// back; the write that follows shows whether the session is still alive. A
// rate limit or challenge is returned so the play is retried.
func (r *writeRun) filmRelation(ctx context.Context, target writeTarget) (letterboxd.Relation, error) {
	uid, err := r.applier.films.ensureUID(ctx, r.client, target)
	if err != nil {
		return letterboxd.Relation{}, err
	}
	if uid == "" {
		r.applier.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating: no film uid", "lid", target.lid)
		return letterboxd.Relation{}, nil
	}
	relation, err := r.client.FilmRelation(ctx, uid)
	switch {
	case err == nil:
		return relation, nil
	case errors.Is(err, letterboxd.ErrNotFound), errors.Is(err, letterboxd.ErrUnexpectedPage), errors.Is(err, letterboxd.ErrForbidden):
		r.applier.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating", "lid", target.lid, "error", err)
		return letterboxd.Relation{}, nil
	default:
		return letterboxd.Relation{}, err
	}
}

// syncDiaryRating gives the rating (1 to 10, or 0 to clear it) to the newest
// entry for the film that the plugin itself logged in the last
// diaryEntryWindow, so the entry shows the rating the member gave after
// watching. Only the newest: an earlier viewing's entry keeps the rating it
// had then. An entry changed since the plugin last wrote it, on the site or
// elsewhere, or one with a review, tags, or a like, is the member's and is
// left alone, as is every entry when diary logging is off. A rate limit or
// failed request is returned, so the rating event is retried.
func (r *writeRun) syncDiaryRating(ctx context.Context, lid string, rating int) error {
	if !r.logPlays {
		return nil
	}
	record, found, err := r.applier.newestEntry(ctx, r.username, lid)
	if err != nil {
		// The rating itself still goes through; only the entry misses it.
		r.applier.logger.Warn("letterboxd logged diary entries unavailable; the rating is not put on them", "error", err)
		return nil
	}
	if !found {
		return nil
	}
	entry, err := r.client.GetLogEntry(ctx, record.ID)
	switch {
	case errors.Is(err, letterboxd.ErrNotFound):
		r.applier.dropEntry(ctx, r.username, record.ID)
		return nil
	case errors.Is(err, letterboxd.ErrForbidden):
		// A refused entry read signals a possibly dead cookie for verification.
		return r.noteRefused()
	case err != nil:
		return err
	}
	if entry.Updated != record.Updated || !entry.Plain() || entry.FilmLID != lid {
		r.applier.logger.Info("letterboxd diary entry changed since the plugin logged it; the rating is not put on it",
			"entry", record.ID, "lid", lid)
		return nil
	}
	if entry.Rating == rating {
		return nil
	}
	var updated letterboxd.LogEntry
	err = r.write(func() error {
		var setErr error
		updated, setErr = r.client.SetLogEntryRating(ctx, entry, rating)
		return setErr
	})
	if errors.Is(err, letterboxd.ErrNotFound) {
		// Deleted after the read: the film's rating is still set.
		r.applier.dropEntry(ctx, r.username, record.ID)
		return nil
	}
	if err != nil {
		return err
	}
	record.Updated = updated.Updated
	if err := r.applier.replaceEntry(ctx, r.username, record); err != nil {
		r.applier.logger.Warn("letterboxd diary entry rated but not recorded", "error", err)
	}
	return nil
}

// writeResult maps the outcome of a write to the event's result.
func (r *writeRun) writeResult(event *pluginv1.WatchSyncEvent, target writeTarget, err error, allowMissing bool) *pluginv1.WatchSyncApplyResult {
	switch {
	case err == nil:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
	case errors.Is(err, letterboxd.ErrNotFound) && allowMissing:
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	case errors.Is(err, letterboxd.ErrNotFound):
		return rejected(event, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, "This movie is not on Letterboxd.")
	case errors.Is(err, errWriteRefused):
		r.applier.logger.Warn("letterboxd refused a change", "lid", target.lid, "operation", event.GetOperation().String())
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY, "Letterboxd refused this change; it will be retried."))
	case errors.Is(err, errDiaryRead):
		r.applier.logger.Warn("letterboxd write failed", "error", err)
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"The Letterboxd diary page for the play's date was not found; the play will be retried."))
	default:
		r.applier.logger.Warn("letterboxd write failed", "error", err)
		return applyResult(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err))
	}
}

// getAccount returns the account's state. An unreadable store is an error,
// never an empty state, so an outage cannot look like a fresh start.
func (a *eventApplier) getAccount(ctx context.Context, username string) (accountState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.loadLocked(ctx); err != nil {
		return accountState{}, err
	}
	return a.accounts[strings.ToLower(username)], nil
}

// updateAccount applies change to a copy of the account's state and keeps it
// only once it is written, so a failed write changes nothing. Entries older
// than diaryEntryWindow are dropped on every write.
func (a *eventApplier) updateAccount(ctx context.Context, username string, change func(*accountState)) (accountState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.loadLocked(ctx); err != nil {
		return accountState{}, err
	}
	key := strings.ToLower(username)
	state := a.accounts[key]
	state.Entries = slices.Clone(state.Entries)
	change(&state)
	cutoff := a.now().Add(-diaryEntryWindow).Unix()
	state.Entries = slices.DeleteFunc(state.Entries, func(e loggedEntry) bool { return e.Logged < cutoff })
	if n := len(state.Entries); n > maxLoggedEntries {
		state.Entries = state.Entries[n-maxLoggedEntries:]
	}
	if a.store != nil {
		next := make(map[string]accountState, len(a.accounts)+1)
		for account, s := range a.accounts {
			next[account] = s
		}
		next[key] = state
		raw, err := json.Marshal(next)
		if err != nil {
			return accountState{}, err
		}
		if err := a.store.Write(ctx, accountsKey, raw); err != nil {
			return accountState{}, fmt.Errorf("write account state: %w", err)
		}
	}
	a.accounts[key] = state
	return state, nil
}

func (a *eventApplier) loadLocked(ctx context.Context) error {
	if a.store == nil || a.loaded {
		return nil
	}
	raw, ok, err := a.store.Read(ctx, accountsKey)
	if err != nil {
		return fmt.Errorf("read account state: %w", err)
	}
	if ok {
		if err := json.Unmarshal(raw, &a.accounts); err != nil {
			return fmt.Errorf("decode account state: %w", err)
		}
		if a.accounts == nil {
			a.accounts = map[string]accountState{}
		}
	}
	a.loaded = true
	return nil
}

// diaryStart returns when the account's diary export started, recording now
// if it has not.
func (a *eventApplier) diaryStart(ctx context.Context, username string) (time.Time, error) {
	state, err := a.getAccount(ctx, username)
	if err == nil && state.DiaryStart == 0 {
		state, err = a.updateAccount(ctx, username, func(s *accountState) {
			if s.DiaryStart == 0 {
				s.DiaryStart = a.now().Unix()
			}
		})
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(state.DiaryStart, 0), nil
}

// newestEntry returns the newest entry for the film the plugin logged within
// diaryEntryWindow.
func (a *eventApplier) newestEntry(ctx context.Context, username, lid string) (loggedEntry, bool, error) {
	state, err := a.getAccount(ctx, username)
	if err != nil {
		return loggedEntry{}, false, err
	}
	cutoff := a.now().Add(-diaryEntryWindow).Unix()
	var newest loggedEntry
	found := false
	for _, e := range state.Entries {
		if e.LID == lid && e.Logged >= cutoff && (!found || e.Logged >= newest.Logged) {
			newest, found = e, true
		}
	}
	return newest, found, nil
}

func (a *eventApplier) addEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := a.updateAccount(ctx, username, func(s *accountState) { s.Entries = append(s.Entries, entry) })
	return err
}

func (a *eventApplier) replaceEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := a.updateAccount(ctx, username, func(s *accountState) {
		for i := range s.Entries {
			if s.Entries[i].ID == entry.ID {
				s.Entries[i] = entry
			}
		}
	})
	return err
}

// dropEntry forgets an entry that no longer exists. A failed write only
// leaves it to be looked up and dropped again.
func (a *eventApplier) dropEntry(ctx context.Context, username, id string) {
	_, _ = a.updateAccount(ctx, username, func(s *accountState) {
		s.Entries = slices.DeleteFunc(s.Entries, func(e loggedEntry) bool { return e.ID == id })
	})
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
