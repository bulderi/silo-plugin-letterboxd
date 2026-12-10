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

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// maxWarningBytes keeps each note under the host's 300-byte limit per page
// warning, so the host never cuts one off mid-title.
const maxWarningBytes = 280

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
// checkout, per-kind read policies, and complete-snapshot safety.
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
	policy    listPolicy
	pagesDone bool
	films     []letterboxd.Poster
	offset    int
	cursor    string
	// readAt is when every list page had been read; ratings report it as
	// their time.
	readAt time.Time
	// seq is the page number the next token must carry, so a replayed or
	// stale token is refused.
	seq     int
	inUse   bool
	touched time.Time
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
		page, err := readListPage(ctx, req.client, tr.reader, tr.policy)
		if err != nil {
			return fail(err, noun+" read")
		}
		worked = true
		if tr.reader.PagesRead() == 1 {
			if films, ok := tr.policy.afterFirstPage(ctx, page, tr.reader.Done()); ok {
				tr.films = films
				tr.readAt = t.now()
				tr.pagesDone = true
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
	warnings := pageWarnings{labels: tr.policy.warnings()}
	complete := tr.policy.completeSnapshot()
	for tr.pagesDone && tr.offset < len(tr.films) {
		poster := tr.films[tr.offset]
		// Only network work spends the page budget.
		film, status, err := t.films.resolvePoster(ctx, req.client, poster, !worked || t.now().Before(req.deadline))
		if status == posterBudgetExceeded {
			break
		}
		if errors.Is(err, errFilmPageMissing) && !complete {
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
			if state, ok := tr.policy.remoteState(film, poster, tr.readAt); ok {
				items = append(items, state)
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
		completeSnapshot: complete,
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
	tr.readAt = t.now()
	tr.films, tr.cursor = tr.policy.finalize(ctx, films, tr.readAt)
	tr.pagesDone = true
	t.logger.Info("letterboxd "+tr.kind.String()+" read", "username", tr.username, "incremental", tr.policy.incremental(),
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
	now := t.now()
	policy := t.newPolicy(kind, username, rawCursor, now)
	reader := letterboxd.NewListReader(kind, username)
	if stop := policy.stopFn(); stop != nil {
		reader.StopWhen(stop)
	}
	tr := &listTraversal{
		id:       hex.EncodeToString(raw[:]),
		username: username,
		kind:     kind,
		reader:   reader,
		policy:   policy,
		inUse:    true,
		touched:  now,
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
// watchlist answers 403 once the cookie is dead, on any page.
func readListPage(ctx context.Context, client *letterboxd.Client, reader *letterboxd.ListReader, policy listPolicy) (letterboxd.ListPage, error) {
	page, err := reader.ReadPage(ctx, client)
	if errors.Is(err, letterboxd.ErrForbidden) && policy.forbiddenMeansDeadCookie(reader.PagesRead()) {
		return letterboxd.ListPage{}, errCookieInvalid
	}
	return page, err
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

// pageWarnings collects safe notes about list entries a ListRemoteState page
// left out or served from older data. The host shows them with the sync run,
// so someone can see why a Letterboxd entry did not reach Silo.
type pageWarnings struct {
	labels   warningLabels
	tv       []string
	unlinked []string
	stale    []string
	missing  []string
}

func (w *pageWarnings) list() []string {
	var out []string
	add := func(names []string, one, many string) {
		if one == "" {
			return
		}
		switch len(names) {
		case 0:
		case 1:
			out = append(out, summarizeNames(one, names))
		default:
			out = append(out, summarizeNames(fmt.Sprintf(many, len(names)), names))
		}
	}
	add(w.tv, w.labels.tvOne, w.labels.tvMany)
	add(w.unlinked,
		"Skipped 1 film that has no TMDB or IMDb link on Letterboxd",
		"Skipped %d films that have no TMDB or IMDb link on Letterboxd")
	add(w.stale,
		"Used saved IDs for 1 film whose Letterboxd page was not found",
		"Used saved IDs for %d films whose Letterboxd page was not found")
	add(w.missing, w.labels.missingOne, w.labels.missingMany)
	return out
}

// summarizeNames appends as many names as fit, then how many were left out.
func summarizeNames(lead string, names []string) string {
	var b strings.Builder
	b.WriteString(lead)
	for i, name := range names {
		sep := ": "
		if i > 0 {
			sep = "; "
		}
		rest := len(names) - i
		more := fmt.Sprintf("; and %d more", rest)
		if b.Len()+len(sep)+len(name)+len(more) > maxWarningBytes {
			if i == 0 {
				more = fmt.Sprintf(": %d not listed", rest)
			}
			b.WriteString(more)
			return b.String()
		}
		b.WriteString(sep)
		b.WriteString(name)
	}
	return b.String()
}
