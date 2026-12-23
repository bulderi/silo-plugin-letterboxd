package letterboxd_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

var (
	quietHarbor = fakesite.Film{LID: "aA1", Slug: "the-quiet-harbor", Title: "The Quiet Harbor", Year: 2019,
		TMDBID: "5550001", TMDBType: "movie", IMDbID: "tt5550001"}
	northernLights = fakesite.Film{LID: "bB2", Slug: "northern-lights-2021", Title: "Northern Lights", Year: 2021,
		TMDBID: "5550002", TMDBType: "movie"}
	miniSeries = fakesite.Film{LID: "eE5", Slug: "the-mini-series", Title: "The Mini Series", Year: 2016,
		TMDBID: "5550005", TMDBType: "tv"}
)

func newSite(t *testing.T) (*fakesite.Site, *letterboxd.Client) {
	t.Helper()
	site := fakesite.New(t)
	site.AddFilms(quietHarbor, northernLights, miniSeries)
	client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	return site, client
}

func TestClientInputValidation(t *testing.T) {
	site, client := newSite(t)
	ctx := context.Background()

	for _, id := range []string{"../sign-in", ""} {
		if _, err := client.FilmByExternalID(ctx, "tmdb", id); !errors.Is(err, letterboxd.ErrNotFound) {
			t.Errorf("tmdb %q: err = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := client.FilmByExternalID(ctx, "tvdb", "1"); err == nil {
		t.Error("tvdb accepted")
	}
	client.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})
	if err := client.SetInWatchlist(ctx, "../x", "", true); err == nil {
		t.Fatal("invalid LID accepted")
	}
	if n := len(site.Requests()); n != 0 {
		t.Fatalf("invalid inputs sent %d requests, want 0", n)
	}
}

func TestThrottleSpacesRequests(t *testing.T) {
	site := fakesite.New(t)
	client, err := letterboxd.New(letterboxd.Options{
		BaseURL:  site.URL,
		Throttle: letterboxd.NewThrottle(40 * time.Millisecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for range 3 {
		if err := client.Home(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("3 requests took %s, want at least 80ms", elapsed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.Home(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request = %v, want context.Canceled", err)
	}
}

func TestThrottleReleasesCancelledSlot(t *testing.T) {
	site := fakesite.New(t)
	interval := 180 * time.Millisecond
	client, err := letterboxd.New(letterboxd.Options{
		BaseURL:  site.URL,
		Throttle: letterboxd.NewThrottle(interval),
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := client.Home(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Reserve the next slot and cancel before it arrives; the slot must be
	// released so the following request waits one interval, not two.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if err := client.Home(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled slot = %v, want context.DeadlineExceeded", err)
	}
	if err := client.Home(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 2*interval {
		t.Fatalf("second completed request took %s (>= 2 intervals); cancelled slot was not released", elapsed)
	}
}

// A kind with no list is an error, never a nil parser or a profile path.
func TestUnknownListKind(t *testing.T) {
	site := fakesite.New(t)
	client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	unknown := letterboxd.ListKind(99)
	if path := letterboxd.ListPath(unknown, site.Username()); path != "" {
		t.Errorf("path = %q, want none", path)
	}
	if _, err := client.ListPage(context.Background(), unknown, "/samplemember/watchlist/"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
		t.Errorf("ListPage err = %v, want ErrUnexpectedPage", err)
	}
	if _, err := client.ReadList(context.Background(), unknown, site.Username()); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
		t.Errorf("ReadList err = %v, want ErrUnexpectedPage", err)
	}
	if got := unknown.String(); got != "list 99" {
		t.Errorf("String() = %q", got)
	}
	if n := len(site.Requests()); n != 0 {
		t.Errorf("%d requests for an unknown list", n)
	}
}

func TestRelationIsRewatch(t *testing.T) {
	stockholm := time.FixedZone("CET", 3600)
	day := time.Date(2026, 11, 16, 23, 30, 0, 0, stockholm)
	cases := []struct {
		name     string
		earliest time.Time
		want     bool
	}{
		{"none", time.Time{}, false},
		{"before", time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC), true},
		{"same day", time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), true},
		{"after", time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC), false},
	}
	for _, tc := range cases {
		if got := (letterboxd.Relation{Earliest: tc.earliest}).IsRewatch(day); got != tc.want {
			t.Errorf("%s: IsRewatch(%v) = %v, want %v", tc.name, day, got, tc.want)
		}
	}
}

func TestDebugPageRedactsPersonBlock(t *testing.T) {
	const secretToken = "abcdefghijklmnopqrstuvwxyz123456"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "com.xk72.webparts.csrf", Value: "csrf-secret", Path: "/"})
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`<script>person = { username: "SampleMember", email: "me@example.com", token: ` + secretToken + ` };</script>`))
		case "/plain":
			_, _ = w.Write([]byte(`<html><body>no person script</body></html>`))
		}
	}))
	defer srv.Close()

	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	client.SetSession(letterboxd.Session{Remember: "super-secret-remember"})

	info, err := client.DebugPage(context.Background(), "/", "samplemember")
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != http.StatusOK || info.FinalPath != "/" || info.BodyBytes == 0 {
		t.Fatalf("info = %+v", info)
	}
	if !slices.Contains(info.CookieNames, "letterboxd.user") || !slices.Contains(info.CookieNames, "com.xk72.webparts.csrf") {
		t.Fatalf("cookies = %v", info.CookieNames)
	}
	if !strings.Contains(info.PersonBlock, `"SampleMember"`) {
		t.Errorf("username was redacted from person block: %s", info.PersonBlock)
	}
	if strings.Contains(info.PersonBlock, "me@example.com") || strings.Contains(info.PersonBlock, secretToken) {
		t.Errorf("secrets leaked in person block: %s", info.PersonBlock)
	}

	plain, err := client.DebugPage(context.Background(), "/plain", "samplemember")
	if err != nil || plain.PersonBlock != "" {
		t.Fatalf("plain = %+v, %v; want empty PersonBlock", plain, err)
	}
}

