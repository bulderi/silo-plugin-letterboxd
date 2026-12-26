package provider_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/provider"
)

const (
	kindWatched   = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED
	opMarkWatched = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED

	diaryGrace       = 24 * time.Hour
	diaryEntryWindow = 7 * 24 * time.Hour
	maxLoggedEntries = 200
)

// stockholm is a fixed UTC+1 zone, so tests do not depend on the machine's.
var stockholm = time.FixedZone("UTC+1", 60*60)

// diaryNow is when the tests' diary export starts.
var diaryNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

// newDiaryHarness is a harness whose connection has diary logging on.
func newDiaryHarness(t *testing.T, opts ...func(*provider.Options)) *harness {
	t.Helper()
	h := newHarness(t, append([]func(*provider.Options){func(o *provider.Options) {
		o.Location = stockholm
		o.Now = func() time.Time { return diaryNow }
	}}, opts...)...)
	h.settings = map[string]string{provider.SettingLogPlays: "true"}
	return h
}

func playEvent(id string, ids map[string]string, at time.Time) *pluginv1.WatchSyncEvent {
	event := movieEvent(id, opMarkWatched, "", ids)
	event.WatchHistoryId = id
	event.Completed = true
	event.OccurredAt = timestamppb.New(at)
	return event
}

func statuses(resp *pluginv1.WatchSyncApplyEventsResponse) map[string]pluginv1.WatchSyncApplyStatus {
	out := map[string]pluginv1.WatchSyncApplyStatus{}
	for _, r := range resp.GetResults() {
		out[r.GetEventId()] = r.GetStatus()
	}
	return out
}

