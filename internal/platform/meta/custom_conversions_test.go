// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// customConversionPages serves the customconversions edge one page per request, in order, and
// records each request's path+query.
func customConversionPages(t *testing.T, pages ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(seen)
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/act_777/customconversions" || n >= len(pages) {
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

// Two pages are walked by the opaque cursor (never paging.next), every field is read, and archived
// and unavailable rows are kept with their state.
func TestListCustomConversions_WalksPagesByCursor(t *testing.T) {
	srv, seen := customConversionPages(t,
		`{"data":[{"id":"111","name":"Registration","custom_event_type":"COMPLETE_REGISTRATION","pixel":{"id":"4242"},
		   "last_fired_time":"2026-12-01T09:30:00-0800","is_archived":false,"is_unavailable":false}],
		  "paging":{"cursors":{"after":"CUR1"},"next":"https://graph.facebook.com/v25.0/act_777/customconversions?access_token=SECRET&after=CUR1"}}`,
		`{"data":[{"id":"222","name":"Old","custom_event_type":"LEAD","is_archived":true,"is_unavailable":true}],"paging":{"cursors":{"after":"CUR2"}}}`)
	got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ListCustomConversions: %v", err)
	}
	fired := time.Date(2026, 12, 1, 17, 30, 0, 0, time.UTC)
	want := []CustomConversion{
		{ID: "111", Name: "Registration", EventType: new("COMPLETE_REGISTRATION"), PixelID: new("4242"), LastFiredTime: &fired, Archived: new(false), Unavailable: new(false)},
		{ID: "222", Name: "Old", EventType: new("LEAD"), Archived: new(true), Unavailable: new(true)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("custom conversions = %+v, want %+v", got, want)
	}
	const first = "/act_777/customconversions?fields=id%2Cname%2Ccustom_event_type%2Cpixel%7Bid%7D%2Clast_fired_time%2Cis_archived%2Cis_unavailable&limit=100"
	if reqs := seen(); len(reqs) != 2 || reqs[0] != first || reqs[1] != first+"&after=CUR1" {
		t.Fatalf("requests = %v", reqs)
	}
}

// An empty account is an empty, non-nil list.
func TestListCustomConversions_EmptyAccountIsEmptyList(t *testing.T) {
	srv, _ := customConversionPages(t, `{"data":[]}`)
	got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an empty non-nil list", got, err)
	}
}

