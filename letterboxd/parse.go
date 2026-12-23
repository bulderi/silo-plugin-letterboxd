package letterboxd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// Poster is one film tile (a LazyPoster component).
type Poster struct {
	LID  string // short id used by the web API and boxd.it links
	UID  string // e.g. "film:426406"
	Slug string
	// Name is the display name including the year, e.g. "Parasite (2019)".
	Name string
	// Rating is the list owner's rating from 1 to 10 (half stars), shown on a
	// ratings page, or 0 when the tile shows none.
	Rating int
	// ViewingID and WatchedOn describe a diary entry: the entry's own id and
	// its date as YYYY-MM-DD. Both are empty for other lists.
	ViewingID string
	WatchedOn string
}

// ListPage is one page of a member's film list: the watchlist, rated films, or
// diary.
type ListPage struct {
	Films []Poster
	// NextPath is the path of the next page, or "" on the last page.
	NextPath string
	// Total is the number of entries the whole list has, as the page reports
	// it, or -1 when the page does not say.
	Total int
}

// FilmPage holds the identifiers of a film's own page.
type FilmPage struct {
	LID string
	// UID is the film's site-wide id, e.g. "film:426406", which the diary's
	// rewatch check takes; empty when the page does not show it.
	UID      string
	Slug     string
	Title    string
	Year     int
	TMDBID   string
	TMDBType string // "movie" or "tv"; empty when Letterboxd has no TMDB link
	IMDbID   string
}

// maxSlugBytes is far above any real film slug. Errors and log lines name the
// slug, so a longer one is not taken from a page.
const maxSlugBytes = 1024

// maxHeadingBytes bounds text accumulated from an unclosed heading tag.
const maxHeadingBytes = 4096

var (
	personPattern    = regexp.MustCompile(`person\s*=\s*\{\s*username:`)
	imdbTitlePattern = regexp.MustCompile(`^/title/(tt\d+)(?:/|$)`)
	shortLinkPattern = regexp.MustCompile(`https://boxd\.it/([A-Za-z0-9]+)"`)
	nameYearPattern  = regexp.MustCompile(`^(.*\S)\s+\((\d{4})\)$`)
	lidPattern       = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	ratedPattern     = regexp.MustCompile(`^rated-(\d+)$`)
	diaryDatePattern = regexp.MustCompile(`/diary/films/for/(\d{4})/(\d{2})/(\d{2})/$`)
	viewingIDPattern = regexp.MustCompile(`^\d{1,20}$`)
	// ratedCountPattern reads "... watched 1,685 films rated between ..." from
	// a ratings page's heading. The heading names a guest's view of the
	// member, so it reads the same for the member signed in.
	ratedCountPattern = regexp.MustCompile(`\bwatched\s+([\d,]+)\s+films?\b`)
	// quotedValue also takes a string that redactPersonBlock's limit cut off.
	quotedValue   = regexp.MustCompile(`"(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)`)
	tokenLikeWord = regexp.MustCompile(`\b[A-Za-z0-9_\-]{24,}\b`)
)

// ErrUnexpectedPage means a page did not have the structure the parser
// expects, which usually means Letterboxd changed its markup.
var ErrUnexpectedPage = errors.New("letterboxd page has an unexpected structure")

// ValidLID reports whether s looks like a Letterboxd LID.
func ValidLID(s string) bool { return len(s) <= 16 && lidPattern.MatchString(s) }

// isSitePage reports whether body is a page of the Letterboxd site rather
// than an error or challenge page: every site page carries an inline
// `person = { username: ..., loggedIn: ... }` script.
//
// That script cannot tell who is signed in. Letterboxd serves the same cached
// guest template to everyone and fills in the member with JavaScript, so it
// reads `loggedIn: false` even for a signed-in session.
func isSitePage(body []byte) bool { return personPattern.Match(body) }

// TitleYear splits a display name such as "Parasite (2019)".
func TitleYear(name string) (string, int) {
	name = strings.TrimSpace(name)
	if m := nameYearPattern.FindStringSubmatch(name); m != nil {
		year, _ := strconv.Atoi(m[2])
		return m[1], year
	}
	return name, 0
}

// parseWatchlistPage reads the film grid, the "older" pagination link, and
// the watchlist's total entry count. Only posters inside grid items count, so
// sidebar or promo posters never leak into the watchlist.
//
// A page without grid items is an empty watchlist only when the page itself
// reports zero entries; otherwise it is ErrUnexpectedPage. Reading "no films"
// from a page that merely failed to parse would delete every synced item in
// Silo.
func parseWatchlistPage(body []byte) (ListPage, error) {
	return parseListPage(body, false)
}