// A diary read gives one row per film with its entry count and newest date,
// at the start of that day in the plugin's time zone. It is history, not a
// snapshot, and leaves out TV titles and unlinked films with warnings.
func TestListDiary(t *testing.T) {
	h := newDiaryHarness(t)
	h.site.SetPageSize(2)
	h.site.SetDiary(
		fakesite.DiaryEntry{LID: "aA1", Date: "2026-11-15"},
		fakesite.DiaryEntry{LID: "bB2", Date: "2026-11-10"},
		fakesite.DiaryEntry{LID: "eE5", Date: "2026-11-09"},
		fakesite.DiaryEntry{LID: "aA1", Date: "2025-02-01"},
		fakesite.DiaryEntry{LID: "fF6", Date: "2024-06-30"},
	)
	h.connectCookie()

	items, _, warnings, fault := h.listKind(kindWatched)
	if fault != nil {
		t.Fatal(fault)
	}
	type row struct {
		plays int32
		last  time.Time
	}
	got := map[string]row{}
	for _, item := range items {
		if item.GetWatched() == nil || item.GetRating() != nil || item.GetWatchlist() != nil {
			t.Errorf("%s: want a watched state only, got %v", item.GetProviderItemKey(), item)
		}
		got[item.GetProviderItemKey()] = row{item.GetWatched().GetPlayCount(), item.GetWatched().GetLastWatchedAt().AsTime()}
	}
	want := map[string]row{
		"letterboxd:aA1": {2, time.Date(2026, 11, 15, 0, 0, 0, 0, stockholm)},
		"letterboxd:bB2": {1, time.Date(2026, 11, 10, 0, 0, 0, 0, stockholm)},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for key, w := range want {
		if got[key].plays != w.plays || !got[key].last.Equal(w.last) {
			t.Errorf("%s = %+v, want %+v", key, got[key], w)
		}
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "Skipped the diary entries of 1 Letterboxd film listed as TV") ||
		!strings.Contains(joined, "Skipped 1 film that has no TMDB or IMDb link") {
		t.Errorf("warnings = %q", warnings)
	}
}

func TestListEmptyDiary(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	items, _, _, fault := h.listKind(kindWatched)
	if fault != nil || len(items) != 0 {
		t.Fatalf("items %v fault %v; want no rows", items, fault)
	}
}

// A diary read is not a snapshot, so a film whose page is gone is skipped
// with a warning instead of failing every later sync.
func TestListDiarySkipsAFilmWhosePageIsGone(t *testing.T) {
	h := newDiaryHarness(t)
	h.site.SetDiary(
		fakesite.DiaryEntry{LID: "aA1", Date: "2026-11-15"},
		fakesite.DiaryEntry{LID: "cC3", Date: "2026-11-14"},
	)
	h.site.RemoveFilmPage("a-long-winter")
	h.connectCookie()
	items, _, warnings, fault := h.listKind(kindWatched)
	if fault != nil || strings.Join(keys(items), ",") != "letterboxd:aA1" {
		t.Fatalf("items %v fault %v", keys(items), fault)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "A Long Winter (1998)") {
		t.Errorf("warnings = %q, want the skipped film named", warnings)
	}
}

// Plays from more than a day before the account's diary export started are
// not logged. Later plays are, once, dated in the plugin's time zone. That
// includes the play whose event started the export, which finished before it
// reached the plugin.
func TestLogPlaysOnlyFromTheStart(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	ids := map[string]string{"tmdb": "5550001"}
	late := time.Date(2026, 11, 16, 23, 30, 0, 0, time.UTC) // 00:30 on 17 November in UTC+1

	resp := h.apply(
		playEvent("old", ids, time.Date(2025, 3, 1, 20, 0, 0, 0, time.UTC)),
		playEvent("day-before", map[string]string{"tmdb": "5550002"}, diaryNow.Add(-diaryGrace-time.Second)),
		playEvent("triggering", map[string]string{"tmdb": "5550003"}, diaryNow.Add(-3*time.Second)),
		playEvent("new", ids, late),
	)
	if resp.GetFault() != nil {
		t.Fatal(resp.GetFault())
	}
	got := statuses(resp)
	if got["old"] != statusNoChange || got["day-before"] != statusNoChange ||
		got["triggering"] != statusApplied || got["new"] != statusApplied {
		t.Fatalf("statuses = %v", got)
	}
	diary := h.site.Diary()
	if len(diary) != 2 || diary[0].LID != "aA1" || diary[0].Date != "2026-11-17" ||
		diary[1].LID != "cC3" || diary[1].Date != "2026-11-16" {
		t.Fatalf("diary = %+v, want aA1 on 2026-11-17 and cC3 on 2026-11-16", diary)
	}

	// The same play again, or another play of the film that day, adds nothing.
	resp = h.apply(playEvent("new", ids, late), playEvent("same-day", ids, late.Add(time.Hour)))
	for id, status := range statuses(resp) {
		if status != statusNoChange {
			t.Errorf("%s: %v, want NO_CHANGE", id, status)
		}
	}
	if n := h.site.Logs(); n != 2 {
		t.Fatalf("diary entries added = %d, want 2", n)
	}

	// Reading the entry back gives a time no later than the play, so Silo
	// does not import it as a second, newer play.
	items, _, _, fault := h.listKind(kindWatched)
	if fault != nil || len(items) != 2 {
		t.Fatalf("items %v fault %v", items, fault)
	}
	for _, item := range items {
		if item.GetProviderItemKey() != "letterboxd:aA1" {
			continue
		}
		if back := item.GetWatched().GetLastWatchedAt().AsTime(); back.After(late) {
			t.Fatalf("read back %v, later than the play at %v", back, late)
		}
	}
}

// The start is kept per account in the plugin's instance state, so a restart
// or a new cookie does not move it.
func TestDiaryStartSurvivesRestartAndIsPerAccount(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	h.apply(playEvent("first", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour)))

	later := diaryNow.Add(48 * time.Hour)
	restarted := provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store, Location: stockholm, Now: func() time.Time { return later }})
	h.p = restarted
	h.connectCookie() // a new cookie for the same account
	resp := h.apply(playEvent("between", map[string]string{"tmdb": "5550002"}, diaryNow.Add(24*time.Hour)))
	if got := statuses(resp)["between"]; got != statusApplied {
		t.Fatalf("a play after the first start = %v, want APPLIED (the start must not move)", got)
	}

	// A second account gets its own first-use start at later (+48h), so a play
	// more than diaryGrace before later is skipped even though it is after the
	// first account's start.
	otherCtx := &pluginv1.WatchSyncAuthenticatedContext{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken:      "other-cookie",
			SecretAttributes: map[string]string{"username": "someoneelse"},
		},
		ConnectionSettings: map[string]string{provider.SettingLogPlays: "true"},
	}
	otherResp, err := restarted.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{
		Context: otherCtx,
		Events:  []*pluginv1.WatchSyncEvent{playEvent("other-old", map[string]string{"tmdb": "5550003"}, later.Add(-diaryGrace-time.Second))},
	})
	if err != nil || otherResp.GetFault() != nil || statuses(otherResp)["other-old"] != statusNoChange {
		t.Fatalf("another account's old play = %v (%v), want NO_CHANGE from its own later start", otherResp, err)
	}
}

