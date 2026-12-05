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

	"github.com/hashicorp/go-hclog"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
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

// errDiaryRead is a day's diary page that answered 404.
var errDiaryRead = errors.New("letterboxd diary day page was not found")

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

// diaryExporter owns opt-in play export to Letterboxd's diary, post-play
// rating propagation onto recent plugin-logged entries, and the persisted
// per-account state backing both.
type diaryExporter struct {
	store    StateStore
	now      func() time.Time
	location *time.Location
	logger   hclog.Logger
	films    *filmCatalog

	mu       sync.Mutex
	accounts map[string]accountState
	loaded   bool
}

func newDiaryExporter(store StateStore, films *filmCatalog, location *time.Location, now func() time.Time, logger hclog.Logger) *diaryExporter {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	return &diaryExporter{
		store:    store,
		now:      now,
		location: location,
		logger:   logger,
		films:    films,
		accounts: map[string]accountState{},
	}
}

// checkPlayEligible decides before any film lookup whether a play should be
// exported. When diary logging is off it returns false and records nothing, so
// the account's export start is set only once logging is turned on.
func (d *diaryExporter) checkPlayEligible(ctx context.Context, sess *session, watchedAt time.Time) (bool, error) {
	if !sess.logPlays {
		return false, nil
	}
	start, err := d.diaryStart(ctx, sess.creds.username)
	if err != nil {
		d.logger.Warn("letterboxd diary start unavailable", "error", err)
		return false, err
	}
	if watchedAt.Before(start.Add(-diaryGrace)) {
		return false, nil
	}
	return true, nil
}

// logPlay logs a completed Silo play as a diary entry dated in the plugin's
// time zone, marked as a rewatch and given the member's non-derived rating the
// way the site's own Log form does. Returns logged=false when the film already
// has an entry on that day.
func (d *diaryExporter) logPlay(ctx context.Context, sess *session, target writeTarget, watchedAt time.Time) (bool, error) {
	username := sess.creds.username
	day := watchedAt.In(d.location)
	exists, err := sess.client.DiaryHasFilm(ctx, username, target.lid, day)
	if errors.Is(err, letterboxd.ErrNotFound) {
		// The day's page is missing, not the film: retry rather than
		// reject the play.
		return false, errDiaryRead
	}
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}

	relation, err := d.filmRelation(ctx, sess, target)
	if err != nil {
		return false, err
	}
	date, _ := time.Parse("2006-01-02", day.Format("2006-01-02"))
	rewatch := !relation.Earliest.IsZero() && !relation.Earliest.After(date)

	var entry letterboxd.LogEntry
	err = sess.write(func() error {
		var logErr error
		entry, logErr = sess.client.LogFilm(ctx, target.lid, target.slug, day, rewatch, relation.Rating)
		return logErr
	})
	if err != nil {
		return false, err
	}
	if entry.ID == "" {
		d.logger.Warn("letterboxd took the diary entry but its answer could not be read; a later Silo rating will not reach it", "lid", target.lid)
	} else if recordErr := d.addEntry(ctx, username, loggedEntry{
		LID: target.lid, ID: entry.ID, Logged: d.now().Unix(), Updated: entry.Updated,
	}); recordErr != nil {
		d.logger.Warn("letterboxd diary entry logged but not recorded; a later Silo rating will not reach it", "error", recordErr)
	}
	return true, nil
}

// filmRelation asks what the site's Log form asks before it shows: the
// member's earliest entry for the film, which decides "rewatch", and the
// member's rating, which the new entry takes. An answer the plugin cannot
// read, or a refusal, logs the play without either rather than holding it
// back; the write that follows shows whether the session is still alive. A
// rate limit or challenge is returned so the play is retried.
func (d *diaryExporter) filmRelation(ctx context.Context, sess *session, target writeTarget) (letterboxd.Relation, error) {
	uid, err := d.films.ensureUID(ctx, sess.client, target)
	if err != nil {
		return letterboxd.Relation{}, err
	}
	if uid == "" {
		d.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating: no film uid", "lid", target.lid)
		return letterboxd.Relation{}, nil
	}
	relation, err := sess.client.FilmRelation(ctx, uid)
	switch {
	case err == nil:
		return relation, nil
	case errors.Is(err, letterboxd.ErrNotFound), errors.Is(err, letterboxd.ErrUnexpectedPage), errors.Is(err, letterboxd.ErrForbidden):
		d.logger.Warn("letterboxd diary entry logged without its rewatch flag and rating", "lid", target.lid, "error", err)
		return letterboxd.Relation{}, nil
	default:
		return letterboxd.Relation{}, err
	}
}

