// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditTargetingFixture is a dispatcher on a stub Reddit API that answers each request with
// respond(path+query) and records it.
type redditTargetingFixture struct {
	d    *RedditDispatcher
	api  *httptest.Server
	mu   sync.Mutex
	hits []string
}

func newRedditTargetingFixture(t *testing.T, respond func(key string) string) *redditTargetingFixture {
	t.Helper()
	f := &redditTargetingFixture{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		f.mu.Lock()
		f.hits = append(f.hits, key)
		f.mu.Unlock()
		_, _ = io.WriteString(w, respond(key))
	}))
	t.Cleanup(api.Close)
	f.api = api
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	f.d = NewRedditDispatcher(fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
	return f
}

func (f *redditTargetingFixture) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hits...)
}

func sp(s string) *string { return &s }
func ip(n int) *int       { return &n }

func optionIDs(res *model.RedditTargetingOptions) string {
	ids := make([]string, 0, len(res.Options))
	for _, o := range res.Options {
		ids = append(ids, o.ID)
	}
	return fmt.Sprint(ids)
}

// Off, and for a search the client refuses, nothing is resolved or sent.
func TestReddit_SearchTargeting_RefusedBeforeAnyCall(t *testing.T) {
	f := newRedditTargetingFixture(t, func(string) string { return `{"data":[]}` })
	for _, tc := range []struct {
		name string
		flag string
		q    model.RedditTargetingQuery
		want error
	}{
		{"flag unset", "", model.RedditTargetingQuery{Kind: "interest"}, domain.ErrTargetingLookupUnsupported},
		{"flag not exactly true", "TRUE", model.RedditTargetingQuery{Kind: "interest"}, domain.ErrTargetingLookupUnsupported},
		{"location without country", "true", model.RedditTargetingQuery{Kind: "location"}, domain.ErrTargetingQueryInvalid},
		{"interest with country", "true", model.RedditTargetingQuery{Kind: "interest", Country: sp("US")}, domain.ErrTargetingQueryInvalid},
		{"blank query", "true", model.RedditTargetingQuery{Kind: "interest", Query: sp(" ")}, domain.ErrTargetingQueryInvalid},
		{"limit over the cap", "true", model.RedditTargetingQuery{Kind: "interest", Limit: ip(101)}, domain.ErrTargetingQueryInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTargetingLookupEnabled, tc.flag)
			res, called, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, tc.q)
			if res != nil || called || !errors.Is(err, tc.want) {
				t.Fatalf("(%v, %v, %v), want %v and no call", res, called, err, tc.want)
			}
		})
	}
	if hits := f.seen(); len(hits) != 0 {
		t.Fatalf("a refused search contacted Reddit: %v", hits)
	}
}