// An unreadable start is retried, never replaced, so a store outage cannot
// drop plays.
func TestDiaryStartUnreadableRetries(t *testing.T) {
	h := newDiaryHarness(t, func(o *provider.Options) { o.Store = &failingStore{memStore: newMemStore(), failing: true} })
	h.connectCookie()
	resp := h.apply(playEvent("play", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour)))
	r := resp.GetResults()[0]
	if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("result = %v, want RETRY", r)
	}
	if n := h.site.Logs(); n != 0 {
		t.Fatalf("logged %d entries without a start", n)
	}
}

func TestLogPlayRejections(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	after := diaryNow.Add(time.Hour)
	series := playEvent("series", map[string]string{"tmdb": "5550005"}, after)
	series.Media.MediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES
	untimed := playEvent("untimed", map[string]string{"tmdb": "5550001"}, after)
	untimed.OccurredAt = nil
	resp := h.apply(
		playEvent("unknown", map[string]string{"tmdb": "9999999"}, after),
		playEvent("tv", map[string]string{"imdb": "tt5550005"}, after),
		series,
		untimed,
	)
	for id, status := range statuses(resp) {
		if status != statusRejected {
			t.Errorf("%s: %v, want REJECTED", id, status)
		}
	}
	if n := h.site.Logs(); n != 0 {
		t.Fatalf("logged %d entries", n)
	}
}

func TestLogPlayWithDeadCookie(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	h.site.ExpireSessions()
	resp := h.apply(playEvent("play", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour)))
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("resp = %v, want INVALID_CREDENTIAL", resp)
	}
	if n := h.site.Logs(); n != 0 {
		t.Fatalf("logged %d entries", n)
	}
}

// The start is read from the host store once per process, not once per play.
func TestDiaryStartIsReadOnce(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	ids := map[string]string{"tmdb": "5550001"}
	h.apply(playEvent("first", ids, diaryNow.Add(time.Hour)))
	h.apply(
		playEvent("second", map[string]string{"tmdb": "5550002"}, diaryNow.Add(2*time.Hour)),
		playEvent("third", map[string]string{"tmdb": "5550003"}, diaryNow.Add(3*time.Hour)),
	)
	if n := h.store.keyReads["accounts"]; n != 1 {
		t.Fatalf("the start was read %d times for three plays, want 1", n)
	}
	if _, ok := h.store.values["accounts"]; !ok {
		t.Fatal("the start was not stored")
	}
}

// Diary logging is off unless the connection turns it on, because Silo turns
// watched export on for every connection. Plays while it is off are not
// logged later, and turning it on does not log the history before it.
func TestDiaryLoggingIsOffUnlessTurnedOn(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	ids := map[string]string{"tmdb": "5550001"}
	for name, settings := range map[string]map[string]string{
		"host without settings": nil,
		"default":               {provider.SettingLogPlays: "false"},
	} {
		h.settings = settings
		resp := h.apply(playEvent(name, ids, diaryNow.Add(time.Hour)))
		if got := statuses(resp)[name]; got != statusNoChange {
			t.Errorf("%s: %v, want NO_CHANGE", name, got)
		}
	}
	if n := h.site.Logs(); n != 0 || h.site.CountRequests("GET /samplemember/diary/") != 0 {
		t.Fatalf("logged %d entries or read the diary with logging off", n)
	}
	if _, ok := h.store.values["accounts"]; ok {
		t.Fatal("the start was recorded while logging was off")
	}

	h.settings = map[string]string{provider.SettingLogPlays: "true"}
	resp := h.apply(
		playEvent("old", map[string]string{"tmdb": "5550002"}, diaryNow.Add(-30*24*time.Hour)),
		playEvent("new", map[string]string{"tmdb": "5550003"}, diaryNow.Add(2*time.Hour)),
	)
	if got := statuses(resp); got["old"] != statusNoChange || got["new"] != statusApplied {
		t.Fatalf("statuses after turning logging on = %v", got)
	}
}

func entryOn(diary []fakesite.DiaryEntry, lid, date string) (fakesite.DiaryEntry, bool) {
	for _, e := range diary {
		if e.LID == lid && e.Date == date {
			return e, true
		}
	}
	return fakesite.DiaryEntry{}, false
}

