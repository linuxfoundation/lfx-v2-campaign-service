// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// pixelPages serves the adspixels edge one page per request, in order, and records each request's
// path+query.
func pixelPages(t *testing.T, pages ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(seen)
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/act_777/adspixels" || n >= len(pages) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pages[n])
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// Two pages are walked by the opaque cursor (never paging.next), every field is read, both Graph
// datetime forms parse to UTC, and a pixel that never fired has no last_fired_time.
func TestListPixels_WalksPagesByCursor(t *testing.T) {
	srv, seen := pixelPages(t,
		`{"data":[{"id":"111","name":"LF site","last_fired_time":"2026-12-01T09:30:00-0800"}],
		  "paging":{"cursors":{"after":"CUR1"},"next":"https://graph.facebook.com/v25.0/act_777/adspixels?access_token=SECRET&after=CUR1"}}`,
		`{"data":[{"id":"222","name":"Events","last_fired_time":"2026-12-02T10:00:00Z"},{"id":"333"}],"paging":{"cursors":{"after":"CUR2"}}}`)
	got, err := audienceClient(srv.URL).ListPixels(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ListPixels: %v", err)
	}
	if len(got) != 3 || got[0].ID != "111" || got[0].Name != "LF site" || got[1].ID != "222" || got[2].ID != "333" || got[2].Name != "" {
		t.Fatalf("pixels = %+v", got)
	}
	if got[0].LastFiredTime == nil || !got[0].LastFiredTime.Equal(time.Date(2026, 12, 1, 17, 30, 0, 0, time.UTC)) || got[0].LastFiredTime.Location() != time.UTC {
		t.Fatalf("first last_fired_time = %v", got[0].LastFiredTime)
	}
	if got[1].LastFiredTime == nil || !got[1].LastFiredTime.Equal(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("second last_fired_time = %v", got[1].LastFiredTime)
	}
	if got[2].LastFiredTime != nil {
		t.Fatalf("a pixel that never fired must have no last_fired_time, got %v", got[2].LastFiredTime)
	}
	reqs := seen()
	if len(reqs) != 2 || reqs[0] != "/act_777/adspixels?fields=id,name,last_fired_time&limit=100" ||
		reqs[1] != "/act_777/adspixels?fields=id,name,last_fired_time&limit=100&after=CUR1" {
		t.Fatalf("requests = %v", reqs)
	}
}

// An empty account is an empty, non-nil list.
func TestListPixels_EmptyAccountIsEmptyList(t *testing.T) {
	srv, _ := pixelPages(t, `{"data":[]}`)
	got, err := audienceClient(srv.URL).ListPixels(context.Background(), "act_777")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an empty non-nil list", got, err)
	}
}

// Every malformed answer fails the whole read, without echoing the upstream value.
func TestListPixels_RefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"no data field":         `{}`,
		"non-numeric id":        `{"data":[{"id":"PIX9","name":"x"}]}`,
		"missing id":            `{"data":[{"name":"x"}]}`,
		"duplicate id":          `{"data":[{"id":"1"},{"id":"1"}]}`,
		"bad last_fired_time":   `{"data":[{"id":"1","last_fired_time":"yesterday"}]}`,
		"name too long":         `{"data":[{"id":"1","name":"` + strings.Repeat("n", maxPixelNameBytes+1) + `"}]}`,
		"next without a cursor": `{"data":[{"id":"1"}],"paging":{"next":"https://x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := pixelPages(t, body)
			got, err := audienceClient(srv.URL).ListPixels(context.Background(), "act_777")
			if err == nil {
				t.Fatalf("want an error, got %+v", got)
			}
			if strings.Contains(err.Error(), "PIX9") || strings.Contains(err.Error(), "yesterday") {
				t.Fatalf("error echoes the upstream value: %v", err)
			}
		})
	}
}

// More pages than the bound fail with ErrPixelListTooLarge rather than truncating.
func TestListPixels_MorePagesThanTheBoundFails(t *testing.T) {
	pages := make([]string, pixelListMaxPages)
	for i := range pages {
		pages[i] = `{"data":[{"id":"` + string(rune('1'+i)) + `"}],"paging":{"cursors":{"after":"C` + string(rune('1'+i)) + `"},"next":"https://x"}}`
	}
	srv, _ := pixelPages(t, pages...)
	if _, err := audienceClient(srv.URL).ListPixels(context.Background(), "act_777"); !errors.Is(err, ErrPixelListTooLarge) {
		t.Fatalf("err = %v, want ErrPixelListTooLarge", err)
	}
}

// One page holding more rows than the bound fails too: the bound is on rows, not only pages.
func TestListPixels_MoreRowsThanTheBoundFails(t *testing.T) {
	rows := make([]string, pixelListPageSize*pixelListMaxPages+1)
	for i := range rows {
		rows[i] = `{"id":"` + strconv.Itoa(1000+i) + `"}`
	}
	srv, _ := pixelPages(t, `{"data":[`+strings.Join(rows, ",")+`]}`)
	if _, err := audienceClient(srv.URL).ListPixels(context.Background(), "act_777"); !errors.Is(err, ErrPixelListTooLarge) {
		t.Fatalf("err = %v, want ErrPixelListTooLarge", err)
	}
}

// A malformed account id is refused before any request.
func TestListPixels_RefusesABadAccountIDLocally(t *testing.T) {
	srv, seen := pixelPages(t)
	if _, err := audienceClient(srv.URL).ListPixels(context.Background(), "777"); err == nil {
		t.Fatal("want an error for an account id without act_")
	}
	if n := len(seen()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
}