// A location query reads the country listing and the cities_search answer, keeps the listing's
// regions and DMAs whose name matches, then Reddit's cities, de-duplicated, postal codes dropped.
// Each read records itself, so called stays false.
func TestReddit_SearchTargeting_LocationWithQueryMergesBothReads(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	const listing = `{"data":[
		{"id":"US","name":"United States","country":"US"},
		{"id":"US-VA","name":"Virginia","country":"US","region":"VA"},
		{"id":"US-WV","name":"West Virginia","country":"US","region":"WV"},
		{"id":"US-TX","name":"Texas","country":"US","region":"TX"},
		{"id":"573","name":"Roanoke-Lynchburg, Virginia","country":"US","dma":573},
		{"id":"US:4744709","name":"Arlington, Virginia, United States","country":"US","region":"VA"},
		{"id":"US-22201","name":"Virginia 22201","country":"US","postal_code":"22201"}
	]}`
	const cities = `{"data":[
		{"id":"US:4744709","name":"Arlington, Virginia, United States","country":"US","region":"VA"},
		{"id":"US:4791259","name":"Virginia Beach, Virginia, United States","country":"US","region":"VA","dma":544}
	]}`
	f := newRedditTargetingFixture(t, func(key string) string {
		if key == "/api/v3/targeting/geolocations?country=US" {
			return listing
		}
		return cities
	})
	rec := &upstreamRecords{}
	res, called, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds,
		model.RedditTargetingQuery{Kind: "location", Country: sp("us"), Query: sp(" virginia ")})
	if err != nil || called {
		t.Fatalf("called=%v err=%v, want no error and called=false", called, err)
	}
	if errs := rec.get(); len(errs) != 2 || errs[0] != nil || errs[1] != nil {
		t.Fatalf("recorded %v, want two successful reads", errs)
	}
	// The listing's city is not name-matched (cities come from cities_search), so Arlington
	// appears once, from the cities answer.
	if got := optionIDs(res); got != "[US-VA US-WV 573 US:4744709 US:4791259]" || res.Truncated {
		t.Fatalf("options = %s truncated=%v", got, res.Truncated)
	}
	kinds := map[string]string{}
	for _, o := range res.Options {
		kinds[o.ID] = o.Kind
		if o.Country != "US" {
			t.Errorf("%s: country %q", o.ID, o.Country)
		}
	}
	if kinds["US-VA"] != "region" || kinds["573"] != "dma" || kinds["US:4791259"] != "city" {
		t.Errorf("kinds = %v", kinds)
	}
	if o := res.Options[4]; o.DMA == nil || *o.DMA != 544 || o.Region != "VA" {
		t.Errorf("Virginia Beach = %+v", o)
	}
	want := []string{"/api/v3/targeting/geolocations?country=US", "/api/v3/targeting/geolocations?cities_search=virginia&country=US"}
	if hits := f.seen(); fmt.Sprint(hits) != fmt.Sprint(want) {
		t.Errorf("requests = %v, want %v", hits, want)
	}
}

// With no query a location search is one read: the country's listing, bounded by limit.
func TestReddit_SearchTargeting_LocationWithoutQueryIsOneRead(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	f := newRedditTargetingFixture(t, func(string) string {
		return `{"data":[{"id":"CA","name":"Canada"},{"id":"CA-ON","name":"Ontario"},{"id":"CA:6167865","name":"Toronto, Ontario, Canada"}]}`
	})
	res, called, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds,
		model.RedditTargetingQuery{Kind: "location", Country: sp("CA"), Limit: ip(2)})
	if err != nil || called || optionIDs(res) != "[CA CA-ON]" || !res.Truncated {
		t.Fatalf("(%v, %v, %v)", res, called, err)
	}
	if hits := f.seen(); len(hits) != 1 || hits[0] != "/api/v3/targeting/geolocations?country=CA" {
		t.Errorf("requests = %v", hits)
	}
}

// An answer the client cannot believe fails the search with nothing partial, recorded as a failed
// call, and is not cached: the next search reads the listing again.
func TestReddit_SearchTargeting_UntrustedAnswerFails(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	f := newRedditTargetingFixture(t, func(string) string {
		return `{"data":[{"id":"US-VA","name":"Virginia"},{"id":"US-VA","name":"Virginia"}]}`
	})
	rec := &upstreamRecords{}
	q := model.RedditTargetingQuery{Kind: "location", Country: sp("US")}
	res, called, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds, q)
	if res != nil || called || !errors.Is(err, reddit.ErrTargetingListMalformed) {
		t.Fatalf("(%v, %v, %v), want nil, not called, ErrTargetingListMalformed", res, called, err)
	}
	if errs := rec.get(); len(errs) != 1 || errs[0] == nil {
		t.Fatalf("recorded %v, want one failure", errs)
	}
	if _, _, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, q); err == nil || len(f.seen()) != 2 {
		t.Fatalf("second search: err=%v after %d requests, want a fresh read that fails again", err, len(f.seen()))
	}
}

