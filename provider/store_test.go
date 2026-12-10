package provider

import (
	"context"
	"errors"
	"fmt"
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
	onRead     func(key string)
	onWrite    func(key string)
}

func (m *limitMemStore) Read(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	hook := m.onRead
	v, ok := m.values[key]
	if ok {
		v = append([]byte(nil), v...)
	}
	m.mu.Unlock()
	if hook != nil {
		hook(key)
	}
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

// Concurrent puts during lock-free flushes never race or drop dirty updates,
// including same-second updates to an entry being trimmed from an oversized shard.
func TestFilmCacheConcurrentPutAndTrimFlush(t *testing.T) {
	store := &limitMemStore{values: map[string][]byte{}}
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	catalog := newFilmCatalog(store, func() time.Time { return now }, nil)
	if err := catalog.loadStore(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Fill one shard past maxShardBytes so flushing trims the oldest film.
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

// A cold watchlistCache.get racing with save must never overwrite a newer
// snapshot or resurrect one deleted after a failed write.
func TestWatchlistCacheGetSaveConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := &limitMemStore{values: map[string][]byte{}}

	oldFilms := []letterboxd.Poster{{LID: "aA1", Slug: "a"}, {LID: "bB2", Slug: "b"}}
	newFilms := []letterboxd.Poster{{LID: "cC3", Slug: "c"}, {LID: "dD4", Slug: "d"}}

	// Seed persisted state with oldFilms via one instance.
	seed := newWatchlistCache(store, func() time.Time { return now })
	if err := seed.save(ctx, "alice", oldFilms, 1, 2); err != nil {
		t.Fatal(err)
	}

	// On a fresh instance, pause cold get right after store.Read while save writes newFilms.
	cache := newWatchlistCache(store, func() time.Time { return now })
	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	var readOnce sync.Once
	store.onRead = func(string) {
		readOnce.Do(func() {
			close(readStarted)
			<-releaseRead
		})
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cache.get(ctx, "alice")
	}()
	<-readStarted
	if err := cache.save(ctx, "alice", newFilms, 1, 2); err != nil {
		t.Fatal(err)
	}
	close(releaseRead)
	wg.Wait()

	snap, ok := cache.get(ctx, "alice")
	if !ok || len(snap.Films) != 2 || snap.Films[0].LID != "cC3" {
		t.Fatalf("cold get overwrote newer save: %+v (ok=%v)", snap, ok)
	}

	// Same race when save fails: cold get must not resurrect a deleted snapshot.
	cache2 := newWatchlistCache(store, func() time.Time { return now })
	readStarted2 := make(chan struct{})
	releaseRead2 := make(chan struct{})
	var readOnce2 sync.Once
	store.onRead = func(string) {
		readOnce2.Do(func() {
			close(readStarted2)
			<-releaseRead2
		})
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cache2.get(ctx, "alice")
	}()
	<-readStarted2
	store.mu.Lock()
	store.failWrites = true
	store.mu.Unlock()
	if err := cache2.save(ctx, "alice", oldFilms, 1, 2); err == nil {
		t.Fatal("expected write failure")
	}
	close(releaseRead2)
	wg.Wait()

	cache2.mu.Lock()
	_, resurrected := cache2.snapshots["alice"]
	cache2.mu.Unlock()
	if resurrected {
		t.Fatal("cold get resurrected snapshot after failed save")
	}
}

// Concurrent accountStore operations never race or lose updates.
func TestAccountStoreConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := &limitMemStore{values: map[string][]byte{}}
	accounts := newAccountStore(store, func() time.Time { return now })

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
