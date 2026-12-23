// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The list-based targeting facets (#1047): memberBehaviors, buyerGroups, companyCategory and
// growthRate, behind LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED.

const listFacetsTargeting = `{"include":[{"skills":["urn:li:skill:1"]},{"memberBehaviors":["urn:li:memberBehavior:2"],"growthRate":["urn:li:growthRate:(3,10)"]}],"exclude":{"companyCategory":["urn:li:organizationRankingList:1"]}}`

// TestLinkedIn_ListTargetingFacetsPreflight pins the create gate: refused by name while the flag is
// not exactly "true", accepted when on, and independent of the search-based facets' flag.
func TestLinkedIn_ListTargetingFacetsPreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, flag, searchFlag, targeting, want string // want "" = accepted
	}{
		{"none named, flag off", "", "", `{"include":[{"skills":["urn:li:skill:1"]}]}`, ""},
		{"named, flag off", "", "", listFacetsTargeting, "facet companyCategory, growthRate, memberBehaviors disabled on this deployment (LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED"},
		{"named, only the search flag on", "", "true", listFacetsTargeting, "LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED"},
		{"flag not exactly true", "TRUE", "", listFacetsTargeting, "disabled on this deployment"},
		{"named, flag on", "true", "", listFacetsTargeting, ""},
		{"bad value, flag on", "true", "", `{"include":[{"buyerGroups":["urn:li:buyerGroup:1"]}]}`, "is not urn:li:standardizedProductCategory:<id>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsListTargetingFacetsEnabled, tc.flag)
			t.Setenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled, tc.searchFlag)
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInTargetingConfig(tc.targeting))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want not applicable", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_ListTargetingFacetsRefusedInDispatch: flag off, nothing may reach LinkedIn.
func TestLinkedIn_ListTargetingFacetsRefusedInDispatch(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsListTargetingFacetsEnabled, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInTargetingConfig(listFacetsTargeting))
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}

// TestLinkedIn_WriteTargeting_ListFacetsBehindFlag pins the update gate.
func TestLinkedIn_WriteTargeting_ListFacetsBehindFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	change := liTargetingChange()
	change.Include = []map[string][]string{{"skills": {"urn:li:skill:17"}}, {"buyerGroups": {"urn:li:standardizedProductCategory:1031"}}}
	for _, flag := range []string{"", "true"} {
		t.Run("flag="+flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsListTargetingFacetsEnabled, flag)
			d, api := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: liCampaignJSON()}})
			err := writeLITargeting(d, liTargetingRow(), change)
			if flag != "true" {
				if !errors.Is(err, domain.ErrTargetingRejected) || !strings.Contains(rejectedReason(err), "buyerGroups disabled on this deployment") {
					t.Fatalf("err = %v (reason %q), want a refusal naming buyerGroups", err, rejectedReason(err))
				}
				if n := len(api.requests()); n != 0 {
					t.Fatalf("%d request(s) sent for a refusal decided locally", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("WriteTargeting: %v", err)
			}
			posts := liPosts(api.requests())
			if len(posts) != 1 || !strings.Contains(posts[0].Body, `urn:li:adTargetingFacet:buyerGroups`) || !strings.Contains(posts[0].Body, `urn:li:standardizedProductCategory:1031`) {
				t.Fatalf("posts = %+v, want one write carrying buyerGroups", posts)
			}
		})
	}
}

// TestLinkedIn_ReadTargeting_ListFacetsEditableOnlyWithFlag: a campaign targeting by a list facet
// is editable only where the update would accept it.
func TestLinkedIn_ReadTargeting_ListFacetsEditableOnlyWithFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	body := strings.Replace(liTargetingCriteriaJSON, `"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]`,
		`"urn:li:adTargetingFacet:skills":["urn:li:skill:17"],"urn:li:adTargetingFacet:growthRate":["urn:li:growthRate:(0,3)"]`, 1)
	for _, flag := range []string{"", "true"} {
		t.Run("flag="+flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsListTargetingFacetsEnabled, flag)
			rb, _, err := readLITargeting(t, liTargetingRow(), liCampaignWithTargeting(body))
			if err != nil {
				t.Fatalf("ReadTargeting: %v", err)
			}
			if flag == "true" {
				if !rb.Editable {
					t.Errorf("not editable with the flag on: %q", rb.NotEditableReason)
				}
				return
			}
			if rb.Editable || !strings.Contains(rb.NotEditableReason, "targets by growthRate") || !strings.Contains(rb.NotEditableReason, constants.EnvLinkedInAdsListTargetingFacetsEnabled) {
				t.Errorf("Editable = %v, reason = %q, want growthRate and the flag named", rb.Editable, rb.NotEditableReason)
			}
		})
	}
}

