package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// Watchlist snapshot shortcut constants: Letterboxd lists the watchlist
	// newest first, so an unchanged first page and entry count lets the plugin
	// serve the last full read instead of loading every page. A full read
	// still runs at least every watchlistFullEvery.
	watchlistKeyPrefix = "watchlist/"
	watchlistFullEvery = 24 * time.Hour

	// Cursor constants for ratings and diary incremental reads. Silo saves the
	// cursor only after taking every item of a read and treats it as a hint: a
	// missing or unreadable cursor means a full read.
	cursorVersion = 1
	// ratingsHeadSize is how many of the most recently rated films a cursor
	// remembers. A read stops at the first page holding one of them with the
	// same rating.
	ratingsHeadSize = 20
	// fullRatingsEvery is how often a ratings read is a complete snapshot,
	// which is how a rating removed on Letterboxd reaches Silo.
	fullRatingsEvery = 24 * time.Hour
	// fullDiaryEvery is how often a diary read reads every page.
	fullDiaryEvery = 7 * 24 * time.Hour
	// diaryLookbackDays is how far before the newest entry of the last read an
	// incremental diary read goes, for entries logged late.
	diaryLookbackDays = 14
)

// warningLabels holds the list-kind-specific copy for skipped entries.
type warningLabels struct {
	tvOne, tvMany           string
	missingOne, missingMany string
}

// listPolicy encapsulates every ListKind-specific read rule inside
// listTraversals: early stopping, snapshot semantics, page-1 shortcuts,
// finalization (cursor/cache/aggregation), remote-state projection, and
// warning copy.
type listPolicy interface {
	stopFn() func(letterboxd.ListPage) bool
	incremental() bool
	completeSnapshot() bool
	// forbiddenMeansDeadCookie reports whether a 403 on page (0-based)
	// indicates an expired session cookie rather than a generic permission
	// denial.
	forbiddenMeansDeadCookie(pagesRead int) bool
	// afterFirstPage runs right after page 1 is read. When it returns ok=true,
	// traversal serves those films immediately without reading more pages.
	afterFirstPage(ctx context.Context, page letterboxd.ListPage, done bool) (films []letterboxd.Poster, ok bool)
	// finalize processes the complete list of read posters (saving snapshots,
	// building the next cursor, or aggregating diary entries) and returns the
	// posters to resolve along with the next host cursor.
	finalize(ctx context.Context, films []letterboxd.Poster, readAt time.Time) (out []letterboxd.Poster, nextCursor string)
	// remoteState projects one resolved film and its poster into Silo's remote
	// state. ok is false only if a diary date cannot be parsed.
	remoteState(film cachedFilm, poster letterboxd.Poster, readAt time.Time) (state *pluginv1.WatchSyncRemoteState, ok bool)
	warnings() warningLabels
}

func (t *listTraversals) newPolicy(kind letterboxd.ListKind, username, rawCursor string, now time.Time) listPolicy {
	switch kind {
	case letterboxd.ListWatchlist:
		return &watchlistPolicy{
			username: username,
			store:    t.watchlists,
			logger:   t.logger,
			total:    -1,
		}
	case letterboxd.ListRatings:
		return newRatingsPolicy(rawCursor, now)
	case letterboxd.ListDiary:
		return newDiaryPolicy(rawCursor, now, t.location)
	default:
		return &watchlistPolicy{username: username, store: t.watchlists, logger: t.logger, total: -1}
	}
}

// --- Watchlist policy and snapshot store ---

type watchlistPolicy struct {
	username     string
	store        *watchlistStore
	logger       hclog.Logger
	firstPageLen int
	total        int
}

func (*watchlistPolicy) stopFn() func(letterboxd.ListPage) bool { return nil }
func (*watchlistPolicy) incremental() bool                      { return false }
func (*watchlistPolicy) completeSnapshot() bool                 { return true }
func (*watchlistPolicy) forbiddenMeansDeadCookie(int) bool      { return true }

func (p *watchlistPolicy) afterFirstPage(ctx context.Context, page letterboxd.ListPage, done bool) ([]letterboxd.Poster, bool) {
	p.firstPageLen = len(page.Films)
	p.total = page.Total
	if done {
		return nil, false
	}
	films, ok := p.store.unchanged(ctx, p.username, page.Films, page.Total)
	if ok {
		p.logger.Info("letterboxd watchlist unchanged; serving the last full read", "username", p.username, "films", len(films))
	}
	return films, ok
}

