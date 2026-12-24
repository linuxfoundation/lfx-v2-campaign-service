// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// promotePageResponses serves the promote_pages edge one response per request, in order, and records
// each request's path+query.
func promotePageResponses(t *testing.T, pages ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(seen)
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/act_777/promote_pages" || n >= len(pages) {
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

// Two pages are walked by the opaque cursor, never by paging.next, and each state is_published can
// take is kept.
func TestListPromotePages_WalksPagesByCursor(t *testing.T) {
	srv, seen := promotePageResponses(t,
		`{"data":[{"id":"101","name":"CNCF","is_published":true},{"id":"102","name":"Old Page","is_published":false}],
		  "paging":{"cursors":{"after":"CUR1"},"next":"https://graph.facebook.com/v25.0/act_777/promote_pages?access_token=SECRET&after=CUR1"}}`,
		`{"data":[{"id":"103","name":"The Linux Foundation"}],"paging":{"cursors":{"after":"CUR2"}}}`)
	got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ListPromotePages: %v", err)
	}
	yes, no := true, false
	want := []PromotePage{{ID: "101", Name: "CNCF", IsPublished: &yes}, {ID: "102", Name: "Old Page", IsPublished: &no}, {ID: "103", Name: "The Linux Foundation"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pages = %+v, want %+v", got, want)
	}
	reqs := seen()
	if len(reqs) != 2 || reqs[0] != "/act_777/promote_pages?fields=id,name,is_published&limit=100" ||
		reqs[1] != "/act_777/promote_pages?fields=id,name,is_published&limit=100&after=CUR1" {
		t.Fatalf("requests = %v", reqs)
	}
}

// A Page node carries the Page's own access token. Every request asks for exactly id, name and
// is_published, and a token Meta sent anyway reaches neither the rows nor an error.
func TestListPromotePages_NeverAsksForOrKeepsAnAccessToken(t *testing.T) {
	const token = "PAGETOKEN"
	srv, seen := promotePageResponses(t,
		`{"data":[{"id":"101","name":"CNCF","access_token":"`+token+`"}],"paging":{"cursors":{"after":"CUR1"},"next":"https://x"}}`,
		`{"data":[{"id":"bad","name":"LF","access_token":"`+token+`"}]}`)
	got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
	if err == nil || got != nil {
		t.Fatalf("got %+v, %v; want the malformed second page to fail the read", got, err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error echoes a Page access token: %v", err)
	}
	reqs := seen()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2", len(reqs))
	}
	for _, r := range reqs {
		u, perr := url.Parse(r)
		if perr != nil {
			t.Fatal(perr)
		}
		if f := u.Query()["fields"]; !slices.Equal(f, []string{"id,name,is_published"}) {
			t.Fatalf("fields = %q, want exactly id,name,is_published", f)
		}
	}

	row, err := decodePromotePage([]byte(`{"id":"101","name":"CNCF","access_token":"` + token + `"}`))
	if err != nil || strings.Contains(fmt.Sprintf("%+v", row), token) {
		t.Fatalf("row = %+v, %v; want no token", row, err)
	}
}

// An empty account is an empty, non-nil list.
func TestListPromotePages_EmptyAccountIsEmptyList(t *testing.T) {
	srv, _ := promotePageResponses(t, `{"data":[]}`)
	got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an empty non-nil list", got, err)
	}
}

// A Page without a name is still listed: the shared account's list must not fail for every project over
// one row.
func TestListPromotePages_MissingNameIsEmpty(t *testing.T) {
	srv, _ := promotePageResponses(t, `{"data":[{"id":"1"},{"id":"2","name":" "},{"id":"3","name":"CNCF","is_published":null}]}`)
	got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
	if want := []PromotePage{{ID: "1"}, {ID: "2"}, {ID: "3", Name: "CNCF"}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

// Every malformed answer fails the whole read, without echoing the upstream value.
func TestListPromotePages_RefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"no data field":           `{}`,
		"non-numeric id":          `{"data":[{"id":"PGX9","name":"x"}]}`,
		"missing id":              `{"data":[{"name":"x"}]}`,
		"name too long":           `{"data":[{"id":"1","name":"` + strings.Repeat("n", maxPageNameBytes+1) + `"}]}`,
		"duplicate Page":          `{"data":[{"id":"1","name":"x"},{"id":"1","name":"x"}]}`,
		"is_published not a bool": `{"data":[{"id":"1","name":"x","is_published":"PGX9"}]}`,
		"repeated JSON key":       `{"data":[{"id":"1","id":"2","name":"x"}]}`,
		"next without a cursor":   `{"data":[{"id":"1","name":"x"}],"paging":{"next":"https://x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := promotePageResponses(t, body)
			got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
			if err == nil {
				t.Fatalf("want an error, got %+v", got)
			}
			if strings.Contains(err.Error(), "PGX9") {
				t.Fatalf("error echoes the upstream value: %v", err)
			}
		})
	}
}

// More pages than the bound fail with ErrPromotePageListTooLarge rather than truncating.
func TestListPromotePages_MorePagesThanTheBoundFails(t *testing.T) {
	pages := make([]string, promotePageListMaxPages)
	for i := range pages {
		pages[i] = `{"data":[{"id":"` + string(rune('1'+i)) + `","name":"x"}],"paging":{"cursors":{"after":"C` + string(rune('1'+i)) + `"},"next":"https://x"}}`
	}
	srv, _ := promotePageResponses(t, pages...)
	if _, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777"); !errors.Is(err, ErrPromotePageListTooLarge) {
		t.Fatalf("err = %v, want ErrPromotePageListTooLarge", err)
	}
}

// One page holding more rows than the bound fails too: the bound is on rows, not only pages.
func TestListPromotePages_MoreRowsThanTheBoundFails(t *testing.T) {
	rows := make([]string, promotePageListPageSize*promotePageListMaxPages+1)
	for i := range rows {
		rows[i] = `{"id":"` + strconv.Itoa(1000+i) + `","name":"x"}`
	}
	srv, _ := promotePageResponses(t, `{"data":[`+strings.Join(rows, ",")+`]}`)
	if _, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777"); !errors.Is(err, ErrPromotePageListTooLarge) {
		t.Fatalf("err = %v, want ErrPromotePageListTooLarge", err)
	}
}

// A malformed account id is refused before any request.
func TestListPromotePages_RefusesABadAccountIDLocally(t *testing.T) {
	srv, seen := promotePageResponses(t)
	if _, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "777"); err == nil {
		t.Fatal("want an error for an account id without act_")
	}
	if n := len(seen()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
}

// Meta refusing the read is an error, never an empty list.
func TestListPromotePages_UpstreamRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"Permissions error","type":"OAuthException","code":200}}`)
	}))
	defer srv.Close()
	got, err := audienceClient(srv.URL).ListPromotePages(context.Background(), "act_777")
	if err == nil || got != nil {
		t.Fatalf("got %+v, %v; want an error and no list", got, err)
	}
}