// A country's listing is read once per TTL (#884): further searches in that country, with or
// without a query, make only their cities_search read; another country has its own entry; past
// the TTL the listing is read again.
func TestReddit_SearchTargeting_CountryListingIsCachedPerCountry(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	f := newRedditTargetingFixture(t, func(key string) string {
		switch key {
		case "/api/v3/targeting/geolocations?country=US":
			return `{"data":[{"id":"US","name":"United States"},{"id":"US-VA","name":"Virginia","dma":573}]}`
		case "/api/v3/targeting/geolocations?country=CA":
			return `{"data":[{"id":"CA","name":"Canada"},{"id":"CA-ON","name":"Ontario"}]}`
		}
		return `{"data":[{"id":"US:4791259","name":"Virginia Beach, Virginia, United States"}]}`
	})
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	f.d.geolocationListingCache().now = func() time.Time { return now }
	rec := &upstreamRecords{}
	search := func(country string, q *string) *model.RedditTargetingOptions {
		t.Helper()
		res, called, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds,
			model.RedditTargetingQuery{Kind: "location", Country: sp(country), Query: q})
		if err != nil || called {
			t.Fatalf("search %s: called=%v err=%v, want no error and called=false", country, called, err)
		}
		return res
	}
	const usListing, usCities, caListing = "/api/v3/targeting/geolocations?country=US",
		"/api/v3/targeting/geolocations?cities_search=vir&country=US", "/api/v3/targeting/geolocations?country=CA"

	if got := optionIDs(search("US", sp("vir"))); got != "[US-VA US:4791259]" {
		t.Fatalf("first search = %s", got)
	}
	if got := optionIDs(search("us", sp("vir"))); got != "[US-VA US:4791259]" {
		t.Fatalf("cached search = %s", got)
	}
	if got := optionIDs(search("US", nil)); got != "[US US-VA]" {
		t.Fatalf("cached listing = %s", got)
	}
	search("CA", nil)
	want := []string{usListing, usCities, usCities, caListing}
	if hits := f.seen(); fmt.Sprint(hits) != fmt.Sprint(want) {
		t.Fatalf("within the TTL: requests = %v, want %v", hits, want)
	}
	if n := len(rec.get()); n != len(want) {
		t.Fatalf("recorded %d reads, want one per request (%d)", n, len(want))
	}
	now = now.Add(redditGeolocationListingTTL)
	search("US", nil)
	if hits := f.seen(); len(hits) != 5 || hits[4] != usListing {
		t.Fatalf("after the TTL: requests = %v, want a fresh listing read", hits)
	}
}

// The listing cache sits after credential resolution: once a project with a working credential
// has warmed it, a project whose credential cannot be resolved is still refused with the
// resolver's error, and nothing is read from the cache or Reddit on its behalf.
func TestReddit_SearchTargeting_CachedListingStillNeedsACredential(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	f := newRedditTargetingFixture(t, func(string) string {
		return `{"data":[{"id":"US","name":"United States"},{"id":"US-VA","name":"Virginia"}]}`
	})
	q := model.RedditTargetingQuery{Kind: "location", Country: sp("US")}
	if _, _, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, q); err != nil {
		t.Fatalf("warming search: %v", err)
	}
	if _, ok := f.d.geolocationListingCache().get("US"); !ok {
		t.Fatal("the warming search did not cache the listing")
	}
	warmed := len(f.seen())

	boom := errors.New("connection store unavailable")
	f.d.creds = newCredsSource(fakeConnReader{err: boom}, identityEncryptor{})
	rec := &upstreamRecords{}
	res, called, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "other-project", model.ProviderRedditAds, q)
	if res != nil || called || !errors.Is(err, boom) {
		t.Fatalf("(%v, %v, %v), want the resolver's error and no result", res, called, err)
	}
	if n := len(f.seen()); n != warmed {
		t.Fatalf("%d Reddit request(s) after the refusal, want none", n-warmed)
	}
	if errs := rec.get(); len(errs) != 0 {
		t.Fatalf("recorded %v for a refused search, want nothing", errs)
	}
}

// A cached listing hands each search its own copy: a caller that changes the rows it got changes
// neither the cache nor another search's answer.
func TestRedditTaxonomyCache_ListingIsCopied(t *testing.T) {
	c := newRedditTaxonomyCache(time.Minute, cloneGeolocationListing)
	dma := int64(573)
	c.put("US", redditGeolocationListing{rows: []reddit.Geolocation{{ID: "US-VA", Name: "Virginia", DMA: &dma}}})
	dma = 1
	got, ok := c.get("US")
	if !ok || *got.rows[0].DMA != 573 {
		t.Fatalf("get = (%+v, %v), want the value put", got, ok)
	}
	got.rows[0].Name = "changed"
	*got.rows[0].DMA = 2
	again, _ := c.get("US")
	if again.rows[0].Name != "Virginia" || *again.rows[0].DMA != 573 {
		t.Fatalf("the cache changed through a returned copy: %+v", again.rows[0])
	}
}