func (p *watchlistPolicy) finalize(ctx context.Context, films []letterboxd.Poster, _ time.Time) ([]letterboxd.Poster, string) {
	out := append(make([]letterboxd.Poster, 0, len(films)), films...)
	if err := p.store.save(ctx, p.username, out, p.firstPageLen, p.total); err != nil {
		p.logger.Warn("letterboxd watchlist snapshot not saved; the next read loads every page", "error", err)
	}
	return out, ""
}

func (*watchlistPolicy) remoteState(film cachedFilm, _ letterboxd.Poster, _ time.Time) (*pluginv1.WatchSyncRemoteState, bool) {
	state := filmState(film)
	state.Watchlist = &pluginv1.WatchSyncRemoteListState{}
	return state, true
}

func (*watchlistPolicy) warnings() warningLabels {
	return warningLabels{
		tvOne:  "Skipped 1 Letterboxd watchlist entry listed as TV, not a movie",
		tvMany: "Skipped %d Letterboxd watchlist entries listed as TV, not movies",
	}
}

// watchlistSnapshot is the last full watchlist read of one account.
type watchlistSnapshot struct {
	// Total is the entry count the first page reported.
	Total int `json:"t"`
	// First is how many films the first page held.
	First int `json:"f"`
	// FullAt is when the read finished, in Unix seconds.
	FullAt int64          `json:"a"`
	Films  []cachedPoster `json:"p"`
}

type cachedPoster struct {
	LID  string `json:"l"`
	UID  string `json:"u,omitempty"`
	Slug string `json:"s"`
	Name string `json:"n,omitempty"`
}

// watchlistStore keeps each account's last full watchlist read in instance
// state, one key per account, and in memory once read.
type watchlistStore struct {
	store StateStore
	now   func() time.Time

	mu        sync.Mutex
	snapshots map[string]watchlistSnapshot
}

func newWatchlistStore(store StateStore, now func() time.Time) *watchlistStore {
	return &watchlistStore{store: store, now: now, snapshots: map[string]watchlistSnapshot{}}
}

// unchanged returns the last full read when the first page and entry count
// match it and it is recent enough. Anything it cannot read means a full read.
func (w *watchlistStore) unchanged(ctx context.Context, username string, firstPage []letterboxd.Poster, total int) ([]letterboxd.Poster, bool) {
	if total < 0 || len(firstPage) == 0 {
		return nil, false
	}
	snap, ok := w.get(ctx, username)
	if !ok || snap.Total != total || snap.First != len(firstPage) || len(snap.Films) != total ||
		w.now().Sub(time.Unix(snap.FullAt, 0)) >= watchlistFullEvery {
		return nil, false
	}
	if !sameLIDs(firstPage, snap.Films[:len(firstPage)]) {
		return nil, false
	}
	films := make([]letterboxd.Poster, len(snap.Films))
	for i, p := range snap.Films {
		films[i] = letterboxd.Poster{LID: p.LID, UID: p.UID, Slug: p.Slug, Name: p.Name}
	}
	return films, true
}

// save records a full read. A write the host refuses, such as one over its
// size limit for a very long watchlist, only means full reads continue.
func (w *watchlistStore) save(ctx context.Context, username string, films []letterboxd.Poster, firstPage, total int) error {
	snap := watchlistSnapshot{Total: total, First: firstPage, FullAt: w.now().Unix()}
	for _, f := range films {
		snap.Films = append(snap.Films, cachedPoster{LID: f.LID, UID: f.UID, Slug: f.Slug, Name: f.Name})
	}
	key := strings.ToLower(username)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.store != nil {
		raw, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		if err := w.store.Write(ctx, watchlistKeyPrefix+key, raw); err != nil {
			delete(w.snapshots, key)
			return fmt.Errorf("write watchlist snapshot: %w", err)
		}
	}
	w.snapshots[key] = snap
	return nil
}

func (w *watchlistStore) get(ctx context.Context, username string) (watchlistSnapshot, bool) {
	key := strings.ToLower(username)
	w.mu.Lock()
	defer w.mu.Unlock()
	if snap, ok := w.snapshots[key]; ok {
		return snap, true
	}
	if w.store == nil {
		return watchlistSnapshot{}, false
	}
	raw, ok, err := w.store.Read(ctx, watchlistKeyPrefix+key)
	if err != nil || !ok {
		return watchlistSnapshot{}, false
	}
	var snap watchlistSnapshot
	if json.Unmarshal(raw, &snap) != nil {
		return watchlistSnapshot{}, false
	}
	w.snapshots[key] = snap
	return snap, true
}

