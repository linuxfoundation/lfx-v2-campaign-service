// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestLinkedIn_LocationFacetPreflight pins linkedInConfig.locationFacet's synchronous 400s (#837).
func TestLinkedIn_LocationFacetPreflight(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"omitted", ``, ""},
		{"locations", `"locationFacet":"locations"`, ""},
		{"profileLocations", `"locationFacet":"profileLocations"`, ""},
		{"unknown value", `"locationFacet":"permanent"`, "linkedInConfig.locationFacet must be the string"},
		{"case variant", `"locationFacet":"ProfileLocations"`, "linkedInConfig.locationFacet must be the string"},
		{"empty", `"locationFacet":""`, "linkedInConfig.locationFacet must be the string"},
		{"null", `"locationFacet":null`, "linkedInConfig.locationFacet must be the string"},
		{"both as an array", `"locationFacet":["locations","profileLocations"]`, "linkedInConfig.locationFacet must be the string"},
		// Two case-variant keys decode as one field, the later overriding the earlier.
		{"two case-variant keys", `"locationFacet":"profileLocations","locationfacet":"locations"`, "more than one locationFacet key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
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

// TestLinkedIn_LocationFacetRefusedByDispatchSendsNothing: a job that skipped the pre-flight with a
// null facet is refused before any request, rather than read as omitted and created with locations.
func TestLinkedIn_LocationFacetRefusedByDispatchSendsNothing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(`"locationFacet":null`))
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}

// TestLinkedIn_LocationFacetReachesTheWire runs the create end to end against an httptest LinkedIn
// (#837): the campaign POST carries the geo URNs under exactly the chosen facet, and a
// permanent-only create records the facet in the service-owned result blob for the update lever.
func TestLinkedIn_LocationFacetReachesTheWire(t *testing.T) {
	for _, tc := range []struct {
		name, extra, wantKey, wantRecorded string
	}{
		{"omitted is locations", ``, "urn:li:adTargetingFacet:locations", ""},
		{"profileLocations", `"locationFacet":"profileLocations"`, "urn:li:adTargetingFacet:profileLocations", linkedin.FacetProfileLocations},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var campaignBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
					return
				}
				switch {
				case strings.Contains(r.URL.Path, "adCampaignGroups"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
				case strings.Contains(r.URL.Path, "adCampaigns"):
					raw, _ := io.ReadAll(r.Body)
					mu.Lock()
					campaignBody = string(raw)
					mu.Unlock()
					w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
					_, _ = io.WriteString(w, `{}`)
				case strings.Contains(r.URL.Path, "posts"):
					_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
				case strings.Contains(r.URL.Path, "creatives"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock))
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			mu.Lock()
			body := campaignBody
			mu.Unlock()
			if !strings.Contains(body, `"`+tc.wantKey+`":["urn:li:geo:103644278"]`) {
				t.Fatalf("campaign POST lacks %s with the geo URN: %s", tc.wantKey, body)
			}
			if strings.Count(body, "adTargetingFacet:locations")+strings.Count(body, "adTargetingFacet:profileLocations") != 1 {
				t.Errorf("campaign POST names a location facet more than once: %s", body)
			}
			got, err := linkedinRecordedLocationFacet(camp)
			if err != nil || got != tc.wantRecorded {
				t.Errorf("recorded location facet = %q, %v; want %q (result %s)", got, err, tc.wantRecorded, camp.Result)
			}
		})
	}
}

// TestLinkedIn_WriteTargeting_KeepsThePermanentOnlyFacet: the targeting update of a campaign created
// permanent-only sends its locations under profileLocations, from the result blob, not the
// caller-replaceable snapshot; a row recording an unknown facet is refused before any request.
func TestLinkedIn_WriteTargeting_KeepsThePermanentOnlyFacet(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	d, api := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: liCampaignJSON()}})
	row := liTargetingRow()
	row.Result = []byte(strings.TrimSuffix(liTargetingResult, "}") + `,"locationFacet":"profileLocations"}`)
	row.ConfigSnapshot = json.RawMessage(strings.TrimSuffix(liTargetingSnapshot, "}") + `,"locationFacet":"locations"}`)
	if err := writeLITargeting(d, row, liTargetingChange()); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	posts := liPosts(api.requests())
	if len(posts) != 1 || !strings.Contains(posts[0].Body, "adTargetingFacet:profileLocations") || strings.Contains(posts[0].Body, "adTargetingFacet:locations") {
		t.Fatalf("writes = %+v, want one write under profileLocations only", posts)
	}
	// The snapshot records the trusted facet sent, over the caller's stale "locations".
	if got := snapshotLocationFacet(t, row); got != `"profileLocations"` {
		t.Errorf("snapshot locationFacet = %s, want \"profileLocations\" (what LinkedIn was sent)", got)
	}

	// A default row whose caller-replaced snapshot claims permanent-only: the update sends
	// locations and the stale claim is cleared.
	d3, api3 := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: liCampaignJSON()}})
	plain := liTargetingRow()
	plain.ConfigSnapshot = json.RawMessage(strings.TrimSuffix(liTargetingSnapshot, "}") + `,"locationFacet":"profileLocations","LocationFacet":"profileLocations"}`)
	if err := writeLITargeting(d3, plain, liTargetingChange()); err != nil {
		t.Fatalf("WriteTargeting (default row): %v", err)
	}
	if posts := liPosts(api3.requests()); len(posts) != 1 || !strings.Contains(posts[0].Body, "adTargetingFacet:locations") || strings.Contains(posts[0].Body, "profileLocations") {
		t.Fatalf("writes = %+v, want one write under locations only", posts)
	}
	if got := snapshotLocationFacet(t, plain); got != "" {
		t.Errorf("snapshot locationFacet = %s, want it cleared for the default facet", got)
	}
	if strings.Contains(strings.ToLower(string(plain.ConfigSnapshot)), "locationfacet") {
		t.Errorf("snapshot keeps a case-variant location facet: %s", plain.ConfigSnapshot)
	}

	// A recorded facet that is present but not a location facet is refused before any request,
	// never defaulted to locations (which would move the campaign to recent locations).
	for _, recorded := range []string{`"permanent"`, `null`, `""`, `1`} {
		d2, api2 := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: liCampaignJSON()}})
		bad := liTargetingRow()
		bad.Result = []byte(strings.TrimSuffix(liTargetingResult, "}") + `,"locationFacet":` + recorded + `}`)
		if err := writeLITargeting(d2, bad, liTargetingChange()); !errors.Is(err, domain.ErrTargetingUnwritable) {
			t.Fatalf("recorded %s: WriteTargeting = %v, want ErrTargetingUnwritable", recorded, err)
		}
		if n := len(api2.requests()); n != 0 {
			t.Errorf("recorded %s: %d requests for a row recording an unusable facet", recorded, n)
		}
	}
}

// snapshotLocationFacet returns the raw locationFacet of a row's config snapshot, "" when absent.
func snapshotLocationFacet(t *testing.T, row *model.Campaign) string {
	t.Helper()
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(row.ConfigSnapshot, &snap); err != nil {
		t.Fatal(err)
	}
	return string(snap["locationFacet"])
}