func TestDeleteLogEntry(t *testing.T) {
	site, client := newSite(t)
	ctx := context.Background()
	day := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)

	if err := client.DeleteLogEntry(ctx, "../bad"); err == nil {
		t.Fatal("invalid entry id accepted")
	}
	if err := client.DeleteLogEntry(ctx, "e1"); !errors.Is(err, letterboxd.ErrSignedOut) {
		t.Fatalf("signed out delete = %v, want ErrSignedOut", err)
	}

	client.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})
	entry, err := client.LogFilm(ctx, "aA1", "the-quiet-harbor", day, false, 0)
	if err != nil || entry.ID == "" {
		t.Fatalf("LogFilm = %+v, %v", entry, err)
	}
	if err := client.DeleteLogEntry(ctx, entry.ID); err != nil {
		t.Fatalf("DeleteLogEntry = %v", err)
	}
	if len(site.Diary()) != 0 {
		t.Fatalf("diary still has entries after delete: %+v", site.Diary())
	}
	if err := client.DeleteLogEntry(ctx, entry.ID); !errors.Is(err, letterboxd.ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
}

func TestSetLogEntryRatingRefusesNonPlainEntry(t *testing.T) {
	site, client := newSite(t)
	ctx := context.Background()
	client.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})

	cases := []letterboxd.LogEntry{
		{ID: "e1", DiaryDate: "2026-11-16", Like: true},
		{ID: "e1", DiaryDate: "2026-11-16", Tags: 1},
		{ID: "e1", DiaryDate: "2026-11-16", Review: true},
	}
	for _, entry := range cases {
		if _, err := client.SetLogEntryRating(ctx, entry, 7); err == nil {
			t.Errorf("non-plain entry %+v was accepted", entry)
		}
	}
	if _, err := client.SetLogEntryRating(ctx, letterboxd.LogEntry{ID: "../bad"}, 7); err == nil {
		t.Error("invalid entry id accepted")
	}
	if _, err := client.SetLogEntryRating(ctx, letterboxd.LogEntry{ID: "e1"}, 11); err == nil {
		t.Error("out-of-range rating accepted")
	}
	if n := len(site.Requests()); n != 0 {
		t.Fatalf("refused entry updates sent %d requests, want 0", n)
	}
}