// parseRatingsPage reads one page of a member's rated films
// (/<member>/films/rated/.5-5/): the films with the member's rating, the next
// page link, and the number of rated films from the page heading. Every film
// on the page must show a rating, and a page without films is an empty list
// only when the page says the member has rated none.
func parseRatingsPage(body []byte) (ListPage, error) {
	page, err := parseListPage(body, true)
	if err != nil {
		return ListPage{}, err
	}
	for _, film := range page.Films {
		if film.Rating < 1 || film.Rating > 10 {
			return ListPage{}, ErrUnexpectedPage
		}
	}
	return page, nil
}

func parseListPage(body []byte, ratings bool) (ListPage, error) {
	if !isSitePage(body) {
		return ListPage{}, ErrUnexpectedPage
	}
	page := ListPage{Total: -1}
	z := html.NewTokenizer(bytes.NewReader(body))
	gridDepth := 0
	// gridFilms is the number of films when the current grid item started,
	// so a rating is only ever given to that item's own poster.
	gridFilms := 0
	// inHeading is inside the ratings page's <p class="ui-block-heading">. A
	// <p> cannot hold another, so its end tag ends the heading, whatever void
	// elements such as <br> it contains.
	inHeading := false
	var heading strings.Builder
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if ratings && page.Total < 0 {
				if m := ratedCountPattern.FindStringSubmatch(heading.String()); m != nil {
					if n, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
						page.Total = n
					}
				}
			}
			if len(page.Films) == 0 && page.Total != 0 {
				return ListPage{}, ErrUnexpectedPage
			}
			return page, nil
		case html.TextToken:
			if inHeading && heading.Len() < maxHeadingBytes {
				text := z.Text()
				if rem := maxHeadingBytes - heading.Len(); len(text) > rem {
					text = text[:rem]
				}
				heading.Write(text)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			class := attr(tok.Attr, "class")
			switch {
			case tok.Data == "li" && hasClass(class, "griditem") && tt == html.StartTagToken:
				gridDepth++
				gridFilms = len(page.Films)
			case gridDepth > 0 && attr(tok.Attr, "data-component-class") == "LazyPoster":
				poster, ok := posterFromAttrs(tok.Attr)
				if !ok {
					return ListPage{}, ErrUnexpectedPage
				}
				page.Films = append(page.Films, poster)
			case ratings && gridDepth > 0 && hasClass(class, "rating"):
				if n, ok := ratedClass(class); ok && len(page.Films) == gridFilms+1 {
					page.Films[gridFilms].Rating = n
				}
			case tok.Data == "a" && hasClass(class, "next") && page.NextPath == "":
				page.NextPath = attr(tok.Attr, "href")
			case !ratings && hasClass(class, "js-watchlist-content") && page.Total < 0:
				if n, err := strconv.Atoi(strings.TrimSpace(attr(tok.Attr, "data-num-entries"))); err == nil && n >= 0 {
					page.Total = n
				}
			case ratings && hasClass(class, "filtered-message") && hasClass(class, "empty-text"):
				page.Total = 0
			case ratings && gridDepth == 0 && tok.Data == "p" && hasClass(class, "ui-block-heading") && tt == html.StartTagToken:
				inHeading = true
			}
		case html.EndTagToken:
			tok := z.Token()
			if tok.Data == "p" {
				inHeading = false
			}
			if tok.Data == "li" && gridDepth > 0 {
				gridDepth--
			}
		}
	}
}

