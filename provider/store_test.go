package provider

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

type limitMemStore struct {
	mu         sync.Mutex
	values     map[string][]byte
	failWrites bool
	onWrite    func(key string)
}

func (m *limitMemStore) Read(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	v, ok := m.values[key]
	if ok {
		v = append([]byte(nil), v...)
	}
	m.mu.Unlock()
	return v, ok, nil
}

func (m *limitMemStore) Write(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	hook := m.onWrite
	fail := m.failWrites
	if !fail {
		if len(key) > 256 || len(value) > 256<<10 {
			m.mu.Unlock()
			return fmt.Errorf("instance state limit exceeded")
		}
		if _, exists := m.values[key]; !exists && len(m.values) >= 256 {
			m.mu.Unlock()
			return fmt.Errorf("instance state key limit exceeded")
		}
		m.values[key] = append([]byte(nil), value...)
	}
	m.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if fail {
		return errors.New("write failed")
	}
	return nil
}

func TestFilmCacheShardsStayWithinHostLimits(t *testing.T) {
	store := &limitMemStore{values: map[string][]byte{}}
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	catalog := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := catalog.loadStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 5000 {
		catalog.put(cachedFilm{
			LID: fmt.Sprintf("L%05d", i), Slug: fmt.Sprintf("film-number-%d", i), Title: strings.Repeat("Title ", 20),
			TMDBID: fmt.Sprint(100000 + i), TMDBType: "movie", CheckedAt: now.Unix() - int64(i),
		})
	}
	if err := catalog.flushStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.values) > cacheShards {
		t.Fatalf("%d keys, want at most %d", len(store.values), cacheShards)
	}
	reloaded := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := reloaded.loadStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if film, ok := reloaded.byExternal("tmdb", "100042"); !ok || film.LID != "L00042" {
		t.Fatalf("reloaded lookup = %+v, %v", film, ok)
	}
}

// Films whose write failed are written by the next flush.
func TestFilmCacheRetriesFailedWrites(t *testing.T) {
	store := &limitMemStore{values: map[string][]byte{}, failWrites: true}
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	catalog := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := catalog.loadStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		catalog.put(cachedFilm{LID: fmt.Sprintf("L%d", i), Slug: "s", CheckedAt: now.Unix()})
	}
	if err := catalog.flushStore(t.Context()); err == nil {
		t.Fatal("a failed write was not reported")
	}
	store.failWrites = false
	if err := catalog.flushStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	reloaded := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := reloaded.loadStore(t.Context()); err != nil || len(reloaded.byLID) != 200 {
		t.Fatalf("%d films saved, err %v; want 200", len(reloaded.byLID), err)
	}
}

