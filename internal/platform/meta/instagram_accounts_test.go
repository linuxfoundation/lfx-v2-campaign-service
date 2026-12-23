// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// instagramAccountPages serves the instagram_accounts edge one page per request, in order, and records each request's
// path+query.
func instagramAccountPages(t *testing.T, pages ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(seen)
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/act_777/instagram_accounts" || n >= len(pages) {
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

// Two pages are walked by the opaque cursor, never by paging.next.
func TestListInstagramAccounts_WalksPagesByCursor(t *testing.T) {
	srv, seen := instagramAccountPages(t,
		`{"data":[{"id":"17841400000000001","username":"cncf"}],
		  "paging":{"cursors":{"after":"CUR1"},"next":"https://graph.facebook.com/v25.0/act_777/instagram_accounts?access_token=SECRET&after=CUR1"}}`,
		`{"data":[{"id":"17841400000000002","username":"linuxfoundation"}],"paging":{"cursors":{"after":"CUR2"}}}`)
	got, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ListInstagramAccounts: %v", err)
	}
	want := []InstagramAccount{{ID: "17841400000000001", Username: "cncf"}, {ID: "17841400000000002", Username: "linuxfoundation"}}
	if !slices.Equal(got, want) {
		t.Fatalf("accounts = %+v, want %+v", got, want)
	}
	reqs := seen()
	if len(reqs) != 2 || reqs[0] != "/act_777/instagram_accounts?fields=id,username&limit=100" ||
		reqs[1] != "/act_777/instagram_accounts?fields=id,username&limit=100&after=CUR1" {
		t.Fatalf("requests = %v", reqs)
	}
}

// An empty account is an empty, non-nil list.
func TestListInstagramAccounts_EmptyAccountIsEmptyList(t *testing.T) {
	srv, _ := instagramAccountPages(t, `{"data":[]}`)
	got, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an empty non-nil list", got, err)
	}
}

// An account without a username is still listed: a create needs only its id, and the shared account's
// list must not fail for every project over one row.
func TestListInstagramAccounts_MissingUsernameIsEmpty(t *testing.T) {
	srv, _ := instagramAccountPages(t, `{"data":[{"id":"1"},{"id":"2","username":" "},{"id":"3","username":"cncf"}]}`)
	got, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777")
	if want := []InstagramAccount{{ID: "1"}, {ID: "2"}, {ID: "3", Username: "cncf"}}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

// Every malformed answer fails the whole read, without echoing the upstream value.
func TestListInstagramAccounts_RefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"no data field":         `{}`,
		"non-numeric id":        `{"data":[{"id":"IGX9","username":"x"}]}`,
		"missing id":            `{"data":[{"username":"x"}]}`,
		"username too long":     `{"data":[{"id":"1","username":"` + strings.Repeat("n", maxInstagramUsernameBytes+1) + `"}]}`,
		"duplicate account":     `{"data":[{"id":"1","username":"x"},{"id":"1","username":"x"}]}`,
		"repeated JSON key":     `{"data":[{"id":"1","id":"2","username":"x"}]}`,
		"next without a cursor": `{"data":[{"id":"1","username":"x"}],"paging":{"next":"https://x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := instagramAccountPages(t, body)
			got, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777")
			if err == nil {
				t.Fatalf("want an error, got %+v", got)
			}
			if strings.Contains(err.Error(), "IGX9") {
				t.Fatalf("error echoes the upstream value: %v", err)
			}
		})
	}
}

// More pages than the bound fail with ErrInstagramAccountListTooLarge rather than truncating.
func TestListInstagramAccounts_MorePagesThanTheBoundFails(t *testing.T) {
	pages := make([]string, instagramAccountListMaxPages)
	for i := range pages {
		pages[i] = `{"data":[{"id":"` + string(rune('1'+i)) + `","username":"x"}],"paging":{"cursors":{"after":"C` + string(rune('1'+i)) + `"},"next":"https://x"}}`
	}
	srv, _ := instagramAccountPages(t, pages...)
	if _, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777"); !errors.Is(err, ErrInstagramAccountListTooLarge) {
		t.Fatalf("err = %v, want ErrInstagramAccountListTooLarge", err)
	}
}

// One page holding more rows than the bound fails too: the bound is on rows, not only pages.
func TestListInstagramAccounts_MoreRowsThanTheBoundFails(t *testing.T) {
	rows := make([]string, instagramAccountListPageSize*instagramAccountListMaxPages+1)
	for i := range rows {
		rows[i] = `{"id":"` + strconv.Itoa(1000+i) + `","username":"x"}`
	}
	srv, _ := instagramAccountPages(t, `{"data":[`+strings.Join(rows, ",")+`]}`)
	if _, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777"); !errors.Is(err, ErrInstagramAccountListTooLarge) {
		t.Fatalf("err = %v, want ErrInstagramAccountListTooLarge", err)
	}
}

// A malformed account id is refused before any request.
func TestListInstagramAccounts_RefusesABadAccountIDLocally(t *testing.T) {
	srv, seen := instagramAccountPages(t)
	if _, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "777"); err == nil {
		t.Fatal("want an error for an account id without act_")
	}
	if n := len(seen()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
}

// Meta refusing the read is an error, never an empty list.
func TestListInstagramAccounts_UpstreamRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"Permissions error","type":"OAuthException","code":200}}`)
	}))
	defer srv.Close()
	got, err := audienceClient(srv.URL).ListInstagramAccounts(context.Background(), "act_777")
	if err == nil || got != nil {
		t.Fatalf("got %+v, %v; want an error and no list", got, err)
	}
}
