package letterboxd_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func clientServing(t *testing.T, routes map[string][]byte) *letterboxd.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "text/html; charset=UTF-8")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

var (
	challengeHTML = []byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></body></html>`)
	forbiddenHTML = []byte(`<!DOCTYPE html><html><head><title>Letterboxd - Forbidden</title></head><body><p>Private.</p></body></html>`)
)

func TestHomeChecksSitePage(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"home_signed_out.html", "watchlist_page1.html", "film_movie.html"} {
		client := clientServing(t, map[string][]byte{"/": fixture(t, name)})
		if err := client.Home(ctx); err != nil {
			t.Errorf("%s: Home() = %v, want nil", name, err)
		}
	}
	for name, body := range map[string][]byte{"challenge": challengeHTML, "forbidden": forbiddenHTML} {
		client := clientServing(t, map[string][]byte{"/": body})
		if err := client.Home(ctx); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: Home() = %v, want ErrUnexpectedPage", name, err)
		}
	}
}

func TestReadWatchlistFixtures(t *testing.T) {
	ctx := context.Background()
	client := clientServing(t, map[string][]byte{
		"/samplemember/watchlist/":        fixture(t, "watchlist_page1.html"),
		"/samplemember/watchlist/page/2/": fixture(t, "watchlist_page2.html"),
	})

	first, err := client.ListPage(ctx, letterboxd.ListWatchlist, letterboxd.ListPath(letterboxd.ListWatchlist, "samplemember"))
	if err != nil {
		t.Fatal(err)
	}
	wantFirst := []letterboxd.Poster{
		{LID: "aA1", UID: "film:1001", Slug: "the-quiet-harbor", Name: "The Quiet Harbor (2019)"},
		{LID: "bB2", UID: "film:1002", Slug: "northern-lights-2021", Name: "Northern Lights (2021)"},
		{LID: "cC3", UID: "film:1003", Slug: "a-long-winter", Name: "A Long Winter & Spring (1998)"},
	}
	if len(first.Films) != len(wantFirst) {
		t.Fatalf("page 1 films = %+v, want %+v (sidebar posters must be ignored)", first.Films, wantFirst)
	}
	for i := range wantFirst {
		if first.Films[i] != wantFirst[i] {
			t.Errorf("film %d = %+v, want %+v", i, first.Films[i], wantFirst[i])
		}
	}
	if first.Total != 5 {
		t.Fatalf("total = %d, want 5", first.Total)
	}

	all, err := client.ReadList(ctx, letterboxd.ListWatchlist, "samplemember")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("all films = %d, want 5 across 2 pages", len(all))
	}
}

func TestReadEmptyWatchlistFixture(t *testing.T) {
	client := clientServing(t, map[string][]byte{
		"/samplemember/watchlist/": fixture(t, "watchlist_empty.html"),
	})
	films, err := client.ReadList(context.Background(), letterboxd.ListWatchlist, "samplemember")
	if err != nil || len(films) != 0 {
		t.Fatalf("empty watchlist = %+v, %v", films, err)
	}
}

// A page without a film grid must never read as an empty watchlist: that
// would remove every synced film from Silo.
func TestWatchlistPageWithoutGridFails(t *testing.T) {
	ctx := context.Background()
	cases := map[string][]byte{
		"watchlist_nogrid.html": fixture(t, "watchlist_nogrid.html"),
		"home_signed_out.html":  fixture(t, "home_signed_out.html"),
		"challenge":             challengeHTML,
		"forbidden":             forbiddenHTML,
	}
	for name, body := range cases {
		client := clientServing(t, map[string][]byte{"/samplemember/watchlist/": body})
		if _, err := client.ListPage(ctx, letterboxd.ListWatchlist, "/samplemember/watchlist/"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", name, err)
		}
	}
}

func TestFilmFixtures(t *testing.T) {
	ctx := context.Background()
	client := clientServing(t, map[string][]byte{
		"/film/the-quiet-harbor/": fixture(t, "film_movie.html"),
		"/film/the-mini-series/":  fixture(t, "film_tv.html"),
		"/film/unlinked-short/":   fixture(t, "film_nolinks.html"),
		"/film/x-film/": []byte(`<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/"><meta property="og:title" content="X Film (2001)"></head>` +
			`<body data-tmdb-type="movie" data-tmdb-id="42"><input value="https://boxd.it/Q9z" readonly></body></html>`),
		"/film/bad-challenge/": challengeHTML,
		"/film/bad-home/":      fixture(t, "home_signed_out.html"),
		"/film/bad-watchlist/": fixture(t, "watchlist_page1.html"),
	})

	film, err := client.Film(ctx, "the-quiet-harbor")
	if err != nil {
		t.Fatal(err)
	}
	want := letterboxd.FilmPage{
		LID: "aA1", UID: "film:3001", Slug: "the-quiet-harbor", Title: "The Quiet Harbor", Year: 2019,
		TMDBID: "5550001", TMDBType: "movie", IMDbID: "tt5550001",
	}
	if film != want {
		t.Fatalf("film = %+v, want %+v", film, want)
	}

	tv, err := client.Film(ctx, "the-mini-series")
	if err != nil || tv.TMDBType != "tv" || tv.LID != "eE5" {
		t.Fatalf("tv = %+v, %v", tv, err)
	}

	unlinked, err := client.Film(ctx, "unlinked-short")
	if err != nil || unlinked.TMDBID != "" || unlinked.IMDbID != "" || unlinked.TMDBType != "" || unlinked.LID != "fF6" {
		t.Fatalf("unlinked = %+v, %v", unlinked, err)
	}

	shortLink, err := client.Film(ctx, "x-film")
	if err != nil || shortLink.LID != "Q9z" || shortLink.Title != "X Film" || shortLink.Year != 2001 {
		t.Fatalf("shortLink = %+v, %v", shortLink, err)
	}

	for _, slug := range []string{"bad-challenge", "bad-home", "bad-watchlist"} {
		if _, err := client.Film(ctx, slug); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", slug, err)
		}
	}
}

