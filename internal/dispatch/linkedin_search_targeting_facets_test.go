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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The search-based targeting facets (#1015): schools, degrees, fieldsOfStudy, titlesPast,
// employersPast and followedCompanies, behind LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED.

const searchFacetsTargeting = `{"include":[{"skills":["urn:li:skill:1"]},{"schools":["urn:li:organization:1035"],"fieldsOfStudy":["urn:li:fieldOfStudy:100275"]}],"exclude":{"employersPast":["urn:li:organization:2"]}}`

// TestLinkedIn_SearchTargetingFacetsPreflight pins the create gate: refused by name while the flag
// is not exactly "true", accepted when on, and a targeting without them unaffected by the flag.
func TestLinkedIn_SearchTargetingFacetsPreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, flag, targeting, want string // want "" = accepted
	}{
		{"none named, flag off", "", `{"include":[{"skills":["urn:li:skill:1"]}]}`, ""},
		{"named, flag off", "", searchFacetsTargeting, "facet employersPast, fieldsOfStudy, schools disabled on this deployment (LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED"},
		{"flag not exactly true", "TRUE", searchFacetsTargeting, "disabled on this deployment"},
		{"named, flag on", "true", searchFacetsTargeting, ""},
		{"misspelled facet, flag off, not offered", "", `{"include":[{"school":["urn:li:organization:1"]}]}`, "accepted: audienceMatchingSegments, dynamicSegments, employers, groups, industries, interests, interfaceLocales, jobFunctions, seniorities, skills, staffCountRanges, titles"},
		{"bad value, flag on", "true", `{"include":[{"degrees":["urn:li:title:1"]}]}`, "is not urn:li:degree:<id>"},
		{"past titles with seniorities, flag on", "true", `{"include":[{"titlesPast":["urn:li:title:1"]},{"seniorities":["urn:li:seniority:3"]}]}`, "included titlesPast together with included seniorities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled, tc.flag)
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

// TestLinkedIn_SearchTargetingFacetsRefusedInDispatch drives the flag-off refusal through Dispatch:
// nothing may reach LinkedIn.
func TestLinkedIn_SearchTargetingFacetsRefusedInDispatch(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInTargetingConfig(searchFacetsTargeting))
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}

// TestLinkedIn_WriteTargeting_SearchFacetsBehindFlag pins the update gate: flag off, an update
// naming a search-based facet is refused by name and sends nothing; on, it is written.
func TestLinkedIn_WriteTargeting_SearchFacetsBehindFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	change := liTargetingChange()
	change.Include = []map[string][]string{{"skills": {"urn:li:skill:17"}}, {"followedCompanies": {"urn:li:organization:1035"}}}
	for _, flag := range []string{"", "true"} {
		t.Run("flag="+flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled, flag)
			d, api := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: liCampaignJSON()}})
			err := writeLITargeting(d, liTargetingRow(), change)
			if flag != "true" {
				if !errors.Is(err, domain.ErrTargetingRejected) || !strings.Contains(rejectedReason(err), "followedCompanies disabled on this deployment") {
					t.Fatalf("err = %v (reason %q), want a refusal naming followedCompanies", err, rejectedReason(err))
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
			if len(posts) != 1 || !strings.Contains(posts[0].Body, `urn:li:adTargetingFacet:followedCompanies`) || !strings.Contains(posts[0].Body, `urn:li:organization:1035`) {
				t.Fatalf("posts = %+v, want one write carrying followedCompanies", posts)
			}
		})
	}
}

// TestLinkedIn_ReadTargeting_SearchFacetsEditableOnlyWithFlag: a campaign targeting by a
// search-based facet is editable only where the update would accept it.
func TestLinkedIn_ReadTargeting_SearchFacetsEditableOnlyWithFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	body := strings.Replace(liTargetingCriteriaJSON, `"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]`,
		`"urn:li:adTargetingFacet:skills":["urn:li:skill:17"],"urn:li:adTargetingFacet:degrees":["urn:li:degree:700"]`, 1)
	for _, flag := range []string{"", "true"} {
		t.Run("flag="+flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled, flag)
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
			if rb.Editable || !strings.Contains(rb.NotEditableReason, "targets by degrees") || !strings.Contains(rb.NotEditableReason, constants.EnvLinkedInAdsSearchTargetingFacetsEnabled) {
				t.Errorf("Editable = %v, reason = %q, want degrees and the flag named", rb.Editable, rb.NotEditableReason)
			}
		})
	}
}
