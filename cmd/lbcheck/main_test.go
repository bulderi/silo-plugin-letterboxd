package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bulderi/silo-plugin-letterboxd/internal/fakesite"
	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// The checks run on somebody's real account, so a rating is put back when a
// step fails halfway, as the file header promises.
func TestRatingChecksUndoTheirChange(t *testing.T) {
	const readBackFails = true
	for name, tc := range map[string]struct {
		before map[string]int // aA1 is the film under test
		fail   bool
	}{
		"rate":                 {map[string]int{"bB2": 6}, !readBackFails},
		"rate, no read-back":   {map[string]int{"bB2": 6}, readBackFails},
		"rerate":               {map[string]int{"bB2": 6, "aA1": 10}, !readBackFails},
		"rerate, no read-back": {map[string]int{"bB2": 6, "aA1": 10}, readBackFails},
	} {
		t.Run(name, func(t *testing.T) {
			site := fakesite.New(t)
			site.AddFilms(
				fakesite.Film{LID: "aA1", Slug: "the-quiet-harbor", Title: "The Quiet Harbor"},
				fakesite.Film{LID: "bB2", Slug: "northern-lights-2021", Title: "Northern Lights"},
			)
			ratings := []fakesite.Rating{{LID: "bB2", Rating: 6}}
			old := tc.before["aA1"]
			if old > 0 {
				ratings = append(ratings, fakesite.Rating{LID: "aA1", Rating: old})
			}
			site.SetRatings(ratings...)
			client, err := letterboxd.New(letterboxd.Options{BaseURL: site.URL})
			if err != nil {
				t.Fatal(err)
			}
			client.SetSession(letterboxd.Session{Remember: site.IssueRememberCookie()})
			rated := false
			site.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				rated = rated || r.Method == http.MethodPatch
				if tc.fail && rated && strings.Contains(r.URL.Path, "/films/rated/") {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
				return false
			})

			film := letterboxd.FilmPage{LID: "aA1", Slug: "the-quiet-harbor"}
			if old > 0 {
				err = checkRerate(t.Context(), client, site.Username(), film, old)
			} else {
				err = checkRatingWrite(t.Context(), client, site.Username(), film, tc.before)
			}
			if (err != nil) != tc.fail {
				t.Errorf("err = %v, want an error: %v", err, tc.fail)
			}
			if !rated {
				t.Error("the check never rated the film")
			}
			if got := site.Ratings()["aA1"]; got != old {
				t.Errorf("rating afterwards = %d, want %d", got, old)
			}
		})
	}
}
