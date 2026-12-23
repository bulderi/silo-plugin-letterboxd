package provider_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/provider"
)

// usage reports what a sync costs outside the plugin. Requests to Letterboxd
// are spaced 1.5 seconds apart, so they decide how long a sync takes; the time
// the benchmark itself reports is mostly the fake site's.
type usage struct {
	h                             *harness
	requests, conns, reads, write int
}

func (u *usage) start() {
	u.requests -= len(u.h.site.Requests())
	u.conns -= u.h.site.Connections()
	u.reads -= u.h.store.reads
	u.write -= u.h.store.writes
}

func (u *usage) stop() {
	u.requests += len(u.h.site.Requests())
	u.conns += u.h.site.Connections()
	u.reads += u.h.store.reads
	u.write += u.h.store.writes
}

func (u *usage) report(b *testing.B) {
	n := float64(b.N)
	b.ReportMetric(float64(u.requests)/n, "requests/op")
	b.ReportMetric(float64(u.conns)/n, "conns/op")
	b.ReportMetric(float64(u.reads)/n, "stateReads/op")
	b.ReportMetric(float64(u.write)/n, "stateWrites/op")
}

// restart is the plugin process Silo starts for a sync: it stops an idle
// plugin after 30 minutes, so an hourly sync always finds an empty memory and
// only what the last one left in instance state.
func (h *harness) restart(state map[string][]byte) {
	h.store.values = maps.Clone(state)
	h.p = provider.New(provider.Options{BaseURL: h.site.URL, Store: h.store})
}

// BenchmarkWatchlistSync is one hourly watchlist read after a change.
func BenchmarkWatchlistSync(b *testing.B) {
	const pageSize = 100
	for _, n := range []int{400, 1000, 5000} {
		h := newHarness(b)
		h.site.SetPageSize(pageSize)
		all := manyFilms(h, n+1)
		added, base := all[0], all[1:]
		h.site.SetWatchlist(base...)
		h.connectCookie()
		if _, _, fault := h.listAll(); fault != nil {
			b.Fatal(fault)
		}
		state := maps.Clone(h.store.values)

		deep := len(base) / 2
		without := slices.Delete(slices.Clone(base), deep, deep+1)
		for _, bc := range []struct {
			name   string
			list   []string
			before func()
		}{
			{"unchanged", base, nil},
			{"added", append([]string{added}, base...), nil},
			{"removedOnSite", without, nil},
			{"removedInSilo", base, func() {
				h.apply(movieEvent("e", opRemove, "letterboxd:"+base[deep], nil))
			}},
		} {
			b.Run(fmt.Sprintf("%s/films=%d", bc.name, n), func(b *testing.B) {
				u := usage{h: h}
				for b.Loop() {
					b.StopTimer()
					h.site.SetWatchlist(bc.list...)
					h.restart(state)
					if bc.before != nil {
						bc.before()
					}
					u.start()
					b.StartTimer()
					items, _, fault := h.listAll()
					if fault != nil || len(items) != len(h.site.Watchlist()) {
						b.Fatalf("%d items, fault %v", len(items), fault)
					}
					u.stop()
				}
				u.report(b)
			})
		}
	}
}

// BenchmarkHourlySync is everything Silo asks for in one hour: the three
// lists, then changes made in Silo, one ApplyEvents call per kind.
func BenchmarkHourlySync(b *testing.B) {
	h := newHarness(b)
	h.site.SetPageSize(100)
	lids := manyFilms(h, 400)
	h.site.SetWatchlist(lids[:300]...)
	var ratings []fakesite.Rating
	var diary []fakesite.DiaryEntry
	for i, lid := range lids[300:] {
		ratings = append(ratings, fakesite.Rating{LID: lid, Rating: 1 + i%10})
		diary = append(diary, fakesite.DiaryEntry{LID: lid, Date: "2026-11-15"})
	}
	h.site.SetRatings(ratings...)
	h.site.SetDiary(diary...)
	h.connectCookie()
	h.listAll()
	ratingCursor := h.listCursor(kindRating, "").cursor
	diaryCursor := h.listCursor(kindWatched, "").cursor
	state := maps.Clone(h.store.values)

	rate := ratingEvent("rate", opSetRating, "letterboxd:"+lids[300], nil, 7)
	for _, bc := range []struct {
		name    string
		changes []*pluginv1.WatchSyncEvent
	}{
		{"idle", nil},
		{"twoChanges", []*pluginv1.WatchSyncEvent{rate, movieEvent("add", opAdd, "letterboxd:"+lids[0], nil)}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			u := usage{h: h}
			for b.Loop() {
				b.StopTimer()
				h.restart(state)
				u.start()
				b.StartTimer()
				h.listCursor(kindWatched, diaryCursor)
				h.listAll()
				h.listCursor(kindRating, ratingCursor)
				for _, change := range bc.changes {
					if status := h.apply(change).GetResults()[0].GetStatus(); status != statusApplied {
						b.Fatal(status)
					}
				}
				u.stop()
			}
			u.report(b)
		})
	}
}
