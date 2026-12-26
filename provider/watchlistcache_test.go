package provider_test

import (
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/provider"
)

func (h *harness) watchlistPagesRead() int {
	return h.site.CountRequests("GET /samplemember/watchlist/")
}

// A watchlist read stops at the first page that, with the last full read,
// accounts for every film: after one page when nothing changed, films were
// added, or Silo removed some; at the page a film was removed from otherwise.
// Once a day, or when a film was added again, every page is read. The result
// is always the whole list in Letterboxd's order.
func TestWatchlistReadsOnlyChangedPages(t *testing.T) {
	clock := newManualClock(time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC))
	h := newHarness(t, func(o *provider.Options) { o.Now = clock.Now })
	h.site.SetPageSize(2)
	h.site.AddFilms(fakesite.Film{LID: "hH8", Slug: "slow-tide", Title: "Slow Tide", Year: 2020, TMDBID: "5550008", TMDBType: "movie"})
	h.connectCookie()

	read := func(wantPages int, lids ...string) {
		t.Helper()
		before := h.watchlistPagesRead()
		items, _, fault := h.listAll()
		if fault != nil {
			t.Fatal(fault)
		}
		want := "letterboxd:" + strings.Join(lids, ",letterboxd:")
		if got := strings.Join(keys(items), ","); got != want {
			t.Fatalf("items = %s, want %s", got, want)
		}
		if n := h.watchlistPagesRead() - before; n != wantPages {
			t.Fatalf("read %d watchlist pages, want %d", n, wantPages)
		}
	}
	change := func(wantPages int, lids ...string) {
		t.Helper()
		h.site.SetWatchlist(lids...)
		read(wantPages, lids...)
		read(1, lids...)
	}
	change(3, "aA1", "bB2", "cC3", "dD4", "gG7")
	change(1, "hH8", "aA1", "bB2", "cC3", "dD4", "gG7") // added
	change(2, "hH8", "aA1", "cC3", "dD4", "gG7")        // removed from the second page
	change(3, "cC3", "hH8", "aA1", "dD4", "gG7")        // added again
	change(2, "cC3", "hH8", "aA1", "dD4")               // removed from the last page
	h.apply(movieEvent("e1", opRemove, "letterboxd:aA1", nil))
	read(1, "cC3", "hH8", "dD4")

	h.apply(movieEvent("e2", opAdd, "letterboxd:gG7", nil))
	read(1, "gG7", "cC3", "hH8", "dD4")

	clock.Add(24 * time.Hour)
	read(2, "gG7", "cC3", "hH8", "dD4")
}

// A count that changes between pages means the list is changing under the
// read, so the snapshot must not fill in the rest.
func TestWatchlistChangedMidReadIsNotCompleted(t *testing.T) {
	// No budget, so each call reads one page and the list can change between.
	h := newHarness(t, func(o *provider.Options) { o.PageBudget = time.Nanosecond })
	h.site.SetPageSize(2)
	m := manyFilms(h, 8)
	h.site.SetWatchlist(m...)
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	call := func(token string) *pluginv1.WatchSyncListRemoteStateResponse {
		resp, err := h.p.ListRemoteState(t.Context(), &pluginv1.WatchSyncListRemoteStateRequest{
			Context: h.authContext(), PageToken: token,
			StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// The last film went before the read, and the second goes after its page
	// was read: the third is then on no page, yet the first two pages and the
	// snapshot still add up to the count on the first.
	h.site.SetWatchlist(m[:7]...)
	resp := call("")
	h.site.SetWatchlist(m[0], m[2], m[3], m[4], m[5], m[6])
	for resp.GetFault() == nil {
		if resp.GetNextPageToken() == "" {
			t.Fatal("a list that changed mid-read was accepted")
		}
		resp = call(resp.GetNextPageToken())
	}
}

// The last full read survives a restart through instance state, and a store
// that cannot be read or written only means every read loads every page.
func TestWatchlistSnapshotStore(t *testing.T) {
	h := newHarness(t)
	h.site.SetPageSize(2)
	h.site.SetWatchlist("aA1", "bB2", "cC3")
	h.connectCookie()
	h.listAll()
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store})
	before := h.watchlistPagesRead()
	h.listAll()
	if n := h.watchlistPagesRead() - before; n != 1 {
		t.Fatalf("after a restart read %d pages, want 1", n)
	}

	broken := newHarness(t, func(o *provider.Options) { o.Store = &failingStore{memStore: newMemStore(), failing: true} })
	broken.site.SetPageSize(2)
	broken.site.SetWatchlist("aA1", "bB2", "cC3")
	broken.connectCookie()
	for range 2 {
		before := broken.watchlistPagesRead()
		if items, _, fault := broken.listAll(); fault != nil || len(items) != 3 {
			t.Fatalf("items %v fault %v", keys(items), fault)
		}
		if n := broken.watchlistPagesRead() - before; n != 2 {
			t.Fatalf("with an unreadable store read %d pages, want 2", n)
		}
	}
}

// A watchlist too large for one instance-state value is stored compressed, so
// the next process still reads one page instead of the whole list every hour.
func TestLargeWatchlistSnapshotFitsTheStore(t *testing.T) {
	h := newHarness(t)
	h.site.SetPageSize(1000)
	lids := manyFilms(h, 3500)
	h.site.SetWatchlist(lids...)
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store})
	before := h.watchlistPagesRead()
	items, _, fault := h.listAll()
	if fault != nil || len(items) != len(lids) {
		t.Fatalf("%d items, fault %v", len(items), fault)
	}
	if n := h.watchlistPagesRead() - before; n != 1 {
		t.Fatalf("read %d pages, want 1", n)
	}
}
