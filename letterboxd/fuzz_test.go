package letterboxd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func seedFixtures(f *testing.F, names ...string) {
	f.Helper()
	for _, name := range names {
		body, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatalf("read seed %s: %v", name, err)
		}
		f.Add(body)
	}
}

func assertValidPoster(t *testing.T, p Poster) {
	t.Helper()
	if !ValidLID(p.LID) {
		t.Fatalf("invalid LID %q", p.LID)
	}
	if !validSlug(p.Slug) {
		t.Fatalf("invalid slug %q", p.Slug)
	}
}

func FuzzParseWatchlistPage(f *testing.F) {
	seedFixtures(f,
		"watchlist_page1.html",
		"watchlist_page2.html",
		"watchlist_empty.html",
		"watchlist_nogrid.html",
		"home_signed_out.html",
	)
	f.Add([]byte{})
	f.Add([]byte(`<script>person = { username: "" };</script><li class="griditem"/>`))
	f.Add([]byte(`<script>person = { username: "" };</script><li class="griditem"><div data-component-class="LazyPoster" data-item-slug=".." data-postered-identifier='{"lid":"aA1","type":"film"}'></div></li>`))

	f.Fuzz(func(t *testing.T, body []byte) {
		page, err := parseWatchlistPage(body)
		if err != nil {
			return
		}
		if len(page.Films) == 0 && page.Total != 0 {
			t.Fatalf("empty watchlist page returned without Total == 0: %+v", page)
		}
		for _, film := range page.Films {
			assertValidPoster(t, film)
		}
	})
}

func FuzzParseRatingsPage(f *testing.F) {
	seedFixtures(f,
		"ratings_page1.html",
		"ratings_empty.html",
		"ratings_unrated_tile.html",
		"watchlist_page1.html",
		"home_signed_out.html",
	)
	f.Add([]byte{})
	f.Add([]byte(`<script>person = { username: "" };</script><p class="ui-block-heading">watched 1,234 films`))

	f.Fuzz(func(t *testing.T, body []byte) {
		page, err := parseRatingsPage(body)
		if err != nil {
			return
		}
		if len(page.Films) == 0 && page.Total != 0 {
			t.Fatalf("empty ratings page returned without Total == 0: %+v", page)
		}
		for _, film := range page.Films {
			assertValidPoster(t, film)
			if film.Rating < 1 || film.Rating > 10 {
				t.Fatalf("rating %d out of range [1, 10]", film.Rating)
			}
		}
	})
}

func FuzzParseDiaryPage(f *testing.F) {
	seedFixtures(f,
		"diary_page1.html",
		"diary_empty.html",
		"diary_bad_row.html",
		"watchlist_page1.html",
		"home_signed_out.html",
	)
	f.Add([]byte{})
	f.Add([]byte(`<script>person = { username: "" };</script><table><tr class="diary-entry-row" data-viewing-id="123"><tr><td>nested</td></tr></tr></table>`))
	f.Add([]byte(`<script>person = { username: "" };</script><table><tr class="diary-entry-row" data-viewing-id="123"/><td><div data-component-class="LazyPoster" data-item-slug="promo" data-postered-identifier='{"lid":"pP9","type":"film"}'></div><a class="daydate" href="/samplemember/diary/films/for/2025/01/02/">2</a></td></tr></table>`))

	f.Fuzz(func(t *testing.T, body []byte) {
		page, err := parseDiaryPage(body)
		if err != nil {
			return
		}
		if len(page.Films) == 0 && page.Total != 0 {
			t.Fatalf("empty diary page returned without Total == 0: %+v", page)
		}
		for _, entry := range page.Films {
			assertValidPoster(t, entry)
			if !viewingIDPattern.MatchString(entry.ViewingID) {
				t.Fatalf("invalid viewing ID %q", entry.ViewingID)
			}
			if entry.WatchedOn == "" {
				t.Fatalf("diary entry missing WatchedOn: %+v", entry)
			}
		}
	})
}

func FuzzParseFilmPage(f *testing.F) {
	seedFixtures(f,
		"film_movie.html",
		"film_tv.html",
		"film_nolinks.html",
		"home_signed_out.html",
	)
	f.Add([]byte{})
	f.Add([]byte(`<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/"><meta property="og:title" content="X Film (2001)"></head><body data-tmdb-type="movie" data-tmdb-id="42"><input value="https://boxd.it/Q9z"></body></html>`))
	f.Add([]byte(`<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/"></head><body data-tmdb-type="movie" data-tmdb-id="-5"><input value="https://boxd.it/0123456789abcdefg"></body></html>`))

	f.Fuzz(func(t *testing.T, body []byte) {
		film, err := parseFilmPage(body)
		if err != nil {
			return
		}
		if !ValidLID(film.LID) {
			t.Fatalf("invalid film LID %q", film.LID)
		}
		if !validSlug(film.Slug) {
			t.Fatalf("invalid film slug %q", film.Slug)
		}
		if film.TMDBID != "" {
			n, convErr := strconv.Atoi(film.TMDBID)
			if convErr != nil || n <= 0 {
				t.Fatalf("invalid TMDB ID %q", film.TMDBID)
			}
		}
	})
}

func FuzzSettingsUsername(f *testing.F) {
	seedFixtures(f, "home_signed_out.html")
	f.Add([]byte{})
	f.Add([]byte(`<form><select name="language"><option value="en"></select><input name="username" value=" SampleMember "></form>`))
	f.Add([]byte(`<input type="text" name="username" value="member_1" />`))
	f.Add([]byte(`<input name="username">`))

	f.Fuzz(func(t *testing.T, body []byte) {
		got := settingsUsername(body)
		if got != strings.TrimSpace(got) {
			t.Fatalf("settingsUsername returned untrimmed value %q", got)
		}
	})
}

func FuzzRedactPersonBlock(f *testing.F) {
	f.Add([]byte(`<script>person = { username: "SampleMember", email: "me@example.com", note: 'secret', esc: "a\"b", token: abcdefghijklmnopqrstuvwxyz123456 };</script>`), "samplemember")
	f.Add([]byte(`<script>person = { username: 'SampleMember', raw: "unterminated`), "SampleMember")
	f.Add([]byte(`<html><body>no person script</body></html>`), "")
	f.Add([]byte{}, "samplemember")

	f.Fuzz(func(t *testing.T, body []byte, username string) {
		got := redactPersonBlock(body, username)
		if len(got) > 8000 {
			t.Fatalf("redacted person block unexpectedly large: %d bytes", len(got))
		}
	})
}
