package provider_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/provider"
)

var testFilms = []fakesite.Film{
	{LID: "aA1", Slug: "the-quiet-harbor", Title: "The Quiet Harbor", Year: 2019, TMDBID: "5550001", TMDBType: "movie", IMDbID: "tt5550001"},
	{LID: "bB2", Slug: "northern-lights-2021", Title: "Northern Lights", Year: 2021, TMDBID: "5550002", TMDBType: "movie"},
	{LID: "cC3", Slug: "a-long-winter", Title: "A Long Winter", Year: 1998, TMDBID: "5550003", TMDBType: "movie", IMDbID: "tt5550003"},
	{LID: "dD4", Slug: "paper-moons", Title: "Paper Moons", Year: 2024, TMDBID: "5550004", TMDBType: "movie"},
	{LID: "eE5", Slug: "the-mini-series", Title: "The Mini Series", Year: 2016, TMDBID: "5550005", TMDBType: "tv", IMDbID: "tt5550005"},
	{LID: "fF6", Slug: "unlinked-short", Title: "Unlinked Short", Year: 2023},
	{LID: "gG7", Slug: "glass-orchard", Title: "Glass Orchard", Year: 2012, TMDBID: "5550007", TMDBType: "movie"},
}

// memStore enforces the host's instance-state limits.
type memStore struct {
	mu       sync.Mutex
	values   map[string][]byte
	reads    int
	writes   int
	keyReads map[string]int
}

func newMemStore() *memStore {
	return &memStore{values: map[string][]byte{}, keyReads: map[string]int{}}
}

func (m *memStore) Read(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	m.keyReads[key]++
	v, ok := m.values[key]
	return v, ok, nil
}

func (m *memStore) Write(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(key) > 256 || len(value) > 256<<10 {
		return fmt.Errorf("instance state limit exceeded")
	}
	if _, exists := m.values[key]; !exists && len(m.values) >= 256 {
		return fmt.Errorf("instance state key limit exceeded")
	}
	m.writes++
	m.values[key] = append([]byte(nil), value...)
	return nil
}

// stepClock advances by step on every read, which makes the page budget
// deterministic: each film lookup costs a fixed number of ticks.
type stepClock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.t
	c.t = c.t.Add(c.step)
	return now
}

type harness struct {
	t     testing.TB
	site  *fakesite.Site
	store *memStore
	p     *provider.Provider
	creds *pluginv1.WatchSyncCredentials
	// settings are the connection settings the host sends.
	settings map[string]string
}

func newHarness(t testing.TB, opts ...func(*provider.Options)) *harness {
	t.Helper()
	site := fakesite.New(t)
	site.AddFilms(testFilms...)
	store := newMemStore()
	o := provider.Options{BaseURL: site.URL, Store: store}
	for _, opt := range opts {
		opt(&o)
	}
	return &harness{t: t, site: site, store: store, p: provider.New(o)}
}

// connectCookie connects the way a new connection does and returns the cookie.
func (h *harness) connectCookie() string {
	h.t.Helper()
	cookie := h.site.IssueRememberCookie()
	resp := h.exchange(h.site.Username(), cookie)
	if resp.GetFault() != nil {
		h.t.Fatalf("connect: %v", resp.GetFault())
	}
	h.creds = resp.GetCredentials()
	return cookie
}

func (h *harness) exchange(username, apiKey string) *pluginv1.WatchSyncCredentialResponse {
	h.t.Helper()
	resp, err := h.p.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId:   "letterboxd",
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{provider.ConnectionUsernameKey: username}},
		ApiKey:         apiKey,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func (h *harness) authContext() *pluginv1.WatchSyncAuthenticatedContext {
	return &pluginv1.WatchSyncAuthenticatedContext{CapabilityId: "letterboxd", Credentials: h.creds, ConnectionSettings: h.settings}
}

// persist applies updated credentials the way the host does.
func (h *harness) persist(updated *pluginv1.WatchSyncCredentials) {
	if updated != nil {
		h.creds = updated
	}
}

// listAll runs a full watchlist traversal the way the host does and returns
// the items.
func (h *harness) listAll() ([]*pluginv1.WatchSyncRemoteState, int, *pluginv1.WatchSyncFault) {
	h.t.Helper()
	items, pages, _, fault := h.listKind(pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST)
	return items, pages, fault
}

// listKind runs a full traversal of one state kind, without a cursor, the way
// the host does and returns the items and every page's warnings.
func (h *harness) listKind(kind pluginv1.WatchSyncRemoteStateKind) ([]*pluginv1.WatchSyncRemoteState, int, []string, *pluginv1.WatchSyncFault) {
	h.t.Helper()
	r := h.listCursor(kind, "")
	if r.fault == nil {
		// The diary is history and never a snapshot; every list read without
		// a cursor is one.
		if want := kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED; r.complete != want {
			h.t.Fatalf("complete_snapshot = %v on a %v read, want %v", r.complete, kind, want)
		}
	}
	return r.items, r.pages, r.warnings, r.fault
}

type traversal struct {
	items    []*pluginv1.WatchSyncRemoteState
	pages    int
	warnings []string
	fault    *pluginv1.WatchSyncFault
	complete bool
	cursor   string
}

// listCursor runs a traversal with the cursor the host saved, the way the
// host does: the snapshot mode stays the same on every page, and the next
// cursor comes only on the last page.
func (h *harness) listCursor(kind pluginv1.WatchSyncRemoteStateKind, cursor string) traversal {
	h.t.Helper()
	var r traversal
	var warnings []string
	var items []*pluginv1.WatchSyncRemoteState
	token := ""
	seen := map[string]bool{}
	for pages := 1; ; pages++ {
		resp, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
			Context:    h.authContext(),
			Cursor:     cursor,
			PageToken:  token,
			PageSize:   10,
			StateKinds: []pluginv1.WatchSyncRemoteStateKind{kind},
		})
		if err != nil {
			h.t.Fatal(err)
		}
		h.persist(resp.GetUpdatedCredentials())
		r.pages = pages
		if resp.GetFault() != nil {
			r.fault = resp.GetFault()
			return r
		}
		if pages > 1 && resp.GetCompleteSnapshot() != r.complete {
			h.t.Fatal("snapshot mode changed during the traversal")
		}
		r.complete = resp.GetCompleteSnapshot()
		items = append(items, resp.GetItems()...)
		warnings = append(warnings, resp.GetWarnings()...)
		token = resp.GetNextPageToken()
		if token == "" {
			isWatchlist := kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST
			if isWatchlist != (resp.GetNextCursor() == "") {
				h.t.Fatalf("next cursor %q on a %v read", resp.GetNextCursor(), kind)
			}
			r.items, r.warnings, r.cursor = items, warnings, resp.GetNextCursor()
			return r
		}
		if resp.GetNextCursor() != "" {
			h.t.Fatal("a cursor before the last page")
		}
		if seen[token] {
			h.t.Fatalf("repeated page token %q", token)
		}
		seen[token] = true
		if pages > 100 {
			h.t.Fatal("traversal did not end")
		}
	}
}

