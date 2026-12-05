package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// errTraversalExpired reports a page token that is malformed, stale, in use,
// expired, or bound to another account or list kind.
var errTraversalExpired = errors.New("letterboxd list traversal expired")

// traversalRequest is one budgeted ListRemoteState step.
type traversalRequest struct {
	username  string
	kind      letterboxd.ListKind
	pageToken string
	cursor    string
	deadline  time.Time
	client    *letterboxd.Client
}

// traversalResult is the outcome of one ListRemoteState step.
type traversalResult struct {
	items            []*pluginv1.WatchSyncRemoteState
	completeSnapshot bool
	nextPageToken    string
	nextCursor       string
	warnings         []string
}

// listTraversals owns active multi-page remote-list reads, page-token
// checkout, per-kind read policies (watchlist shortcut, ratings/diary cursors,
// diary aggregation), and complete-snapshot safety.
type listTraversals struct {
	ttl        time.Duration
	now        func() time.Time
	location   *time.Location
	logger     hclog.Logger
	watchlists *watchlistStore
	films      *filmCatalog

	mu     sync.Mutex
	active map[string]*listTraversal
}

func newListTraversals(
	ttl time.Duration,
	store StateStore,
	films *filmCatalog,
	location *time.Location,
	now func() time.Time,
	logger hclog.Logger,
) *listTraversals {
	return &listTraversals{
		ttl:        ttl,
		now:        now,
		location:   location,
		logger:     logger,
		watchlists: newWatchlistStore(store, now),
		films:      films,
		active:     map[string]*listTraversal{},
	}
}

// listTraversal is one in-flight remote-list read. A traversal reads every
// required Letterboxd page before emitting any film, so a film removed on
// Letterboxd while the host is paging cannot shift the list and make another
// film look removed.
type listTraversal struct {
	id        string
	username  string
	kind      letterboxd.ListKind
	reader    *letterboxd.ListReader
	plan      readPlan
	pagesDone bool
	films     []letterboxd.Poster
	plays     map[string]int
	offset    int
	cursor    string
	// readAt is when every list page had been read; ratings report it as
	// their time (see remoteState).
	readAt time.Time
	// seq is the page number the next token must carry, so a replayed or
	// stale token is refused.
	seq     int
	inUse   bool
	touched time.Time
}

// completeSnapshot is the single source of truth for whether a missing film
// would be interpreted by Silo as a removal. Watchlist reads and full ratings
// reads are complete snapshots; incremental ratings reads and diary history
// reads are not.
func (tr *listTraversal) completeSnapshot() bool {
	return tr.kind == letterboxd.ListWatchlist || (tr.kind == letterboxd.ListRatings && !tr.plan.incremental)
}

func (tr *listTraversal) finished() bool {
	return tr.pagesDone && tr.offset >= len(tr.films)
}