// sameLIDs reports whether two film lists hold the same films in order.
func sameLIDs(a []letterboxd.Poster, b []cachedPoster) bool {
	return slices.EqualFunc(a, b, func(p letterboxd.Poster, c cachedPoster) bool { return p.LID == c.LID })
}

// --- Ratings policy ---

type ratingsCursor struct {
	V    int      `json:"v"`
	Full int64    `json:"full"`
	Head []string `json:"head,omitempty"`
}

func parseRatingsCursor(raw string) (ratingsCursor, bool) {
	var c ratingsCursor
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &c) != nil || c.V != cursorVersion || c.Full <= 0 {
		return ratingsCursor{}, false
	}
	return c, true
}

func headKey(film letterboxd.Poster) string {
	return film.LID + ":" + strconv.Itoa(film.Rating)
}

type ratingsPolicy struct {
	isIncremental bool
	previous      ratingsCursor
	stop          func(letterboxd.ListPage) bool
}

func newRatingsPolicy(rawCursor string, now time.Time) *ratingsPolicy {
	previous, ok := parseRatingsCursor(rawCursor)
	if !ok {
		return &ratingsPolicy{}
	}
	p := &ratingsPolicy{previous: previous}
	if now.Sub(time.Unix(previous.Full, 0)) >= fullRatingsEvery || len(previous.Head) == 0 {
		return p
	}
	seen := make(map[string]bool, len(previous.Head))
	for _, key := range previous.Head {
		seen[key] = true
	}
	p.isIncremental = true
	p.stop = func(page letterboxd.ListPage) bool {
		for _, film := range page.Films {
			if seen[headKey(film)] {
				return true
			}
		}
		return false
	}
	return p
}

func (p *ratingsPolicy) stopFn() func(letterboxd.ListPage) bool    { return p.stop }
func (p *ratingsPolicy) incremental() bool                         { return p.isIncremental }
func (p *ratingsPolicy) completeSnapshot() bool                    { return !p.isIncremental }
func (*ratingsPolicy) forbiddenMeansDeadCookie(pagesRead int) bool { return pagesRead == 0 }
func (*ratingsPolicy) afterFirstPage(context.Context, letterboxd.ListPage, bool) ([]letterboxd.Poster, bool) {
	return nil, false
}

func (p *ratingsPolicy) finalize(_ context.Context, films []letterboxd.Poster, readAt time.Time) ([]letterboxd.Poster, string) {
	out := append(make([]letterboxd.Poster, 0, len(films)), films...)
	next := ratingsCursor{V: cursorVersion, Full: p.previous.Full}
	if !p.isIncremental {
		next.Full = readAt.Unix()
	}
	for i := 0; i < len(out) && i < ratingsHeadSize; i++ {
		next.Head = append(next.Head, headKey(out[i]))
	}
	raw, _ := json.Marshal(next)
	return out, string(raw)
}

// remoteState builds a rating state carrying the read time as rated_at.
// Letterboxd shows no rating times, and Letterboxd is the member's source of
// truth: when Silo and Letterboxd both changed a film's rating since they last
// agreed, Silo keeps the newer one and, without a time, its own. On a first
// sync every differing rating counts as changed on both sides, so Silo's
// ratings would overwrite Letterboxd's. With the read time, Letterboxd's wins
// such a conflict, while a rating changed only in Silo still reaches Letterboxd.
func (*ratingsPolicy) remoteState(film cachedFilm, poster letterboxd.Poster, readAt time.Time) (*pluginv1.WatchSyncRemoteState, bool) {
	state := filmState(film)
	state.Rating = &pluginv1.WatchSyncRemoteRatingState{Rating: int32(poster.Rating), RatedAt: timestamppb.New(readAt)}
	return state, true
}

func (*ratingsPolicy) warnings() warningLabels {
	return warningLabels{
		tvOne:       "Skipped the rating of 1 Letterboxd film listed as TV, not a movie",
		tvMany:      "Skipped the ratings of %d Letterboxd films listed as TV, not movies",
		missingOne:  "Skipped the rating of 1 film whose Letterboxd page was not found",
		missingMany: "Skipped the ratings of %d films whose Letterboxd page was not found",
	}
}

// --- Diary policy ---

type diaryCursor struct {
	V      int    `json:"v"`
	Full   int64  `json:"full"`
	Newest string `json:"newest,omitempty"`
}

