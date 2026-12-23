package provider

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// maxStateBytes leaves headroom under the host's 256 KiB value limit.
	maxStateBytes = 240 << 10

	// Film catalog shard constants (preserve 64-shard films/%02x layout).
	cacheShards        = 64
	positiveTTL        = 180 * 24 * time.Hour
	negativeTTL        = 30 * 24 * time.Hour
	cacheShardKeyFmt   = "films/%02x"
	cacheSchemaVersion = 1

	// Watchlist snapshot cache constants.
	watchlistKeyPrefix = "watchlist/"
	watchlistFullEvery = 24 * time.Hour

	// Account diary state constants.
	accountsKey      = "accounts"
	diaryGrace       = 24 * time.Hour
	diaryEntryWindow = 7 * 24 * time.Hour
	maxLoggedEntries = 200
)

// errBudgetExceeded reports that resolving a poster would require a network
// request after the page budget was spent.
var errBudgetExceeded = errors.New("page budget exceeded")

// readJSON loads and unmarshals one key from store. Decode errors are returned
// separately from store I/O errors via errDecodeJSON so callers can decide
// whether corrupt state means "refetch" or "retry".
var errDecodeJSON = errors.New("decode stored state")

func readJSON[T any](ctx context.Context, store StateStore, key string) (T, bool, error) {
	var zero T
	if store == nil {
		return zero, false, nil
	}
	raw, found, err := store.Read(ctx, key)
	if err != nil || !found {
		return zero, false, err
	}
	var value T
	if raw, err = gunzipState(raw); err == nil {
		err = json.Unmarshal(raw, &value)
	}
	if err != nil {
		return zero, false, fmt.Errorf("%w %s: %w", errDecodeJSON, key, err)
	}
	return value, true, nil
}

// writeJSON stores value as JSON, gzipped only when the host would refuse it
// for its size.
func writeJSON(ctx context.Context, store StateStore, key string, value any) error {
	if store == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(raw) > maxStateBytes {
		var packed bytes.Buffer
		zw := gzip.NewWriter(&packed)
		if _, err := zw.Write(raw); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		raw = packed.Bytes()
	}
	return store.Write(ctx, key, raw)
}

