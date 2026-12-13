package letterboxd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

func newChallengedSite(t *testing.T) *fakesite.Site {
	t.Helper()
	site := fakesite.New(t)
	site.AddFilms(quietHarbor)
	site.Challenge("/film/the-quiet-harbor/", true)
	return site
}

func clientWithSolver(t *testing.T, site *fakesite.Site, solverURL string) *letterboxd.Client {
	t.Helper()
	solver, err := letterboxd.NewFlareSolverr(solverURL)
	if err != nil {
		t.Fatalf("NewFlareSolverr: %v", err)
	}
	client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL, FlareSolverr: solver})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func clientWithSolverHandler(t *testing.T, site *fakesite.Site, handler http.HandlerFunc) *letterboxd.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return clientWithSolver(t, site, srv.URL)
}

func TestSecurityRedirectOriginConfinement(t *testing.T) {
	ctx := context.Background()

	t.Run("direct redirect with injected userinfo is refused", func(t *testing.T) {
		var siteURL string
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			withUser := strings.Replace(siteURL, "http://", "http://attacker:pw@", 1) + "/film/the-quiet-harbor/"
			http.Redirect(w, r, withUser, http.StatusFound)
		}))
		defer site.Close()
		siteURL = site.URL

		client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.FilmByExternalID(ctx, "tmdb", "1"); err == nil || !strings.Contains(err.Error(), "another site") {
			t.Fatalf("userinfo redirect = %v, want off-site error", err)
		}
	})

	t.Run("FlareSolverr solution URL rejects scheme change and userinfo", func(t *testing.T) {
		site := newChallengedSite(t)
		var finalURL string
		client := clientWithSolverHandler(t, site, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"solution": map[string]any{
					"url":      finalURL,
					"status":   http.StatusOK,
					"response": string(fixture(t, "film_movie.html")),
				},
			})
		})

		for name, candidate := range map[string]string{
			"scheme change": strings.Replace(site.URL, "http://", "https://", 1) + "/film/the-quiet-harbor/",
			"userinfo":      strings.Replace(site.URL, "http://", "http://attacker@", 1) + "/film/the-quiet-harbor/",
			"empty":         "",
		} {
			finalURL = candidate
			if _, err := client.Film(ctx, "the-quiet-harbor"); err == nil || !strings.Contains(err.Error(), "another site") {
				t.Errorf("%s: err = %v, want off-site error", name, err)
			}
		}
	})

	t.Run("FlareSolverr endpoint refuses cross-origin redirect", func(t *testing.T) {
		site := newChallengedSite(t)

		otherHit := false
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			otherHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer other.Close()

		client := clientWithSolverHandler(t, site, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/v1", http.StatusTemporaryRedirect)
		})
		if _, err := client.Film(ctx, "the-quiet-harbor"); !errors.Is(err, letterboxd.ErrChallenge) {
			t.Fatalf("off-origin solver redirect = %v, want ErrChallenge", err)
		}
		if otherHit {
			t.Fatal("FlareSolverr client followed redirect to another origin")
		}
	})

	t.Run("FlareSolverr credentialed endpoint refuses altered userinfo redirect", func(t *testing.T) {
		site := newChallengedSite(t)
		var redirectTarget string
		hits := 0
		solverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			http.Redirect(w, r, redirectTarget, http.StatusTemporaryRedirect)
		}))
		defer solverSrv.Close()

		credURL := strings.Replace(solverSrv.URL, "http://", "http://solver:super-secret@", 1)
		client := clientWithSolver(t, site, credURL)

		for name, target := range map[string]string{
			"different user":     strings.Replace(solverSrv.URL, "http://", "http://other:super-secret@", 1) + "/v1",
			"different password": strings.Replace(solverSrv.URL, "http://", "http://solver:wrong-pass@", 1) + "/v1",
			"stripped userinfo":  solverSrv.URL + "/v1",
		} {
			hits = 0
			redirectTarget = target
			_, err := client.Film(ctx, "the-quiet-harbor")
			if !errors.Is(err, letterboxd.ErrChallenge) || !strings.Contains(err.Error(), "another site") {
				t.Errorf("%s: err = %v, want ErrChallenge wrapping off-site error", name, err)
			}
			if hits != 1 {
				t.Errorf("%s: solver received %d requests, want 1", name, hits)
			}
			for _, secret := range []string{"super-secret", "wrong-pass"} {
				if err != nil && strings.Contains(err.Error(), secret) {
					t.Errorf("%s: error leaked %q: %v", name, secret, err)
				}
			}
		}
	})
}