func (h *harness) apply(events ...*pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyEventsResponse {
	h.t.Helper()
	resp, err := h.p.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{Context: h.authContext(), Events: events})
	if err != nil {
		h.t.Fatal(err)
	}
	h.persist(resp.GetUpdatedCredentials())
	return resp
}

func keys(items []*pluginv1.WatchSyncRemoteState) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.GetProviderItemKey())
	}
	return out
}

func movieEvent(id string, op pluginv1.WatchSyncOperation, providerKey string, ids map[string]string) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId:         id,
		Operation:       op,
		ProviderItemKey: providerKey,
		Media:           &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, ExternalIds: ids},
	}
}

const (
	opAdd    = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST
	opRemove = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST
)

func TestExchangeAPIKeyStoresTheCookie(t *testing.T) {
	h := newHarness(t)
	h.site.SetPrivate(true)
	h.site.SetWatchlist("aA1")
	cookie := h.site.IssueRememberCookie()
	resp := h.exchange(h.site.Username(), "letterboxd.user="+cookie)
	if resp.GetFault() != nil {
		t.Fatal(resp.GetFault())
	}
	if got := resp.GetAccount(); got.GetUsername() != h.site.Username() || got.GetExternalSubject() != h.site.Username() {
		t.Fatalf("account = %v", got)
	}
	creds := resp.GetCredentials()
	// Silo refuses credentials without an access token.
	if creds.GetAccessToken() != cookie || creds.GetRefreshToken() != cookie {
		t.Fatalf("access = %q, refresh = %q, want the cookie in both", creds.GetAccessToken(), creds.GetRefreshToken())
	}
	// Using the returned credentials reads the private watchlist cleanly;
	// fakesite verifies the remember-me cookie is not sent as the session cookie.
	h.creds = creds
	items, _, fault := h.listAll()
	if fault != nil || len(items) != 1 || items[0].GetProviderItemKey() != "letterboxd:aA1" {
		t.Fatalf("private read with stored creds: items=%v fault=%v", keys(items), fault)
	}
}

func TestExchangeAPIKeyFaults(t *testing.T) {
	const (
		invalidRequest    = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST
		invalidCredential = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL
		rateLimited       = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED
	)
	cases := []struct {
		name     string
		username string
		apiKey   string
		setup    func(*fakesite.Site)
		want     pluginv1.WatchSyncFaultCode
	}{
		{"missing username", "", "cookie-value", nil, invalidRequest},
		{"missing cookie", "samplemember", " ", nil, invalidRequest},
		{"email instead of username", "samplemember@example.com", "cookie-value", nil, invalidRequest},
		{"dot segment as username", "..", "cookie-value", nil, invalidRequest},
		{"profile address as username", "https://letterboxd.com/samplemember/", "cookie-value", nil, invalidRequest},
		{"whole cookie header", "samplemember", "a=b; letterboxd.user=cookie-value", nil, invalidRequest},
		{"the session cookie", "samplemember", "letterboxd.user.CURRENT=cookie-value", nil, invalidRequest},
		{"dead cookie or a pasted password", "samplemember", "cookie-value", nil, invalidCredential},
		{"challenge", "samplemember", "cookie-value", func(s *fakesite.Site) { s.Challenge("/settings/", true) }, rateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.setup != nil {
				tc.setup(h.site)
			}
			resp := h.exchange(tc.username, tc.apiKey)
			if resp.GetFault().GetCode() != tc.want || resp.GetCredentials() != nil {
				t.Fatalf("fault = %v, want %v and no credentials", resp.GetFault(), tc.want)
			}
			if strings.Contains(resp.GetFault().GetSafeMessage(), "cookie-value") {
				t.Fatal("fault message leaks the cookie")
			}
		})
	}
}

// Reads would go to the typed member's list and writes to the cookie owner's.
func TestExchangeAPIKeyRefusesAnotherMembersCookie(t *testing.T) {
	h := newHarness(t)
	resp := h.exchange("someoneelse", h.site.IssueRememberCookie())
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || resp.GetCredentials() != nil {
		t.Fatalf("resp = %v", resp)
	}
	if !strings.Contains(resp.GetFault().GetSafeMessage(), "not signed in as") {
		t.Fatalf("message = %q", resp.GetFault().GetSafeMessage())
	}
}

func TestExchangeAPIKeyIgnoresUsernameCase(t *testing.T) {
	h := newHarness(t)
	if resp := h.exchange("SampleMember", h.site.IssueRememberCookie()); resp.GetFault() != nil {
		t.Fatal(resp.GetFault())
	}
}

func TestCookieConnectionReadsAndWrites(t *testing.T) {
	h := newHarness(t)
	h.site.SetPageSize(2)
	h.site.SetPrivate(true)
	h.site.SetWatchlist("gG7", "bB2", "cC3")
	h.connectCookie()

	items, _, fault := h.listAll()
	if fault != nil || strings.Join(keys(items), ",") != "letterboxd:gG7,letterboxd:bB2,letterboxd:cC3" {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
	resp := h.apply(
		movieEvent("add", opAdd, "tmdb:5550001", map[string]string{"tmdb": "5550001"}),
		movieEvent("remove", opRemove, "letterboxd:bB2", nil),
	)
	if resp.GetFault() != nil {
		t.Fatal(resp.GetFault())
	}
	for _, r := range resp.GetResults() {
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
			t.Errorf("%s: %v", r.GetEventId(), r)
		}
	}
	if got := strings.Join(h.site.Watchlist(), ","); got != "aA1,gG7,cC3" {
		t.Fatalf("watchlist = %s", got)
	}
}