// syncRating gives the rating (1 to 10, or 0 to clear it) to the newest entry
// for the film that the plugin itself logged in the last diaryEntryWindow, so
// the entry shows the rating the member gave after watching. Only the newest:
// an earlier viewing's entry keeps the rating it had then. An entry changed
// since the plugin last wrote it, on the site or elsewhere, or one with a
// review, tags, or a like, is the member's and is left alone, as is every
// entry when diary logging is off. A rate limit or failed request is returned,
// so the rating event is retried.
func (d *diaryExporter) syncRating(ctx context.Context, sess *session, lid string, rating int) error {
	if !sess.logPlays {
		return nil
	}
	username := sess.creds.username
	record, found, err := d.newestEntry(ctx, username, lid)
	if err != nil {
		// The rating itself still goes through; only the entry misses it.
		d.logger.Warn("letterboxd logged diary entries unavailable; the rating is not put on them", "error", err)
		return nil
	}
	if !found {
		return nil
	}
	entry, err := sess.client.GetLogEntry(ctx, record.ID)
	switch {
	case errors.Is(err, letterboxd.ErrNotFound):
		d.dropEntry(ctx, username, record.ID)
		return nil
	case errors.Is(err, letterboxd.ErrForbidden):
		// A refused entry read signals a possibly dead cookie for verification.
		return sess.noteRefused()
	case err != nil:
		return err
	}
	if entry.Updated != record.Updated || !entry.Plain() || entry.FilmLID != lid {
		d.logger.Info("letterboxd diary entry changed since the plugin logged it; the rating is not put on it",
			"entry", record.ID, "lid", lid)
		return nil
	}
	if entry.Rating == rating {
		return nil
	}
	var updated letterboxd.LogEntry
	err = sess.write(func() error {
		var setErr error
		updated, setErr = sess.client.SetLogEntryRating(ctx, entry, rating)
		return setErr
	})
	if errors.Is(err, letterboxd.ErrNotFound) {
		// Deleted after the read: the film's rating is still set.
		d.dropEntry(ctx, username, record.ID)
		return nil
	}
	if err != nil {
		return err
	}
	record.Updated = updated.Updated
	if err := d.replaceEntry(ctx, username, record); err != nil {
		d.logger.Warn("letterboxd diary entry rated but not recorded", "error", err)
	}
	return nil
}

// getAccount returns the account's state. An unreadable store is an error,
// never an empty state, so an outage cannot look like a fresh start.
func (d *diaryExporter) getAccount(ctx context.Context, username string) (accountState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(ctx); err != nil {
		return accountState{}, err
	}
	return d.accounts[strings.ToLower(username)], nil
}

// updateAccount applies change to a copy of the account's state and keeps it
// only once it is written, so a failed write changes nothing. Entries older
// than diaryEntryWindow are dropped on every write.
func (d *diaryExporter) updateAccount(ctx context.Context, username string, change func(*accountState)) (accountState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(ctx); err != nil {
		return accountState{}, err
	}
	key := strings.ToLower(username)
	state := d.accounts[key]
	state.Entries = slices.Clone(state.Entries)
	change(&state)
	cutoff := d.now().Add(-diaryEntryWindow).Unix()
	state.Entries = slices.DeleteFunc(state.Entries, func(e loggedEntry) bool { return e.Logged < cutoff })
	if n := len(state.Entries); n > maxLoggedEntries {
		state.Entries = state.Entries[n-maxLoggedEntries:]
	}
	if d.store != nil {
		next := make(map[string]accountState, len(d.accounts)+1)
		for account, s := range d.accounts {
			next[account] = s
		}
		next[key] = state
		raw, err := json.Marshal(next)
		if err != nil {
			return accountState{}, err
		}
		if err := d.store.Write(ctx, accountsKey, raw); err != nil {
			return accountState{}, fmt.Errorf("write account state: %w", err)
		}
	}
	d.accounts[key] = state
	return state, nil
}

func (d *diaryExporter) loadLocked(ctx context.Context) error {
	if d.store == nil || d.loaded {
		return nil
	}
	raw, ok, err := d.store.Read(ctx, accountsKey)
	if err != nil {
		return fmt.Errorf("read account state: %w", err)
	}
	if ok {
		if err := json.Unmarshal(raw, &d.accounts); err != nil {
			return fmt.Errorf("decode account state: %w", err)
		}
		if d.accounts == nil {
			d.accounts = map[string]accountState{}
		}
	}
	d.loaded = true
	return nil
}

// diaryStart returns when the account's diary export started, recording now
// if it has not.
func (d *diaryExporter) diaryStart(ctx context.Context, username string) (time.Time, error) {
	state, err := d.getAccount(ctx, username)
	if err == nil && state.DiaryStart == 0 {
		state, err = d.updateAccount(ctx, username, func(s *accountState) {
			if s.DiaryStart == 0 {
				s.DiaryStart = d.now().Unix()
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
func (d *diaryExporter) newestEntry(ctx context.Context, username, lid string) (loggedEntry, bool, error) {
	state, err := d.getAccount(ctx, username)
	if err != nil {
		return loggedEntry{}, false, err
	}
	cutoff := d.now().Add(-diaryEntryWindow).Unix()
	var newest loggedEntry
	found := false
	for _, e := range state.Entries {
		if e.LID == lid && e.Logged >= cutoff && (!found || e.Logged >= newest.Logged) {
			newest, found = e, true
		}
	}
	return newest, found, nil
}

func (d *diaryExporter) addEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := d.updateAccount(ctx, username, func(s *accountState) { s.Entries = append(s.Entries, entry) })
	return err
}

func (d *diaryExporter) replaceEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := d.updateAccount(ctx, username, func(s *accountState) {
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
func (d *diaryExporter) dropEntry(ctx context.Context, username, id string) {
	_, _ = d.updateAccount(ctx, username, func(s *accountState) {
		s.Entries = slices.DeleteFunc(s.Entries, func(e loggedEntry) bool { return e.ID == id })
	})
}