func TestSecurityFlareSolverrCredentialRedaction(t *testing.T) {
	ctx := context.Background()
	site := newChallengedSite(t)

	// Reserve and close a local listener so connections fail deterministically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	cases := []struct {
		name    string
		rawURL  string
		secrets []string
	}{
		{
			name:    "username-only token on transport error",
			rawURL:  "http://super-secret-api-token@" + closedAddr,
			secrets: []string{"super-secret-api-token"},
		},
		{
			name:    "user password and secret path on transport error",
			rawURL:  "http://solver-user:super-secret-pass@" + closedAddr + "/secret-prefix",
			secrets: []string{"solver-user", "super-secret-pass", "secret-prefix"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := clientWithSolver(t, site, tc.rawURL)
			_, err := client.Film(ctx, "the-quiet-harbor")
			if !errors.Is(err, letterboxd.ErrChallenge) {
				t.Fatalf("err = %v, want ErrChallenge", err)
			}
			msg := err.Error()
			for _, secret := range tc.secrets {
				if strings.Contains(msg, secret) {
					t.Errorf("error leaked %q: %s", secret, msg)
				}
			}
		})
	}
}

func TestSecurityCookieAndCSRFRedaction(t *testing.T) {
	ctx := context.Background()
	const (
		rememberSecret = "REM_SECRET_VALUE_987654321"
		currentSecret  = "CUR_SECRET_VALUE_123456789"
		csrfSecret     = "CSRF_SECRET_VALUE_ABCDEF"
	)

	assertNoLeak := func(t *testing.T, label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: want error, got nil", label)
		}
		msg := err.Error()
		for _, secret := range []string{rememberSecret, currentSecret, csrfSecret} {
			if strings.Contains(msg, secret) {
				t.Errorf("%s leaked %q in error: %s", label, secret, msg)
			}
		}
	}

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "com.xk72.webparts.csrf", Value: csrfSecret, Path: "/"})
		switch r.URL.Path {
		case "/":
			_, _ = w.Write(fixture(t, "home_signed_out.html"))
		case "/film/server-error/":
			w.WriteHeader(http.StatusInternalServerError)
		case "/tmdb/1/":
			http.Redirect(w, r, other.URL+"/film/the-quiet-harbor/", http.StatusFound)
		case "/api/v0/me/watchlist/aA1":
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))

	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	client.SetSession(letterboxd.Session{Current: currentSecret, Remember: rememberSecret})
	if err := client.Home(ctx); err != nil {
		t.Fatal(err)
	}

	_, err = client.Film(ctx, "server-error")
	assertNoLeak(t, "HTTP 500", err)

	_, err = client.FilmByExternalID(ctx, "tmdb", "1")
	assertNoLeak(t, "cross-origin redirect", err)

	err = client.SetInWatchlist(ctx, "aA1", "", true)
	assertNoLeak(t, "write 403", err)

	srv.Close()
	err = client.Home(ctx)
	assertNoLeak(t, "transport failure", err)
}

func TestSecurityResponseBodyLimits(t *testing.T) {
	ctx := context.Background()
	const maxBody = 8 << 20

	t.Run("direct response exceeding 8 MiB fails closed", func(t *testing.T) {
		padding := bytes.Repeat([]byte("a"), maxBody)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/html; charset=UTF-8")
			_, _ = w.Write(fixture(t, "home_signed_out.html"))
			_, _ = w.Write(padding)
		}))
		defer srv.Close()

		client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		err = client.Home(ctx)
		if err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("oversized direct response = %v, want size-limit error", err)
		}
	})

	t.Run("FlareSolverr answer exceeding 16 MiB fails closed", func(t *testing.T) {
		site := newChallengedSite(t)
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		client := clientWithSolverHandler(t, site, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			for range 17 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		})
		_, err := client.Film(ctx, "the-quiet-harbor")
		if !errors.Is(err, letterboxd.ErrChallenge) || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("oversized solver JSON = %v, want ErrChallenge wrapping size limit", err)
		}
	})

	t.Run("FlareSolverr decoded page exceeding 8 MiB fails closed", func(t *testing.T) {
		site := newChallengedSite(t)
		bigPage := string(fixture(t, "film_movie.html")) + strings.Repeat(" ", maxBody)
		client := clientWithSolverHandler(t, site, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"solution": map[string]any{
					"url":      site.URL + "/film/the-quiet-harbor/",
					"status":   http.StatusOK,
					"response": bigPage,
				},
			})
		})
		_, err := client.Film(ctx, "the-quiet-harbor")
		if !errors.Is(err, letterboxd.ErrChallenge) || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("oversized solver page = %v, want ErrChallenge wrapping size limit", err)
		}
	})
}

func TestSecurityParserHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("backslash pagination path fails closed", func(t *testing.T) {
		badNext := strings.Replace(string(fixture(t, "watchlist_page1.html")),
			"/samplemember/watchlist/page/2/", `/\evil.example/watchlist/page/2/`, 1)
		client := clientServing(t, map[string][]byte{"/samplemember/watchlist/": []byte(badNext)})
		if _, err := client.ReadList(ctx, letterboxd.ListWatchlist, "samplemember"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Fatalf("backslash pagination = %v, want ErrUnexpectedPage", err)
		}
	})

	t.Run("self-closing griditem cannot leak sidebar posters", func(t *testing.T) {
		page := `<!DOCTYPE html><html><head><script>person = { username: "" };</script></head><body>` +
			`<li class="griditem"/>` +
			`<section class="sidebar"><div data-component-class="LazyPoster" data-item-slug="promo" ` +
			`data-postered-identifier='{"lid":"pP9","type":"film"}'></div></section></body></html>`
		client := clientServing(t, map[string][]byte{"/samplemember/watchlist/": []byte(page)})
		if _, err := client.ListPage(ctx, letterboxd.ListWatchlist, "/samplemember/watchlist/"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Fatalf("self-closing griditem = %v, want ErrUnexpectedPage", err)
		}
	})

	t.Run("self-closing diary row cannot consume subsequent posters or dates", func(t *testing.T) {
		page := `<!DOCTYPE html><html><head><script>person = { username: "" };</script></head><body><table>` +
			`<tr class="diary-entry-row" data-viewing-id="12345"/>` +
			`<td><div data-component-class="LazyPoster" data-item-slug="promo" ` +
			`data-postered-identifier='{"lid":"pP9","type":"film"}'></div>` +
			`<a class="daydate" href="/samplemember/diary/films/for/2025/01/02/">2</a></td></tr>` +
			`</table></body></html>`
		client := clientServing(t, map[string][]byte{"/samplemember/diary/films/": []byte(page)})
		if _, err := client.ListPage(ctx, letterboxd.ListDiary, "/samplemember/diary/films/"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Fatalf("self-closing diary row = %v, want ErrUnexpectedPage", err)
		}
	})

	t.Run("film page rejects oversized short-link LID and dot-segment slug", func(t *testing.T) {
		oversizedLID := `<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/"></head>` +
			`<body data-tmdb-type="movie" data-tmdb-id="-7"><input value="https://boxd.it/0123456789abcdefg"></body></html>`
		dotSlug := `<html><head><meta property="og:url" content="https://letterboxd.com/film/../"></head>` +
			`<body><input value="https://boxd.it/Q9z"></body></html>`
		negTMDB := `<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/?ref=1"></head>` +
			`<body data-tmdb-type="movie" data-tmdb-id="-7"><input value="https://boxd.it/Q9z"></body></html>`
		client := clientServing(t, map[string][]byte{
			"/film/oversized/": []byte(oversizedLID),
			"/film/dotslug/":   []byte(dotSlug),
			"/film/negtmdb/":   []byte(negTMDB),
		})
		if _, err := client.Film(ctx, "oversized"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Fatalf("oversized LID = %v, want ErrUnexpectedPage", err)
		}
		if _, err := client.Film(ctx, "dotslug"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Fatalf("dot slug = %v, want ErrUnexpectedPage", err)
		}
		film, err := client.Film(ctx, "negtmdb")
		if err != nil {
			t.Fatalf("neg TMDB page = %v", err)
		}
		if film.Slug != "x-film" || film.TMDBID != "" || film.TMDBType != "" {
			t.Fatalf("film = %+v, want slug x-film and empty TMDB fields", film)
		}
	})

	t.Run("DebugPage redacts single-quoted and escaped strings", func(t *testing.T) {
		page := `<script>person = { username: 'SampleMember', single: 'secret-single', escaped: "keep\"secret-escaped" };</script>`
		client := clientServing(t, map[string][]byte{"/": []byte(page)})
		info, err := client.DebugPage(ctx, "/", "samplemember")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(info.PersonBlock, `'SampleMember'`) {
			t.Errorf("username redacted from person block: %s", info.PersonBlock)
		}
		if strings.Contains(info.PersonBlock, "secret-single") || strings.Contains(info.PersonBlock, "secret-escaped") {
			t.Errorf("secrets leaked in person block: %s", info.PersonBlock)
		}
	})

	t.Run("IMDb ID ignores lookalike and malformed hosts", func(t *testing.T) {
		page := `<html><head><meta property="og:url" content="https://letterboxd.com/film/x-film/"></head>` +
			`<body><input value="https://boxd.it/Q9z">` +
			`<a href="https://evilimdb.com/title/tt9999999/">Fake</a>` +
			`<a href="https://.imdb.com/title/tt8888888/">Leading dot</a>` +
			`<a href="https://a..imdb.com/title/tt7777777/">Empty label</a>` +
			`<a href="https://.a.imdb.com/title/tt6666666/">Leading subdomain dot</a>` +
			`<a href="https://-a.imdb.com/title/tt5555555/">Leading hyphen</a>` +
			`<a href="https://www.imdb.com/title/tt1234567/maindetails">Real</a></body></html>`
		client := clientServing(t, map[string][]byte{"/film/x-film/": []byte(page)})
		film, err := client.Film(ctx, "x-film")
		if err != nil {
			t.Fatal(err)
		}
		if film.IMDbID != "tt1234567" {
			t.Fatalf("IMDbID = %q, want tt1234567", film.IMDbID)
		}
	})
}
