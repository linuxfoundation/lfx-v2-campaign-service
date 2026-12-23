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

// LinkedIn extra targeting facets (#975). linkedInTargetingConfig (linkedin_targeting_test.go) is a
// valid create with the given targeting.

const extraFacetsTargeting = `{"include":[{"skills":["urn:li:skill:1"]},{"ageRanges":["urn:li:ageRange:(25,34)"]}],"exclude":{"yearsOfExperienceRanges":["urn:li:yearsOfExperience:1"]}}`

// TestLinkedIn_ExtraTargetingFacetsPreflight pins the gate: refused while the flag is not exactly
// "true", accepted when on, and a targeting without them unaffected by the flag.
func TestLinkedIn_ExtraTargetingFacetsPreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, flag, targeting, want string // want "" = accepted
	}{
		{"none named, flag off", "", `{"include":[{"skills":["urn:li:skill:1"]}]}`, ""},
		{"named, flag off", "", extraFacetsTargeting, "facet ageRanges, yearsOfExperienceRanges disabled on this deployment (LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED"},
		{"flag not exactly true", "TRUE", extraFacetsTargeting, "disabled on this deployment"},
		{"named, flag on", "true", extraFacetsTargeting, ""},
		{"misspelled facet, flag off, extras not offered", "", `{"include":[{"agerange":["urn:li:ageRange:(25,34)"]}]}`, "accepted: audienceMatchingSegments, dynamicSegments, employers, groups, industries, interests, interfaceLocales, jobFunctions, seniorities, skills, staffCountRanges, titles"},
		{"bad value, flag on", "true", `{"include":[{"genders":["urn:li:gender:OTHER"]}]}`, "is not urn:li:gender:FEMALE or urn:li:gender:MALE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsExtraTargetingFacetsEnabled, tc.flag)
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

// TestLinkedIn_ExtraTargetingFacetsRefusedInDispatch drives the flag-off refusal through Dispatch:
// nothing may reach LinkedIn.
func TestLinkedIn_ExtraTargetingFacetsRefusedInDispatch(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsExtraTargetingFacetsEnabled, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInTargetingConfig(extraFacetsTargeting))
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}
