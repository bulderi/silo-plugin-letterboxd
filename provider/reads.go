package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// maxWarningBytes keeps each note under the host's 300-byte limit per page
	// warning, so the host never cuts one off mid-title.
	maxWarningBytes = 280
	// maxRefreshes is how many film lookups one list read makes before it uses
	// expired ones as they are. The films of a first sync all expire at once, and
	// looking them all up again would take as long as that sync did.
	maxRefreshes = 20

	// Cursor constants for ratings and diary incremental reads. Silo saves the
	// cursor only after taking every item of a read and treats it as a hint: a
	// missing or unreadable cursor means a full read.
	cursorVersion     = 1
	ratingsHeadSize   = 20
	fullRatingsEvery  = 24 * time.Hour
	fullDiaryEvery    = 7 * 24 * time.Hour
	diaryLookbackDays = 14
)

type ratingsCursor struct {
	V    int      `json:"v"`
	Full int64    `json:"full"`
	Head []string `json:"head,omitempty"`
}

type diaryCursor struct {
	V      int    `json:"v"`
	Full   int64  `json:"full"`
	Newest string `json:"newest,omitempty"`
}

// listRead is one in-flight remote-list read. It reads every required HTML
// page before emitting any film, so a film removed on Letterboxd while the
// host is paging cannot shift the list and make another film look removed.
type listRead struct {
	*letterboxd.ListReader
	username string
	touched  time.Time

	pagesDone bool

	// last is the watchlist snapshot from before this read.
	last watchlistSnapshot

	// Incremental cursor state (ratings and diary).
	incremental   bool
	stopped       bool
	stopOn        func(letterboxd.ListPage) bool
	prevRatings   ratingsCursor
	prevDiary     diaryCursor
	nextCursor    string
	diaryPlayCnts map[string]int

	// Film resolution state once pagesDone is true.
	offset  int
	lookups int
	readAt  time.Time
}

func (r *listRead) completeSnapshot() bool {
	return r.Kind == letterboxd.ListWatchlist || (r.Kind == letterboxd.ListRatings && !r.incremental)
}

func (r *listRead) finished() bool {
	return r.pagesDone && r.offset >= len(r.Films)
}

// ListRemoteState returns the watchlist, ratings, or diary over one or more
// budgeted host pages.
func (p *Provider) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	kind, ok := listKind(req.GetStateKinds())
	if !ok {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync provides the watchlist, ratings, and diary, one at a time.")}, nil
	}
	sess, fault := p.openSession(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	defer p.films.flush(ctx)

	var rd *listRead
	if token := strings.TrimSpace(req.GetPageToken()); token != "" {
		rd, ok = p.popRead(token, sess.username, kind)
		if !ok {
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
				"The Letterboxd "+kind.String()+" read expired before Silo finished it; the next sync starts over.")}, nil
		}
	} else {
		rd = p.newListRead(sess.username, kind, req.GetCursor(), p.now())
	}

	deadline := p.pageDeadline(ctx, p.now())
	noun := kind.String()
	fail := func(err error, what string) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
		p.logger.Warn("letterboxd "+what+" failed", "username", sess.username, "error", err)
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: faultFor(err), UpdatedCredentials: sess.updated()}, nil
	}

	// Each call makes progress by at least one HTML page or one film lookup.
	worked := false
	for !rd.pagesDone {
		if worked && !p.now().Before(deadline) {
			break
		}
		if err := p.readNextListPage(ctx, sess.client, rd); err != nil {
			return fail(err, noun+" read")
		}
		worked = true
	}

	var items []*pluginv1.WatchSyncRemoteState
	warnings := pageWarnings{kind: kind}
	complete := rd.completeSnapshot()
	for rd.pagesDone && rd.offset < len(rd.Films) {
		poster := rd.Films[rd.offset]
		// Only network work spends the page budget.
		film, fetched, stale, err := p.films.resolvePoster(ctx, sess.client, poster,
			!worked || p.now().Before(deadline), rd.lookups >= maxRefreshes)
		if errors.Is(err, errBudgetExceeded) {
			break
		}
		if errors.Is(err, errFilmPageMissing) && !complete {
			// Non-snapshot reads (diary, incremental ratings) can skip a film
			// whose page is gone; complete snapshots must fail so Silo does
			// not treat the film as removed or unrated.
			warnings.missing = append(warnings.missing, poster.Name)
			rd.offset++
			worked = true
			continue
		}
		if err != nil {
			return fail(err, "film lookup "+poster.Slug)
		}
		if fetched {
			worked = true
			rd.lookups++
		}
		if stale {
			warnings.stale = append(warnings.stale, poster.Name)
		}
		switch film.kind() {
		case filmKindMovie:
			if state, ok := p.projectRemoteState(rd, film, poster); ok {
				items = append(items, state)
			}
		case filmKindTV:
			warnings.tv = append(warnings.tv, poster.Name)
		default:
			warnings.unlinked = append(warnings.unlinked, poster.Name)
		}
		rd.offset++
	}

	resp := &pluginv1.WatchSyncListRemoteStateResponse{
		Items:              items,
		CompleteSnapshot:   complete,
		UpdatedCredentials: sess.updated(),
		Warnings:           warnings.list(),
	}
	if rd.finished() {
		resp.NextCursor = rd.nextCursor
	} else {
		token, err := p.parkRead(rd)
		if err != nil {
			return fail(err, noun+" token")
		}
		resp.NextPageToken = token
	}
	p.keep(sess)
	return resp, nil
}

