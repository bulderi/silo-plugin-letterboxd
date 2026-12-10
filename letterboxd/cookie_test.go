package letterboxd_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// The client refuses redirects to another host, scheme, or past the redirect
// cap, so session cookies never leave the site.
func TestClientRedirectPolicies(t *testing.T) {
	ctx := context.Background()

	t.Run("other host", func(t *testing.T) {
		hit := false
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
		defer other.Close()
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/film/some-film/", http.StatusFound)
		}))
		defer site.Close()

		c, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
		if err != nil {
			t.Fatal(err)
		}
		c.SetSession(letterboxd.Session{Remember: "remember"})
		if _, err := c.FilmByExternalID(ctx, "tmdb", "1"); err == nil {
			t.Fatal("want an error for a redirect to another host")
		}
		if hit {
			t.Fatal("the client followed a redirect to another host")
		}
	})

	t.Run("scheme change", func(t *testing.T) {
		var siteURL string
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpsURL := strings.Replace(siteURL, "http://", "https://", 1) + "/film/some-film/"
			http.Redirect(w, r, httpsURL, http.StatusFound)
		}))
		defer site.Close()
		siteURL = site.URL

		c, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.FilmByExternalID(ctx, "tmdb", "1"); err == nil || !strings.Contains(err.Error(), "another site") {
			t.Fatalf("scheme-change redirect = %v, want off-site error", err)
		}
	})

	t.Run("too many redirects", func(t *testing.T) {
		hops := 0
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops++
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}))
		defer site.Close()

		c, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.FilmByExternalID(ctx, "tmdb", "1"); err == nil || !strings.Contains(err.Error(), "stopped after") {
			t.Fatalf("redirect loop = %v, want max-redirects error", err)
		}
		if hops > 11 {
			t.Fatalf("followed %d hops, want <= 11", hops)
		}
	})
}

func TestIsSignedInAsIgnoresCase(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<select name="language"><option value="en"></select><input name="locale" value="en">` +
			`<input name="username" value="SampleMember">`))
	}))
	defer site.Close()
	c, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	// "en" matches other fields' values, not the username field.
	for username, want := range map[string]bool{"samplemember": true, "SAMPLEMEMBER": true, "someoneelse": false, "en": false} {
		got, err := c.IsSignedInAs(context.Background(), username)
		if err != nil || got != want {
			t.Errorf("%s: got %v, %v; want %v", username, got, err, want)
		}
	}
}

func TestSessionCanWrite(t *testing.T) {
	site := fakesite.New(t)
	site.AddFilms(quietHarbor)
	site.Challenge("/", true) // front page challenged; film slug avoids it
	c, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})
	if ok, err := c.SessionCanWrite(context.Background(), quietHarbor.Slug); err != nil || !ok {
		t.Fatalf("live cookie: %v, %v", ok, err)
	}
	site.ExpireSessions()
	if ok, err := c.SessionCanWrite(context.Background(), quietHarbor.Slug); err != nil || ok {
		t.Fatalf("dead cookie: %v, %v", ok, err)
	}
	if len(site.Watchlist()) != 0 {
		t.Fatalf("the check changed the watchlist: %v", site.Watchlist())
	}
	// Missing film page falls back to the front page rather than misreporting
	// ErrNotFound as a live session.
	site.Challenge("/", false)
	fresh, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := fresh.SessionCanWrite(context.Background(), "missing-slug"); err != nil || ok {
		t.Fatalf("dead cookie with missing slug: %v, %v; want false, nil", ok, err)
	}
}

func TestParseRememberCookie(t *testing.T) {
	cases := []struct {
		name, input, want string
		ok                bool
	}{
		{"value", "abc123", "abc123", true},
		{"value with padding", "abc123==", "abc123==", true},
		{"surrounding space", "  abc123\n", "abc123", true},
		{"name and value", "letterboxd.user=abc123", "abc123", true},
		{"empty", "   ", "", false},
		{"name only", "letterboxd.user=", "", false},
		{"session cookie", "letterboxd.user.CURRENT=abc123", "", false},
		{"cookie header", "a=b; letterboxd.user=abc123", "", false},
		{"inner space", "my pass phrase", "", false},
		{"non-ascii", "lösenord", "", false},
	}
	for _, tc := range cases {
		got, ok := letterboxd.ParseRememberCookie(tc.input)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
