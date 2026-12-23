// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ─── targeting readback (#851) ───

// liTargetingCriteriaJSON is the targetingCriteria a custom-targeting create sends for
// liTargetingRow (geo first, the caller's clauses, the staff exclusion merged into exclude).
const liTargetingCriteriaJSON = `"targetingCriteria":{"include":{"and":[` +
	`{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:103644278"]}},` +
	`{"or":{"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]}},` +
	`{"or":{"urn:li:adTargetingFacet:interfaceLocales":["urn:li:locale:en_US"]}}]},` +
	`"exclude":{"or":{"urn:li:adTargetingFacet:employers":["urn:li:organization:1337","urn:li:organization:208777"]}}},` +
	`"locale":{"country":"US","language":"en"},`

func liCampaignWithTargeting(criteria string) string {
	return liCampaignJSON(replace(`"name":`, criteria+`"name":`))
}

func readLITargeting(t *testing.T, row *model.Campaign, body string) (*model.CampaignTargetingReadback, []budgetRequest, error) {
	t.Helper()
	d, api := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: body}})
	rb, err := d.ReadTargeting(context.Background(), "proj", model.ProviderLinkedInAds, row)
	return rb, api.requests(), err
}

func TestLinkedIn_ReadTargeting_ReturnsTheUpdateShapeWithOneGET(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	rb, reqs, err := readLITargeting(t, liTargetingRow(), liCampaignWithTargeting(liTargetingCriteriaJSON))
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != liCampaignPath {
		t.Fatalf("requests = %+v, want exactly the campaign GET", reqs)
	}
	want := &model.CampaignTargetingReadback{
		PlatformCampaignID: "777",
		GeoTargets:         []string{"urn:li:geo:103644278"},
		LocationFacet:      linkedin.FacetLocations,
		Include:            []map[string][]string{{"skills": {"urn:li:skill:17"}}, {"interfaceLocales": {"urn:li:locale:en_US"}}},
		Exclude:            map[string][]string{"employers": {"urn:li:organization:1337"}},
		InterfaceLocales:   []string{"urn:li:locale:en_US"},
		CampaignLocale:     "en_US",
		EmployerExclusions: []string{"urn:li:organization:208777"},
		Editable:           true,
	}
	if !reflect.DeepEqual(rb, want) {
		t.Errorf("readback =\n %+v\nwant\n %+v", rb, want)
	}
}

// The readback is what WriteTargeting accepts: sent back unchanged, the write carries the same
// criteria LinkedIn already holds.
func TestLinkedIn_ReadTargeting_RoundTripsThroughWriteTargeting(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	body := liCampaignWithTargeting(liTargetingCriteriaJSON)
	rb, _, err := readLITargeting(t, liTargetingRow(), body)
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	d, api := liLeverDispatcher(t, map[string]settingsRoute{liCampaignPath: {status: 200, body: body}})
	change := model.TargetingChange{Include: rb.Include, Exclude: rb.Exclude, GeoTargets: rb.GeoTargets}
	if err := writeLITargeting(d, liTargetingRow(), change); err != nil {
		t.Fatalf("WriteTargeting of the readback: %v", err)
	}
	posts := liPosts(api.requests())
	if len(posts) != 1 {
		t.Fatalf("posts = %+v", posts)
	}
	var sent struct {
		Patch struct {
			Set struct {
				TargetingCriteria any `json:"targetingCriteria"`
			} `json:"$set"`
		} `json:"patch"`
	}
	var held struct {
		TargetingCriteria any `json:"targetingCriteria"`
	}
	if err := json.Unmarshal([]byte(posts[0].Body), &sent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &held); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent.Patch.Set.TargetingCriteria, held.TargetingCriteria) {
		t.Errorf("write sent %v\nwant the criteria LinkedIn holds %v", sent.Patch.Set.TargetingCriteria, held.TargetingCriteria)
	}
}