func TestFilmRelationValidation(t *testing.T) {
	ctx := context.Background()
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := client.FilmRelation(ctx, "not-a-uid"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
		t.Fatalf("invalid uid = %v, want ErrUnexpectedPage", err)
	}
	for name, raw := range map[string]string{
		"result false":      `{"result":false}`,
		"bad json":          `<html>err</html>`,
		"fractional rating": `{"result":true,"rating":7.5}`,
		"out of range":      `{"result":true,"rating":11}`,
		"short date":        `{"result":true,"earliestViewingDate":"2026"}`,
		"bad date":          `{"result":true,"earliestViewingDate":"2026-99-99"}`,
	} {
		body = raw
		if _, err := client.FilmRelation(ctx, "film:1001"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", name, err)
		}
	}

	body = `{"result":true,"rating":8,"isDerivedRating":true,"earliestViewingDate":"2024-05-01"}`
	rel, err := client.FilmRelation(ctx, "film:1001")
	if err != nil || rel.Rating != 0 || rel.Earliest.Format("2006-01-02") != "2024-05-01" {
		t.Fatalf("derived rating relation = %+v, %v", rel, err)
	}
}

func TestReadListPaginationGuards(t *testing.T) {
	ctx := context.Background()

	// Foreign pagination link in HTML fails closed.
	foreignNext := strings.Replace(string(fixture(t, "watchlist_page1.html")),
		"/samplemember/watchlist/page/2/", "https://example.com/x/", 1)
	badClient := clientServing(t, map[string][]byte{"/samplemember/watchlist/": []byte(foreignNext)})
	if _, err := badClient.ReadList(ctx, letterboxd.ListWatchlist, "samplemember"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
		t.Errorf("foreign next path: err = %v, want ErrUnexpectedPage", err)
	}

	// Cyclic pagination stops instead of looping forever.
	loopPage := strings.Replace(string(fixture(t, "watchlist_page1.html")),
		"/samplemember/watchlist/page/2/", "/samplemember/watchlist/page/1/", 1)
	loopClient := clientServing(t, map[string][]byte{
		"/samplemember/watchlist/": []byte(loopPage), "/samplemember/watchlist/page/1/": []byte(loopPage),
	})
	if _, err := loopClient.ReadList(ctx, letterboxd.ListWatchlist, "samplemember"); err == nil || !strings.Contains(err.Error(), "did not end") {
		t.Fatalf("cyclic pagination = %v, want pagination error", err)
	}

	// Entry count mismatch fails closed with ErrIncompleteList.
	site, client := newSite(t)
	site.SetWatchlist("aA1", "bB2")
	site.ReportCount(5)
	if _, err := client.ReadList(ctx, letterboxd.ListWatchlist, site.Username()); !errors.Is(err, letterboxd.ErrIncompleteList) {
		t.Fatalf("incomplete list = %v, want ErrIncompleteList", err)
	}
}

func TestUnauthorizedStatusMapping(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "com.xk72.webparts.csrf", Value: "csrf-1", Path: "/"})
		if r.URL.Path == "/" {
			_, _ = w.Write(fixture(t, "home_signed_out.html"))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var statusErr *letterboxd.StatusError
	if _, err := client.Film(ctx, "the-quiet-harbor"); !errors.As(err, &statusErr) || statusErr.Status != http.StatusUnauthorized {
		t.Fatalf("HTML 401 = %v, want *StatusError 401", err)
	}
	if _, err := client.GetLogEntry(ctx, "e1"); !errors.Is(err, letterboxd.ErrForbidden) {
		t.Fatalf("JSON GET 401 = %v, want ErrForbidden", err)
	}
	if err := client.SetInWatchlist(ctx, "aA1", "", true); !errors.Is(err, letterboxd.ErrSignedOut) {
		t.Fatalf("JSON PATCH 401 = %v, want ErrSignedOut", err)
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	future := time.Now().UTC().Add(3 * time.Minute).Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", future.Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var rl *letterboxd.RateLimitError
	err = client.Home(context.Background())
	if !errors.As(err, &rl) {
		t.Fatalf("err = %v, want *RateLimitError", err)
	}
	if rl.RetryAfter < 2*time.Minute || rl.RetryAfter > 4*time.Minute {
		t.Fatalf("RetryAfter = %s, want ~3m", rl.RetryAfter)
	}
}