// Calls share a connection and CSRF cookie, which is no reason to rewrite the
// stored credentials. When the site no longer takes that cookie, the write is
// sent again with a new one, once.
func TestCallsShareAClient(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.site.SetWatchlist("cC3")
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	conns, requests := h.site.Connections(), len(h.site.Requests())
	add := func(lid string, want ...string) {
		t.Helper()
		resp := h.apply(movieEvent(lid, opAdd, "letterboxd:"+lid, nil))
		if resp.GetFault() != nil || resp.GetResults()[0].GetStatus() != statusApplied {
			t.Fatalf("resp = %v", resp)
		}
		if resp.GetUpdatedCredentials() != nil {
			t.Fatalf("rewrote unchanged credentials: %v", resp.GetUpdatedCredentials())
		}
		if got := h.site.Requests()[requests:]; !slices.Equal(got, want) {
			t.Fatalf("requests = %q, want %q", got, want)
		}
		requests += len(want)
	}
	add("aA1", "PATCH /api/v0/me/watchlist/aA1")
	add("bB2", "PATCH /api/v0/me/watchlist/bB2")
	if n := h.site.Connections() - conns; n != 0 {
		t.Fatalf("opened %d more connections, want 0", n)
	}

	stale := true
	h.site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPatch || !stale {
			return false
		}
		stale = false
		h.site.WriteForbidden(w)
		return true
	})
	add("dD4", "PATCH /api/v0/me/watchlist/dD4", "GET /", "PATCH /api/v0/me/watchlist/dD4")
}

// A write the site refuses is not sent again and again, and only a new CSRF
// cookie may prove that the member's cookie is dead.
func TestReusedClientFindsDeadCookie(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.listAll()
	h.site.ExpireSessions()
	before := len(h.site.Requests())
	resp := h.apply(movieEvent("add", opAdd, "letterboxd:aA1", nil))
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("resp = %v, want the cookie refused", resp)
	}
	if got := h.site.Requests()[before:]; len(got) != 4 {
		t.Fatalf("requests = %q, want the write, a CSRF page, the write, and one check", got)
	}
}

func TestCookieExpiredOnPrivateRead(t *testing.T) {
	h := newHarness(t)
	h.site.SetPrivate(true)
	h.site.SetWatchlist("aA1")
	h.connectCookie()
	h.site.ExpireSessions()
	items, _, fault := h.listAll()
	if fault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || items != nil {
		t.Fatalf("fault = %v, items = %v", fault, keys(items))
	}
	if !strings.Contains(fault.GetSafeMessage(), "new one") {
		t.Fatalf("message = %q, want it to ask for a new cookie", fault.GetSafeMessage())
	}
}

// If a cookie expires between pages of a private watchlist traversal, the
// resumed page's 403 still asks for a new cookie instead of reporting a
// permission error.
func TestCookieExpiredMidPrivateWatchlistRead(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = time.Second })
	h.site.SetPrivate(true)
	h.site.SetPageSize(2)
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
	h.connectCookie()

	req := &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	}
	first, err := h.p.ListRemoteState(context.Background(), req)
	if err != nil || first.GetFault() != nil || first.GetNextPageToken() == "" {
		t.Fatalf("first page = %v, %v; want a page token", first, err)
	}
	h.site.ExpireSessions()
	req.PageToken = first.GetNextPageToken()
	second, err := h.p.ListRemoteState(context.Background(), req)
	if err != nil || second.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || len(second.GetItems()) != 0 {
		t.Fatalf("second page = %v, %v; want INVALID_CREDENTIAL and no items", second, err)
	}
}

func TestCookieExpiredOnPublicReadStillReads(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1")
	h.connectCookie()
	h.site.ExpireSessions()
	if items, _, fault := h.listAll(); fault != nil || len(items) != 1 {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
}

func TestCookieExpiredOnWrite(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("cC3")
	h.connectCookie()
	h.site.ExpireSessions()
	resp := h.apply(
		movieEvent("1", opAdd, "letterboxd:aA1", nil),
		movieEvent("2", opAdd, "letterboxd:bB2", nil),
	)
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("fault = %v, want INVALID_CREDENTIAL", resp.GetFault())
	}
	if !strings.Contains(resp.GetFault().GetSafeMessage(), "new one") {
		t.Fatalf("message = %q, want it to ask for a new cookie", resp.GetFault().GetSafeMessage())
	}
	if got := strings.Join(h.site.Watchlist(), ","); got != "cC3" {
		t.Fatalf("watchlist = %s", got)
	}
}

// When a batch fails with a dead cookie while the front page is challenged,
// the refusal probe still detects the dead cookie by loading CSRF from the
// refused film's page instead of "/".
func TestCookieExpiredProbeUsesRefusedFilmSlug(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1")
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	h.site.ExpireSessions()
	h.site.Challenge("/", true)
	resp := h.apply(movieEvent("1", opAdd, "letterboxd:aA1", nil))
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("fault = %v, want INVALID_CREDENTIAL without hitting challenged front page", resp.GetFault())
	}
	if slices.Contains(h.site.Requests(), "GET /") {
		t.Fatalf("probe touched front page: %v", h.site.Requests())
	}
}

// One film the site refuses says nothing about the cookie when another write
// in the batch went through, in either order.
func TestCookieRefusedFilmDoesNotFailBatch(t *testing.T) {
	for _, order := range [][]string{{"aA1", "bB2"}, {"bB2", "aA1"}} {
		h := newHarness(t)
		h.connectCookie()
		h.site.RefuseWrite("aA1", true)
		resp := h.apply(
			movieEvent(order[0], opAdd, "letterboxd:"+order[0], nil),
			movieEvent(order[1], opAdd, "letterboxd:"+order[1], nil),
		)
		if resp.GetFault() != nil {
			t.Fatalf("order %v: fault %v", order, resp.GetFault())
		}
		got := map[string]pluginv1.WatchSyncApplyStatus{}
		for _, r := range resp.GetResults() {
			got[r.GetEventId()] = r.GetStatus()
		}
		if got["aA1"] != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY ||
			got["bB2"] != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
			t.Fatalf("order %v: statuses = %v", order, got)
		}
		if n := h.site.WriteProbes(); n != 0 {
			t.Fatalf("order %v: write probes = %d, want 0 (another write succeeded)", order, n)
		}
	}
}

// A film refused on its own says nothing about a cookie that still works.
func TestCookieLoneRefusedFilmKeepsConnection(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.site.RefuseWrite("aA1", true)
	resp := h.apply(movieEvent("1", opAdd, "letterboxd:aA1", nil))
	if resp.GetFault() != nil || resp.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("resp = %v", resp)
	}
	if n := h.site.WriteProbes(); n != 1 {
		t.Fatalf("cookie checks = %d, want 1", n)
	}
	if len(h.site.Watchlist()) != 0 {
		t.Fatalf("the check changed the watchlist: %v", h.site.Watchlist())
	}
}