// step advances a new or resumed traversal within req.deadline.
func (t *listTraversals) step(ctx context.Context, req traversalRequest) (traversalResult, error) {
	t.films.load(ctx)
	defer t.films.flush(ctx)

	tr, err := t.acquire(req)
	if err != nil {
		return traversalResult{}, err
	}
	// Guarantee tr is never left pinned as inUse if step fails or panics.
	released := false
	defer func() {
		if !released {
			t.drop(tr.id)
		}
	}()
	noun := req.kind.String()
	fail := func(err error, what string) (traversalResult, error) {
		t.logger.Warn("letterboxd "+what+" failed", "username", req.username, "error", err)
		return traversalResult{}, err
	}

	// Each call makes progress by at least one page or one film lookup.
	worked := false
	for !tr.pagesDone {
		if worked && !t.now().Before(req.deadline) {
			break
		}
		if err := readListPage(ctx, req.client, tr.reader); err != nil {
			return fail(err, noun+" read")
		}
		worked = true
		if tr.kind == letterboxd.ListWatchlist && tr.reader.PagesRead() == 1 && !tr.reader.Done() {
			if films, ok := t.watchlists.unchanged(ctx, req.username, tr.reader.FirstPage(), tr.reader.Total()); ok {
				tr.films = films
				tr.readAt = t.now()
				tr.pagesDone = true
				t.logger.Info("letterboxd watchlist unchanged; serving the last full read", "username", req.username, "films", len(films))
				break
			}
		}
		if tr.reader.Done() {
			if err := t.finalizePages(ctx, tr); err != nil {
				return fail(err, noun+" read")
			}
		}
	}

	var items []*pluginv1.WatchSyncRemoteState
	warnings := pageWarnings{kind: tr.kind}
	for tr.pagesDone && tr.offset < len(tr.films) {
		poster := tr.films[tr.offset]
		// Only network work spends the page budget.
		film, status, err := t.films.resolvePoster(ctx, req.client, poster, !worked || t.now().Before(req.deadline))
		if status == posterBudgetExceeded {
			break
		}
		if errors.Is(err, errFilmPageMissing) && !tr.completeSnapshot() {
			// Non-snapshot reads (diary, incremental ratings) can skip a
			// film whose page is gone; complete snapshots must fail so
			// Silo does not treat the film as removed or unrated.
			warnings.missing = append(warnings.missing, poster.Name)
			tr.offset++
			worked = true
			continue
		}
		if err != nil {
			return fail(err, "film lookup "+poster.Slug)
		}
		if status != posterFromCache {
			worked = true
		}
		if status == posterStale {
			warnings.stale = append(warnings.stale, poster.Name)
		}
		switch film.kind() {
		case filmKindMovie:
			if tr.kind == letterboxd.ListDiary {
				if day, ok := t.diaryDay(poster.WatchedOn); ok {
					items = append(items, watchedState(film, day, tr.plays[poster.LID]))
				}
			} else {
				items = append(items, remoteState(film, tr.kind, poster.Rating, tr.readAt))
			}
		case filmKindTV:
			warnings.tv = append(warnings.tv, poster.Name)
		default:
			warnings.unlinked = append(warnings.unlinked, poster.Name)
		}
		tr.offset++
	}

	result := traversalResult{
		items:            items,
		completeSnapshot: tr.completeSnapshot(),
		warnings:         warnings.list(),
	}
	if tr.finished() {
		result.nextCursor = tr.cursor
	} else {
		result.nextPageToken = t.release(tr)
		released = true
	}
	return result, nil
}

func (t *listTraversals) finalizePages(ctx context.Context, tr *listTraversal) error {
	films, err := tr.reader.Films()
	if err != nil {
		return err
	}
	tr.films = append(make([]letterboxd.Poster, 0, len(films)), films...)
	tr.readAt = t.now()
	tr.pagesDone = true
	if tr.kind != letterboxd.ListWatchlist {
		tr.cursor = nextCursor(tr.kind, tr.plan, films, t.now())
	}
	if tr.kind == letterboxd.ListDiary {
		tr.films, tr.plays = aggregateDiary(films)
	}
	if tr.kind == letterboxd.ListWatchlist {
		if err := t.watchlists.save(ctx, tr.username, films, len(tr.reader.FirstPage()), tr.reader.Total()); err != nil {
			t.logger.Warn("letterboxd watchlist snapshot not saved; the next read loads every page", "error", err)
		}
	}
	t.logger.Info("letterboxd "+tr.kind.String()+" read", "username", tr.username, "incremental", tr.plan.incremental,
		"films", len(films), "pages", tr.reader.PagesRead())
	return nil
}

func (t *listTraversals) acquire(req traversalRequest) (*listTraversal, error) {
	if token := strings.TrimSpace(req.pageToken); token != "" {
		tr, ok := t.checkout(token, req.username, req.kind)
		if !ok {
			return nil, errTraversalExpired
		}
		return tr, nil
	}
	return t.start(req.username, req.kind, req.cursor)
}

func (t *listTraversals) start(username string, kind letterboxd.ListKind, rawCursor string) (*listTraversal, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	plan := planRead(kind, rawCursor, t.now())
	reader := letterboxd.NewListReader(kind, username)
	if plan.stop != nil {
		reader.StopWhen(plan.stop)
	}
	tr := &listTraversal{
		id:       hex.EncodeToString(raw[:]),
		username: username,
		kind:     kind,
		reader:   reader,
		plan:     plan,
		inUse:    true,
		touched:  t.now(),
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gcLocked()
	t.active[tr.id] = tr
	return tr, nil
}

// checkout claims the traversal named by token exclusively for this step.
// A token that is already checked out, replayed, expired, or for another
// account or list kind is refused.
func (t *listTraversals) checkout(token, username string, kind letterboxd.ListKind) (*listTraversal, bool) {
	id, seq, err := parsePageToken(token)
	if err != nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gcLocked()
	tr, ok := t.active[id]
	if !ok || tr.inUse || !strings.EqualFold(tr.username, username) || tr.kind != kind || tr.seq != seq {
		return nil, false
	}
	tr.inUse = true
	tr.touched = t.now()
	return tr, true
}

// release unlocks the traversal and issues the next sequential page token.
func (t *listTraversals) release(tr *listTraversal) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	tr.inUse = false
	tr.seq++
	tr.touched = t.now()
	return pageToken(tr.id, tr.seq)
}