// A play is logged as a rewatch exactly when the diary already has an entry
// for the film on or before its date, as the site's own Log form decides.
func TestLogPlayMarksRewatches(t *testing.T) {
	h := newDiaryHarness(t)
	h.site.SetDiary(
		fakesite.DiaryEntry{LID: "bB2", Date: "2024-05-01"},
		fakesite.DiaryEntry{LID: "cC3", Date: "2026-12-24"}, // logged ahead, after the play
	)
	h.connectCookie()
	at := diaryNow.Add(time.Hour) // 2026-11-16 in UTC+1
	resp := h.apply(
		playEvent("first", map[string]string{"tmdb": "5550001"}, at),
		playEvent("seen-before", map[string]string{"tmdb": "5550002"}, at),
		playEvent("seen-later", map[string]string{"tmdb": "5550003"}, at),
	)
	for id, status := range statuses(resp) {
		if status != statusApplied {
			t.Fatalf("%s: %v", id, status)
		}
	}
	diary := h.site.Diary()
	for lid, want := range map[string]bool{"aA1": false, "bB2": true, "cC3": false} {
		entry, ok := entryOn(diary, lid, "2026-11-16")
		if !ok || entry.Rewatch != want {
			t.Errorf("%s: entry %+v (found %v), want rewatch %v", lid, entry, ok, want)
		}
	}

	// A second Silo play of a film first logged by the plugin is a rewatch.
	resp = h.apply(playEvent("again", map[string]string{"tmdb": "5550001"}, at.Add(48*time.Hour)))
	if got := statuses(resp)["again"]; got != statusApplied {
		t.Fatalf("again: %v", got)
	}
	if entry, ok := entryOn(h.site.Diary(), "aA1", "2026-11-18"); !ok || !entry.Rewatch {
		t.Fatalf("second play: %+v (found %v), want a rewatch", entry, ok)
	}
}

// An answer the plugin cannot read logs the play without the flag rather
// than holding the diary back; a rate limit retries the play unlogged.
func TestRewatchCheckFailures(t *testing.T) {
	h := newDiaryHarness(t)
	h.site.SetDiary(fakesite.DiaryEntry{LID: "bB2", Date: "2024-05-01"})
	h.connectCookie()
	at := diaryNow.Add(time.Hour)

	h.site.RateLimit("/s/check-viewingable-relation", true)
	resp := h.apply(playEvent("limited", map[string]string{"tmdb": "5550002"}, at))
	if r := resp.GetResults()[0]; r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY ||
		r.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
		t.Fatalf("rate limited check: %v", r)
	}
	if n := h.site.Logs(); n != 0 {
		t.Fatalf("logged %d entries while the check was rate limited", n)
	}

	h.site.RateLimit("/s/check-viewingable-relation", false)
	h.site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/s/check-viewingable-relation" {
			w.Header().Set("content-type", "text/html; charset=UTF-8")
			_, _ = io.WriteString(w, "<html>maintenance</html>")
			return true
		}
		return false
	})
	resp = h.apply(playEvent("broken", map[string]string{"tmdb": "5550002"}, at))
	if got := statuses(resp)["broken"]; got != statusApplied {
		t.Fatalf("broken check: %v, want APPLIED", got)
	}
	if entry, ok := entryOn(h.site.Diary(), "bB2", "2026-11-16"); !ok || entry.Rewatch {
		t.Fatalf("entry %+v (found %v), want logged without the flag", entry, ok)
	}

	// A refused check does not fail the connection: the write decides.
	h.site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/s/check-viewingable-relation" {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	resp = h.apply(playEvent("refused", map[string]string{"tmdb": "5550002"}, at.Add(48*time.Hour)))
	if resp.GetFault() != nil || statuses(resp)["refused"] != statusApplied {
		t.Fatalf("refused check: %v", resp)
	}
	if entry, ok := entryOn(h.site.Diary(), "bB2", "2026-11-18"); !ok || entry.Rewatch {
		t.Fatalf("entry %+v (found %v), want logged without the flag", entry, ok)
	}
}