func (p *Provider) newListRead(username string, kind letterboxd.ListKind, rawCursor string, now time.Time) *listRead {
	rd := &listRead{
		ListReader: letterboxd.NewListReader(kind, username),
		username:   username,
		touched:    now,
	}
	switch kind {
	case letterboxd.ListRatings:
		var prev ratingsCursor
		if strings.TrimSpace(rawCursor) != "" && json.Unmarshal([]byte(rawCursor), &prev) == nil && prev.V == cursorVersion && prev.Full > 0 {
			rd.prevRatings = prev
			if now.Sub(time.Unix(prev.Full, 0)) < fullRatingsEvery && len(prev.Head) > 0 {
				seen := make(map[string]bool, len(prev.Head))
				for _, key := range prev.Head {
					seen[key] = true
				}
				rd.incremental = true
				rd.stopOn = func(page letterboxd.ListPage) bool {
					for _, film := range page.Films {
						if seen[headKey(film)] {
							return true
						}
					}
					return false
				}
			}
		}
	case letterboxd.ListDiary:
		var prev diaryCursor
		if strings.TrimSpace(rawCursor) != "" && json.Unmarshal([]byte(rawCursor), &prev) == nil && prev.V == cursorVersion && prev.Full > 0 {
			rd.prevDiary = prev
			if now.Sub(time.Unix(prev.Full, 0)) < fullDiaryEvery && prev.Newest != "" {
				if newest, err := time.Parse("2006-01-02", prev.Newest); err == nil {
					cutoff := newest.AddDate(0, 0, -diaryLookbackDays).Format("2006-01-02")
					rd.incremental = true
					rd.stopOn = func(page letterboxd.ListPage) bool {
						return len(page.Films) > 0 && page.Films[len(page.Films)-1].WatchedOn < cutoff
					}
				}
			}
		}
	}
	return rd
}

func (p *Provider) readNextListPage(ctx context.Context, client *letterboxd.Client, rd *listRead) error {
	page, err := rd.ReadPage(ctx, client)
	if errors.Is(err, letterboxd.ErrForbidden) {
		return errCookieInvalid
	}
	if err != nil {
		return err
	}
	if rd.Next != "" && rd.stopOn != nil && rd.stopOn(page) {
		rd.Next = ""
		rd.stopped = true
	}

	if rd.Kind == letterboxd.ListWatchlist {
		return p.continueWatchlist(ctx, rd, page.Total)
	}
	if rd.Next == "" {
		return p.finalizeListRead(rd)
	}
	return nil
}

