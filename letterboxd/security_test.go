package letterboxd_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// TestMain makes httptest's certificate trusted for the whole run: Go reads
// SSL_CERT_FILE once, and the client under test takes no certificate pool.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		srv.Close()
		dir, err := os.MkdirTemp("", "letterboxd-ca")
		if err != nil {
			log.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		file := filepath.Join(dir, "ca.pem")
		if err := os.WriteFile(file, ca, 0o600); err != nil {
			log.Fatal(err)
		}
		if err := os.Setenv("SSL_CERT_FILE", file); err != nil {
			log.Fatal(err)
		}
		return m.Run()
	}())
}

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

// Pages from FlareSolverr are followed by requests that carry the member's
// cookie, so a page must not choose where those go.
func TestSecurityNextPageStaysOnTheMembersPages(t *testing.T) {
	ctx := context.Background()
	root := letterboxd.ListPath(letterboxd.ListRatings, "samplemember")

	readWithNext := func(t *testing.T, next string) (*fakesite.Site, error) {
		t.Helper()
		site := newChallengedSite(t)
		site.Challenge(root, true)
		page := strings.Replace(string(fixture(t, "ratings_page1.html")), `class="next" href="`, `class="next" href="`+next+`" data-was="`, 1)
		client := clientWithSolverHandler(t, site, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"solution": map[string]any{
					"url": site.URL + root, "status": http.StatusOK, "response": page,
				},
			})
		})
		client.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})
		_, err := client.ReadList(ctx, letterboxd.ListRatings, "samplemember")
		return site, err
	}

	for _, next := range []string{
		"/user/some-action/?confirm=1",
		"/user/some-action/page/2/",
		"/samplemember/../user/some-action/page/2/",
		"/samplemember/./films/page/2/",
		"/samplemember/%2e%2e/user/page/2/",
		"/samplemember/films/page/2/?confirm=1",
		"/samplemember/films/page/2/#x",
		"/samplemember/films/some-action/",
		"/samplemember-two/films/page/2/",
		"samplemember/films/page/2/",
	} {
		site, err := readWithNext(t, next)
		if !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("%s: err = %v, want ErrUnexpectedPage", next, err)
		}
		if requests := site.Requests(); len(requests) != 1 {
			t.Errorf("%s: requests = %v, want only the list's first page", next, requests)
		}
	}

	// The site may write the name with the member's own capitals.
	next := "/SampleMember/films/rated/.5-5/by/rated-date/page/2/"
	if site, _ := readWithNext(t, next); len(site.Requests()) != 2 {
		t.Errorf("%s was not followed: %v", next, site.Requests())
	}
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

// answerRaw answers every request with these bytes and closes the connection.
func answerRaw(raw string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte(raw))
		_ = conn.Close()
	}
}

// Errors end up in the log. The HTTP libraries quote what they could not
// parse, which can be a rotated cookie or megabytes of a page.
func TestSecurityErrorsLeaveOutWhatTheServerSent(t *testing.T) {
	ctx := context.Background()
	const secret = "SERVER-SENT-SECRET"
	junk := strings.Repeat(secret, 100_000)

	check := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("want an error")
		}
		msg := err.Error()
		if strings.Contains(msg, secret) || len(msg) > 1000 {
			t.Errorf("error of %d bytes quotes the answer: %.200s", len(msg), msg)
		}
	}
	for name, raw := range map[string]string{
		"status line":   junk + "\r\n\r\n",
		"header line":   "HTTP/1.1 200 OK\r\nset-cookie letterboxd.user.CURRENT=" + junk + "\r\n\r\n",
		"location":      "HTTP/1.1 302 Found\r\nlocation: http://[" + junk + "\r\ncontent-length: 0\r\n\r\n",
		"chunk of body": "HTTP/1.1 200 OK\r\ntransfer-encoding: chunked\r\n\r\n" + junk + "\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(answerRaw(raw))
			defer srv.Close()
			client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.FilmByExternalID(ctx, "tmdb", "1")
			check(t, err)
		})
		t.Run("FlareSolverr "+name, func(t *testing.T) {
			client := clientWithSolverHandler(t, newChallengedSite(t), answerRaw(raw))
			_, err := client.Film(ctx, "the-quiet-harbor")
			if !errors.Is(err, letterboxd.ErrChallenge) {
				t.Errorf("err = %.200v, want ErrChallenge", err)
			}
			check(t, err)
		})
	}

	t.Run("HTTP/2 cookie with a control character", func(t *testing.T) {
		client, err := letterboxd.New(letterboxd.Options{BaseURL: serveBadHTTP2Cookie(t, secret)})
		if err != nil {
			t.Fatal(err)
		}
		err = client.Home(ctx)
		check(t, err)
		if !strings.Contains(err.Error(), "not valid HTTP") {
			t.Errorf("err = %v, want the answer refused as invalid", err)
		}
	})

	t.Run("FlareSolverr message is cut short", func(t *testing.T) {
		client := clientWithSolverHandler(t, newChallengedSite(t), func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "error", "message": "Timeout after 60.0 seconds. " + junk,
			})
		})
		_, err := client.Film(ctx, "the-quiet-harbor")
		if err == nil || !strings.Contains(err.Error(), "Timeout after 60.0 seconds.") || len(err.Error()) > 1000 {
			t.Errorf("err = %.300v, want the start of the message only", err)
		}
	})

	t.Run("oversized film slug is refused", func(t *testing.T) {
		page := strings.ReplaceAll(string(fixture(t, "watchlist_page2.html")), `data-item-slug="`, `data-item-slug="`+strings.Repeat("a", 5000))
		client := clientServing(t, map[string][]byte{"/samplemember/watchlist/": []byte(page)})
		if _, err := client.ListPage(ctx, letterboxd.ListWatchlist, "/samplemember/watchlist/"); !errors.Is(err, letterboxd.ErrUnexpectedPage) {
			t.Errorf("err = %.200v, want ErrUnexpectedPage", err)
		}
	})
}