// A listing still paging at its cap is answered, marked truncated, but not cached: the next search
// reads it again.
func TestReddit_SearchTargeting_CutListingIsNotCached(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	var page atomic.Int32
	var api *httptest.Server
	f := newRedditTargetingFixture(t, func(key string) string {
		n := page.Add(1)
		// Every page names a next page that keeps the country: the read stops at its cap.
		return fmt.Sprintf(`{"data":[{"id":"US-R%04d","name":"Region %d"}],"pagination":{"next_url":"%s/api/v3/targeting/geolocations?country=US&page=%d"}}`,
			n, n, api.URL, n+1)
	})
	api = f.api
	q := model.RedditTargetingQuery{Kind: "location", Country: sp("US")}
	res, _, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, q)
	if err != nil || !res.Truncated {
		t.Fatalf("(%+v, %v), want a truncated answer", res, err)
	}
	first := len(f.seen())
	if _, ok := f.d.geolocationListingCache().get("US"); ok {
		t.Fatal("a cut listing was cached")
	}
	if _, _, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, q); err != nil || len(f.seen()) != 2*first {
		t.Fatalf("second search: err=%v, %d requests after %d, want the listing read again", err, len(f.seen()), first)
	}
}

// Concurrent searches in one country share one listing walk; each then makes its own cities read.
func TestReddit_SearchTargeting_ConcurrentListingMissesShareOneWalk(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	release := make(chan struct{})
	var releaseOnce sync.Once
	f := newRedditTargetingFixture(t, func(key string) string {
		if key == "/api/v3/targeting/geolocations?country=US" {
			<-release
			return `{"data":[{"id":"US-VA","name":"Virginia"}]}`
		}
		return `{"data":[]}`
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	joined := make(chan struct{}, 16)
	f.d.geoListingFlightJoined = func() { joined <- struct{}{} }
	const callers = 6
	errs := make(chan error, callers)
	for range callers {
		go func() {
			res, _, err := f.d.SearchRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds,
				model.RedditTargetingQuery{Kind: "location", Country: sp("US"), Query: sp("vir")})
			if err == nil && optionIDs(res) != "[US-VA]" {
				err = fmt.Errorf("options = %s", optionIDs(res))
			}
			errs <- err
		}()
	}
	awaitJoins(t, joined, callers)
	releaseOnce.Do(func() { close(release) })
	for range callers {
		if err := <-errs; err != nil {
			t.Errorf("caller: %v", err)
		}
	}
	listings := 0
	for _, h := range f.seen() {
		if h == "/api/v3/targeting/geolocations?country=US" {
			listings++
		}
	}
	if listings != 1 || len(f.seen()) != 1+callers {
		t.Fatalf("requests = %v, want one shared listing read and one cities read per caller", f.seen())
	}
}

// awaitJoins waits until n callers have registered with the interest singleflight.
func awaitJoins(t *testing.T, joined <-chan struct{}, n int) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for i := 0; i < n; i++ {
		select {
		case <-joined:
		case <-timeout:
			t.Fatalf("%d of %d callers registered with the interest walk", i, n)
		}
	}
}

// upstreamRecords counts the calls a searcher records itself through the context recorder.
type upstreamRecords struct {
	mu   sync.Mutex
	errs []error
}

func (r *upstreamRecords) ctx(parent context.Context) context.Context {
	return service.WithUpstreamCallRecorder(parent, func(err error, _ time.Duration) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.errs = append(r.errs, err)
	})
}

func (r *upstreamRecords) get() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.errs...)
}

