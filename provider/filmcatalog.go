package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// StateStore is the host's per-installation key/value store (runtime host
// instance state). Keys are at most 256 bytes, values at most 256 KiB, and an
// installation holds at most 256 keys.
type StateStore interface {
	Read(ctx context.Context, key string) ([]byte, bool, error)
	Write(ctx context.Context, key string, value []byte) error
}

const (
	cacheShards        = 64
	maxShardBytes      = 240 << 10 // headroom under the host's 256 KiB value limit
	positiveTTL        = 180 * 24 * time.Hour
	negativeTTL        = 30 * 24 * time.Hour
	cacheShardKeyFmt   = "films/%02x"
	cacheSchemaVersion = 1
)

// errFilmPageMissing is a listed film whose page answers 404. Leaving the film
// out of a complete snapshot would make Silo remove it, so the read fails
// instead, unless an older lookup of the film is cached.
var errFilmPageMissing = errors.New("a listed film's page was not found")

// filmKind classifies a resolved Letterboxd film page for sync eligibility.
type filmKind int

const (
	filmKindUnlinked filmKind = iota
	filmKindMovie
	filmKindTV
)

// posterResolution reports how filmCatalog.resolvePoster satisfied a lookup.
type posterResolution int

const (
	posterFromCache posterResolution = iota
	posterBudgetExceeded
	posterFetched
	posterStale
)

// writeTarget is the Letterboxd film an event changes.
type writeTarget struct {
	lid  string
	uid  string // optional; the diary's rewatch check needs it
	slug string // optional; used as the Referer
	tv   bool   // Letterboxd maps the title to a TMDB TV entry
}

// cachedFilm is a resolved film page. Films without a TMDB movie link are
// cached too, so TV entries and unlinked shorts are not refetched every sync.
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
type filmCatalog struct {
	store  StateStore
	now    func() time.Time
	logger hclog.Logger

	mu     sync.Mutex
	loaded bool
	byLID  map[string]cachedFilm
	byTMDB map[string]string
	byIMDb map[string]string
	dirty  map[int]bool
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
		byTMDB: map[string]string{},
		byIMDb: map[string]string{},
		dirty:  map[int]bool{},
	}
}