// continueWatchlist ends a watchlist read as soon as the pages so far and the
// last snapshot account for every film the site counts, and saves the result
// when the next read can build on it. pageTotal is the count on the page just
// read; one that differs from the first page's means the list is changing.
func (p *Provider) continueWatchlist(ctx context.Context, rd *listRead, pageTotal int) error {
	fullAt, changed := p.now().Unix(), rd.Pages > 1
	if rd.Next != "" {
		if rd.Pages == 1 {
			rd.last = p.watchlists.load(ctx, rd.username)
		}
		var films []letterboxd.Poster
		ok := false
		if pageTotal == rd.Total {
			films, changed, ok = rd.last.extend(rd.Films, rd.Total)
		}
		if !ok {
			return nil
		}
		rd.Films, rd.Next, fullAt = films, "", rd.last.FullAt
	}
	if err := p.finalizeListRead(rd); err != nil {
		return err
	}
	// A list of one page is always read whole, and one without a count can
	// never be completed from a snapshot.
	if changed && rd.Total >= 0 {
		if err := p.watchlists.save(ctx, rd.username, newWatchlistSnapshot(rd.Films, fullAt)); err != nil {
			p.logger.Warn("letterboxd watchlist snapshot not saved; the next read loads every page", "error", err)
		}
	}
	return nil
}

func (p *Provider) finalizeListRead(rd *listRead) error {
	if !rd.stopped {
		if err := rd.CheckComplete(); err != nil {
			return err
		}
	}
	rd.readAt = p.now()
	rd.pagesDone = true
	p.logger.Info("letterboxd "+rd.Kind.String()+" read", "username", rd.username,
		"incremental", rd.incremental, "films", len(rd.Films), "pages", rd.Pages)

	switch rd.Kind {
	case letterboxd.ListRatings:
		next := ratingsCursor{V: cursorVersion, Full: rd.prevRatings.Full}
		if !rd.incremental {
			next.Full = rd.readAt.Unix()
		}
		for i := 0; i < len(rd.Films) && i < ratingsHeadSize; i++ {
			next.Head = append(next.Head, headKey(rd.Films[i]))
		}
		raw, _ := json.Marshal(next)
		rd.nextCursor = string(raw)
	case letterboxd.ListDiary:
		next := diaryCursor{V: cursorVersion, Full: rd.prevDiary.Full, Newest: rd.prevDiary.Newest}
		if !rd.incremental {
			next.Full = rd.readAt.Unix()
		}
		if len(rd.Films) > 0 && rd.Films[0].WatchedOn > next.Newest {
			next.Newest = rd.Films[0].WatchedOn
		}
		raw, _ := json.Marshal(next)
		rd.nextCursor = string(raw)
		rd.Films, rd.diaryPlayCnts = aggregateDiary(rd.Films)
	}
	return nil
}

func (p *Provider) projectRemoteState(rd *listRead, film cachedFilm, poster letterboxd.Poster) (*pluginv1.WatchSyncRemoteState, bool) {
	switch rd.Kind {
	case letterboxd.ListWatchlist:
		state := filmState(film)
		state.Watchlist = &pluginv1.WatchSyncRemoteListState{}
		return state, true
	case letterboxd.ListRatings:
		// Letterboxd shows no rating times, and Letterboxd is the member's
		// source of truth: carrying readAt lets Letterboxd win both-sides
		// rating conflicts while a rating changed only in Silo still exports.
		state := filmState(film)
		state.Rating = &pluginv1.WatchSyncRemoteRatingState{
			Rating:  clampInt32(poster.Rating),
			RatedAt: timestamppb.New(rd.readAt),
		}
		return state, true
	case letterboxd.ListDiary:
		// Date at the start of that day in the plugin's time zone, so an entry
		// logged for a Silo play reads back no newer than that play.
		day, err := time.ParseInLocation("2006-01-02", poster.WatchedOn, p.location)
		if err != nil {
			return nil, false
		}
		state := filmState(film)
		state.Watched = &pluginv1.WatchSyncRemoteWatchedState{
			PlayCount:     clampInt32(max(rd.diaryPlayCnts[poster.LID], 1)),
			LastWatchedAt: timestamppb.New(day),
		}
		return state, true
	default:
		return nil, false
	}
}