// The interest list is read once per TTL; a search within it makes no request; it is filtered by
// name and sorted; past the TTL it is read again. Each walk records itself once, so called stays
// false.
func TestReddit_SearchTargeting_InterestListIsCached(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	f := newRedditTargetingFixture(t, func(string) string {
		return `{"data":[{"id":"technology_v3","name":"Technology"},{"id":"programming_v3","name":"programming"},{"id":"animals_v2","name":"Animals"},{"id":"biotech_v1","name":"Biotech"}]}`
	})
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	f.d.interestCache().now = func() time.Time { return now }
	rec := &upstreamRecords{}

	search := func(q *string, limit *int) *model.RedditTargetingOptions {
		t.Helper()
		res, called, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds,
			model.RedditTargetingQuery{Kind: "interest", Query: q, Limit: limit})
		if err != nil || called {
			t.Fatalf("search: called=%v err=%v, want no error and called=false", called, err)
		}
		return res
	}
	res := search(sp("TECH"), nil)
	if optionIDs(res) != "[biotech_v1 technology_v3]" || res.Truncated || res.Options[0].Kind != "" || len(rec.get()) != 1 {
		t.Fatalf("first search: %+v, %d recorded", res, len(rec.get()))
	}
	res = search(nil, ip(2))
	if optionIDs(res) != "[animals_v2 biotech_v1]" || !res.Truncated {
		t.Fatalf("cached search: %+v", res)
	}
	if n, r := len(f.seen()), len(rec.get()); n != 1 || r != 1 {
		t.Fatalf("within the TTL: %d requests, %d recorded, want 1 and 1", n, r)
	}
	now = now.Add(redditInterestTTL)
	if search(sp("anim"), nil); len(f.seen()) != 2 || len(rec.get()) != 2 {
		t.Fatalf("after the TTL: %d requests, %d recorded, want a fresh, recorded read", len(f.seen()), len(rec.get()))
	}
}

// A failed interest read is not cached, and is recorded as the failure it was: the next search
// tries again.
func TestReddit_SearchTargeting_FailedInterestReadIsNotCached(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	var body atomic.Value
	body.Store(`{"data":[{"id":"bad id","name":"Animals"}]}`)
	f := newRedditTargetingFixture(t, func(string) string { return body.Load().(string) })
	rec := &upstreamRecords{}
	q := model.RedditTargetingQuery{Kind: "interest"}
	if _, _, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds, q); !errors.Is(err, reddit.ErrTargetingListMalformed) {
		t.Fatalf("err=%v", err)
	}
	body.Store(`{"data":[{"id":"animals_v2","name":"Animals"}]}`)
	res, _, err := f.d.SearchRedditTargeting(rec.ctx(context.Background()), "cncf", model.ProviderRedditAds, q)
	if err != nil || optionIDs(res) != "[animals_v2]" {
		t.Fatalf("(%v, %v)", res, err)
	}
	if errs := rec.get(); len(errs) != 2 || errs[0] == nil || errs[1] != nil {
		t.Fatalf("recorded %v, want a failure then a success", errs)
	}
}