// A film cached by an older plugin version has no UID; its page is read once
// for it, and the UID is persisted so later plays and restarts reuse it.
func TestRewatchCheckFillsAMissingUID(t *testing.T) {
	h := newDiaryHarness(t)
	h.site.SetWatchlist("bB2")
	h.site.SetDiary(fakesite.DiaryEntry{LID: "bB2", Date: "2024-05-01"})
	h.connectCookie()
	if _, _, fault := h.listAll(); fault != nil {
		t.Fatal(fault)
	}
	// Strip the cached UID from persisted shard JSON to simulate a pre-v0.5.0 entry.
	for k, v := range h.store.values {
		if strings.HasPrefix(k, "films/") {
			h.store.values[k] = []byte(strings.ReplaceAll(string(v), `"u":"film:bB2",`, ""))
		}
	}
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store, Location: stockholm, Now: func() time.Time { return diaryNow }})
	before := h.site.CountRequests("GET /film/northern-lights-2021/")
	at := diaryNow.Add(time.Hour)
	h.apply(playEvent("old-cache", map[string]string{"tmdb": "5550002"}, at))
	if entry, ok := entryOn(h.site.Diary(), "bB2", "2026-11-16"); !ok || !entry.Rewatch {
		t.Fatalf("entry %+v (found %v), want a rewatch", entry, ok)
	}
	// Restarting from host state must keep the backfilled UID without re-reading the film page.
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store, Location: stockholm, Now: func() time.Time { return diaryNow }})
	h.apply(playEvent("cached", map[string]string{"tmdb": "5550002"}, at.Add(48*time.Hour)))
	if entry, ok := entryOn(h.site.Diary(), "bB2", "2026-11-18"); !ok || !entry.Rewatch {
		t.Fatalf("second entry %+v (found %v), want a rewatch", entry, ok)
	}
	if n := h.site.CountRequests("GET /film/northern-lights-2021/") - before; n != 1 {
		t.Fatalf("film page read %d times, want once", n)
	}
}

// Entries older than the window are dropped on the next write, and an account
// keeps at most maxLoggedEntries, so the stored state stays small.
func TestLoggedEntriesPruneByAgeAndCap(t *testing.T) {
	clock := newManualClock(diaryNow)
	h := newDiaryHarness(t, func(o *provider.Options) { o.Now = clock.Now })
	lids := manyFilms(h, maxLoggedEntries+6)
	h.connectCookie()

	// Log film 0, then advance past the entry window so later writes prune it.
	resp := h.apply(playEvent("old", map[string]string{"tmdb": "770000"}, clock.Now().Add(time.Hour)))
	if resp.GetFault() != nil || statuses(resp)["old"] != statusApplied {
		t.Fatalf("old play = %v", resp)
	}
	clock.Add(diaryEntryWindow + time.Second)

	events := make([]*pluginv1.WatchSyncEvent, 0, maxLoggedEntries+5)
	for i := 1; i <= maxLoggedEntries+5; i++ {
		events = append(events, playEvent(fmt.Sprintf("p%d", i), map[string]string{"tmdb": fmt.Sprintf("77%04d", i)}, clock.Now()))
	}
	resp = h.apply(events...)
	if resp.GetFault() != nil {
		t.Fatalf("bulk plays fault = %v", resp.GetFault())
	}
	for id, st := range statuses(resp) {
		if st != statusApplied {
			t.Fatalf("%s: %v, want APPLIED", id, st)
		}
	}

	// Rating the expired entry (0) and the oldest capped-out entry (1) leaves
	// their diary entries untouched without fetching them; rating the newest
	// entry updates its diary entry too.
	beforeGets := h.site.CountRequests("GET /api/v0/log-entry/")
	rate(t, h, "rate-old", lids[0], 7)
	rate(t, h, "rate-capped", lids[1], 7)
	if got := h.site.CountRequests("GET /api/v0/log-entry/") - beforeGets; got != 0 {
		t.Fatalf("fetched %d pruned entries, want 0", got)
	}
	for _, idx := range []int{0, 1} {
		for _, e := range h.site.Diary() {
			if e.LID == lids[idx] && e.Rating != 0 {
				t.Fatalf("pruned entry %s was rated: %+v", lids[idx], e)
			}
		}
	}

	newest := lids[maxLoggedEntries+5]
	rate(t, h, "rate-newest", newest, 9)
	entry, ok := entryOn(h.site.Diary(), newest, clock.Now().In(stockholm).Format("2006-01-02"))
	if !ok || entry.Rating != 9 {
		t.Fatalf("newest entry = %+v (found %v), want rating 9", entry, ok)
	}
}