func gunzipState(raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		return raw, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// --- Film catalog ---

type filmKind int

const (
	filmKindUnlinked filmKind = iota
	filmKindMovie
	filmKindTV
)

type writeTarget struct {
	lid  string
	uid  string // optional; the diary's rewatch check needs it
	slug string // optional; used as Referer and CSRF page
	tv   bool   // Letterboxd maps the title to a TMDB TV entry
}

// cachedFilm is a resolved film page persisted in films/%02x shards.
type cachedFilm struct {
	LID       string `json:"l"`
	UID       string `json:"u,omitempty"`
	Slug      string `json:"s"`
	Title     string `json:"t,omitempty"`
	Year      int    `json:"y,omitempty"`
	TMDBID    string `json:"tm,omitempty"`
	TMDBType  string `json:"tt,omitempty"`
	IMDbID    string `json:"im,omitempty"`
	CheckedAt int64  `json:"c"`
}

func cachedFromPage(f letterboxd.FilmPage, now time.Time) cachedFilm {
	return cachedFilm{
		LID: f.LID, UID: f.UID, Slug: f.Slug, Title: f.Title, Year: f.Year,
		TMDBID: f.TMDBID, TMDBType: f.TMDBType, IMDbID: f.IMDbID,
		CheckedAt: now.Unix(),
	}
}

func (f cachedFilm) kind() filmKind {
	if f.TMDBType == "tv" {
		return filmKindTV
	}
	if f.TMDBType == "movie" && (f.TMDBID != "" || f.IMDbID != "") {
		return filmKindMovie
	}
	return filmKindUnlinked
}

func (f cachedFilm) fresh(now time.Time) bool {
	ttl := negativeTTL
	if f.kind() == filmKindMovie {
		ttl = positiveTTL
	}
	return now.Sub(time.Unix(f.CheckedAt, 0)) < ttl
}

type shardFile struct {
	Version int                   `json:"v"`
	Films   map[string]cachedFilm `json:"f"`
}

// filmCatalog resolves Letterboxd films to external IDs, classifies movies vs
// TV vs unlinked titles, and persists lookups across 64 host StateStore shards.
// Store RPCs run outside mu so concurrent accounts never stall behind 64-shard
// loads or flushes.
type filmCatalog struct {
	store  StateStore
	now    func() time.Time
	logger hclog.Logger

	loadMu  sync.Mutex
	flushMu sync.Mutex

	mu       sync.Mutex
	loaded   bool
	byLID    map[string]cachedFilm
	dirty    map[int]bool
	shardGen [cacheShards]uint64
}

func newFilmCatalog(store StateStore, now func() time.Time, logger hclog.Logger) *filmCatalog {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	return &filmCatalog{
		store:  store,
		now:    now,
		logger: logger,
		byLID:  map[string]cachedFilm{},
		dirty:  map[int]bool{},
	}
}

func (c *filmCatalog) ensureLoaded(ctx context.Context) {
	if err := c.loadStore(ctx); err != nil {
		c.logger.Warn("letterboxd film cache unavailable; continuing without it", "error", err)
	}
}

// flush persists dirty shards with a detached timeout so an almost-spent RPC
// deadline does not lose lookups already paid for.
func (c *filmCatalog) flush(ctx context.Context) {
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.flushStore(flushCtx); err != nil {
		c.logger.Warn("letterboxd film cache write failed", "error", err)
	}
}

// resolvePoster returns external IDs and classification for a listed poster.
// Fresh cache hits return fetched=false; misses return errBudgetExceeded when
// allowNetwork is false, or fetch the film page and fall back to a stale entry
// (stale=true) if the page now answers 404.
func (c *filmCatalog) resolvePoster(
	ctx context.Context,
	client *letterboxd.Client,
	poster letterboxd.Poster,
	allowNetwork bool,
) (film cachedFilm, fetched, stale bool, err error) {
	c.ensureLoaded(ctx)
	if cached, ok := c.byLIDFresh(poster.LID); ok {
		return cached, false, false, nil
	}
	if !allowNetwork {
		return cachedFilm{}, false, false, errBudgetExceeded
	}
	page, err := client.Film(ctx, poster.Slug)
	if errors.Is(err, letterboxd.ErrNotFound) {
		if old, ok := c.byLIDAny(poster.LID); ok {
			return old, true, true, nil
		}
		return cachedFilm{}, false, false, fmt.Errorf("film %s: %w", poster.Slug, errFilmPageMissing)
	}
	if err != nil {
		return cachedFilm{}, false, false, err
	}
	film = cachedFromPage(page, c.now())
	film.LID = poster.LID
	if film.UID == "" {
		film.UID = poster.UID
	}
	if film.Title == "" {
		film.Title, film.Year = letterboxd.TitleYear(poster.Name)
	}
	c.put(film)
	return film, true, false, nil
}

// resolveTarget finds the Letterboxd film for a Silo event: by the
// letterboxd:<lid> key a previous read returned, else by TMDB ID, else by IMDb
// ID. A known key reuses its cached slug and UID even past the refresh TTL.
func (c *filmCatalog) resolveTarget(
	ctx context.Context,
	client *letterboxd.Client,
	providerItemKey string,
	externalIDs map[string]string,
) (writeTarget, error) {
	c.ensureLoaded(ctx)
	if lid, ok := strings.CutPrefix(providerItemKey, itemKeyPrefix); ok && letterboxd.ValidLID(lid) {
		target := writeTarget{lid: lid}
		if film, ok := c.byLIDAny(lid); ok {
			target.slug, target.uid = film.Slug, film.UID
		}
		return target, nil
	}
	lookups := [2]struct{ namespace, id string }{
		{"tmdb", externalIDs["tmdb"]},
		{"imdb", externalIDs["imdb"]},
	}
	for _, lookup := range lookups {
		id := strings.TrimSpace(lookup.id)
		if id == "" {
			continue
		}
		film, ok := c.byExternal(lookup.namespace, id)
		if !ok {
			page, err := client.FilmByExternalID(ctx, lookup.namespace, id)
			if errors.Is(err, letterboxd.ErrNotFound) {
				continue
			}
			if err != nil {
				return writeTarget{}, err
			}
			film = cachedFromPage(page, c.now())
			c.put(film)
		}
		// Letterboxd redirecting a TMDB id to a film with another TMDB id
		// means it is not this movie.
		if lookup.namespace == "tmdb" && film.TMDBID != "" && film.TMDBID != id {
			continue
		}
		return writeTarget{lid: film.LID, uid: film.UID, slug: film.Slug, tv: film.kind() == filmKindTV}, nil
	}
	return writeTarget{}, letterboxd.ErrNotFound
}

// ensureUID returns target's Letterboxd UID, fetching and caching the film
// page once when an entry predates UID caching.
func (c *filmCatalog) ensureUID(ctx context.Context, client *letterboxd.Client, target writeTarget) (string, error) {
	if target.uid != "" || target.slug == "" {
		return target.uid, nil
	}
	c.ensureLoaded(ctx)
	page, err := client.Film(ctx, target.slug)
	switch {
	case err == nil:
		film := cachedFromPage(page, c.now())
		if film.LID == target.lid {
			c.put(film)
		}
		return page.UID, nil
	case errors.Is(err, letterboxd.ErrNotFound), errors.Is(err, letterboxd.ErrUnexpectedPage):
		return "", nil
	default:
		return "", err
	}
}

func shardOf(lid string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(lid))
	return int(h.Sum32() % cacheShards)
}