// A cookie check that cannot finish is no proof the cookie died.
func TestCookieFailedCheckKeepsConnection(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.site.ExpireSessions()
	h.site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v0/me/watchlist/") && !strings.HasSuffix(r.URL.Path, "/aA1") {
			h.site.WriteChallenge(w)
			return true
		}
		return false
	})
	resp := h.apply(movieEvent("1", opAdd, "letterboxd:aA1", nil))
	if resp.GetFault() != nil || resp.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("resp = %v", resp)
	}
}

// A rate limit is not evidence that the cookie died.
func TestCookieRefusalThenRateLimitKeepsConnection(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.site.RefuseWrite("aA1", true)
	h.site.RateLimit("/api/v0/me/watchlist/bB2", true)
	resp := h.apply(
		movieEvent("1", opAdd, "letterboxd:aA1", nil),
		movieEvent("2", opAdd, "letterboxd:bB2", nil),
	)
	if resp.GetFault() != nil || len(resp.GetResults()) != 2 {
		t.Fatalf("resp = %v", resp)
	}
	if n := h.site.WriteProbes(); n != 0 {
		t.Fatalf("cookie checks = %d during a rate limit, want 0", n)
	}
}

func TestCookieRotationIsPersisted(t *testing.T) {
	h := newHarness(t)
	old := h.connectCookie()
	h.site.RotateRememberOnWrite(true)
	resp := h.apply(movieEvent("1", opAdd, "letterboxd:aA1", nil))
	updated := resp.GetUpdatedCredentials()
	if updated.GetRefreshToken() == "" || updated.GetRefreshToken() == old || updated.GetAccessToken() != updated.GetRefreshToken() {
		t.Fatalf("access = %q, refresh = %q, want the new cookie in both", updated.GetAccessToken(), updated.GetRefreshToken())
	}
	h.site.RotateRememberOnWrite(false)
	second := h.apply(movieEvent("2", opAdd, "letterboxd:bB2", nil))
	if second.GetFault() != nil || second.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("write with the rotated cookie: %v", second)
	}
}

// If the site does start setting a session cookie, it takes over the access
// token and the remember-me cookie stays the refresh token.
func TestCookieConnectionKeepsANewSessionCookie(t *testing.T) {
	h := newHarness(t)
	cookie := h.connectCookie()
	h.site.RotateSessionOnWrite(true)
	resp := h.apply(movieEvent("1", opAdd, "letterboxd:aA1", nil))
	updated := resp.GetUpdatedCredentials()
	if updated.GetAccessToken() == "" || updated.GetAccessToken() == cookie || updated.GetRefreshToken() != cookie {
		t.Fatalf("access = %q, refresh = %q", updated.GetAccessToken(), updated.GetRefreshToken())
	}
}

func TestRefreshCookieConnectionReturnsWhatItHas(t *testing.T) {
	h := newHarness(t)
	cookie := h.connectCookie()
	before := len(h.site.Requests())
	resp, err := h.p.RefreshCredentials(context.Background(), &pluginv1.WatchSyncRefreshCredentialsRequest{Context: h.authContext()})
	if err != nil || resp.GetFault() != nil {
		t.Fatalf("refresh = %v, %v", resp, err)
	}
	if resp.GetCredentials().GetAccessToken() != cookie || resp.GetCredentials().GetRefreshToken() != cookie {
		t.Fatalf("credentials = %v", resp.GetCredentials())
	}
	if resp.GetAccount().GetUsername() != h.site.Username() {
		t.Fatalf("account = %v", resp.GetAccount())
	}
	if len(h.site.Requests()) != before {
		t.Fatal("refreshing a cookie connection must not contact Letterboxd")
	}
}

func TestListWatchlistAcrossPages(t *testing.T) {
	h := newHarness(t)
	h.site.SetPageSize(2)
	h.site.SetWatchlist("gG7", "eE5", "aA1", "fF6", "bB2", "cC3", "dD4")
	h.connectCookie()

	items, _, fault := h.listAll()
	if fault != nil {
		t.Fatal(fault)
	}
	// Newest first; the TV entry and the film without TMDB/IMDb ids are left out.
	want := []string{"letterboxd:gG7", "letterboxd:aA1", "letterboxd:bB2", "letterboxd:cC3", "letterboxd:dD4"}
	if strings.Join(keys(items), ",") != strings.Join(want, ",") {
		t.Fatalf("keys = %v, want %v", keys(items), want)
	}
	first := items[1]
	media := first.GetMedia()
	if media.GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE ||
		media.GetTitle() != "The Quiet Harbor" || media.GetYear() != 2019 ||
		media.GetExternalIds()["tmdb"] != "5550001" || media.GetExternalIds()["imdb"] != "tt5550001" ||
		first.GetWatchlist() == nil || first.GetWatchlist().GetRemoved() {
		t.Fatalf("item = %v", first)
	}
	if items[2].GetMedia().GetExternalIds()["imdb"] != "" {
		t.Fatal("a film without an IMDb link must not get one")
	}
}

func TestListWatchlistSplitsSlowLookupsOverPages(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 4 * time.Second })
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4", "gG7")
	h.connectCookie()

	items, pages, fault := h.listAll()
	if fault != nil {
		t.Fatal(fault)
	}
	if len(items) != 5 || pages < 2 {
		t.Fatalf("items = %d over %d pages, want 5 over several pages", len(items), pages)
	}
	// With every film cached, the next traversal needs no film pages and one
	// host page.
	before := h.site.CountRequests("GET /film/")
	items, pages, fault = h.listAll()
	if fault != nil || len(items) != 5 || pages != 1 {
		t.Fatalf("cached traversal: %d items over %d pages, fault %v", len(items), pages, fault)
	}
	if after := h.site.CountRequests("GET /film/"); after != before {
		t.Fatalf("cached traversal fetched %d film pages", after-before)
	}
}

// A film removed on Letterboxd after the pages were read must not shift what
// the host receives: the traversal serves the list as it was read.
func TestListWatchlistIsASnapshot(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 3 * time.Second })
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
	h.connectCookie()

	req := &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	}
	resp, _ := h.p.ListRemoteState(context.Background(), req)
	if resp.GetFault() != nil || resp.GetNextPageToken() == "" {
		t.Fatalf("first page: %v", resp)
	}
	got := keys(resp.GetItems())
	h.site.SetWatchlist("bB2", "cC3", "dD4") // aA1 removed mid-traversal
	for token := resp.GetNextPageToken(); token != ""; token = resp.GetNextPageToken() {
		req.PageToken = token
		resp, _ = h.p.ListRemoteState(context.Background(), req)
		if resp.GetFault() != nil {
			t.Fatal(resp.GetFault())
		}
		got = append(got, keys(resp.GetItems())...)
	}
	want := "letterboxd:aA1,letterboxd:bB2,letterboxd:cC3,letterboxd:dD4"
	if strings.Join(got, ",") != want {
		t.Fatalf("keys = %v, want %s", got, want)
	}
}

