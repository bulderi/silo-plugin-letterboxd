package letterboxd_test

import (
	"context"
	"encoding/json"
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

func newSolvingSite(t *testing.T) (*fakesite.Site, *letterboxd.Client, *[]string) {
	t.Helper()
	site := fakesite.New(t)
	site.AddFilms(quietHarbor, northernLights, miniSeries)
	var solved []string
	solver, err := letterboxd.NewFlareSolverr(site.SolverURL())
	if err != nil {
		t.Fatal(err)
	}
	client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL, FlareSolverr: solver,
		Solved: func(path string) { solved = append(solved, path) }})
	if err != nil {
		t.Fatal(err)
	}
	return site, client, &solved
}

// The day's diary page decides whether a play is logged, and signed out it
// could miss a private entry, so it never goes through FlareSolverr.
func TestChallengedDiaryDayStaysAChallenge(t *testing.T) {
	site, client, _ := newSolvingSite(t)
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	site.Challenge(letterboxd.DiaryDayPath(site.Username(), day), true)
	if _, err := client.DiaryHasFilm(context.Background(), site.Username(), "aA1", day); !errors.Is(err, letterboxd.ErrChallenge) {
		t.Fatalf("err = %v, want ErrChallenge", err)
	}
	if n := site.CountRequests("SOLVE "); n != 0 {
		t.Errorf("FlareSolverr was asked %d times", n)
	}
}

// Film lookups go through FlareSolverr too, including the /tmdb/ redirect,
// which the browser follows.
func TestChallengedFilmPagesGoThroughFlareSolverr(t *testing.T) {
	site, client, _ := newSolvingSite(t)
	ctx := context.Background()
	site.Challenge("/film/the-quiet-harbor/", true)
	site.Challenge("/tmdb/5550002/", true)
	film, err := client.Film(ctx, "the-quiet-harbor")
	if err != nil || film.TMDBID != "5550001" {
		t.Fatalf("film = %+v, %v", film, err)
	}
	film, err = client.FilmByExternalID(ctx, "tmdb", "5550002")
	if err != nil || film.Slug != "northern-lights-2021" {
		t.Fatalf("by tmdb = %+v, %v", film, err)
	}
	reqs := site.Requests()
	if !slices.Contains(reqs, "SOLVE GET /tmdb/5550002/") || !slices.Contains(reqs, "SOLVE GET /film/northern-lights-2021/") {
		t.Errorf("requests = %v", reqs)
	}
	if _, err := client.FilmByExternalID(ctx, "tmdb", "9999999"); !errors.Is(err, letterboxd.ErrNotFound) {
		t.Errorf("unknown film: err = %v, want ErrNotFound", err)
	}
}

// When FlareSolverr fails, the challenge stands, so the caller backs off as
// it would without it.
func TestFailedFlareSolverrIsStillAChallenge(t *testing.T) {
	site, client, solved := newSolvingSite(t)
	site.SetRatings(fakesite.Rating{LID: "aA1", Rating: 7})
	path := letterboxd.ListPath(letterboxd.ListRatings, site.Username())
	site.Challenge(path, true)
	site.FailSolver("Error solving the challenge. Timeout after 60.0 seconds.")
	if _, err := client.FirstListPage(context.Background(), letterboxd.ListRatings, site.Username()); !errors.Is(err, letterboxd.ErrChallenge) {
		t.Fatalf("err = %v, want ErrChallenge", err)
	}
	if len(*solved) != 0 {
		t.Errorf("solved = %v", *solved)
	}
}

func TestNewFlareSolverrValidation(t *testing.T) {
	for _, valid := range []string{
		"http://flaresolverr:8191",
		"http://flaresolverr:8191/",
		"https://solver.example/v1",
		"https://solver.example/v1/",
	} {
		if _, err := letterboxd.NewFlareSolverr(valid); err != nil {
			t.Errorf("%q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"",
		"ftp://flaresolverr:8191",
		"http:///v1",
		"http://flaresolverr:8191?key=secret",
		"http://flaresolverr:8191#frag",
		"http://user:secret-pass@flaresolverr:badport",
	} {
		_, err := letterboxd.NewFlareSolverr(invalid)
		if err == nil {
			t.Errorf("%q accepted", invalid)
			continue
		}
		if strings.Contains(err.Error(), "secret-pass") {
			t.Errorf("error leaks password: %v", err)
		}
	}
}

func TestFlareSolverrResponseEdgeCases(t *testing.T) {
	ctx := context.Background()
	site := fakesite.New(t)
	site.AddFilms(quietHarbor)
	site.Challenge("/film/the-quiet-harbor/", true)

	var handler func(w http.ResponseWriter)
	customSolver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handler(w)
	}))
	defer customSolver.Close()

	solver, err := letterboxd.NewFlareSolverr(customSolver.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL, FlareSolverr: solver})
	if err != nil {
		t.Fatal(err)
	}

	writeSolution := func(w http.ResponseWriter, finalURL string, status int, body string) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"solution": map[string]any{
				"url":      finalURL,
				"status":   status,
				"response": body,
			},
		})
	}

	t.Run("off-site redirect", func(t *testing.T) {
		handler = func(w http.ResponseWriter) {
			writeSolution(w, "https://evil.example/film/the-quiet-harbor/", http.StatusOK, "<html></html>")
		}
		if _, err := client.Film(ctx, "the-quiet-harbor"); err == nil || !strings.Contains(err.Error(), "another site") {
			t.Fatalf("off-site redirect = %v, want off-site error", err)
		}
	})

	t.Run("unexpected redirect when follow is false", func(t *testing.T) {
		handler = func(w http.ResponseWriter) {
			writeSolution(w, site.URL+"/film/other-film/", http.StatusOK, "<html></html>")
		}
		var statusErr *letterboxd.StatusError
		err := func() error { _, e := client.Film(ctx, "the-quiet-harbor"); return e }()
		if !errors.As(err, &statusErr) || statusErr.Status != http.StatusFound {
			t.Fatalf("unexpected redirect = %v, want StatusError 302", err)
		}
	})

	t.Run("solved response still challenged", func(t *testing.T) {
		handler = func(w http.ResponseWriter) {
			writeSolution(w, site.URL+"/film/the-quiet-harbor/", http.StatusForbidden, string(challengeHTML))
		}
		if _, err := client.Film(ctx, "the-quiet-harbor"); !errors.Is(err, letterboxd.ErrChallenge) {
			t.Fatalf("challenged solver answer = %v, want ErrChallenge", err)
		}
	})

	t.Run("solved response rate limited", func(t *testing.T) {
		handler = func(w http.ResponseWriter) {
			writeSolution(w, site.URL+"/film/the-quiet-harbor/", http.StatusTooManyRequests, "")
		}
		var rl *letterboxd.RateLimitError
		if _, err := client.Film(ctx, "the-quiet-harbor"); !errors.As(err, &rl) {
			t.Fatalf("429 solver answer = %v, want *RateLimitError", err)
		}
	})

	t.Run("non-JSON solver answer", func(t *testing.T) {
		handler = func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
		}
		if _, err := client.Film(ctx, "the-quiet-harbor"); !errors.Is(err, letterboxd.ErrChallenge) {
			t.Fatalf("non-JSON solver answer = %v, want ErrChallenge", err)
		}
	})

	t.Run("expired context", func(t *testing.T) {
		expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
		if _, err := client.Film(expired, "the-quiet-harbor"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired ctx = %v, want DeadlineExceeded", err)
		}
	})
}