func (c *filmCatalog) loadStore(ctx context.Context) error {
	c.mu.Lock()
	if c.loaded || c.store == nil {
		c.loaded = true
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	c.loadMu.Lock()
	defer c.loadMu.Unlock()

	c.mu.Lock()
	if c.loaded {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	// Read all 64 shards without holding c.mu so concurrent lookups never stall.
	var fetched []cachedFilm
	for shard := range cacheShards {
		file, found, err := readJSON[shardFile](ctx, c.store, fmt.Sprintf(cacheShardKeyFmt, shard))
		if err != nil {
			if errors.Is(err, errDecodeJSON) {
				continue // unreadable shard: refetching is cheap enough
			}
			return fmt.Errorf("read film cache: %w", err)
		}
		if !found || file.Version != cacheSchemaVersion {
			continue
		}
		for lid, film := range file.Films {
			if film.LID == lid && letterboxd.ValidLID(lid) {
				fetched = append(fetched, film)
			}
		}
	}

	c.mu.Lock()
	for _, film := range fetched {
		// A lookup made while the store was unreachable is newer.
		if current, ok := c.byLID[film.LID]; ok && current.CheckedAt >= film.CheckedAt {
			continue
		}
		c.byLID[film.LID] = film
	}
	c.loaded = true
	c.mu.Unlock()
	return nil
}

func (c *filmCatalog) byLIDAny(lid string) (cachedFilm, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	film, ok := c.byLID[lid]
	return film, ok
}

func (c *filmCatalog) byLIDFresh(lid string) (cachedFilm, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	film, ok := c.byLID[lid]
	if !ok || !film.fresh(c.now()) {
		return cachedFilm{}, false
	}
	return film, true
}

// byExternal finds a fresh cached film by TMDB movie ID or IMDb ID by scanning
// byLID directly, eliminating secondary index maps that could desync on trim or
// overwrite.
func (c *filmCatalog) byExternal(namespace, id string) (cachedFilm, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, film := range c.byLID {
		match := false
		if namespace == "imdb" {
			match = film.IMDbID == id
		} else {
			match = film.TMDBID == id && film.TMDBType == "movie"
		}
		if match && film.fresh(now) {
			return film, true
		}
	}
	return cachedFilm{}, false
}

func (c *filmCatalog) put(film cachedFilm) {
	if !letterboxd.ValidLID(film.LID) {
		return
	}
	shard := shardOf(film.LID)
	c.mu.Lock()
	c.byLID[film.LID] = film
	c.dirty[shard] = true
	c.shardGen[shard]++
	c.mu.Unlock()
}

func (c *filmCatalog) flushStore(ctx context.Context) error {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	// Snapshot dirty shards and group their films in one O(N) pass under mu.
	c.mu.Lock()
	if c.store == nil {
		clear(c.dirty)
		c.mu.Unlock()
		return nil
	}
	if !c.loaded || len(c.dirty) == 0 {
		c.mu.Unlock()
		return nil
	}
	shards := make([]int, 0, len(c.dirty))
	gens := make(map[int]uint64, len(c.dirty))
	grouped := make(map[int][]cachedFilm, len(c.dirty))
	for shard := range c.dirty {
		shards = append(shards, shard)
		gens[shard] = c.shardGen[shard]
	}
	sort.Ints(shards)
	for lid, film := range c.byLID {
		if shard := shardOf(lid); c.dirty[shard] {
			grouped[shard] = append(grouped[shard], film)
		}
	}
	c.mu.Unlock()

	for _, shard := range shards {
		raw, dropped, err := encodeShard(grouped[shard])
		if err != nil {
			return err
		}
		if err := c.store.Write(ctx, fmt.Sprintf(cacheShardKeyFmt, shard), raw); err != nil {
			return fmt.Errorf("write film cache: %w", err)
		}
		c.mu.Lock()
		for _, film := range dropped {
			if cur, ok := c.byLID[film.LID]; ok && cur == film {
				delete(c.byLID, film.LID)
			}
		}
		if c.shardGen[shard] == gens[shard] {
			delete(c.dirty, shard)
		}
		c.mu.Unlock()
	}
	return nil
}

func encodeShard(films []cachedFilm) ([]byte, []cachedFilm, error) {
	// Newest first, so trimming drops the entries checked longest ago.
	sort.Slice(films, func(i, j int) bool {
		if films[i].CheckedAt != films[j].CheckedAt {
			return films[i].CheckedAt > films[j].CheckedAt
		}
		return films[i].LID < films[j].LID
	})
	var dropped []cachedFilm
	for {
		file := shardFile{Version: cacheSchemaVersion, Films: make(map[string]cachedFilm, len(films))}
		for _, film := range films {
			file.Films[film.LID] = film
		}
		raw, err := json.Marshal(file)
		if err != nil {
			return nil, nil, err
		}
		if len(raw) <= maxStateBytes || len(films) == 0 {
			return raw, dropped, nil
		}
		keep := len(films) * 9 / 10
		dropped = append(dropped, films[keep:]...)
		films = films[:keep]
	}
}

// --- Watchlist snapshot cache ---

// watchlistSnapshot is an account's watchlist as last known, newest first.
type watchlistSnapshot struct {
	// FullAt is when every page was last read.
	FullAt int64          `json:"a"`
	Films  []cachedPoster `json:"p"`
}

type cachedPoster struct {
	LID  string `json:"l"`
	UID  string `json:"u,omitempty"`
	Slug string `json:"s"`
	Name string `json:"n,omitempty"`
}

func newWatchlistSnapshot(films []letterboxd.Poster, fullAt int64) watchlistSnapshot {
	snap := watchlistSnapshot{FullAt: fullAt, Films: make([]cachedPoster, len(films))}
	for i, f := range films {
		snap.Films[i] = cachedPoster{LID: f.LID, UID: f.UID, Slug: f.Slug, Name: f.Name}
	}
	return snap
}

// extend completes the first pages of a watchlist of total films with the
// older films of the snapshot. changed reports whether the result differs from
// the snapshot, and ok is false when the pages do not prove what the rest is.
//
// The site lists films newest first, so once the pages reach a film the
// snapshot has, everything after them was already there: the rest is the
// snapshot's films after that one, less any removed since. The site's own count
// says whether any were. A film added again, or an order that is not newest
// first, breaks the pattern, and the read goes on to the next page.
func (s watchlistSnapshot) extend(pages []letterboxd.Poster, total int) (films []letterboxd.Poster, changed, ok bool) {
	next, added := 0, 0
	for _, film := range pages {
		i := slices.IndexFunc(s.Films[next:], func(c cachedPoster) bool { return c.LID == film.LID })
		switch {
		case i >= 0:
			next += i + 1
		case next > 0:
			return nil, false, false
		default:
			added++
		}
	}
	// Mostly new pages are weak evidence of where the snapshot continues.
	if 2*added > len(pages) || len(pages)+len(s.Films)-next != total {
		return nil, false, false
	}
	films = slices.Grow(slices.Clone(pages), len(s.Films)-next)
	for _, p := range s.Films[next:] {
		films = append(films, letterboxd.Poster{LID: p.LID, UID: p.UID, Slug: p.Slug, Name: p.Name})
	}
	return films, added > 0 || next != len(pages), true
}

// watchlistCache keeps each account's watchlist snapshot in instance state,
// one key per account.
type watchlistCache struct {
	store StateStore
	now   func() time.Time
}

func watchlistKey(username string) string { return watchlistKeyPrefix + strings.ToLower(username) }

// load returns the account's snapshot, or an empty one when there is none or
// a full read is due.
func (w watchlistCache) load(ctx context.Context, username string) watchlistSnapshot {
	snap, found, err := readJSON[watchlistSnapshot](ctx, w.store, watchlistKey(username))
	if err != nil || !found || w.now().Sub(time.Unix(snap.FullAt, 0)) >= watchlistFullEvery {
		return watchlistSnapshot{}
	}
	return snap
}

func (w watchlistCache) save(ctx context.Context, username string, snap watchlistSnapshot) error {
	return writeJSON(ctx, w.store, watchlistKey(username), snap)
}

// remove takes films the plugin removed on the site out of the snapshot, so
// the next read does not have to look for what is gone.
func (w watchlistCache) remove(ctx context.Context, username string, lids []string) error {
	snap := w.load(ctx, username)
	known := len(snap.Films)
	snap.Films = slices.DeleteFunc(snap.Films, func(p cachedPoster) bool { return slices.Contains(lids, p.LID) })
	if len(snap.Films) == known {
		return nil
	}
	return w.save(ctx, username, snap)
}

// --- Per-account diary state ---

type accountState struct {
	DiaryStart int64         `json:"s,omitempty"`
	Entries    []loggedEntry `json:"e,omitempty"`
}

type loggedEntry struct {
	LID     string `json:"l"`
	ID      string `json:"i"`
	Logged  int64  `json:"t"`
	Updated string `json:"u"`
}

// accountStore persists per-account diary start timestamps and recent logged
// entries under accountsKey. Reads after warm-up take only an RLock; store I/O
// is serialized under ioMu so concurrent updates never clobber each other.
type accountStore struct {
	store StateStore
	now   func() time.Time

	ioMu     sync.Mutex
	mu       sync.RWMutex
	loaded   bool
	accounts map[string]accountState
}

func newAccountStore(store StateStore, now func() time.Time) *accountStore {
	return &accountStore{store: store, now: now, accounts: map[string]accountState{}}
}

func (s *accountStore) ensureLoaded(ctx context.Context) error {
	s.mu.RLock()
	if s.loaded || s.store == nil {
		s.mu.RUnlock()
		return nil
	}
	s.mu.RUnlock()

	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	return s.loadWithIOLock(ctx)
}

func (s *accountStore) loadWithIOLock(ctx context.Context) error {
	s.mu.RLock()
	if s.loaded || s.store == nil {
		s.mu.RUnlock()
		return nil
	}
	s.mu.RUnlock()

	loaded, found, err := readJSON[map[string]accountState](ctx, s.store, accountsKey)
	if err != nil {
		return fmt.Errorf("read account state: %w", err)
	}
	s.mu.Lock()
	if found && loaded != nil {
		s.accounts = loaded
	}
	s.loaded = true
	s.mu.Unlock()
	return nil
}

func (s *accountStore) get(ctx context.Context, username string) (accountState, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return accountState{}, err
	}
	key := strings.ToLower(username)
	s.mu.RLock()
	state := s.accounts[key]
	s.mu.RUnlock()
	return state, nil
}

func (s *accountStore) update(ctx context.Context, username string, change func(*accountState)) (accountState, error) {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if err := s.loadWithIOLock(ctx); err != nil {
		return accountState{}, err
	}
	key := strings.ToLower(username)
	s.mu.RLock()
	next := make(map[string]accountState, len(s.accounts)+1)
	for account, st := range s.accounts {
		next[account] = st
	}
	s.mu.RUnlock()

	state := next[key]
	state.Entries = slices.Clone(state.Entries)
	change(&state)
	cutoff := s.now().Add(-diaryEntryWindow).Unix()
	state.Entries = slices.DeleteFunc(state.Entries, func(e loggedEntry) bool { return e.Logged < cutoff })
	if n := len(state.Entries); n > maxLoggedEntries {
		state.Entries = state.Entries[n-maxLoggedEntries:]
	}
	next[key] = state
	if err := writeJSON(ctx, s.store, accountsKey, next); err != nil {
		return accountState{}, fmt.Errorf("write account state: %w", err)
	}
	s.mu.Lock()
	s.accounts = next
	s.mu.Unlock()
	return state, nil
}

func (s *accountStore) diaryStart(ctx context.Context, username string) (time.Time, error) {
	state, err := s.get(ctx, username)
	if err == nil && state.DiaryStart == 0 {
		state, err = s.update(ctx, username, func(st *accountState) {
			if st.DiaryStart == 0 {
				st.DiaryStart = s.now().Unix()
			}
		})
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(state.DiaryStart, 0), nil
}

func (s *accountStore) newestEntry(ctx context.Context, username, lid string) (loggedEntry, bool, error) {
	state, err := s.get(ctx, username)
	if err != nil {
		return loggedEntry{}, false, err
	}
	cutoff := s.now().Add(-diaryEntryWindow).Unix()
	var newest loggedEntry
	found := false
	for _, e := range state.Entries {
		if e.LID == lid && e.Logged >= cutoff && (!found || e.Logged >= newest.Logged) {
			newest, found = e, true
		}
	}
	return newest, found, nil
}

func (s *accountStore) addEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := s.update(ctx, username, func(st *accountState) {
		// Only the newest viewing of a film may receive later ratings, so
		// replace any older entry for the same LID.
		st.Entries = slices.DeleteFunc(st.Entries, func(e loggedEntry) bool { return e.LID == entry.LID })
		st.Entries = append(st.Entries, entry)
	})
	return err
}

func (s *accountStore) replaceEntry(ctx context.Context, username string, entry loggedEntry) error {
	_, err := s.update(ctx, username, func(st *accountState) {
		for i := range st.Entries {
			if st.Entries[i].ID == entry.ID {
				st.Entries[i] = entry
			}
		}
	})
	return err
}

// dropFilmEntries forgets every tracked entry for lid, so an edited or deleted
// newest entry can never fall back and overwrite an earlier viewing's rating.
func (s *accountStore) dropFilmEntries(ctx context.Context, username, lid string) {
	_, _ = s.update(ctx, username, func(st *accountState) {
		st.Entries = slices.DeleteFunc(st.Entries, func(e loggedEntry) bool { return e.LID == lid })
	})
}