// Concurrent cache misses share one GET /targeting/interests walk: every caller gets the list. A
// caller whose ctx ends stops waiting without failing the shared walk for the others, and the walk
// is recorded once, as the success it was, though the caller that started it gave up.
func TestReddit_SearchTargeting_ConcurrentInterestMissesShareOneWalk(t *testing.T) {
	t.Setenv(constants.EnvRedditTargetingLookupEnabled, "true")
	release := make(chan struct{})
	var releaseOnce sync.Once
	f := newRedditTargetingFixture(t, func(string) string {
		<-release
		return `{"data":[{"id":"animals_v2","name":"Animals"}]}`
	})
	// Registered after the fixture, so it runs before the fixture's api.Close even if an
	// assertion below fails first: a handler still blocked on release would hang Close.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	// Every caller signals once its call is registered with the singleflight; the walk cannot end
	// before release, so a registered waiter has joined the starting caller's walk.
	joined := make(chan struct{}, 16)
	f.d.interestsFlightJoined = func() { joined <- struct{}{} }
	q := model.RedditTargetingQuery{Kind: "interest"}

	// The first caller starts the walk, then gives up while it is still in flight.
	leaderRec, waiterRec := &upstreamRecords{}, &upstreamRecords{}
	firstCtx, cancelFirst := context.WithCancel(leaderRec.ctx(context.Background()))
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := f.d.SearchRedditTargeting(firstCtx, "cncf", model.ProviderRedditAds, q)
		firstDone <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); len(f.seen()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the walk never started")
		}
	}

	const waiters = 8
	var wg sync.WaitGroup
	var calledCount atomic.Int32
	errs := make(chan error, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, called, err := f.d.SearchRedditTargeting(waiterRec.ctx(context.Background()), "cncf", model.ProviderRedditAds, q)
			if called {
				calledCount.Add(1)
			}
			if err == nil && optionIDs(res) != "[animals_v2]" {
				err = fmt.Errorf("options = %s", optionIDs(res))
			}
			errs <- err
		}()
	}
	awaitJoins(t, joined, 1+waiters) // the starting caller and every waiter
	cancelFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: err = %v, want context.Canceled", err)
	}
	releaseOnce.Do(func() { close(release) })
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("waiter: %v", err)
		}
	}
	if hits := f.seen(); len(hits) != 1 {
		t.Fatalf("requests = %v, want one shared walk", hits)
	}
	if n := calledCount.Load(); n != 0 {
		t.Errorf("%d waiter(s) reported called; the walk records itself", n)
	}
	if errs := leaderRec.get(); len(errs) != 1 || errs[0] != nil {
		t.Errorf("starting caller's recorder got %v, want one success though it gave up", errs)
	}
	if errs := waiterRec.get(); len(errs) != 0 {
		t.Errorf("waiters recorded %v, want nothing: they shared the walk", errs)
	}
}

