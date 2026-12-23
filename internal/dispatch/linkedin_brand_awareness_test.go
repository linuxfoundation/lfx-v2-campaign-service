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

// TestLinkedIn_BrandAwarenessPreflight pins the synchronous 400s of objective "brand_awareness" and
// awarenessGoal (#983): the deployment gate, the required goal, the goal with another objective,
// the formats, automatic bidding only, and a wrong JSON type. Accepted shapes are not applicable.
func TestLinkedIn_BrandAwarenessPreflight(t *testing.T) {
	const manual = `"bidding":{"strategy":"manual","bidAmount":4.5}`
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"flag off refuses the objective", "", `"objective":"brand_awareness","awarenessGoal":"reach"`, constants.EnvLinkedInAdsBrandAwarenessEnabled},
		{"flag TRUE (wrong case) refuses", "TRUE", `"objective":"brand_awareness","awarenessGoal":"reach"`, constants.EnvLinkedInAdsBrandAwarenessEnabled},
		{"flag off refuses a goal alone", "", `"awarenessGoal":"reach"`, constants.EnvLinkedInAdsBrandAwarenessEnabled},
		{"reach", "true", `"objective":"brand_awareness","awarenessGoal":"reach"`, ""},
		{"impressions", "true", `"objective":"brand_awareness","awarenessGoal":"impressions"`, ""},
		{"goal missing", "true", `"objective":"brand_awareness"`, `requires awarenessGoal "reach"`},
		{"goal null", "true", `"objective":"brand_awareness","awarenessGoal":null`, `requires awarenessGoal "reach"`},
		{"goal wrong case", "true", `"objective":"brand_awareness","awarenessGoal":"Reach"`, `requires awarenessGoal "reach"`},
		{"goal wrong type", "true", `"objective":"brand_awareness","awarenessGoal":1`, `awarenessGoal: must be "reach" or "impressions"`},
		{"goal with another objective", "true", `"objective":"traffic","awarenessGoal":"reach"`, `awarenessGoal is used only with objective "brand_awareness"`},
		{"empty goal with another objective", "true", `"objective":"traffic","awarenessGoal":""`, `awarenessGoal: must be "reach" or "impressions"`},
		{"goal with no objective", "true", `"awarenessGoal":"impressions"`, `awarenessGoal is used only with objective "brand_awareness"`},
		{"carousel reach", "true", `"objective":"brand_awareness","awarenessGoal":"reach","format":"carousel"`, "impressions only"},
		{"text", "true", `"objective":"brand_awareness","awarenessGoal":"impressions","format":"text",` + manual, `not for format "text"`},
		{"boost", "true", `"objective":"brand_awareness","awarenessGoal":"reach","format":"boost","boostPost":"urn:li:share:1"`, `not for format "boost"`},
		{"manual bid", "true", `"objective":"brand_awareness","awarenessGoal":"reach",` + manual, "automatic bidding only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsBrandAwarenessEnabled, tc.flag)
			d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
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

// TestLinkedIn_BrandAwarenessTargetAmountRefused: a target cost on a brand awareness create is
// refused, with the target cost flag on, before the objective is resolved.
func TestLinkedIn_BrandAwarenessTargetAmountRefused(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsBrandAwarenessEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsTargetCostEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds,
		linkedInObjectiveConfig(`"objective":"brand_awareness","awarenessGoal":"reach","bidding":{"strategy":"automatic","targetAmount":10}`))
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "brand awareness") {
		t.Fatalf("PreflightCreate = %v, want a 400 refusing targetAmount for brand awareness", err)
	}
}

// TestLinkedIn_BrandAwarenessRefusedByDispatchSendsNothing: the refusals, reached through Dispatch
// (a path that skipped the preflight), fail not-created with no LinkedIn request.
func TestLinkedIn_BrandAwarenessRefusedByDispatchSendsNothing(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra string }{
		{"flag off", "", `"objective":"brand_awareness","awarenessGoal":"reach"`},
		{"goal missing", "true", `"objective":"brand_awareness"`},
		{"goal with another objective", "true", `"objective":"traffic","awarenessGoal":"reach"`},
		{"goal wrong type", "true", `"objective":"brand_awareness","awarenessGoal":true`},
		{"empty goal with another objective", "true", `"objective":"traffic","awarenessGoal":""`},
		{"carousel reach", "true", `"objective":"brand_awareness","awarenessGoal":"reach","format":"carousel"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsBrandAwarenessEnabled, tc.flag)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			var nuc interface{ NoUpstreamCreate() bool }
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d LinkedIn requests for a refused create", n)
			}
		})
	}
}