// load warms the catalog from host state once, warning and continuing on a
// store failure. A failed load leaves loaded=false so flush waits until a
// later load succeeds and never overwrites stored shards with a partial copy.
func (c *filmCatalog) load(ctx context.Context) {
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
// Fresh cache hits spend no network budget; misses return posterBudgetExceeded
// when allowNetwork is false, or fetch the film page and fall back to a stale
// cached entry if the page now answers 404.
func (c *filmCatalog) resolvePoster(
	ctx context.Context,
	client *letterboxd.Client,
	poster letterboxd.Poster,
	allowNetwork bool,
) (cachedFilm, posterResolution, error) {
	if film, ok := c.byLIDFresh(poster.LID); ok {
		return film, posterFromCache, nil
	}
	if !allowNetwork {
		return cachedFilm{}, posterBudgetExceeded, nil
	}
	page, err := client.Film(ctx, poster.Slug)
	if errors.Is(err, letterboxd.ErrNotFound) {
		if old, ok := c.byLIDAny(poster.LID); ok {
			return old, posterStale, nil
		}
		return cachedFilm{}, posterFetched, fmt.Errorf("film %s: %w", poster.Slug, errFilmPageMissing)
	}
	if err != nil {
		return cachedFilm{}, posterFetched, err
	}
	film := cachedFromPage(page, c.now())
	film.LID = poster.LID
	if film.UID == "" {
		film.UID = poster.UID
	}
	if film.Title == "" {
		film.Title, film.Year = letterboxd.TitleYear(poster.Name)
	}
	c.put(film)
	return film, posterFetched, nil
}

// resolveTarget finds the Letterboxd film for a Silo event: by the
// letterboxd:<lid> key a previous read returned, else by TMDB ID, else by IMDb
// ID. A known key reuses its cached slug and UID even past the refresh TTL,
// since Letterboxd LID-to-slug/UID mappings do not expire.
func (c *filmCatalog) resolveTarget(
	ctx context.Context,
	client *letterboxd.Client,
	providerItemKey string,
	externalIDs map[string]string,
) (writeTarget, error) {
	if lid, ok := strings.CutPrefix(providerItemKey, itemKeyPrefix); ok && letterboxd.ValidLID(lid) {
		// Keys come from our own reads, which only return movies, so the LID
		// alone is enough to write.
		target := writeTarget{lid: lid}
		if film, ok := c.byLIDAny(lid); ok {
			target.slug, target.uid = film.Slug, film.UID
		}
		return target, nil
	}
	lookups := []struct{ namespace, id string }{{"tmdb", externalIDs["tmdb"]}, {"imdb", externalIDs["imdb"]}}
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
// page once when an entry predates UID caching. A missing or unreadable page
// returns an empty UID so diary logging can proceed without a rewatch flag;
// transient errors such as rate limits are returned so the play retries.
func (c *filmCatalog) ensureUID(ctx context.Context, client *letterboxd.Client, target writeTarget) (string, error) {
	if target.uid != "" || target.slug == "" {
		return target.uid, nil
	}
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
	defer c.mu.Unlock()
	if c.loaded || c.store == nil {
		c.loaded = true
		return nil
	}
	for shard := 0; shard < cacheShards; shard++ {
		raw, found, err := c.store.Read(ctx, fmt.Sprintf(cacheShardKeyFmt, shard))
		if err != nil {
			return fmt.Errorf("read film cache: %w", err)
		}
		if !found {
			continue
		}
		var file shardFile
		if json.Unmarshal(raw, &file) != nil || file.Version != cacheSchemaVersion {
			continue // unreadable or old shard: refetching is cheap enough
		}
		for lid, film := range file.Films {
			if film.LID != lid || !letterboxd.ValidLID(lid) {
				continue
			}
			// A lookup made while the store was unreachable is newer.
			if current, ok := c.byLID[lid]; ok && current.CheckedAt >= film.CheckedAt {
				continue
			}
			c.indexLocked(film)
		}
	}
	c.loaded = true
	return nil
}

func (c *filmCatalog) indexLocked(film cachedFilm) {
	c.forgetLocked(film.LID)
	c.byLID[film.LID] = film
	if film.TMDBID != "" && film.TMDBType == "movie" {
		c.byTMDB[film.TMDBID] = film.LID
	}
	if film.IMDbID != "" {
		c.byIMDb[film.IMDbID] = film.LID
	}
}

// forgetLocked removes a film and the external ids that point to it.
func (c *filmCatalog) forgetLocked(lid string) {
	old, ok := c.byLID[lid]
	if !ok {
		return
	}
	if c.byTMDB[old.TMDBID] == lid {
		delete(c.byTMDB, old.TMDBID)
	}
	if c.byIMDb[old.IMDbID] == lid {
		delete(c.byIMDb, old.IMDbID)
	}
	delete(c.byLID, lid)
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

func (c *filmCatalog) byExternal(namespace, id string) (cachedFilm, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	index := c.byTMDB
	if namespace == "imdb" {
		index = c.byIMDb
	}
	lid, ok := index[id]
	if !ok {
		return cachedFilm{}, false
	}
	film, ok := c.byLID[lid]
	if !ok || !film.fresh(c.now()) {
		return cachedFilm{}, false
	}
	return film, true
}

func (c *filmCatalog) put(film cachedFilm) {
	if !letterboxd.ValidLID(film.LID) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.indexLocked(film)
	c.dirty[shardOf(film.LID)] = true
}

func (c *filmCatalog) flushStore(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		c.dirty = map[int]bool{}
		return nil
	}
	if !c.loaded || len(c.dirty) == 0 {
		return nil
	}
	shards := make([]int, 0, len(c.dirty))
	for shard := range c.dirty {
		shards = append(shards, shard)
	}
	sort.Ints(shards)
	for _, shard := range shards {
		raw, err := c.encodeShardLocked(shard)
		if err != nil {
			return err
		}
		if err := c.store.Write(ctx, fmt.Sprintf(cacheShardKeyFmt, shard), raw); err != nil {
			return fmt.Errorf("write film cache: %w", err)
		}
		delete(c.dirty, shard)
	}
	return nil
}

func (c *filmCatalog) encodeShardLocked(shard int) ([]byte, error) {
	var films []cachedFilm
	for lid, film := range c.byLID {
		if shardOf(lid) == shard {
			films = append(films, film)
		}
	}
	// Newest first, so trimming drops the entries checked longest ago.
	sort.Slice(films, func(i, j int) bool {
		if films[i].CheckedAt != films[j].CheckedAt {
			return films[i].CheckedAt > films[j].CheckedAt
		}
		return films[i].LID < films[j].LID
	})
	for {
		file := shardFile{Version: cacheSchemaVersion, Films: make(map[string]cachedFilm, len(films))}
		for _, film := range films {
			file.Films[film.LID] = film
		}
		raw, err := json.Marshal(file)
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxShardBytes || len(films) == 0 {
			return raw, nil
		}
		keep := len(films) * 9 / 10
		for _, dropped := range films[keep:] {
			c.forgetLocked(dropped.LID)
		}
		films = films[:keep]
	}
}