// parseDiaryPage reads one page of a member's film diary
// (/<member>/diary/films/, or one day's /<member>/diary/films/for/Y/M/D/):
// one Poster per entry, with the entry's id and date, and the next page of
// the diary. Every entry row must carry its film, id, and date. A page
// without entries is an empty diary only when the page says so.
func parseDiaryPage(body []byte) (ListPage, error) {
	if !isSitePage(body) {
		return ListPage{}, ErrUnexpectedPage
	}
	page := ListPage{Total: -1}
	z := html.NewTokenizer(bytes.NewReader(body))
	rowDepth := 0
	var entry Poster
	sawPoster := false
	finish := func() bool {
		if !sawPoster || !viewingIDPattern.MatchString(entry.ViewingID) || entry.WatchedOn == "" {
			return false
		}
		page.Films = append(page.Films, entry)
		return true
	}
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if rowDepth > 0 {
				return ListPage{}, ErrUnexpectedPage
			}
			if len(page.Films) == 0 && page.Total != 0 {
				return ListPage{}, ErrUnexpectedPage
			}
			return page, nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			class := attr(tok.Attr, "class")
			if rowDepth > 0 && tok.Data == "tr" && tt == html.StartTagToken {
				rowDepth++
			}
			switch {
			case tok.Data == "tr" && hasClass(class, "diary-entry-row") && rowDepth == 0 && tt == html.StartTagToken:
				rowDepth = 1
				entry = Poster{ViewingID: strings.TrimSpace(attr(tok.Attr, "data-viewing-id"))}
				sawPoster = false
			case rowDepth > 0 && attr(tok.Attr, "data-component-class") == "LazyPoster" && !sawPoster:
				poster, ok := posterFromAttrs(tok.Attr)
				if !ok {
					return ListPage{}, ErrUnexpectedPage
				}
				entry.LID, entry.UID, entry.Slug, entry.Name = poster.LID, poster.UID, poster.Slug, poster.Name
				sawPoster = true
			case rowDepth > 0 && tok.Data == "a" && hasClass(class, "daydate"):
				if m := diaryDatePattern.FindStringSubmatch(attr(tok.Attr, "href")); m != nil {
					entry.WatchedOn = m[1] + "-" + m[2] + "-" + m[3]
				}
			case rowDepth == 0 && tok.Data == "a" && hasClass(class, "next") && page.NextPath == "":
				// A day's page links its next day as "next"; only the diary's own
				// pages continue a read.
				if href := attr(tok.Attr, "href"); strings.Contains(href, "/diary/films/page/") {
					page.NextPath = href
				}
			case hasClass(class, "filtered-message") && hasClass(class, "empty-text"):
				page.Total = 0
			}
		case html.EndTagToken:
			if tok := z.Token(); tok.Data == "tr" && rowDepth > 0 {
				rowDepth--
				if rowDepth == 0 && !finish() {
					return ListPage{}, ErrUnexpectedPage
				}
			}
		}
	}
}

// ratedClass reads the rating from a class list such as
// "rating -micro -darker rated-7".
func ratedClass(classAttr string) (int, bool) {
	for c := range strings.FieldsSeq(classAttr) {
		if m := ratedPattern.FindStringSubmatch(c); m != nil {
			n, err := strconv.Atoi(m[1])
			return n, err == nil
		}
	}
	return 0, false
}

// parseFilmPage reads a film page's identifiers.
func parseFilmPage(body []byte) (FilmPage, error) {
	var film FilmPage
	var posters []Poster
	z := html.NewTokenizer(bytes.NewReader(body))
loop:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break loop
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			switch {
			case tok.Data == "body":
				film.TMDBID = strings.TrimSpace(attr(tok.Attr, "data-tmdb-id"))
				film.TMDBType = strings.TrimSpace(attr(tok.Attr, "data-tmdb-type"))
			case tok.Data == "meta" && attr(tok.Attr, "property") == "og:url":
				film.Slug = slugFromFilmURL(attr(tok.Attr, "content"))
			case tok.Data == "meta" && attr(tok.Attr, "property") == "og:title" && film.Title == "":
				film.Title, film.Year = TitleYear(attr(tok.Attr, "content"))
			case tok.Data == "a" && film.IMDbID == "":
				if id := imdbIDFromURL(attr(tok.Attr, "href")); id != "" {
					film.IMDbID = id
				}
			case attr(tok.Attr, "data-component-class") == "LazyPoster":
				if poster, ok := posterFromAttrs(tok.Attr); ok {
					posters = append(posters, poster)
				}
			}
		}
	}
	if film.Slug == "" {
		return FilmPage{}, ErrUnexpectedPage
	}
	// The page shows other films' posters too (similar films, lists), so the
	// film's own LID is the poster whose slug matches the page.
	for _, poster := range posters {
		if poster.Slug == film.Slug {
			film.LID = poster.LID
			film.UID = poster.UID
			if title, year := TitleYear(poster.Name); year > 0 {
				film.Title, film.Year = title, year
			}
			break
		}
	}
	if film.LID == "" {
		if m := shortLinkPattern.FindSubmatch(body); m != nil && ValidLID(string(m[1])) {
			film.LID = string(m[1])
		}
	}
	if !ValidLID(film.LID) {
		return FilmPage{}, ErrUnexpectedPage
	}
	if n, err := strconv.Atoi(film.TMDBID); err != nil || n <= 0 {
		film.TMDBID, film.TMDBType = "", ""
	}
	return film, nil
}