func parseDiaryCursor(raw string) (diaryCursor, bool) {
	var c diaryCursor
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &c) != nil || c.V != cursorVersion || c.Full <= 0 {
		return diaryCursor{}, false
	}
	return c, true
}

type diaryPolicy struct {
	isIncremental bool
	previous      diaryCursor
	stop          func(letterboxd.ListPage) bool
	location      *time.Location
	plays         map[string]int
}

func newDiaryPolicy(rawCursor string, now time.Time, location *time.Location) *diaryPolicy {
	previous, ok := parseDiaryCursor(rawCursor)
	if !ok {
		return &diaryPolicy{location: location}
	}
	p := &diaryPolicy{previous: previous, location: location}
	if now.Sub(time.Unix(previous.Full, 0)) >= fullDiaryEvery || previous.Newest == "" {
		return p
	}
	newest, err := time.Parse("2006-01-02", previous.Newest)
	if err != nil {
		return p
	}
	boundary := newest.AddDate(0, 0, -diaryLookbackDays).Format("2006-01-02")
	p.isIncremental = true
	p.stop = func(page letterboxd.ListPage) bool {
		return len(page.Films) > 0 && page.Films[len(page.Films)-1].WatchedOn < boundary
	}
	return p
}

func (p *diaryPolicy) stopFn() func(letterboxd.ListPage) bool    { return p.stop }
func (p *diaryPolicy) incremental() bool                         { return p.isIncremental }
func (*diaryPolicy) completeSnapshot() bool                      { return false }
func (*diaryPolicy) forbiddenMeansDeadCookie(pagesRead int) bool { return pagesRead == 0 }
func (*diaryPolicy) afterFirstPage(context.Context, letterboxd.ListPage, bool) ([]letterboxd.Poster, bool) {
	return nil, false
}

// finalize computes the diary cursor from the raw chronological entries before
// collapsing multiple viewings of a film into one row with its newest date and
// play count.
func (p *diaryPolicy) finalize(_ context.Context, films []letterboxd.Poster, readAt time.Time) ([]letterboxd.Poster, string) {
	next := diaryCursor{V: cursorVersion, Full: p.previous.Full, Newest: p.previous.Newest}
	if !p.isIncremental {
		next.Full = readAt.Unix()
	}
	if len(films) > 0 && films[0].WatchedOn > next.Newest {
		next.Newest = films[0].WatchedOn
	}
	raw, _ := json.Marshal(next)

	aggregated, plays := aggregateDiary(films)
	p.plays = plays
	return aggregated, string(raw)
}

// remoteState projects a film's newest diary date (at the start of that day in
// the plugin's time zone, so an entry logged for a Silo play reads back no
// newer than that play) and its play count.
func (p *diaryPolicy) remoteState(film cachedFilm, poster letterboxd.Poster, _ time.Time) (*pluginv1.WatchSyncRemoteState, bool) {
	day, err := time.ParseInLocation("2006-01-02", poster.WatchedOn, p.location)
	if err != nil {
		return nil, false
	}
	state := filmState(film)
	state.Watched = &pluginv1.WatchSyncRemoteWatchedState{
		PlayCount:     int32(max(p.plays[poster.LID], 1)),
		LastWatchedAt: timestamppb.New(day),
	}
	return state, true
}

func (*diaryPolicy) warnings() warningLabels {
	return warningLabels{
		tvOne:       "Skipped the diary entries of 1 Letterboxd film listed as TV, not a movie",
		tvMany:      "Skipped the diary entries of %d Letterboxd films listed as TV, not movies",
		missingOne:  "Skipped the diary entries of 1 film whose Letterboxd page was not found",
		missingMany: "Skipped the diary entries of %d films whose Letterboxd page was not found",
	}
}

// aggregateDiary turns diary entries into one entry per film, keeping the
// newest date, and counts each film's entries. Silo imports the newest play
// of a title, so one row per film carries everything it uses.
func aggregateDiary(entries []letterboxd.Poster) ([]letterboxd.Poster, map[string]int) {
	plays := map[string]int{}
	index := map[string]int{}
	var films []letterboxd.Poster
	for _, entry := range entries {
		plays[entry.LID]++
		if i, ok := index[entry.LID]; ok {
			if entry.WatchedOn > films[i].WatchedOn {
				films[i] = entry
			}
			continue
		}
		index[entry.LID] = len(films)
		films = append(films, entry)
	}
	return films, plays
}