// A failure the server has no part in keeps its reason, so the log still
// tells why Letterboxd could not be reached.
func TestTransportErrorsKeepTheirReason(t *testing.T) {
	ctx := context.Background()
	home := func(url string) string {
		t.Helper()
		client, err := letterboxd.New(letterboxd.Options{BaseURL: url})
		if err != nil {
			t.Fatal(err)
		}
		if err = client.Home(ctx); err == nil {
			t.Fatalf("%s answered", url)
		}
		return err.Error()
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if msg := home(closed.URL); !strings.Contains(msg, "connection refused") {
		t.Errorf("refused connection: %s", msg)
	}
	// Also the check that a certificate nobody vouches for never gets the cookie.
	untrusted := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request reached a server with an untrusted certificate")
	}))
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	untrusted.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	untrusted.StartTLS()
	defer untrusted.Close()
	if msg := home(untrusted.URL); !strings.Contains(msg, "certificate") {
		t.Errorf("untrusted certificate: %s", msg)
	}
	hangUp := httptest.NewServer(answerRaw(""))
	defer hangUp.Close()
	if msg := home(hangUp.URL); !strings.Contains(msg, "closed") {
		t.Errorf("closed connection: %s", msg)
	}
}

// selfSigned is a certificate for 127.0.0.1 that no test pool trusts.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serveBadHTTP2Cookie is an HTTP/2 server, which httptest cannot make send an
// invalid header, whose answer sets a session cookie holding secret and a
// control character. TestMain makes its certificate trusted.
func serveBadHTTP2Cookie(t *testing.T, secret string) string {
	t.Helper()
	helper := httptest.NewTLSServer(http.NotFoundHandler())
	cert := helper.TLS.Certificates[0]
	helper.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); err != nil {
			return
		}
		framer := http2.NewFramer(conn, conn)
		_ = framer.WriteSettings()
		for {
			frame, err := framer.ReadFrame()
			if err != nil {
				return
			}
			if frame.Header().Type != http2.FrameHeaders {
				continue
			}
			var block bytes.Buffer
			enc := hpack.NewEncoder(&block)
			_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
			_ = enc.WriteField(hpack.HeaderField{Name: "set-cookie", Value: "letterboxd.user.CURRENT=" + secret + "\x01"})
			_ = framer.WriteHeaders(http2.HeadersFrameParam{
				StreamID: frame.Header().StreamID, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true,
			})
		}
	}()
	return "https://" + ln.Addr().String()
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

// A list whose pages never end must not fill the memory the plugin shares
// with Silo.
func TestSecurityListSizeLimit(t *testing.T) {
	const perPage = 40_000
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pages++
		var page strings.Builder
		page.WriteString(`<script>person = { username: "" };</script><a class="next" href="/samplemember/films/page/` + strconv.Itoa(pages+1) + `/"></a>`)
		for i := range perPage {
			fmt.Fprintf(&page, `<li class="griditem"><i data-component-class="LazyPoster" data-item-slug="a" `+
				`data-postered-identifier='{"lid":"%dx%d","type":"film"}'></i><b class="rating rated-7"></b></li>`, pages, i)
		}
		_, _ = io.WriteString(w, page.String())
	}))
	defer srv.Close()
	client, err := letterboxd.New(letterboxd.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	list := letterboxd.NewListReader(letterboxd.ListRatings, "samplemember")
	for err == nil && pages < 6 {
		_, err = list.ReadPage(context.Background(), client)
	}
	if err == nil || len(list.Films) > 100_000+perPage {
		t.Fatalf("read %d films from %d pages, err = %v; want the read to stop after 100,000", len(list.Films), pages, err)
	}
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

	t.Run("DebugPage redacts a string its size limit cuts off", func(t *testing.T) {
		page := `<script>person = { username: "", pad: [` + strings.Repeat("0,", 1465) + `], csrf: "short-secret` + strings.Repeat(" ", 200) + `" };</script>`
		client := clientServing(t, map[string][]byte{"/": []byte(page)})
		info, err := client.DebugPage(ctx, "/", "samplemember")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(info.PersonBlock, "csrf:") || strings.Contains(info.PersonBlock, "short-secret") {
			t.Errorf("want csrf shown without its value: …%s", info.PersonBlock[len(info.PersonBlock)-60:])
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