// A film removed while the pages are still being read shifts the later
// pages, so one film is never seen. The entry count catches it and fails the
// read instead of reporting that film as removed.
func TestListWatchlistChangedWhileReadingPages(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = time.Second })
	h.site.SetPageSize(2)
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
	h.connectCookie()

	req := &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	}
	resp, _ := h.p.ListRemoteState(context.Background(), req)
	if resp.GetFault() != nil || resp.GetNextPageToken() == "" || len(resp.GetItems()) != 0 {
		t.Fatalf("first call should read one page and hand out nothing yet: %v", resp)
	}
	h.site.SetWatchlist("bB2", "cC3", "dD4") // cC3 moves onto page 1, which was already read
	var fault *pluginv1.WatchSyncFault
	for token := resp.GetNextPageToken(); token != "" && fault == nil; token = resp.GetNextPageToken() {
		req.PageToken = token
		resp, _ = h.p.ListRemoteState(context.Background(), req)
		fault = resp.GetFault()
		if len(resp.GetItems()) != 0 {
			t.Fatalf("items handed out from an inconsistent read: %v", keys(resp.GetItems()))
		}
	}
	if fault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY {
		t.Fatalf("fault = %v, want TEMPORARY", fault)
	}
}

// Reading a large watchlist's pages also spreads over host pages, so no
// single call runs into the host's deadline, even with every film cached.
func TestListWatchlistReadsPagesAcrossCalls(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 2 * time.Second })
	h.site.SetPageSize(1)
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4", "gG7")
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil { // fills the film cache
		t.Fatal(fault)
	}
	// A film added on Letterboxd changes the first page, so the read loads
	// every page again rather than serving the last full read.
	h.site.SetWatchlist("gG7", "aA1", "bB2", "cC3", "dD4")
	before := h.site.CountRequests("GET /samplemember/watchlist/")
	resp, _ := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	})
	read := h.site.CountRequests("GET /samplemember/watchlist/") - before
	if resp.GetFault() != nil || resp.GetNextPageToken() == "" || read >= 5 {
		t.Fatalf("first call read %d of 5 pages (fault %v); page reads must stop at the budget", read, resp.GetFault())
	}
	items, _, fault := h.listAll()
	if fault != nil || len(items) != 5 {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
}

func TestListEmptyWatchlist(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist()
	h.connectCookie()
	items, _, fault := h.listAll()
	if fault != nil || len(items) != 0 {
		t.Fatalf("items %v fault %v, want an empty complete snapshot", keys(items), fault)
	}
}