func (t *listTraversals) drop(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, id)
}

func (t *listTraversals) gcLocked() {
	now := t.now()
	for id, tr := range t.active {
		if !tr.inUse && now.Sub(tr.touched) > t.ttl {
			delete(t.active, id)
		}
	}
}

func pageToken(id string, seq int) string { return id + ":" + strconv.Itoa(seq) }

func parsePageToken(token string) (id string, seq int, err error) {
	id, rawSeq, ok := strings.Cut(token, ":")
	if !ok || id == "" {
		return "", 0, fmt.Errorf("malformed page token")
	}
	seq, err = strconv.Atoi(rawSeq)
	if err != nil || seq < 1 {
		return "", 0, fmt.Errorf("malformed page token")
	}
	return id, seq, nil
}

// readListPage reads the next list page with the member's session, so private
// watchlists work too. A public list reads fine without a session; a private
// one answers 403 on its first page once the cookie is dead.
func readListPage(ctx context.Context, client *letterboxd.Client, reader *letterboxd.ListReader) error {
	err := reader.ReadPage(ctx, client)
	if errors.Is(err, letterboxd.ErrForbidden) && reader.PagesRead() == 0 {
		return errCookieInvalid
	}
	return err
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

// diaryDay is the start of a diary date in the plugin's time zone. A diary
// entry has no time, and the start of the day is never later than a Silo play
// on that date, so an entry the plugin logged for a Silo play reads back as no
// newer than that play and does not become a second one.
func (t *listTraversals) diaryDay(watchedOn string) (time.Time, bool) {
	day, err := time.ParseInLocation("2006-01-02", watchedOn, t.location)
	return day, err == nil
}

// remoteState is a film of a watchlist or ratings traversal. A rating comes
// from the ratings page, which only lists films with one.
//
// A rating carries the time of the read as its rated_at. Letterboxd shows no
// rating times, and Letterboxd is the member's source of truth: when Silo and
// Letterboxd both changed a film's rating since they last agreed, Silo keeps
// the newer one and, without a time, its own. On a first sync every differing
// rating counts as changed on both sides, so Silo's ratings, for example ones
// imported from another tracker, would overwrite the member's Letterboxd
// ratings. With the read time, Letterboxd's wins such a conflict, while a
// rating changed only in Silo still reaches Letterboxd.
func remoteState(film cachedFilm, kind letterboxd.ListKind, rating int, readAt time.Time) *pluginv1.WatchSyncRemoteState {
	state := filmState(film)
	if kind == letterboxd.ListRatings {
		state.Rating = &pluginv1.WatchSyncRemoteRatingState{Rating: int32(rating), RatedAt: timestamppb.New(readAt)}
	} else {
		state.Watchlist = &pluginv1.WatchSyncRemoteListState{}
	}
	return state
}

// watchedState is a film of a diary read: its entry count and newest date.
func watchedState(film cachedFilm, day time.Time, plays int) *pluginv1.WatchSyncRemoteState {
	state := filmState(film)
	state.Watched = &pluginv1.WatchSyncRemoteWatchedState{PlayCount: int32(max(plays, 1)), LastWatchedAt: timestamppb.New(day)}
	return state
}

func filmState(film cachedFilm) *pluginv1.WatchSyncRemoteState {
	ids := map[string]string{}
	if film.TMDBID != "" {
		ids["tmdb"] = film.TMDBID
	}
	if film.IMDbID != "" {
		ids["imdb"] = film.IMDbID
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: itemKeyPrefix + film.LID,
		Media: &pluginv1.WatchSyncMedia{
			MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			Title:       film.Title,
			Year:        int32(film.Year),
			ExternalIds: ids,
		},
	}
}