// A 403 on the day's diary check runs the cookie verification probe after the
// batch: a dead cookie fails the connection with INVALID_CREDENTIAL, while a
// live cookie retries the play as TEMPORARY instead of PERMISSION_DENIED.
func TestDiaryDayForbiddenVerifiesCookie(t *testing.T) {
	dayPath := "/samplemember/diary/films/for/2026/11/16/"
	forbidDay := func(h *harness) {
		h.site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == dayPath {
				h.site.WriteForbidden(w)
				return true
			}
			return false
		})
	}
	t.Run("dead cookie", func(t *testing.T) {
		h := newDiaryHarness(t)
		h.connectCookie()
		h.site.ExpireSessions()
		forbidDay(h)
		resp := h.apply(playEvent("play", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour)))
		if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
			t.Fatalf("resp = %v, want INVALID_CREDENTIAL", resp)
		}
		if n := h.site.WriteProbes(); n != 1 {
			t.Fatalf("write probes = %d, want 1", n)
		}
	})
	t.Run("live cookie", func(t *testing.T) {
		h := newDiaryHarness(t)
		h.connectCookie()
		forbidDay(h)
		resp := h.apply(playEvent("play", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour)))
		if resp.GetFault() != nil || len(resp.GetResults()) != 1 {
			t.Fatalf("resp = %v, want per-event RETRY without batch fault", resp)
		}
		r := resp.GetResults()[0]
		if r.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY ||
			r.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY {
			t.Fatalf("result = %v, want RETRY/TEMPORARY", r)
		}
		if n := h.site.WriteProbes(); n != 1 {
			t.Fatalf("write probes = %d, want 1", n)
		}
	})
}

// Silo sends a play the member just finished outside the connection's sync, so
// two calls can carry the same play at once, and two profiles can share an
// account. The diary must still get it once: the plugin cannot remove the copy.
func TestConcurrentCallsLogAPlayOnce(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	h.apply(playEvent("warm-up", map[string]string{"tmdb": "5550002"}, diaryNow))
	var wg sync.WaitGroup
	for i := range 8 {
		auth := h.authContext()
		if i%2 == 1 {
			auth.Credentials = &pluginv1.WatchSyncCredentials{
				AccessToken: h.creds.GetAccessToken(), RefreshToken: h.creds.GetRefreshToken(),
				SecretAttributes: map[string]string{"username": "SampleMember"},
			}
		}
		wg.Go(func() {
			resp, err := h.p.ApplyEvents(t.Context(), &pluginv1.WatchSyncApplyEventsRequest{
				Context: auth,
				Events:  []*pluginv1.WatchSyncEvent{playEvent("play", map[string]string{"tmdb": "5550001"}, diaryNow.Add(time.Hour))},
			})
			if err != nil || (statuses(resp)["play"] != statusApplied && statuses(resp)["play"] != statusNoChange) {
				t.Errorf("resp = %v, err = %v", resp, err)
			}
		})
	}
	wg.Wait()
	if n := h.site.Logs(); n != 2 {
		t.Fatalf("diary entries added = %d, want the warm-up and one more: %+v", n, h.site.Diary())
	}
}

// A call that waits for another call's play gives up when Silo does, and in
// time to answer: Silo drops every result of a call that misses its deadline.
func TestPlayWaitingForAnotherCallGivesUp(t *testing.T) {
	h := newDiaryHarness(t)
	h.connectCookie()
	ids := map[string]string{"tmdb": "5550001"}
	h.apply(playEvent("warm-up", ids, diaryNow))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.site.Intercept(func(http.ResponseWriter, *http.Request) bool {
		once.Do(func() { close(entered); <-release })
		return false
	})
	play := func(ctx context.Context) pluginv1.WatchSyncApplyStatus {
		resp, err := h.p.ApplyEvents(ctx, &pluginv1.WatchSyncApplyEventsRequest{
			Context: h.authContext(), Events: []*pluginv1.WatchSyncEvent{playEvent("play", ids, diaryNow.Add(48*time.Hour))},
		})
		if err != nil {
			t.Error(err)
		}
		return statuses(resp)["play"]
	}
	first := make(chan pluginv1.WatchSyncApplyStatus, 1)
	go func() { first <- play(context.Background()) }()
	<-entered
	cancelled, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	const headroom = 30 * time.Second
	short, stop := context.WithTimeout(t.Context(), headroom+300*time.Millisecond)
	defer stop()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "nearly spent": short} {
		if got := play(ctx); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
			t.Errorf("%s: play = %v, want RETRY", name, got)
		}
	}
	if left, _ := short.Deadline(); time.Until(left) < headroom/2 {
		t.Errorf("the call answered %s before its deadline, want about %s", time.Until(left), headroom)
	}
	close(release)
	if got := <-first; got != statusApplied {
		t.Errorf("first play = %v, want APPLIED", got)
	}
	if n := h.site.Logs(); n != 2 {
		t.Errorf("diary entries added = %d, want 2", n)
	}
}