func TestTitleYear(t *testing.T) {
	cases := map[string]struct {
		title string
		year  int
	}{
		"Parasite (2019)":       {"Parasite", 2019},
		"Title (With) (1999)":   {"Title (With)", 1999},
		"No Year":               {"No Year", 0},
		"  Spaced Out (2020)  ": {"Spaced Out", 2020},
	}
	for in, want := range cases {
		title, year := letterboxd.TitleYear(in)
		if title != want.title || year != want.year {
			t.Errorf("TitleYear(%q) = %q, %d", in, title, year)
		}
	}
}

func TestRatingsFixtures(t *testing.T) {
	ctx := context.Background()
	ratingsPath := letterboxd.ListPath(letterboxd.ListRatings, "samplemember")
	client := clientServing(t, map[string][]byte{
		ratingsPath: fixture(t, "ratings_page1.html"),
	})

	page, err := client.ListPage(ctx, letterboxd.ListRatings, ratingsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []letterboxd.Poster{
		{LID: "aA1", UID: "film:1001", Slug: "the-quiet-harbor", Name: "The Quiet Harbor (2019)", Rating: 7},
		{LID: "bB2", UID: "film:1002", Slug: "northern-lights-2021", Name: "Northern Lights (2021)", Rating: 10},
		{LID: "cC3", UID: "film:1003", Slug: "a-long-winter", Name: "A Long Winter (1998)", Rating: 1},
	}
	if len(page.Films) != len(want) {
		t.Fatalf("films = %+v, want %+v (sidebar posters must be ignored)", page.Films, want)
	}
	for i := range want {
		if page.Films[i] != want[i] {
			t.Errorf("film %d = %+v, want %+v", i, page.Films[i], want[i])
		}
	}
	if page.Total != 1204 {
		t.Errorf("total = %d, want 1204 from the heading", page.Total)
	}

	emptyClient := clientServing(t, map[string][]byte{ratingsPath: fixture(t, "ratings_empty.html")})
	empty, err := emptyClient.ReadList(ctx, letterboxd.ListRatings, "samplemember")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty ratings = %+v, %v", empty, err)
	}

	// A ratings page Silo cannot fully read fails: a tile without a rating, or no
	// grid without the empty-list message, could otherwise remove ratings.
	bad := map[string][]byte{
		"ratings_unrated_tile.html": fixture(t, "ratings_unrated_tile.html"),
		"watchlist_nogrid.html":     fixture(t, "watchlist_nogrid.html"),
		"watchlist_empty.html":      fixture(t, "watchlist_empty.html"),
		"home_signed_out.html":      fixture(t, "home_signed_out.html"),
		"challenge":                 challengeHTML,
	}
	for name, body := range bad {
		c := clientServing(t, map[string][]byte{ratingsPath: body})
		if _, err := c.ListPage(ctx, letterboxd.ListRatings, ratingsPath); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", name, err)
		}
	}
}