// Concurrent puts during lock-free flushes never race or drop dirty updates,
// including same-second updates to an entry being trimmed from an oversized shard.
func TestFilmCacheConcurrentPutAndTrimFlush(t *testing.T) {
	store := &limitMemStore{values: map[string][]byte{}}
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	catalog := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := catalog.loadStore(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Fill one shard past maxStateBytes so flushing trims the oldest film.
	targetShard := shardOf("OLD0")
	oldest := cachedFilm{
		LID: "OLD0", Slug: "oldest", Title: strings.Repeat("A", 300),
		TMDBID: "1", TMDBType: "movie", CheckedAt: now.Unix() - 999999,
	}
	catalog.put(oldest)
	for i := 1; i < 40000 && len(catalog.byLID) < 700; i++ {
		lid := fmt.Sprintf("T%05d", i)
		if shardOf(lid) != targetShard {
			continue
		}
		catalog.put(cachedFilm{
			LID: lid, Slug: "s-" + lid, Title: strings.Repeat("Title ", 60),
			TMDBID: fmt.Sprint(300000 + i), TMDBType: "movie", CheckedAt: now.Unix() - int64(i),
		})
	}
	// While flush writes the trimmed shard, update oldest in the same Unix second
	// (e.g. backfilling UID). Trim eviction must not delete the updated entry.
	updated := oldest
	updated.UID = "film:OLD0"
	var once sync.Once
	store.onWrite = func(string) {
		once.Do(func() { catalog.put(updated) })
	}
	if err := catalog.flushStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, ok := catalog.byLIDAny(oldest.LID)
	if !ok || got.UID != updated.UID {
		t.Fatalf("same-second updated film evicted during trim: got=%+v ok=%v", got, ok)
	}

	// Concurrent multi-worker put/flush/lookup stress under -race.
	store.onWrite = nil
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 50 {
				id := worker*100 + i
				catalog.put(cachedFilm{
					LID: fmt.Sprintf("C%04d", id), Slug: fmt.Sprintf("slug-%d", id),
					TMDBID: fmt.Sprint(200000 + id), TMDBType: "movie", CheckedAt: now.Unix(),
				})
				if i%10 == 0 {
					_ = catalog.flushStore(context.Background())
				}
				_, _ = catalog.byExternal("tmdb", fmt.Sprint(200000+id))
			}
		}(g)
	}
	wg.Wait()
	if err := catalog.flushStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := reloaded.loadStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	for g := range 4 {
		for i := range 50 {
			id := g*100 + i
			if _, ok := reloaded.byLIDAny(fmt.Sprintf("C%04d", id)); !ok {
				t.Fatalf("concurrently put film C%04d missing after flush+reload", id)
			}
		}
	}
}

func posters(lids string) []letterboxd.Poster {
	var out []letterboxd.Poster
	for _, lid := range strings.Fields(lids) {
		out = append(out, letterboxd.Poster{LID: lid, Slug: "slug-" + lid})
	}
	return out
}

// extend must either return the site's exact list or refuse: Silo removes
// every film a complete read leaves out.
func TestWatchlistSnapshotExtend(t *testing.T) {
	var snap watchlistSnapshot
	for _, p := range posters("a b c d e f g h") {
		snap.Films = append(snap.Films, cachedPoster{LID: p.LID, Slug: p.Slug})
	}
	for _, tc := range []struct {
		name, pages string
		total       int
		want        string // "" when the pages prove nothing
		changed     bool
	}{
		{"unchanged", "a b c d", 8, "a b c d e f g h", false},
		{"added on top", "x a b c", 9, "x a b c d e f g h", true},
		{"removed from the pages", "a c d e", 7, "a c d e f g h", true},
		{"added and removed in the pages", "x a c d", 8, "x a c d e f g h", true},
		{"removed further down", "a b c d", 7, "", false},
		{"found on a later page", "a b c d e g", 7, "a b c d e g h", true},
		{"added on top and removed further down", "x a b c", 8, "", false},
		{"added again from further down", "g a b c", 8, "", false},
		{"new film below a known one", "a x b c", 9, "", false},
		{"mostly new films", "x y z a", 11, "", false},
		{"only new films", "w x y z", 12, "", false},
		{"no count", "a b c d", -1, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			films, changed, ok := snap.extend(posters(tc.pages), tc.total)
			if ok != (tc.want != "") || changed != tc.changed || !slices.Equal(films, posters(tc.want)) {
				t.Fatalf("extend = %v, changed %v, ok %v; want %q, changed %v", films, changed, ok, tc.want, tc.changed)
			}
		})
	}
	if _, _, ok := (watchlistSnapshot{}).extend(posters("a b"), 2); ok {
		t.Fatal("an empty snapshot completed a read")
	}
}