// popRead atomically removes and returns the active read for token when it
// matches username and kind. Pop-on-checkout makes token replay, concurrent
// use, and leaked in-use locks structurally impossible, and refuses another
// account's or kind's guess without evicting the owner's read.
func (p *Provider) popRead(token, username string, kind letterboxd.ListKind) (*listRead, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gcReadsLocked()
	rd, ok := p.reads[token]
	if !ok || !strings.EqualFold(rd.username, username) || rd.Kind != kind {
		return nil, false
	}
	delete(p.reads, token)
	rd.touched = p.now()
	return rd, true
}

// parkRead stores rd under a fresh random page token and returns it.
func (p *Provider) parkRead(rd *listRead) (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gcReadsLocked()
	rd.touched = p.now()
	p.reads[token] = rd
	return token, nil
}

func (p *Provider) gcReadsLocked() {
	now := p.now()
	for token, rd := range p.reads {
		if now.Sub(rd.touched) > readTTL {
			delete(p.reads, token)
		}
	}
}

func listKind(kinds []pluginv1.WatchSyncRemoteStateKind) (letterboxd.ListKind, bool) {
	if len(kinds) != 1 {
		return 0, false
	}
	switch kinds[0] {
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST:
		return letterboxd.ListWatchlist, true
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING:
		return letterboxd.ListRatings, true
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED:
		return letterboxd.ListDiary, true
	default:
		return 0, false
	}
}

func headKey(film letterboxd.Poster) string {
	return film.LID + ":" + strconv.Itoa(film.Rating)
}

// aggregateDiary turns diary entries into one entry per film, keeping the
// newest date, and counts each film's entries.
func aggregateDiary(entries []letterboxd.Poster) ([]letterboxd.Poster, map[string]int) {
	plays := make(map[string]int, len(entries))
	index := make(map[string]int, len(entries))
	films := make([]letterboxd.Poster, 0, len(entries))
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
			Year:        clampInt32(film.Year),
			ExternalIds: ids,
		},
	}
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// pageWarnings collects safe notes about list entries a ListRemoteState page
// left out or served from older data.
type pageWarnings struct {
	kind     letterboxd.ListKind
	tv       []string
	unlinked []string
	stale    []string
	missing  []string
}

func (w *pageWarnings) list() []string {
	var tvOne, tvMany, missingOne, missingMany string
	switch w.kind {
	case letterboxd.ListWatchlist:
		tvOne = "Skipped 1 Letterboxd watchlist entry listed as TV, not a movie"
		tvMany = "Skipped %d Letterboxd watchlist entries listed as TV, not movies"
	case letterboxd.ListRatings:
		tvOne = "Skipped the rating of 1 Letterboxd film listed as TV, not a movie"
		tvMany = "Skipped the ratings of %d Letterboxd films listed as TV, not movies"
		missingOne = "Skipped the rating of 1 film whose Letterboxd page was not found"
		missingMany = "Skipped the ratings of %d films whose Letterboxd page was not found"
	case letterboxd.ListDiary:
		tvOne = "Skipped the diary entries of 1 Letterboxd film listed as TV, not a movie"
		tvMany = "Skipped the diary entries of %d Letterboxd films listed as TV, not movies"
		missingOne = "Skipped the diary entries of 1 film whose Letterboxd page was not found"
		missingMany = "Skipped the diary entries of %d films whose Letterboxd page was not found"
	}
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
	add(w.tv, tvOne, tvMany)
	add(w.unlinked,
		"Skipped 1 film that has no TMDB or IMDb link on Letterboxd",
		"Skipped %d films that have no TMDB or IMDb link on Letterboxd")
	add(w.stale,
		"Used saved IDs for 1 film whose Letterboxd page was not found",
		"Used saved IDs for %d films whose Letterboxd page was not found")
	add(w.missing, missingOne, missingMany)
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