// A value Meta left out, or sent as null, is nil: an unreported boolean is never a false.
func TestListCustomConversions_UnreportedValuesAreNil(t *testing.T) {
	srv, _ := customConversionPages(t, `{"data":[{"id":"1"},
		{"id":"2","name":null,"custom_event_type":null,"pixel":null,"last_fired_time":null,"is_archived":null,"is_unavailable":null},
		{"id":"3","last_fired_time":"","is_archived":true}]}`)
	got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
	if want := []CustomConversion{{ID: "1"}, {ID: "2"}, {ID: "3", Archived: new(true)}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

// An event type this service does not know is kept; one that is not a bounded token is dropped.
// Neither fails the read.
func TestListCustomConversions_EventTypeNeverFailsTheRead(t *testing.T) {
	for name, tc := range map[string]struct {
		sent string
		want *string
	}{
		"unknown event":     {"BRAND_NEW_EVENT", new("BRAND_NEW_EVENT")},
		"longest token":     {strings.Repeat("A", 64), new(strings.Repeat("A", 64))},
		"too long":          {strings.Repeat("A", 65), nil},
		"empty":             {"", nil},
		"markup":            {"<b>LEAD</b>", nil},
		"control character": {`LEAD\u0000`, nil},
		"trailing newline":  {`LEAD\n`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := customConversionPages(t, `{"data":[{"id":"1","custom_event_type":"`+tc.sent+`"}]}`)
			got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
			if want := []CustomConversion{{ID: "1", EventType: tc.want}}; err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

// Every malformed answer fails the whole read, without echoing the upstream value.
func TestListCustomConversions_RefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"no data field":           `{}`,
		"row is not an object":    `{"data":["UPSTREAM9"]}`,
		"non-numeric id":          `{"data":[{"id":"UPSTREAM9"}]}`,
		"missing id":              `{"data":[{"name":"UPSTREAM9"}]}`,
		"id too long":             `{"data":[{"id":"` + strings.Repeat("9", maxMetaIDDigits+1) + `"}]}`,
		"name too long":           `{"data":[{"id":"1","name":"` + strings.Repeat("n", maxCustomConversionNameBytes+1) + `"}]}`,
		"event type not a string": `{"data":[{"id":"1","custom_event_type":7}]}`,
		"pixel not an object":     `{"data":[{"id":"1","pixel":"UPSTREAM9"}]}`,
		"pixel without an id":     `{"data":[{"id":"1","pixel":{}}]}`,
		"non-numeric pixel id":    `{"data":[{"id":"1","pixel":{"id":"UPSTREAM9"}}]}`,
		"pixel id too long":       `{"data":[{"id":"1","pixel":{"id":"` + strings.Repeat("9", maxMetaIDDigits+1) + `"}}]}`,
		"bad last_fired_time":     `{"data":[{"id":"1","last_fired_time":"UPSTREAM9"}]}`,
		"is_archived not bool":    `{"data":[{"id":"1","is_archived":"UPSTREAM9"}]}`,
		"is_unavailable not bool": `{"data":[{"id":"1","is_unavailable":"UPSTREAM9"}]}`,
		"duplicate id":            `{"data":[{"id":"1"},{"id":"1"}]}`,
		"repeated JSON key":       `{"data":[{"id":"1","id":"2"}]}`,
		"next without a cursor":   `{"data":[{"id":"1"}],"paging":{"next":"https://x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := customConversionPages(t, body)
			got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
			if err == nil || got != nil {
				t.Fatalf("got %+v, %v; want an error and no list", got, err)
			}
			if strings.Contains(err.Error(), "UPSTREAM9") {
				t.Fatalf("error echoes the upstream value: %v", err)
			}
		})
	}
}

// Across pages, a repeated cursor and a repeated id each fail the read.
func TestListCustomConversions_RefusesRepeatsAcrossPages(t *testing.T) {
	const paging = `"paging":{"cursors":{"after":"CUR1"},"next":"https://x"}`
	for name, second := range map[string]string{
		"repeated cursor": `{"data":[{"id":"2"}],` + paging + `}`,
		"duplicate id":    `{"data":[{"id":"1"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, seen := customConversionPages(t, `{"data":[{"id":"1"}],`+paging+`}`, second)
			got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
			if err == nil || got != nil || errors.Is(err, ErrCustomConversionListTooLarge) {
				t.Fatalf("got %+v, %v; want an error and no list", got, err)
			}
			if n := len(seen()); n != 2 {
				t.Fatalf("%d requests, want 2", n)
			}
		})
	}
}

// More pages than the bound fail with ErrCustomConversionListTooLarge rather than truncating.
func TestListCustomConversions_MorePagesThanTheBoundFails(t *testing.T) {
	pages := make([]string, customConversionListMaxPages)
	for i := range pages {
		n := strconv.Itoa(i + 1)
		pages[i] = `{"data":[{"id":"` + n + `"}],"paging":{"cursors":{"after":"C` + n + `"},"next":"https://x"}}`
	}
	srv, _ := customConversionPages(t, pages...)
	if _, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777"); !errors.Is(err, ErrCustomConversionListTooLarge) {
		t.Fatalf("err = %v, want ErrCustomConversionListTooLarge", err)
	}
}

// The bound is on rows too: one page of exactly the bound is listed, one row more fails.
func TestListCustomConversions_RowBound(t *testing.T) {
	const bound = customConversionListPageSize * customConversionListMaxPages
	rows := make([]string, bound+1)
	for i := range rows {
		rows[i] = `{"id":"` + strconv.Itoa(1000+i) + `"}`
	}
	srv, _ := customConversionPages(t, `{"data":[`+strings.Join(rows[:bound], ",")+`]}`)
	if got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777"); err != nil || len(got) != bound {
		t.Fatalf("got %d rows, %v; want %d", len(got), err, bound)
	}
	srv, _ = customConversionPages(t, `{"data":[`+strings.Join(rows, ",")+`]}`)
	if _, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777"); !errors.Is(err, ErrCustomConversionListTooLarge) {
		t.Fatalf("err = %v, want ErrCustomConversionListTooLarge", err)
	}
}

// A malformed account id is refused before any request.
func TestListCustomConversions_RefusesABadAccountIDLocally(t *testing.T) {
	srv, seen := customConversionPages(t)
	if _, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "777"); err == nil {
		t.Fatal("want an error for an account id without act_")
	}
	if n := len(seen()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
}

// Meta refusing the read is an error, never an empty list.
func TestListCustomConversions_UpstreamRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"Permissions error","type":"OAuthException","code":200}}`)
	}))
	defer srv.Close()
	got, err := audienceClient(srv.URL).ListCustomConversions(context.Background(), "act_777")
	if err == nil || got != nil {
		t.Fatalf("got %+v, %v; want an error and no list", got, err)
	}
}