// Any failed read must fail the whole traversal instead of returning a
// shorter list, which the host would read as removals.
func TestListWatchlistFailuresNeverReturnPartialLists(t *testing.T) {
	cases := map[string]struct {
		setup func(site *fakesite.Site)
		want  pluginv1.WatchSyncFaultCode
	}{
		"challenge on page 2": {
			func(site *fakesite.Site) { site.Challenge("/samplemember/watchlist/page/2/", true) },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
		},
		"rate limit on page 2": {
			func(site *fakesite.Site) { site.RateLimit("/samplemember/watchlist/page/2/", true) },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
		},
		"challenge on a film page": {
			func(site *fakesite.Site) { site.Challenge("/film/a-long-winter/", true) },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
		},
		"count does not match the pages": {
			func(site *fakesite.Site) { site.ReportCount(9) },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		},
		"page without films or a count": {
			func(site *fakesite.Site) { site.SetWatchlist(); site.ReportCount(-1) },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		},
		"film page gone and never cached": {
			func(site *fakesite.Site) { site.RemoveFilmPage("a-long-winter") },
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		},
		"cyclic pagination loop": {
			func(site *fakesite.Site) {
				site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/samplemember/watchlist/page/2/" {
						w.Header().Set("content-type", "text/html; charset=UTF-8")
						_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><script>person = { username: "", loggedIn: false };</script></head>` +
							`<body><div class="js-watchlist-content"><ul class="grid"><li class="griditem">` +
							`<div data-component-class="LazyPoster" data-item-slug="a-long-winter" data-item-name="A Long Winter (1998)" data-postered-identifier='{"lid":"cC3","uid":"film:cC3","type":"film"}'></div>` +
							`</li></ul></div><a class="next" href="/samplemember/watchlist/">Older</a></body></html>`))
						return true
					}
					return false
				})
			},
			pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.site.SetPageSize(2)
			h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
			h.connectCookie()
			tc.setup(h.site)
			items, _, fault := h.listAll()
			if fault.GetCode() != tc.want || items != nil {
				t.Fatalf("fault = %v, items = %v; want %v and no items", fault, keys(items), tc.want)
			}
		})
	}
}

func TestListWatchlistCachesLookupsBeforeAFailure(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1", "bB2", "cC3")
	h.connectCookie()
	h.site.Challenge("/film/a-long-winter/", true)
	if _, _, fault := h.listAll(); fault == nil {
		t.Fatal("want a fault")
	}
	h.site.Challenge("/film/a-long-winter/", false)
	before := h.site.CountRequests("GET /film/")
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	if fetched := h.site.CountRequests("GET /film/") - before; fetched != 1 {
		t.Fatalf("retry fetched %d film pages, want only the one that failed", fetched)
	}
}

func TestFilmCachePersistsAcrossRestarts(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1", "bB2", "eE5")
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	restarted := provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store})
	h.p = restarted
	before := h.site.CountRequests("GET /film/")
	items, _, fault := h.listAll()
	if fault != nil || len(items) != 2 {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
	if fetched := h.site.CountRequests("GET /film/") - before; fetched != 0 {
		t.Fatalf("restarted plugin fetched %d film pages, want 0 (TV entries are cached too)", fetched)
	}
}

func TestListRemoteStateRejectsBadRequests(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1")
	h.connectCookie()
	watchlist := []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST}
	cases := map[string]*pluginv1.WatchSyncListRemoteStateRequest{
		"other kind": {Context: h.authContext(), StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS}},
		"two kinds": {Context: h.authContext(), StateKinds: []pluginv1.WatchSyncRemoteStateKind{
			pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST,
			pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING,
		}},
		"no kind":   {Context: h.authContext()},
		"bad token": {Context: h.authContext(), StateKinds: watchlist, PageToken: "nope"},
		"old token": {Context: h.authContext(), StateKinds: watchlist, PageToken: "0123:1"},
		"no creds":  {Context: &pluginv1.WatchSyncAuthenticatedContext{}, StateKinds: watchlist},
	}
	for name, req := range cases {
		resp, err := h.p.ListRemoteState(context.Background(), req)
		if err != nil || resp.GetFault() == nil || len(resp.GetItems()) != 0 {
			t.Errorf("%s: resp = %v, err = %v; want a fault and no items", name, resp, err)
		}
	}
}

func TestPageTokenBelongsToOneAccount(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 2 * time.Second })
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
	h.connectCookie()
	watchlist := []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST}
	resp, _ := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{Context: h.authContext(), StateKinds: watchlist})
	if resp.GetNextPageToken() == "" {
		t.Fatal("want more than one page")
	}
	token := resp.GetNextPageToken()
	other := &pluginv1.WatchSyncCredentials{
		AccessToken:      "x",
		SecretAttributes: map[string]string{"username": "someoneelse"},
	}
	rejected, _ := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    &pluginv1.WatchSyncAuthenticatedContext{Credentials: other},
		StateKinds: watchlist, PageToken: token,
	})
	if rejected.GetFault() == nil || len(rejected.GetItems()) != 0 {
		t.Fatalf("another account read the snapshot: %v", rejected)
	}
	// The rejected guess must not evict the legitimate owner's active read.
	resumed, _ := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: watchlist, PageToken: token,
	})
	if resumed.GetFault() != nil || len(resumed.GetItems()) == 0 {
		t.Fatalf("owner's read was evicted after another account's guess: %v", resumed)
	}
}

func TestConcurrentPageTokenRejectedWithoutRace(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 2 * time.Second })
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4")
	h.connectCookie()
	watchlist := []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST}
	first, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{Context: h.authContext(), StateKinds: watchlist})
	if err != nil || first.GetFault() != nil || first.GetNextPageToken() == "" {
		t.Fatalf("first page = %v, %v; want a page token", first, err)
	}

	token := first.GetNextPageToken()
	start := make(chan struct{})
	resps := make([]*pluginv1.WatchSyncListRemoteStateResponse, 2)
	var wg sync.WaitGroup
	for i := range resps {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			resps[idx], _ = h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
				Context: h.authContext(), StateKinds: watchlist, PageToken: token,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, faultCount int
	for _, resp := range resps {
		if resp.GetFault() == nil {
			okCount++
		} else {
			faultCount++
			if len(resp.GetItems()) != 0 {
				t.Errorf("rejected concurrent request returned items: %v", resp)
			}
		}
	}
	if okCount != 1 || faultCount != 1 {
		t.Fatalf("ok=%d fault=%d, want 1 succeeded and 1 rejected", okCount, faultCount)
	}
}

func TestApplyEventsAddAndRemove(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("bB2")
	h.connectCookie()

	resp := h.apply(
		movieEvent("add-1", opAdd, "tmdb:5550001", map[string]string{"tmdb": "5550001", "imdb": "tt5550001"}),
		movieEvent("add-2", opAdd, "imdb:tt5550003", map[string]string{"imdb": "tt5550003"}),
		movieEvent("rm-1", opRemove, "letterboxd:bB2", map[string]string{"tmdb": "5550002"}),
	)
	if resp.GetFault() != nil {
		t.Fatal(resp.GetFault())
	}
	for _, r := range resp.GetResults() {
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
			t.Errorf("%s: %v", r.GetEventId(), r)
		}
	}
	if got := strings.Join(h.site.Watchlist(), ","); got != "cC3,aA1" {
		t.Fatalf("watchlist = %s, want cC3,aA1", got)
	}
	// The read after the writes agrees with Silo.
	items, _, fault := h.listAll()
	if fault != nil || strings.Join(keys(items), ",") != "letterboxd:cC3,letterboxd:aA1" {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
}

// Adding, removing and adding again leaves the film on the watchlist, and
// removing a film that is not there is harmless.
func TestApplyEventsSequences(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	ids := map[string]string{"tmdb": "5550004"}
	resp := h.apply(
		movieEvent("1", opAdd, "", ids),
		movieEvent("2", opRemove, "", ids),
		movieEvent("3", opAdd, "", ids),
		movieEvent("4", opRemove, "", map[string]string{"tmdb": "5550007"}),
	)
	for _, r := range resp.GetResults() {
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
			t.Errorf("%s: %v", r.GetEventId(), r)
		}
	}
	if got := strings.Join(h.site.Watchlist(), ","); got != "dD4" {
		t.Fatalf("watchlist = %s, want dD4", got)
	}
	if lookups := h.site.CountRequests("GET /tmdb/5550004/"); lookups != 1 {
		t.Fatalf("TMDB lookups = %d, want 1 (cached after the first)", lookups)
	}
}

func TestApplyEventsRejections(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	series := movieEvent("series", opAdd, "", map[string]string{"tmdb": "5550005"})
	series.Media.MediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES
	resp := h.apply(
		movieEvent("unknown", opAdd, "", map[string]string{"tmdb": "9999999"}),
		movieEvent("no-ids", opAdd, "", nil),
		movieEvent("tv-on-letterboxd", opAdd, "", map[string]string{"imdb": "tt5550005"}),
		series,
		movieEvent("favorite", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_FAVORITE, "", map[string]string{"tmdb": "5550001"}),
	)
	if resp.GetFault() != nil || len(resp.GetResults()) != 5 {
		t.Fatalf("resp = %v", resp)
	}
	for _, r := range resp.GetResults() {
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
			t.Errorf("%s: %v, want REJECTED", r.GetEventId(), r)
		}
	}
	if len(h.site.Watchlist()) != 0 || h.site.CountRequests("PATCH") != 0 {
		t.Fatal("a rejected event reached Letterboxd")
	}
}

func TestApplyEventsRateLimitPausesTheRest(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	h.site.RateLimit("/api/v0/me/watchlist/aA1", true)
	resp := h.apply(
		movieEvent("1", opAdd, "letterboxd:aA1", nil),
		movieEvent("2", opAdd, "letterboxd:bB2", nil),
	)
	for _, r := range resp.GetResults() {
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY ||
			r.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED ||
			r.GetFault().GetRetryAfter().AsDuration() != 2*time.Minute {
			t.Errorf("%s: %v", r.GetEventId(), r)
		}
	}
	if n := h.site.CountRequests("PATCH"); n != 1 {
		t.Fatalf("PATCH requests = %d, want 1 (the rest wait for the retry)", n)
	}
}

func TestRefreshAndGetAccount(t *testing.T) {
	h := newHarness(t)
	h.connectCookie()
	account, err := h.p.GetAccount(context.Background(), &pluginv1.WatchSyncGetAccountRequest{Context: h.authContext()})
	if err != nil || account.GetAccount().GetUsername() != h.site.Username() {
		t.Fatalf("account = %v, %v", account, err)
	}
	empty := &pluginv1.WatchSyncAuthenticatedContext{}
	if resp, _ := h.p.RefreshCredentials(context.Background(), &pluginv1.WatchSyncRefreshCredentialsRequest{Context: empty}); resp.GetFault() == nil {
		t.Fatal("refresh without stored account must fault")
	}
}

func TestFilmCacheExpiry(t *testing.T) {
	clock := newManualClock(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now })
	h.site.SetWatchlist("aA1", "eE5")
	h.connectCookie()

	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	if n := h.site.CountRequests("GET /film/"); n != 2 {
		t.Fatalf("initial film fetches = %d, want 2", n)
	}

	// After 40 days (> 30d negative TTL, < 180d positive TTL), only the TV
	// entry is rechecked; the movie stays cached.
	clock.Add(40 * 24 * time.Hour)
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	if got := h.site.CountRequests("GET /film/the-quiet-harbor/"); got != 1 {
		t.Errorf("movie fetches after 40d = %d, want 1 (still fresh)", got)
	}
	if got := h.site.CountRequests("GET /film/the-mini-series/"); got != 2 {
		t.Errorf("TV fetches after 40d = %d, want 2 (rechecked after negative TTL)", got)
	}

	// After 190 days total (> 180d positive TTL), the movie is refreshed too.
	clock.Add(150 * 24 * time.Hour)
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	if got := h.site.CountRequests("GET /film/the-quiet-harbor/"); got != 2 {
		t.Errorf("movie fetches after 190d = %d, want 2 (refreshed after positive TTL)", got)
	}
}

func TestListWatchlistUsesStaleCacheWhenFilmPageGone(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	h := newHarness(t, func(o *provider.Options) { o.Now = func() time.Time { return now } })
	h.site.SetWatchlist("aA1", "bB2")
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	now = now.Add(200 * 24 * time.Hour) // past the cache lifetime
	h.site.RemoveFilmPage("the-quiet-harbor")
	items, _, fault := h.listAll()
	if fault != nil || strings.Join(keys(items), ",") != "letterboxd:aA1,letterboxd:bB2" {
		t.Fatalf("items %v fault %v; a film whose page is gone must keep its old ids", keys(items), fault)
	}
}

// The lookups of a first sync expire together. They are made again a few per
// read, with the saved IDs meanwhile, instead of all at once.
func TestExpiredLookupsAreSpreadOut(t *testing.T) {
	clock := newManualClock(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now })
	h.site.SetPageSize(100)
	h.site.SetWatchlist(manyFilms(h, 50)...)
	h.connectCookie()
	read := func(want int) {
		t.Helper()
		before := h.site.CountRequests("GET /film/")
		items, _, fault := h.listAll()
		if fault != nil || len(items) != 50 {
			t.Fatalf("%d items, fault %v", len(items), fault)
		}
		if got := h.site.CountRequests("GET /film/") - before; got != want {
			t.Fatalf("looked up %d films, want %d", got, want)
		}
	}
	read(50)
	clock.Add(181 * 24 * time.Hour)
	for _, want := range []int{20, 20, 10, 0} {
		read(want)
	}
}

// failingStore fails reads until healed, like a host that has not bound the
// runtime broker yet.
type failingStore struct {
	*memStore
	failing bool
}

func (f *failingStore) Read(ctx context.Context, key string) ([]byte, bool, error) {
	if f.failing {
		return nil, false, fmt.Errorf("runtime host is not bound yet")
	}
	return f.memStore.Read(ctx, key)
}

// Lookups made while the stored cache could not be read must not overwrite
// the stored entries; they are merged once the store answers, with newer
// lookups winning over older stored copies.
func TestFilmCacheFlushWaitsForLoad(t *testing.T) {
	clock := newManualClock(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
	store := &failingStore{memStore: newMemStore()}
	h := newHarness(t, func(o *provider.Options) { o.Store = store; o.Now = clock.Now })
	// 65 films across 64 shards guarantees shard sharing without reaching
	// into the shard hash function.
	lids := manyFilms(h, 65)
	h.site.SetWatchlist(lids...)
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}

	// Store goes unreachable; a restarted provider looks up a new film (aA1)
	// and a newer version of m0 (updated TMDB id). Neither may clobber the
	// stored shards while the store is unreadable.
	store.failing = true
	clock.Add(time.Hour)
	h.site.AddFilms(fakesite.Film{
		LID: "m0", Slug: "film-number-0", Title: "Film 0", Year: 2000,
		TMDBID: "9990000", TMDBType: "movie",
	})
	h.site.SetWatchlist("aA1", "m0")
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: store, Now: clock.Now})
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}

	// Once the store heals, a lookup merges stored shards with the in-memory
	// lookups and flushes them.
	store.failing = false
	h.site.SetWatchlist("bB2")
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}

	// A freshly restarted provider sees every original film, the added film,
	// and the newer TMDB id for m0 without fetching a single film page.
	all := append([]string{"aA1"}, lids...)
	h.site.SetWatchlist(all...)
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: store, Now: clock.Now})
	before := h.site.CountRequests("GET /film/")
	items, _, fault := h.listAll()
	if fault != nil || len(items) != len(all) {
		t.Fatalf("after restart: %d items, fault %v; want %d", len(items), fault, len(all))
	}
	if fetched := h.site.CountRequests("GET /film/") - before; fetched != 0 {
		t.Fatalf("restarted provider fetched %d film pages, want 0 (stored entries must survive)", fetched)
	}
	for _, item := range items {
		if item.GetProviderItemKey() == "letterboxd:m0" {
			if got := item.GetMedia().GetExternalIds()["tmdb"]; got != "9990000" {
				t.Fatalf("m0 TMDB id = %q, want 9990000 (stored copy overwrote newer lookup)", got)
			}
		}
	}
}

// Rejected calls and expired page tokens do not trigger 64 cold-start shard
// reads from host state.
func TestFilmCacheLazyLoadsOnlyWhenNeeded(t *testing.T) {
	h := newHarness(t)
	h.site.SetWatchlist("aA1")
	h.connectCookie()

	// Expired page token rejects before touching the film cache.
	resp, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
		PageToken:  "dead:1",
	})
	if err != nil || resp.GetFault() == nil {
		t.Fatalf("expired token = %v, %v", resp, err)
	}
	// Rejected series event and disabled MARK_WATCHED never resolve a film.
	series := movieEvent("series", opAdd, "", map[string]string{"tmdb": "5550005"})
	series.Media.MediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES
	h.apply(series, playEvent("off", map[string]string{"tmdb": "5550001"}, time.Now()))
	if h.store.reads != 0 {
		t.Fatalf("store reads = %d before any film lookup, want 0", h.store.reads)
	}

	// A real watchlist read loads the film cache lazily.
	if items, _, fault := h.listAll(); fault != nil || len(items) != 1 {
		t.Fatalf("items = %v, fault = %v", keys(items), fault)
	}
	if h.store.reads == 0 {
		t.Fatal("film cache never loaded on first real lookup")
	}
}

func TestTraversalLifetimeAndTokens(t *testing.T) {
	clock := &stepClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC), step: time.Second}
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now; o.PageBudget = 2 * time.Second })
	h.site.SetWatchlist("aA1", "bB2", "cC3", "dD4", "gG7")
	h.connectCookie()
	watchlist := []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST}

	page := func(token string) *pluginv1.WatchSyncListRemoteStateResponse {
		t.Helper()
		resp, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
			Context: h.authContext(), StateKinds: watchlist, PageToken: token,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	first := page("")
	if first.GetFault() != nil || first.GetNextPageToken() == "" {
		t.Fatalf("first page = %v; want a page token", first)
	}
	token := first.GetNextPageToken()

	// Stay alive across 60 minutes of active paging (20 minutes per step).
	for i := 0; i < 3; i++ {
		clock.mu.Lock()
		clock.t = clock.t.Add(20 * time.Minute)
		clock.mu.Unlock()
		resp := page(token)
		if resp.GetFault() != nil || resp.GetNextPageToken() == "" {
			t.Fatalf("step %d after %d minutes = %v; want active traversal to continue", i+1, 20*(i+1), resp)
		}
		// A replayed token from the previous step is rejected.
		if replay := page(token); replay.GetFault() == nil || len(replay.GetItems()) != 0 {
			t.Fatalf("replayed token was accepted: %v", replay)
		}
		token = resp.GetNextPageToken()
	}

	// An idle traversal expires after 30 minutes.
	clock.mu.Lock()
	clock.t = clock.t.Add(31 * time.Minute)
	clock.mu.Unlock()
	if expired := page(token); expired.GetFault() == nil || len(expired.GetItems()) != 0 {
		t.Fatalf("expired traversal was accepted: %v", expired)
	}
}

// Entries left out of the snapshot, and films served from older data, are
// named in page warnings that Silo shows with the sync run.
func TestListWatchlistReportsSkippedEntries(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	h := newHarness(t, func(o *provider.Options) { o.Now = func() time.Time { return now } })
	h.site.SetWatchlist("aA1", "eE5", "fF6")
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	now = now.Add(200 * 24 * time.Hour)
	h.site.RemoveFilmPage("the-quiet-harbor")
	resp, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    h.authContext(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	})
	if err != nil || resp.GetFault() != nil || resp.GetNextPageToken() != "" {
		t.Fatalf("resp = %v, %v", resp, err)
	}
	got := strings.Join(resp.GetWarnings(), "\n")
	for _, want := range []string{
		"Skipped 1 Letterboxd watchlist entry listed as TV, not a movie: The Mini Series (2016)",
		"Skipped 1 film that has no TMDB or IMDb link on Letterboxd: Unlinked Short (2023)",
		"Used saved IDs for 1 film whose Letterboxd page was not found: The Quiet Harbor (2019)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings missing %q:\n%s", want, got)
		}
	}
	if keys := keys(resp.GetItems()); strings.Join(keys, ",") != "letterboxd:aA1" {
		t.Fatalf("items = %v", keys)
	}
}

// Warnings stay under the host's 300-byte limit even when dozens of films or
// a single oversized title are skipped.
func TestWarningsStayUnderHostLimit(t *testing.T) {
	h := newHarness(t)
	var lids []string
	for i := range 40 {
		lid := fmt.Sprintf("u%02d", i)
		h.site.AddFilms(fakesite.Film{
			LID: lid, Slug: fmt.Sprintf("unlinked-%d", i),
			Title: fmt.Sprintf("A Fairly Long Film Title Number %d", i), Year: 2001,
		})
		lids = append(lids, lid)
	}
	h.site.SetWatchlist(lids...)
	h.connectCookie()
	_, _, warnings, fault := h.listKind(pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST)
	if fault != nil || len(warnings) != 1 {
		t.Fatalf("warnings=%v fault=%v", warnings, fault)
	}
	if len(warnings[0]) > 300 || !strings.Contains(warnings[0], "more") {
		t.Fatalf("%d bytes: %s", len(warnings[0]), warnings[0])
	}

	h.site.AddFilms(fakesite.Film{LID: "long1", Slug: "oversized-title", Title: strings.Repeat("x", 400), Year: 2020})
	h.site.SetWatchlist("long1")
	_, _, warnings, fault = h.listKind(pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST)
	if fault != nil || len(warnings) != 1 || len(warnings[0]) > 300 || !strings.Contains(warnings[0], "1 not listed") {
		t.Fatalf("oversized warning = %v, fault = %v", warnings, fault)
	}
}

func TestStoredInvalidUsernameIsRejected(t *testing.T) {
	h := newHarness(t)
	badCreds := &pluginv1.WatchSyncCredentials{
		AccessToken:      "cookie-value",
		RefreshToken:     "cookie-value",
		SecretAttributes: map[string]string{"username": "../settings"},
	}
	resp, err := h.p.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    &pluginv1.WatchSyncAuthenticatedContext{Credentials: badCreds},
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	})
	if err != nil || resp.GetFault() == nil || resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("resp = %v, err = %v; want INVALID_CREDENTIAL fault", resp, err)
	}
	if n := len(h.site.Requests()); n != 0 {
		t.Fatalf("invalid stored username sent %d requests, want 0", n)
	}
}