func posterFromAttrs(attrs []html.Attribute) (Poster, bool) {
	var ident struct {
		LID  string `json:"lid"`
		UID  string `json:"uid"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(attr(attrs, "data-postered-identifier")), &ident); err != nil {
		return Poster{}, false
	}
	if ident.Type != "film" || !ValidLID(ident.LID) {
		return Poster{}, false
	}
	slug := strings.TrimSpace(attr(attrs, "data-item-slug"))
	if slug == "" {
		slug = slugFromFilmURL(attr(attrs, "data-item-link"))
	}
	if !validSlug(slug) {
		return Poster{}, false
	}
	name := attr(attrs, "data-item-full-display-name")
	if name == "" {
		name = attr(attrs, "data-item-name")
	}
	return Poster{LID: ident.LID, UID: ident.UID, Slug: slug, Name: html.UnescapeString(name)}, true
}

// slugFromFilmURL extracts "parasite-2019" from ".../film/parasite-2019/".
func slugFromFilmURL(raw string) string {
	_, rest, ok := strings.Cut(raw, "/film/")
	if !ok {
		return ""
	}
	slug, _, _ := strings.Cut(rest, "/")
	slug, _, _ = strings.Cut(slug, "?")
	slug, _, _ = strings.Cut(slug, "#")
	slug = strings.TrimSpace(slug)
	if !validSlug(slug) {
		return ""
	}
	return slug
}

// validSlug reports whether s is a non-empty film slug without path or URL
// delimiters.
func validSlug(s string) bool {
	return s != "" && len(s) <= maxSlugBytes && s != "." && s != ".." && !strings.ContainsAny(s, "/?#")
}

// imdbIDFromURL extracts an IMDb title ID (e.g. "tt5550001") from an http(s)
// imdb.com link, rejecting lookalike or malformed hosts such as evilimdb.com,
// .imdb.com, or a..imdb.com.
func imdbIDFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" {
		return ""
	}
	if !isIMDbHost(strings.ToLower(u.Hostname())) {
		return ""
	}
	m := imdbTitlePattern.FindStringSubmatch(u.Path)
	if m == nil {
		return ""
	}
	return m[1]
}

func isIMDbHost(host string) bool {
	if host == "imdb.com" {
		return true
	}
	sub, ok := strings.CutSuffix(host, ".imdb.com")
	if !ok || sub == "" {
		return false
	}
	for label := range strings.SplitSeq(sub, ".") {
		if !validDNSLabel(label) {
			return false
		}
	}
	return true
}

func validDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range len(label) {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// settingsUsername is the value of the settings page's username field, or ""
// when the page has none. Only that field counts: another field whose value
// happens to equal a short username, such as a language code, must not.
func settingsUsername(body []byte) string {
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			if tok.Data != "input" {
				continue
			}
			if attr(tok.Attr, "name") == "username" {
				return strings.TrimSpace(attr(tok.Attr, "value"))
			}
		}
	}
}

func attr(attrs []html.Attribute, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(classAttr, class string) bool {
	for c := range strings.FieldsSeq(classAttr) {
		if c == class {
			return true
		}
	}
	return false
}

// redactPersonBlock extracts the inline `person = { ... };` script (up to 3000
// bytes) and redacts every quoted string and long token-like word except
// username.
func redactPersonBlock(body []byte, username string) string {
	start := bytes.Index(body, []byte("person = {"))
	if start < 0 {
		return ""
	}
	rest := body[start:]
	if len(rest) > 3000 {
		rest = rest[:3000]
	}
	if end := bytes.Index(rest, []byte("};")); end >= 0 {
		rest = rest[:end+2]
	}
	redacted := quotedValue.ReplaceAllFunc(rest, func(v []byte) []byte {
		if username != "" && (strings.EqualFold(string(v), `"`+username+`"`) || strings.EqualFold(string(v), `'`+username+`'`)) {
			return v
		}
		return []byte(`"…"`)
	})
	redacted = tokenLikeWord.ReplaceAll(redacted, []byte("…"))
	return string(redacted)
}
