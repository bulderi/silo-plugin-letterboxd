package provider

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// slowStore answers after about as long as a host state call takes.
type slowStore struct{ limitMemStore }

func (s *slowStore) Read(ctx context.Context, key string) ([]byte, bool, error) {
	time.Sleep(time.Millisecond)
	return s.limitMemStore.Read(ctx, key)
}

func benchCatalog(b *testing.B, films int) (*filmCatalog, *slowStore) {
	b.Helper()
	store := &slowStore{limitMemStore{values: map[string][]byte{}}}
	now := time.Now()
	catalog := newFilmCatalog(store, func() time.Time { return now }, nil)
	catalog.loaded = true
	for i := range films {
		catalog.put(cachedFilm{
			LID: fmt.Sprintf("L%05d", i), UID: fmt.Sprintf("film:%d", i), Slug: fmt.Sprintf("film-number-%d", i),
			Title: "A Film Title", Year: 2020, TMDBID: fmt.Sprint(100000 + i), TMDBType: "movie",
			IMDbID: fmt.Sprintf("tt%07d", i), CheckedAt: now.Unix(),
		})
	}
	if err := catalog.flushStore(context.Background()); err != nil {
		b.Fatal(err)
	}
	return catalog, store
}

func BenchmarkFilmCache(b *testing.B) {
	ctx := context.Background()
	for _, films := range []int{500, 5000} {
		catalog, store := benchCatalog(b, films)
		b.Run(fmt.Sprintf("load/films=%d", films), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := newFilmCatalog(store, time.Now, nil).loadStore(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("byTMDB/films=%d", films), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := catalog.byExternal("tmdb", "100042"); !ok {
					b.Fatal("not found")
				}
			}
		})
		b.Run(fmt.Sprintf("flushOne/films=%d", films), func(b *testing.B) {
			b.ReportAllocs()
			film, _ := catalog.byLIDAny("L00042")
			for b.Loop() {
				catalog.put(film)
				if err := catalog.flushStore(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