// TestLinkedIn_ListTargetingEntities: a list facet is read once from the adTargetingFacet finder
// (no query sent), cached whole, and an optional query filters the cached list locally.
func TestLinkedIn_ListTargetingEntities(t *testing.T) {
	srv, calls, last := linkedInTypeaheadServer(t, http.StatusOK,
		`{"elements":[{"urn":"urn:li:memberBehavior:2","name":"Mobile Users"},{"urn":"urn:li:memberBehavior:3","name":"iPhone Users"},{"urn":"urn:li:skill:1","name":"wrong facet"}]}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	rows, called, err := d.SearchTargetingEntities(context.Background(), "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "memberBehaviors"})
	if err != nil || !called || len(rows) != 2 {
		t.Fatalf("list = %+v (called %v, err %v), want the two member behaviors", rows, called, err)
	}
	if q, _ := last.Load().(string); !strings.Contains(q, "q=adTargetingFacet") || !strings.Contains(q, "facet=urn%3Ali%3AadTargetingFacet%3AmemberBehaviors") || strings.Contains(q, "query=") {
		t.Errorf("query string %s", q)
	}
	// A query filters the cached list by name, case-insensitive: no second request.
	got, called, err := d.SearchTargetingEntities(context.Background(), "other", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "memberBehaviors", Query: " IPHONE "})
	if err != nil || called || len(got) != 1 || got[0].URN != "urn:li:memberBehavior:3" || calls.Load() != 1 {
		t.Errorf("filtered = %+v (called %v, err %v, requests %d), want iPhone Users from the cache", got, called, err, calls.Load())
	}
	// A query that would be refused for a typeahead facet is refused here too.
	if _, _, err := d.SearchTargetingEntities(context.Background(), "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "memberBehaviors", Query: "x"}); !errors.Is(err, domain.ErrTargetingQueryInvalid) {
		t.Errorf("a one-character filter = %v, want ErrTargetingQueryInvalid", err)
	}
}

// An empty list (every entry dropped, say after a URN shape change) is not cached: the next read
// asks LinkedIn again rather than serving an empty picker for six hours.
func TestLinkedIn_ListTargetingEntities_EmptyNotCached(t *testing.T) {
	srv, calls, _ := linkedInTypeaheadServer(t, http.StatusOK, `{"elements":[{"urn":"urn:li:company:1","name":"wrong shape"}]}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	for i := range 2 {
		rows, called, err := d.SearchTargetingEntities(context.Background(), "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "companyCategory"})
		if err != nil || !called || len(rows) != 0 {
			t.Fatalf("read %d = %+v (called %v, err %v), want an empty uncached answer", i, rows, called, err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("%d requests, want 2: an empty list must not be cached", n)
	}
}

// Overlapping cold reads of one facet share a single LinkedIn call.
func TestLinkedIn_ListTargetingEntities_ConcurrentColdReadsShareOneCall(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"elements":[{"urn":"urn:li:growthRate:(0,3)","name":"0-3%"}]}`))
	}))
	t.Cleanup(srv.Close)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	const n = 5
	errs := make(chan error, n)
	var reported atomic.Int32
	for range n {
		go func() {
			rows, called, err := d.SearchTargetingEntities(context.Background(), "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "growthRate"})
			if err == nil && len(rows) != 1 {
				err = errors.New("want one row")
			}
			if called {
				reported.Add(1)
			}
			errs <- err
		}()
	}
	// Give every reader time to join the flight before LinkedIn answers.
	for deadline := time.Now().Add(2 * time.Second); calls.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("read: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("%d LinkedIn calls for %d overlapping cold reads, want 1", got, n)
	}
	// The shared read is reported as one upstream call, not one per waiter.
	if got := reported.Load(); got != 1 {
		t.Errorf("%d readers reported an upstream call for one shared read, want 1", got)
	}
}

// A reader that gives up while the shared read runs returns its own context error, and the read
// still completes and caches for the next reader. Run under -race: the giving-up path must not
// touch what the flight writes.
func TestLinkedIn_ListTargetingEntities_CanceledReaderLeavesTheReadRunning(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"elements":[{"urn":"urn:li:growthRate:(0,3)","name":"0-3%"}]}`))
	}))
	t.Cleanup(srv.Close)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, called, err := d.SearchTargetingEntities(ctx, "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "growthRate"}); !errors.Is(err, context.DeadlineExceeded) || !called {
		t.Fatalf("canceled reader = (called %v, err %v), want its deadline and called", called, err)
	}
	close(release)
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if rows, called, err := d.SearchTargetingEntities(context.Background(), "cncf", model.ProviderLinkedInAds, model.TargetingEntityQuery{Facet: "growthRate"}); err == nil && !called && len(rows) == 1 {
			if n := calls.Load(); n != 1 {
				t.Errorf("%d LinkedIn calls, want the one detached read", n)
			}
			return
		}
	}
	t.Fatal("the detached read never cached its answer")
}