func TestLinkedIn_ReadTargeting_SaysWhyItIsNotEditable(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "true")
	adopted := liTargetingRow()
	adopted.Result = []byte(`{"accountId":"123456789","adopted":true,"employerExclusions":[]}`)
	unrecorded := liTargetingRow()
	unrecorded.Result = liRow().Result
	permanent := liTargetingRow()
	permanent.Result = []byte(`{"accountId":"123456789","employerExclusions":["urn:li:organization:208777"],"locationFacet":"profileLocations"}`)
	badFacet := liTargetingRow()
	badFacet.Result = []byte(`{"accountId":"123456789","employerExclusions":["urn:li:organization:208777"],"locationFacet":"everywhere"}`)
	refused := strings.Replace(liTargetingCriteriaJSON, `"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]`,
		`"urn:li:adTargetingFacet:titles":["urn:li:title:1"],"urn:li:adTargetingFacet:seniorities":["urn:li:seniority:3"]`, 1)
	extraFacet := strings.Replace(liTargetingCriteriaJSON, `"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]`,
		`"urn:li:adTargetingFacet:skills":["urn:li:skill:17"],"urn:li:adTargetingFacet:ageRanges":["urn:li:ageRange:(25,34)"]`, 1)
	canceled := func(s string) string { return strings.Replace(s, `"status":"ACTIVE"`, `"status":"CANCELED"`, 1) }
	noStatus := func(s string) string { return strings.Replace(s, `"status":"ACTIVE",`, ``, 1) }
	noAccount := func(s string) string {
		return strings.Replace(s, `"account":"urn:li:sponsoredAccount:123456789",`, ``, 1)
	}
	for _, tc := range []struct {
		name, body, reason string
		row                *model.Campaign
		mutate             func(string) string
	}{
		{"terminal", liTargetingCriteriaJSON, "CANCELED on LinkedIn", liTargetingRow(), canceled},
		{"status unreported", liTargetingCriteriaJSON, "did not report this campaign's status", liTargetingRow(), noStatus},
		{"account unreported", liTargetingCriteriaJSON, "did not report this campaign's ad account", liTargetingRow(), noAccount},
		{"adopted", liTargetingCriteriaJSON, "adopted", adopted, nil},
		{"no recorded exclusions", liTargetingCriteriaJSON, "employer exclusions", unrecorded, nil},
		{"facet differs from recorded", liTargetingCriteriaJSON, "by locations, but an update would send them as profileLocations", permanent, nil},
		{"unknown recorded facet", liTargetingCriteriaJSON, "location facet this service does not send", badFacet, nil},
		{"create-only facet (#975)", extraFacet, "targets by ageRanges, which the targeting update does not carry", liTargetingRow(), nil},
		{"combination the update refuses", refused, "an update would refuse this targeting as read: LinkedIn does not accept included titles", liTargetingRow(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := liCampaignWithTargeting(tc.body)
			if tc.mutate != nil {
				body = tc.mutate(body)
			}
			rb, _, err := readLITargeting(t, tc.row, body)
			if err != nil {
				t.Fatalf("ReadTargeting: %v", err)
			}
			if rb.Editable || !strings.Contains(rb.NotEditableReason, tc.reason) {
				t.Errorf("Editable = %v, reason = %q, want it to name %q", rb.Editable, rb.NotEditableReason, tc.reason)
			}
		})
	}
	// The deployment gate off: the update would answer 400, so the readback is not editable.
	t.Setenv(constants.EnvLinkedInAdsTargetingUpdateEnabled, "")
	rb, _, err := readLITargeting(t, liTargetingRow(), liCampaignWithTargeting(liTargetingCriteriaJSON))
	if err != nil || rb.Editable || !strings.Contains(rb.NotEditableReason, constants.EnvLinkedInAdsTargetingUpdateEnabled) {
		t.Errorf("gate off: err = %v, editable = %v, reason = %q", err, rb.Editable, rb.NotEditableReason)
	}
	// Without recorded exclusions nothing is stripped: the exclude is reported as LinkedIn holds it.
	rb, _, err = readLITargeting(t, unrecorded, liCampaignWithTargeting(liTargetingCriteriaJSON))
	if err != nil || len(rb.Exclude["employers"]) != 2 || rb.EmployerExclusions != nil {
		t.Errorf("unrecorded row: err = %v, exclude = %v, exclusions = %v", err, rb.Exclude, rb.EmployerExclusions)
	}
}

func TestLinkedIn_ReadTargeting_Refusals(t *testing.T) {
	unknown := liTargetingRow()
	unknown.Result = []byte(`{}`)
	for _, tc := range []struct {
		name  string
		row   *model.Campaign
		body  string
		check func(error) bool
		reqs  int
	}{
		{"unknown provenance", unknown, liCampaignWithTargeting(liTargetingCriteriaJSON), func(e error) bool {
			return errors.Is(e, domain.ErrCampaignProvenanceUnknown)
		}, 0},
		{"no targetingCriteria", liTargetingRow(), liCampaignJSON(), func(e error) bool {
			return errors.Is(e, domain.ErrTargetingUnreadable)
		}, 1},
		{"no location clause", liTargetingRow(), liCampaignWithTargeting(`"targetingCriteria":{"include":{"and":[{"or":{"urn:li:adTargetingFacet:skills":["urn:li:skill:17"]}}]}},`), func(e error) bool {
			return errors.Is(e, domain.ErrTargetingUnreadable)
		}, 1},
		{"another account", liTargetingRow(), strings.Replace(liCampaignWithTargeting(liTargetingCriteriaJSON), "sponsoredAccount:123456789", "sponsoredAccount:999", 1), func(e error) bool {
			return errors.Is(e, domain.ErrCampaignUpstreamIdentityMismatch)
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reqs, err := readLITargeting(t, tc.row, tc.body)
			if !tc.check(err) {
				t.Errorf("err = %v", err)
			}
			if len(reqs) != tc.reqs {
				t.Errorf("requests = %+v, want %d", reqs, tc.reqs)
			}
		})
	}
}