// A failure of the starting caller's credential (here a 401) is not shared: the waiter reads the
// list itself with its own client and caches it. Any other failure is shared: a 429 whose reset is
// past the client's wait cap, and a 403, which leaves the shared token in place, so retrying it
// would only repeat the refusal. The waiter returns it without a read of its own.
func TestRedditInterests_WaiterFallsBackOnlyForACredentialFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		retryAfter   string
		wantFallback bool
	}{
		{"shared 401 falls back", http.StatusUnauthorized, "", true},
		{"shared 429 is returned", http.StatusTooManyRequests, "3600", false},
		{"shared 403 is returned", http.StatusForbidden, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newClient := func(t *testing.T, h http.HandlerFunc) *reddit.Client {
				t.Helper()
				api := httptest.NewServer(h)
				t.Cleanup(api.Close)
				tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
				}))
				t.Cleanup(tok.Close)
				return reddit.NewClient(reddit.Credentials{ClientID: "cid", ClientSecret: "sec", RefreshToken: "rt"}, reddit.AccountConfig{},
					reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
			}
			release := make(chan struct{})
			var releaseOnce sync.Once
			var leaderHits, waiterHits atomic.Int32
			leader := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				leaderHits.Add(1)
				<-release
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{}`)
			})
			waiter := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				waiterHits.Add(1)
				_, _ = io.WriteString(w, `{"data":[{"id":"animals_v2","name":"Animals"}]}`)
			})
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) }) // before the servers' Close
			joined := make(chan struct{}, 4)
			d := &RedditDispatcher{interestsFlightJoined: func() { joined <- struct{}{} }}
			leaderRec, waiterRec := &upstreamRecords{}, &upstreamRecords{}

			leaderDone := make(chan error, 1)
			go func() {
				_, err := d.redditInterests(leaderRec.ctx(context.Background()), leader)
				leaderDone <- err
			}()
			for deadline := time.Now().Add(5 * time.Second); leaderHits.Load() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the leader's walk never started")
				}
			}
			type result struct {
				rows []reddit.Interest
				err  error
			}
			waiterDone := make(chan result, 1)
			go func() {
				rows, err := d.redditInterests(waiterRec.ctx(context.Background()), waiter)
				waiterDone <- result{rows, err}
			}()
			// The leader's walk is blocked on release, so once both calls are registered the waiter
			// has joined it: the waiter's outcome below is the shared read's.
			awaitJoins(t, joined, 2)
			releaseOnce.Do(func() { close(release) })

			if err := <-leaderDone; err == nil {
				t.Fatal("leader: want its own walk's error")
			}
			got := <-waiterDone
			if !tc.wantFallback {
				if got.err == nil || got.rows != nil || waiterHits.Load() != 0 || len(waiterRec.get()) != 0 {
					t.Fatalf("waiter: (%v, %v) after %d reads of its own, want the shared error and no read", got.rows, got.err, waiterHits.Load())
				}
				if _, ok := d.interestCache().get(redditInterestsFlightKey); ok {
					t.Error("a failed walk was cached")
				}
				return
			}
			if got.err != nil || len(got.rows) != 1 || got.rows[0].ID != "animals_v2" {
				t.Fatalf("waiter: (%v, %v), want the list from its own client", got.rows, got.err)
			}
			if n := waiterHits.Load(); n != 1 {
				t.Errorf("waiter's client read %d times, want 1", n)
			}
			if cached, ok := d.interestCache().get(redditInterestsFlightKey); !ok || len(cached) != 1 {
				t.Errorf("cache = (%v, %v), want the waiter's list", cached, ok)
			}
			if l, w := leaderRec.get(), waiterRec.get(); len(l) != 1 || l[0] == nil || len(w) != 1 || w[0] != nil {
				t.Errorf("recorded leader %v, waiter %v; want one failure and one success", l, w)
			}
		})
	}
}

// Interests match and sort with case folded (σ and ς are one letter), and names that differ only
// in case are ordered by id.
func TestFilterRedditInterests_FoldsCaseAndBreaksTiesByID(t *testing.T) {
	rows := []reddit.Interest{
		{ID: "rhodes_b", Name: "ΡΌΔΟΣ"},
		{ID: "tech_b", Name: "TECH"},
		{ID: "rhodes_a", Name: "Ρόδος"},
		{ID: "tech_a", Name: "tech"},
	}
	got, _ := filterRedditInterests(rows, "ρόδοσ", 10)
	if ids := optionIDs(&model.RedditTargetingOptions{Options: got}); ids != "[rhodes_a rhodes_b]" {
		t.Errorf("sigma query matched %s, want both spellings, ordered by id", ids)
	}
	got, _ = filterRedditInterests(rows, "", 10)
	if ids := optionIDs(&model.RedditTargetingOptions{Options: got}); ids != "[tech_a tech_b rhodes_a rhodes_b]" {
		t.Errorf("order = %s, want case-only ties by id", ids)
	}
}

func TestMergeRedditLocations(t *testing.T) {
	g := func(id, name, kind string) reddit.Geolocation {
		return reddit.Geolocation{ID: id, Name: name, Kind: kind, Country: "US"}
	}
	listing := []reddit.Geolocation{
		g("US-VA", "Virginia", "region"), g("US-TX", "Texas", "region"), g("573", "Roanoke, Virginia", "dma"),
		g("US:1", "Richmond, Virginia", "city"),
	}
	cities := []reddit.Geolocation{g("US:2", "Norfolk, Virginia", "city"), g("US-VA", "Virginia", "region"), g("US-TX", "Texas", "region")}
	for _, tc := range []struct {
		name          string
		query         string
		limit         int
		want          string
		wantTruncated bool
	}{
		{"no query is the listing", "", 25, "[US-VA US-TX 573 US:1]", false},
		{"no query, cut at limit", "", 3, "[US-VA US-TX 573]", true},
		{"query matches regions and dmas from the listing, then only cities from cities_search", "virginia", 25, "[US-VA 573 US:2]", false},
		{"query, cut at limit", "virginia", 2, "[US-VA 573]", true},
		{"query matching nothing", "ohio", 25, "[US:2]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, truncated := mergeRedditLocations(listing, cities, tc.query, tc.limit)
			if got == nil || optionIDs(&model.RedditTargetingOptions{Options: got}) != tc.want || truncated != tc.wantTruncated {
				t.Fatalf("got %v truncated=%v, want %s truncated=%v", got, truncated, tc.want, tc.wantTruncated)
			}
		})
	}
}