// Whatever members do between two reads, extend never returns a wrong list.
func TestWatchlistSnapshotExtendRandomEdits(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	accepted := 0
	for range 20000 {
		size := 5 + rng.IntN(30)
		var site []string
		for i := range size {
			site = append(site, fmt.Sprintf("s%d", i))
		}
		var snap watchlistSnapshot
		for _, p := range posters(strings.Join(site, " ")) {
			snap.Films = append(snap.Films, cachedPoster{LID: p.LID, Slug: p.Slug})
		}
		for edit := range rng.IntN(6) {
			switch i := rng.IntN(len(site)); rng.IntN(3) {
			case 0:
				site = append([]string{fmt.Sprintf("n%d", edit)}, site...)
			case 1:
				site = slices.Delete(site, i, i+1)
			default: // removed and added again
				lid := site[i]
				site = append([]string{lid}, slices.Delete(site, i, i+1)...)
			}
			if len(site) == 0 {
				break
			}
		}
		read := min(len(site), 4*(1+rng.IntN(4)))
		want := posters(strings.Join(site, " "))
		if films, _, ok := snap.extend(want[:read], len(site)); ok {
			accepted++
			if !slices.Equal(films, want) {
				t.Fatalf("read %d films of %v, got %v", read, site, films)
			}
		}
	}
	if accepted < 1000 {
		t.Fatalf("only %d reads were completed from the snapshot", accepted)
	}
}

// Concurrent accountStore operations never race or lose updates.
func TestAccountStoreConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := &limitMemStore{values: map[string][]byte{}}
	accounts := &accountStore{store: store, now: func() time.Time { return now }}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			user := fmt.Sprintf("user%d", worker)
			if _, err := accounts.diaryStart(ctx, user); err != nil {
				t.Errorf("diaryStart %s: %v", user, err)
			}
			for i := range 10 {
				entry := loggedEntry{LID: fmt.Sprintf("L%d", i), ID: fmt.Sprintf("e%d-%d", worker, i), Logged: now.Unix(), Updated: "1"}
				if err := accounts.addEntry(ctx, user, entry); err != nil {
					t.Errorf("addEntry: %v", err)
				}
				_, _, _ = accounts.newestEntry(ctx, user, entry.LID)
			}
			accounts.dropFilmEntries(ctx, user, "L0")
		}(g)
	}
	wg.Wait()

	for g := range 4 {
		user := fmt.Sprintf("user%d", g)
		if _, found, err := accounts.newestEntry(ctx, user, "L0"); err != nil || found {
			t.Fatalf("%s L0: found=%v err=%v, want dropped", user, found, err)
		}
		if _, found, err := accounts.newestEntry(ctx, user, "L9"); err != nil || !found {
			t.Fatalf("%s L9: found=%v err=%v, want kept", user, found, err)
		}
	}
}

// A rating of an entry can finish after a newer viewing was logged or the
// film's entries were forgotten. It must not bring the old entry back, or the
// next rating would overwrite the earlier viewing's.
func TestReplaceEntryNeverBringsAnEntryBack(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	accounts := &accountStore{store: &limitMemStore{values: map[string][]byte{}}, now: func() time.Time { return now }}
	older := loggedEntry{LID: "L1", ID: "e1", Logged: now.Unix(), Updated: "1"}
	newer := loggedEntry{LID: "L1", ID: "e2", Logged: now.Unix(), Updated: "1"}
	for _, entry := range []loggedEntry{older, newer} {
		if err := accounts.addEntry(ctx, "user", entry); err != nil {
			t.Fatal(err)
		}
	}
	older.Updated = "2"
	if err := accounts.replaceEntry(ctx, "user", older); err != nil {
		t.Fatal(err)
	}
	if got, found, err := accounts.newestEntry(ctx, "user", "L1"); err != nil || !found || got != newer {
		t.Fatalf("newest = %+v, %v, %v; want %+v", got, found, err, newer)
	}
	accounts.dropFilmEntries(ctx, "user", "L1")
	if err := accounts.replaceEntry(ctx, "user", newer); err != nil {
		t.Fatal(err)
	}
	if got, found, _ := accounts.newestEntry(ctx, "user", "L1"); found {
		t.Fatalf("forgotten entry came back: %+v", got)
	}
}
