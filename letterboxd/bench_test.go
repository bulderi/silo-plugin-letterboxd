package letterboxd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// benchPage grows a fixture to the size of a real page: rows copies of its
// first film row, and the navigation, scripts, and footer around the list.
func benchPage(b *testing.B, name, rowStart, rowEnd string, rows int) []byte {
	b.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		b.Fatal(err)
	}
	page := string(raw)
	if rows > 0 {
		start := strings.Index(page, rowStart)
		end := strings.Index(page, rowEnd) + len(rowEnd)
		if start < 0 || end <= start {
			b.Fatalf("%s has no row", name)
		}
		page = page[:end] + strings.Repeat("\n"+page[start:end], rows-1) + page[end:]
	}
	var chrome strings.Builder
	for i := range 300 {
		fmt.Fprintf(&chrome, `<li class="navitem -item%d"><a class="navlink replace" href="/section/%d/" data-track-action="nav"><span class="label">Section %d</span></a></li>`+"\n", i, i, i)
	}
	fmt.Fprintf(&chrome, "<script>var data = %q;</script>\n", strings.Repeat("x", 40<<10))
	body := strings.Index(page, "<body")
	if body < 0 {
		b.Fatalf("%s has no body", name)
	}
	body += strings.Index(page[body:], ">") + 1
	return []byte(page[:body] + chrome.String() + page[body:])
}

func BenchmarkParsePage(b *testing.B) {
	list := func(parse func([]byte) (ListPage, error), want int) func(*testing.B, []byte) {
		return func(b *testing.B, body []byte) {
			if page, err := parse(body); err != nil || len(page.Films) < want {
				b.Fatalf("%d films, err %v", len(page.Films), err)
			}
		}
	}
	for _, bc := range []struct {
		name             string
		fixture          string
		rowStart, rowEnd string
		rows             int
		parse            func(*testing.B, []byte)
	}{
		{"watchlist", "watchlist_page1.html", `<li class="griditem">`, "</li>", 100, list(parseWatchlistPage, 100)},
		{"ratings", "ratings_page1.html", `<li class="griditem">`, "</li>", 72, list(parseRatingsPage, 72)},
		{"diary", "diary_page1.html", `<tr class="diary-entry-row`, "</tr>", 50, list(parseDiaryPage, 50)},
		{"film", "film_movie.html", "", "", 0, func(b *testing.B, body []byte) {
			if film, err := parseFilmPage(body); err != nil || film.LID == "" {
				b.Fatalf("film %+v, err %v", film, err)
			}
		}},
		{"settings", "film_movie.html", "", "", 0, func(_ *testing.B, body []byte) { settingsUsername(body) }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			body := benchPage(b, bc.fixture, bc.rowStart, bc.rowEnd, bc.rows)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				bc.parse(b, body)
			}
		})
	}
}