// The rated count comes from the heading alone: a <br> inside it must not let
// a later "watched N films" elsewhere on the page stand in for it.
func TestRatingsCountStaysInTheHeading(t *testing.T) {
	body := strings.Replace(string(fixture(t, "ratings_page1.html")),
		"watched 1,204 films rated between", "<br>rated<br> between", 1)
	body = strings.Replace(body, `<section class="sidebar">`,
		`<section class="sidebar"><p class="profile-stats">Sample has watched 3 films</p>`, 1)
	ratingsPath := letterboxd.ListPath(letterboxd.ListRatings, "samplemember")
	client := clientServing(t, map[string][]byte{ratingsPath: []byte(body)})
	page, err := client.ListPage(context.Background(), letterboxd.ListRatings, ratingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != -1 {
		t.Fatalf("total = %d, want -1: the heading gives no count", page.Total)
	}
}

func TestDiaryFixtures(t *testing.T) {
	ctx := context.Background()
	diaryPath := letterboxd.ListPath(letterboxd.ListDiary, "samplemember")
	client := clientServing(t, map[string][]byte{diaryPath: fixture(t, "diary_page1.html")})

	page, err := client.ListPage(ctx, letterboxd.ListDiary, diaryPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []letterboxd.Poster{
		{LID: "aA1", UID: "film:1001", Slug: "the-quiet-harbor", Name: "The Quiet Harbor (2019)", ViewingID: "9000000003", WatchedOn: "2026-11-16"},
		{LID: "bB2", UID: "film:1002", Slug: "northern-lights-2021", Name: "Northern Lights (2021)", ViewingID: "9000000002", WatchedOn: "2026-11-15"},
		{LID: "aA1", UID: "film:1001", Slug: "the-quiet-harbor", Name: "The Quiet Harbor (2019)", ViewingID: "9000000001", WatchedOn: "2026-10-02"},
	}
	if len(page.Films) != len(want) {
		t.Fatalf("entries = %+v, want %+v (sidebar posters must be ignored)", page.Films, want)
	}
	for i := range want {
		if page.Films[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, page.Films[i], want[i])
		}
	}

	// An empty diary is the site's own message; a day page's link to the next
	// day is not a next page of the diary.
	emptyClient := clientServing(t, map[string][]byte{diaryPath: fixture(t, "diary_empty.html")})
	empty, err := emptyClient.ReadList(ctx, letterboxd.ListDiary, "samplemember")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty diary = %+v, %v", empty, err)
	}

	bad := map[string][]byte{
		"diary_bad_row.html":    fixture(t, "diary_bad_row.html"),
		"watchlist_page1.html":  fixture(t, "watchlist_page1.html"),
		"watchlist_nogrid.html": fixture(t, "watchlist_nogrid.html"),
		"home_signed_out.html":  fixture(t, "home_signed_out.html"),
		"challenge":             challengeHTML,
	}
	for name, body := range bad {
		c := clientServing(t, map[string][]byte{diaryPath: body})
		if _, err := c.ListPage(ctx, letterboxd.ListDiary, diaryPath); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", name, err)
		}
	}
}
