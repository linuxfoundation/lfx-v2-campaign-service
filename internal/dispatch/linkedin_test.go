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
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/platformtest"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const goodLinkedInCreds = `{"AccessToken":"tok"}`

func activeLinkedInConn(creds string) *model.Connection {
	return &model.Connection{
		Provider:             model.ProviderLinkedInAds,
		AccountID:            "123456789",
		EncryptedCredentials: []byte(creds),
		ProviderConfig:       map[string]string{"org_id": "987654321"},
		Status:               model.StatusActive,
	}
}

// ---- pre-create paths -----------------------------------------------------

func TestLinkedIn_PreCreateErrorsReleaseClaim(t *testing.T) {
	cases := []struct {
		name string
		repo connReader
		enc  domain.Encryptor
	}{
		{"missing connection", fakeConnReader{err: domain.ErrNotFound}, identityEncryptor{}},
		{"no stored credentials", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, Status: model.StatusActive}}, identityEncryptor{}},
		{"decrypt fails", fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, errEncryptor{}},
		{"empty access token", fakeConnReader{conn: activeLinkedInConn(`{"AccessToken":""}`)}, identityEncryptor{}},
		{"inactive connection", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, AccountID: "1", EncryptedCredentials: []byte(goodLinkedInCreds), ProviderConfig: map[string]string{"org_id": "o"}, Status: model.StatusInactive}}, identityEncryptor{}},
		{"missing org id", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, AccountID: "1", EncryptedCredentials: []byte(goodLinkedInCreds), Status: model.StatusActive}}, identityEncryptor{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewLinkedInDispatcher(tc.repo, tc.enc)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, nil)
			var nuc interface{ NoUpstreamCreate() bool }
			if err == nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Errorf("a pre-create failure must be NoUpstreamCreate, got %T: %v", err, err)
			}
		})
	}
}

// TestLinkedIn_DispatchIsGovernedByTheForcedSystemFlag pins WHICH credential entry point Dispatch
// hands resolveLinkedInCredentials. A create is governed by LFX_FORCE_SYSTEM_ADS_ACCOUNT
// (d.creds.resolve), not by a campaign's recorded creation account (existingResolver) — there is
// no campaign yet. Passing existingResolver("") instead would read the project's own row first
// and create on the project's account while forcing is on, with every other Dispatch test green.
// The observable is the scope the repository is asked for: forced creation never reads the
// project row. The config is deliberately nil so Dispatch stops after resolution.
func TestLinkedIn_DispatchIsGovernedByTheForcedSystemFlag(t *testing.T) {
	t.Setenv(constants.EnvForceSystemAdsAccount, "true")
	sys := activeLinkedInConn(goodLinkedInCreds)
	sys.AccountID = "999999999"
	repo := &scopedConnReader{rows: map[string]*model.Connection{
		"cncf":                activeLinkedInConn(goodLinkedInCreds),
		model.SystemProjectID: sys,
	}}
	d := NewLinkedInDispatcher(repo, identityEncryptor{})
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, nil); !isNoUpstreamCreate(err) {
		t.Fatalf("want a pre-create failure from the nil config, got %v", err)
	}
	if len(repo.gets) != 1 || repo.gets[0] != model.SystemProjectID {
		t.Errorf("Dispatch asked the repository for %q, want only the LF system scope: forcing governs creation", repo.gets)
	}
}

// ---- VerifyAccountOrg (connection-test upstream cross-check) --------------

// TestLinkedIn_VerifyAccountOrg mirrors the pre-create resolution failures in
// TestLinkedIn_PreCreateErrorsReleaseClaim: VerifyAccountOrg resolves credentials through
// resolveLinkedInOwnedDiscoveryCredentials (d.creds.resolveOwned, the connection-test read's
// own project only, never the LF system fallback), then additionally requires both the
// connection's account id and its org id to be present, because verifying a PAIRING needs
// both.
//
// The two resolvers diverge in TWO ways, and both are tenant boundaries. With forcing OFF,
// resolve falls back to the reserved system scope whenever the project has no connection of its
// own (creds.go), while resolveOwned never falls back. With LFX_FORCE_SYSTEM_ADS_ACCOUNT ON,
// resolve answers from the LF system row even for a project that HAS one. The last two subtests
// turn forcing on because that is the stronger of the two — a fixture holding only the system
// row would discriminate the unforced fallback without t.Setenv, but only the forced path
// substitutes the LF row for a connection that exists. They pin both halves of it: a project with no
// connection of its own must not be answered from the LF system row (resolve would have
// verified an account the project cannot reach and reported the connection healthy), and a
// project that does have one must be checked against ITS row, not the LF row that forcing
// would substitute for dispatch. Without them, swapping resolveOwned for resolve here passes
// every other case in this file unchanged.
func TestLinkedIn_VerifyAccountOrg(t *testing.T) {
	t.Run("resolution failures surface as errors", func(t *testing.T) {
		cases := []struct {
			name string
			repo connReader
			enc  domain.Encryptor
		}{
			{"missing connection", fakeConnReader{err: domain.ErrNotFound}, identityEncryptor{}},
			{"no stored credentials", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, Status: model.StatusActive}}, identityEncryptor{}},
			{"decrypt fails", fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, errEncryptor{}},
			{"empty access token", fakeConnReader{conn: activeLinkedInConn(`{"AccessToken":""}`)}, identityEncryptor{}},
			{"inactive connection", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, AccountID: "1", EncryptedCredentials: []byte(goodLinkedInCreds), ProviderConfig: map[string]string{"org_id": "o"}, Status: model.StatusInactive}}, identityEncryptor{}},
			{"missing org id", fakeConnReader{conn: &model.Connection{Provider: model.ProviderLinkedInAds, AccountID: "1", EncryptedCredentials: []byte(goodLinkedInCreds), Status: model.StatusActive}}, identityEncryptor{}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := NewLinkedInDispatcher(tc.repo, tc.enc)
				if err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds); err == nil {
					t.Error("VerifyAccountOrg: want an error, got nil")
				}
			})
		}
	})

	t.Run("agreement with the platform's reference passes", func(t *testing.T) {
		rec := &requestRecorder{}
		srv := linkedInAccountsServer(t, rec, `{"id":123456789,"reference":"urn:li:organization:987654321"}`)
		d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		if err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds); err != nil {
			t.Errorf("VerifyAccountOrg: %v, want nil on agreement", err)
		}
	})

	t.Run("confirmed disagreement with the platform's reference fails", func(t *testing.T) {
		rec := &requestRecorder{}
		srv := linkedInAccountsServer(t, rec, `{"id":123456789,"reference":"urn:li:organization:111111111"}`)
		d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds)
		if err == nil {
			t.Fatal("VerifyAccountOrg: want an error when the connection's org_id disagrees with the platform's reference")
		}
		if !strings.Contains(err.Error(), "111111111") || !strings.Contains(err.Error(), "987654321") {
			t.Errorf("error = %v, want it to name both org ids", err)
		}
		// The mirror image of the inconclusive conversion below: internal/service echoes
		// this error's text into the operator-visible message, and it does so ONLY for an
		// error carrying this sentinel. Without the tag the verdict falls to the default arm
		// and the operator is told "could not be completed" about a cross-check that
		// completed and disagreed.
		if !errors.Is(err, domain.ErrOrgVerificationFailed) {
			t.Errorf("VerifyAccountOrg: %v, want domain.ErrOrgVerificationFailed — the service echoes only allowlisted verdicts", err)
		}
		// The tag is additive and MUST add no text of its own: the service renders this
		// message after its own prefix, and a sentinel sentence in between would be a third
		// restatement of "verification failed" before the operator reaches the facts.
		if strings.Contains(err.Error(), domain.ErrOrgVerificationFailed.Error()) {
			t.Errorf("VerifyAccountOrg: %v, want the sentinel attached without rendering its own sentence", err)
		}
	})

	// A stored pairing missing either id is decided before any request is made, and it is a
	// verdict in the same sense: stored configuration alone answers it. It must carry the
	// same tag, or the one message that names the field to repair is replaced by fixed text.
	t.Run("a half-configured pairing is a confirmed verdict naming the missing fields", func(t *testing.T) {
		c := activeLinkedInConn(goodLinkedInCreds)
		c.ProviderConfig = map[string]string{"org_id": ""}
		d := NewLinkedInDispatcher(fakeConnReader{conn: c}, identityEncryptor{})
		err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds)
		if err == nil {
			t.Fatal("VerifyAccountOrg: want an error when the stored org id is absent")
		}
		if !errors.Is(err, domain.ErrOrgVerificationFailed) {
			t.Errorf("VerifyAccountOrg: %v, want domain.ErrOrgVerificationFailed", err)
		}
		if !strings.Contains(err.Error(), "account id or org id") {
			t.Errorf("VerifyAccountOrg: %v, want the message to name the fields to repair", err)
		}
	})

	// The third outcome, and the one that is a verdict about neither the pairing nor the
	// token: LinkedIn refused the discovery request itself. The walk sends neither id, so a
	// 400 says this service built a malformed request — reporting that as a failed
	// verification would send an operator to audit fields that were never consulted.
	t.Run("a rejected discovery request is a service defect, not a failed verification", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		t.Cleanup(srv.Close)
		d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds)
		if err == nil {
			t.Fatal("VerifyAccountOrg: want an error when linkedin refuses the discovery request")
		}
		if !errors.Is(err, domain.ErrServiceDefect) {
			t.Errorf("VerifyAccountOrg: %v, want domain.ErrServiceDefect — the stored connection is not at fault and cannot be repaired into a well-formed request", err)
		}
		if errors.Is(err, domain.ErrOrgVerificationFailed) {
			t.Errorf("VerifyAccountOrg: %v, want NOT domain.ErrOrgVerificationFailed — no account and no organization were compared", err)
		}
		// And it must not fold into the try-again bucket either: a 400 does not clear on
		// its own, so calling the walk incomplete tells the operator to retry forever.
		if errors.Is(err, domain.ErrOrgVerificationInconclusive) {
			t.Errorf("VerifyAccountOrg: %v, want NOT domain.ErrOrgVerificationInconclusive — a refusal is permanent and that sentinel reports a platform that could not be reached, inviting a retry that can never succeed", err)
		}
	})

	// The conversion to the domain sentinel is also the redaction boundary: internal/service
	// logs an error carrying domain.ErrOrgVerificationInconclusive verbatim, which is only
	// safe because the platform error's chain stops HERE. A *url.Error inside it renders the
	// full discovery request URL, pagination cursor included.
	t.Run("an inconclusive walk becomes the domain sentinel and carries no request url", func(t *testing.T) {
		// A refused dial: the request fails, which is the real inconclusive case and the one
		// whose error carries the URL.
		closedURL := platformtest.RefusedURL
		d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
			linkedin.WithBaseURL(closedURL), linkedin.WithHTTPClient(&http.Client{Transport: platformtest.RefusedDialTransport(t)}))
		err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds)
		if err == nil {
			t.Fatal("VerifyAccountOrg: want an error when ad-account discovery cannot be reached")
		}
		if !errors.Is(err, domain.ErrOrgVerificationInconclusive) {
			t.Errorf("VerifyAccountOrg: %v, want domain.ErrOrgVerificationInconclusive — the service classifies on the domain sentinel, not on the platform package's", err)
		}
		// The platform sentinel must NOT ride along: a caller matching on it would be
		// reaching across the layer this conversion exists to close.
		if errors.Is(err, linkedin.ErrOrgVerificationInconclusive) {
			t.Errorf("VerifyAccountOrg: %v, want the platform sentinel's chain dropped, not wrapped", err)
		}
		if strings.Contains(err.Error(), "adAccounts") || strings.Contains(err.Error(), closedURL) {
			t.Errorf("VerifyAccountOrg: %v, leaked the discovery request url — internal/service logs this error verbatim", err)
		}
	})

	// Forcing exists for DISPATCH: it makes paid-ads creates run on the LF-owned account
	// regardless of the project's own connection. A connection TEST is the opposite question
	// — "is THIS project's stored connection usable?" — so resolving it through the forced
	// path would answer about a row the project does not own, and hand back a green result
	// for a connection that does not exist.
	t.Run("forced system mode does not answer the check from the LF system row", func(t *testing.T) {
		t.Setenv(constants.EnvForceSystemAdsAccount, "true")
		rec := &requestRecorder{}
		srv := linkedInAccountsServer(t, rec, `{"id":123456789,"reference":"urn:li:organization:987654321"}`)
		repo := &scopedConnReader{rows: map[string]*model.Connection{
			// Only the LF row exists. Under resolve this verifies cleanly and the project
			// is told its (absent) connection is fine; under resolveOwned there is nothing
			// to verify and the absence is reported.
			model.SystemProjectID: activeLinkedInConn(goodLinkedInCreds),
		}}
		d := NewLinkedInDispatcher(repo, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		if err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds); err == nil {
			t.Error("VerifyAccountOrg: want an error for a project with no connection of its own, got nil")
		}
		if len(repo.gets) != 1 || repo.gets[0] != "cncf" {
			t.Errorf("scopes asked = %v, want the project scope ONLY", repo.gets)
		}
		// The refusal must happen before any credential reaches LinkedIn: a request here
		// means the LF token was used to answer a question about another project.
		if paths, _, _ := rec.all(); len(paths) != 0 {
			t.Errorf("requests to linkedin = %v, want none", paths)
		}
	})

	t.Run("forced system mode still verifies the project's own row, not the LF row", func(t *testing.T) {
		t.Setenv(constants.EnvForceSystemAdsAccount, "true")
		rec := &requestRecorder{}
		srv := linkedInAccountsServer(t, rec, `{"id":123456789,"reference":"urn:li:organization:987654321"}`)
		repo := &scopedConnReader{rows: map[string]*model.Connection{
			"cncf": activeLinkedInConn(goodLinkedInCreds), // org 987654321 — agrees
			// Same account id, DIFFERENT org id: if forcing redirected this read, the
			// walk would find the same account and report a confirmed mismatch.
			model.SystemProjectID: {
				Provider:             model.ProviderLinkedInAds,
				AccountID:            "123456789",
				EncryptedCredentials: []byte(goodLinkedInCreds),
				ProviderConfig:       map[string]string{"org_id": "111111111"},
				Status:               model.StatusActive,
			},
		}}
		d := NewLinkedInDispatcher(repo, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		if err := d.VerifyAccountOrg(context.Background(), "cncf", model.ProviderLinkedInAds); err != nil {
			t.Errorf("VerifyAccountOrg: %v, want nil — the project's own org id agrees", err)
		}
		if len(repo.gets) != 1 || repo.gets[0] != "cncf" {
			t.Errorf("scopes asked = %v, want the project scope ONLY", repo.gets)
		}
	})
}

func TestLinkedIn_BadConfigIsPreCreate(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{})
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, json.RawMessage(`{bad`))
	var nuc interface{ NoUpstreamCreate() bool }
	if err == nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a malformed config must be a pre-create error, got %T: %v", err, err)
	}
}

// An empty variant set is rejected UP FRONT (pre-create, claim released) — no upstream
// call is made. Per Rashad's #37 review.
func TestLinkedIn_EmptyVariantsIsPreCreate(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{})
	// A well-formed config with NO variants.
	cfg := json.RawMessage(`{"linkedInConfig":{"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01","variants":[]}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if err == nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("empty variants must be a pre-create (claim-releasing) error, got %T: %v", err, err)
	}
	if err != nil && !strings.Contains(err.Error(), "at least one creative variant") {
		t.Errorf("error should name the empty-variants cause, got: %v", err)
	}
}

// campaignFromLinkedIn maps a creative shortfall (fewer creatives than requested) to
// created_degraded, a group-only orphan to group_created, and a full result to created.
// Per Rashad's #37 review (degraded-state detection).
func TestLinkedIn_CampaignFromLinkedInStatus(t *testing.T) {
	ctx := context.Background()
	// Full success: 3 creatives created for 3 requested → clean created.
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "c1", CreativeCount: 3}, 3, linkedinConfig{}); c.Status != campaignStatusCreated {
		t.Errorf("3/3 creatives should be %q, got %q", campaignStatusCreated, c.Status)
	}
	// Creative shortfall: campaign created but only 2 of 3 creatives → degraded.
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "c1", CreativeCount: 2}, 3, linkedinConfig{}); c.Status != campaignStatusCreatedDegraded {
		t.Errorf("2/3 creatives should be %q, got %q", campaignStatusCreatedDegraded, c.Status)
	}
	// A boost creative that failed the author check (#673): the campaign id is kept and the row is
	// pending, never created_degraded, so the orchestrator does not reuse it and a retry does not
	// post and delete another creative.
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "c1", BoostCreativeUnverified: true}, 1, linkedinConfig{}); c.Status != model.CampaignStatusPending || c.PlatformCampaignID != "c1" {
		t.Errorf("an unverified boost creative should be %q with its campaign id kept, got %q %q", model.CampaignStatusPending, c.Status, c.PlatformCampaignID)
	}
	// Group-only orphan: empty CampaignID + group id → group_created (not degraded).
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "", CampaignGroupID: "g1"}, 3, linkedinConfig{}); c.Status != campaignStatusGroupCreated {
		t.Errorf("group-only orphan should be %q, got %q", campaignStatusGroupCreated, c.Status)
	}
	// Group-AMBIGUOUS partial: BOTH ids empty (the group create itself was
	// unconfirmed) → unconfirmed, NOT a false "created" (dealako #37).
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "", CampaignGroupID: ""}, 3, linkedinConfig{}); c.Status != campaignStatusUnconfirmed {
		t.Errorf("both-ids-empty ambiguous partial should be %q, got %q", campaignStatusUnconfirmed, c.Status)
	}
	// The Result blob must be populated on the happy path.
	if c := campaignFromLinkedIn(ctx, &linkedin.CampaignResult{CampaignID: "c1", CreativeCount: 3}, 3, linkedinConfig{}); len(c.Result) == 0 {
		t.Error("Result blob should be marshaled on a normal result")
	}
}

// ---- happy path through an httptest linkedin API --------------------------

func TestLinkedIn_DispatchSuccessMapsResult(t *testing.T) {
	// Minimal LinkedIn REST API: search GETs return empty (force create), then
	// group/campaign/post/creative creates return ids. Mirrors the client's own
	// happy-path harness, just enough to yield a CampaignID for the adapter to map.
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
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	cfg := json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp == nil || camp.PlatformCampaignID != "200" {
		t.Fatalf("adapter must map the upstream campaign id (numeric), got %+v", camp)
	}
	if camp.CampaignName == "" || len(camp.Result) == 0 {
		t.Error("campaign name + result blob should be populated")
	}
	// Persistence-contract columns populated from the config (not left NULL).
	if camp.BudgetAmount == nil || *camp.BudgetAmount != 100 {
		t.Errorf("BudgetAmount = %v, want 100", camp.BudgetAmount)
	}
	if camp.BudgetType == nil || *camp.BudgetType != model.BudgetDaily {
		t.Errorf("BudgetType = %v, want daily (no lifetimeBudget in config)", camp.BudgetType)
	}
	if camp.StartDate == nil || camp.StartDate.Format("2006-01-02") != "2099-01-01" {
		t.Errorf("StartDate = %v, want 2099-01-01", camp.StartDate)
	}
	if camp.EndDate == nil || camp.EndDate.Format("2006-01-02") != "2099-02-01" {
		t.Errorf("EndDate = %v, want 2099-02-01", camp.EndDate)
	}
	if len(camp.ConfigSnapshot) == 0 {
		t.Error("ConfigSnapshot should capture the validated linkedin config")
	}
}

func TestLinkedIn_ForeignAccountIDRejected(t *testing.T) {
	// A caller adAccountId that doesn't match the connection's account must be
	// rejected up front (pre-create) — appending it to the allowlist would defeat the
	// client's cross-tenant fail-closed check.
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{})
	// A variant IS supplied so the flow gets PAST the empty-variants pre-create check
	// and actually reaches the cross-account guard — otherwise this test would pass on
	// the wrong error and a broken account guard would go unnoticed.
	cfg := json.RawMessage(`{"linkedInConfig":{"adAccountId":"999999999","targetingProfile":"x","targetingProfiles":[{"id":"x","label":"X"}],"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if err == nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a foreign adAccountId must be rejected pre-create, got %T: %v", err, err)
	}
	// The rejection must be the ACCOUNT-mismatch guard, not the empty-variants check —
	// assert the cause so this test genuinely exercises the cross-account rejection.
	if err != nil && strings.Contains(err.Error(), "creative variant") {
		t.Errorf("test must reach the account guard, but failed on empty-variants instead: %v", err)
	}
}

// A whitespace-PADDED adAccountId that TRIMS to the connection's account must be
// ACCEPTED (the guard trims once and uses the trimmed value both to compare and to
// build the client input) — the complement of the reject path, per dealako's #37 note.
func TestLinkedIn_PaddedMatchingAccountIDAccepted(t *testing.T) {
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
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	// The connection's account is "123456789"; supply it whitespace-padded.
	cfg := json.RawMessage(`{"linkedInConfig":{
		"adAccountId":"  123456789  ",
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("a padded adAccountId that trims to the connection account must be accepted, got: %v", err)
	}
	if camp == nil || camp.PlatformCampaignID != "200" {
		t.Fatalf("adapter must map the upstream campaign id, got %+v", camp)
	}
}

func TestLinkedIn_AmbiguousCreateRetainsClaim(t *testing.T) {
	// A 5xx on the campaign-group create is ambiguous → the linkedin client returns a
	// non-nil partial (empty CampaignID). The adapter must retain the claim.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
			return
		}
		w.WriteHeader(http.StatusBadGateway) // ambiguous 5xx on a create POST
	}))
	defer srv.Close()
	clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	cfg := json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err == nil {
		t.Fatal("expected an error from an ambiguous create")
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
		t.Error("an ambiguous create must NOT be NoUpstreamCreate — the claim must be retained")
	}
	if camp == nil {
		t.Fatal("an ambiguous create must return a non-nil campaign for orphan recording")
	}
	// Both the group and campaign creates 5xx'd, so BOTH ids are empty — the object
	// must be `unconfirmed`, never a false `created` (dealako #37).
	if camp.PlatformCampaignID != "" {
		t.Errorf("an ambiguous group create yields no campaign id, got %q", camp.PlatformCampaignID)
	}
	if camp.Status != campaignStatusUnconfirmed {
		t.Errorf("a both-ids-empty ambiguous create must be %q, got %q", campaignStatusUnconfirmed, camp.Status)
	}
}

func TestLinkedIn_ConfigHSTokenTakesPrecedence(t *testing.T) {
	// hsToken is a documented TOP-LEVEL config field (sibling to linkedInConfig, per
	// api-catalog). A request supplying config.hsToken must be honored — it drives
	// utm_campaign for HubSpot attribution on the dark post's destination URL — and take
	// precedence over any token in the brief blobs, mirroring the reddit adapter.
	var gotPostBody string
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
			w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "posts"):
			body, _ := io.ReadAll(r.Body)
			gotPostBody = string(body) // the dark post carries the utm destination URL
			_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
		case strings.Contains(r.URL.Path, "creatives"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	// hsToken is a TOP-LEVEL envelope field (sibling to linkedInConfig, per api-catalog).
	cfg := json.RawMessage(`{"hsToken":"HS-FROM-CONFIG","linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.Contains(gotPostBody, "HS-FROM-CONFIG") {
		t.Errorf("config.hsToken must drive utm_campaign on the dark post; body did not carry it: %q", gotPostBody)
	}
}

func TestLinkedIn_GroupCreatedButCampaignFails_RecordsGroupOrphan(t *testing.T) {
	// The campaign GROUP is created, then the campaign create 5xx's. The client
	// returns a non-nil result with CampaignGroupID set + empty CampaignID. The
	// adapter must retain the claim AND capture the group orphan — recorded via the
	// group_created status plus the CampaignGroupID in Result (PlatformCampaignID stays
	// empty) — so it's reconcilable.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
		case strings.Contains(r.URL.Path, "adCampaignGroups"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:500"}`) // group created
		case strings.Contains(r.URL.Path, "adCampaigns"):
			w.WriteHeader(http.StatusBadGateway) // campaign create fails (group already exists)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	cfg := json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err == nil {
		t.Fatal("expected an error")
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
		t.Error("a group-created failure must retain the claim, not release it")
	}
	// PlatformCampaignID MUST stay empty (no campaign was created) so the orchestrator's
	// idempotency doesn't short-circuit a retry as success; the group orphan is captured
	// via the group_created status + the CampaignGroupID in Result.
	if camp == nil {
		t.Fatalf("expected a non-nil campaign for orphan recording, got nil")
	}
	if camp.PlatformCampaignID != "" {
		t.Errorf("PlatformCampaignID must be empty for a group-only orphan (else idempotency false-succeeds), got %q", camp.PlatformCampaignID)
	}
	if camp.Status != campaignStatusGroupCreated {
		t.Errorf("a group-only orphan must have the group_created status, got %q", camp.Status)
	}
	if len(camp.Result) == 0 || !strings.Contains(string(camp.Result), "500") {
		t.Errorf("the group id must be preserved in Result for reconciliation, got %s", camp.Result)
	}
}

// TestPartialOrphanStatusValues locks the STRING VALUES of the partial-orphan
// statuses. The orchestrator's service-layer partialOrphanStatuses map
// (internal/service/orchestrator.go) hardcodes these same literals to decide which
// degraded statuses to PRESERVE on a retained orphan row (rather than flatten to
// "pending") and to exclude from completed-campaign reuse. The service test package
// deliberately does not import dispatch (to avoid coupling), so nothing there fails if
// these constants are renamed — this test in the OWNING package is the drift guard: if
// a value changes, update the service map in lockstep. (Addresses dealako's PR #37 nit.)
func TestPartialOrphanStatusValues(t *testing.T) {
	if campaignStatusGroupCreated != "group_created" {
		t.Errorf("campaignStatusGroupCreated = %q; the service partialOrphanStatuses map expects %q — update both in lockstep", campaignStatusGroupCreated, "group_created")
	}
	if campaignStatusUnconfirmed != "unconfirmed" {
		t.Errorf("campaignStatusUnconfirmed = %q; the service partialOrphanStatuses map expects %q — update both in lockstep", campaignStatusUnconfirmed, "unconfirmed")
	}
	// These two are also exported from the model package, where the postgres delete guard
	// checks them via CampaignStatusDeletable's whitelist (postgres cannot import this
	// package). A divergence would silently make a partial orphan deletable again.
	if campaignStatusGroupCreated != model.CampaignStatusGroupCreated {
		t.Errorf("campaignStatusGroupCreated = %q but model.CampaignStatusGroupCreated = %q; the postgres delete guard keys off the model constant — update both in lockstep", campaignStatusGroupCreated, model.CampaignStatusGroupCreated)
	}
	if campaignStatusUnconfirmed != model.CampaignStatusUnconfirmed {
		t.Errorf("campaignStatusUnconfirmed = %q but model.CampaignStatusUnconfirmed = %q; the postgres delete guard keys off the model constant — update both in lockstep", campaignStatusUnconfirmed, model.CampaignStatusUnconfirmed)
	}
	if campaignStatusCreatedDegraded != model.CampaignStatusCreatedDegraded {
		t.Errorf("campaignStatusCreatedDegraded = %q but model.CampaignStatusCreatedDegraded = %q — update both in lockstep", campaignStatusCreatedDegraded, model.CampaignStatusCreatedDegraded)
	}
}

// linkedinToggleHandler routes the cascade's requests: the campaign PARTIAL_UPDATE, the
// creatives FINDER (returns the given creative URNs), and each creative PARTIAL_UPDATE. It
// records every request on a buffered channel (race-safe) and returns 200 for updates.
func linkedinToggleHandler(t *testing.T, gotCh chan<- struct{ method, path, restli, status string }, creativeURNs ...string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		restli := r.Header.Get("X-Restli-Method")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives") {
			gotCh <- struct{ method, path, restli, status string }{r.Method, r.URL.Path, restli, ""}
			w.Header().Set("Content-Type", "application/json")
			els := ""
			for i, u := range creativeURNs {
				if i > 0 {
					els += ","
				}
				els += `{"id":"` + u + `"}`
			}
			_, _ = io.WriteString(w, `{"elements":[`+els+`],"metadata":{}}`)
			return
		}
		var body struct {
			Patch struct {
				Set struct {
					Status         string `json:"status"`
					IntendedStatus string `json:"intendedStatus"`
				} `json:"$set"`
			} `json:"patch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		status := body.Patch.Set.Status
		if status == "" {
			status = body.Patch.Set.IntendedStatus
		}
		w.WriteHeader(http.StatusOK)
		gotCh <- struct{ method, path, restli, status string }{r.Method, r.URL.Path, restli, status}
	}
}

// TestLinkedIn_ToggleStatus_CascadesToCreatives verifies the dispatcher issues the campaign
// PARTIAL_UPDATE, discovers the creatives via the FINDER, and PARTIAL_UPDATEs each creative's
// intendedStatus (creatives are DRAFT at creation, so activating only the campaign would not
// serve).
func TestLinkedIn_ToggleStatus_CascadesToCreatives(t *testing.T) {
	type req = struct{ method, path, restli, status string }
	gotCh := make(chan req, 8)
	srv := httptest.NewServer(linkedinToggleHandler(t, gotCh, "urn:li:sponsoredCreative:900", "urn:li:sponsoredCreative:901"))
	defer srv.Close()
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	close(gotCh)
	var campaignUpdated, finderCalled int
	creativeUpdates := 0
	for r := range gotCh {
		switch {
		case r.method == http.MethodGet:
			finderCalled++
		case strings.Contains(r.path, "/adCampaigns/555"):
			campaignUpdated++
			if r.restli != "PARTIAL_UPDATE" || r.status != "ACTIVE" {
				t.Errorf("campaign update = restli %q status %q, want PARTIAL_UPDATE ACTIVE", r.restli, r.status)
			}
		case strings.Contains(r.path, "/creatives/"):
			creativeUpdates++
			if r.restli != "PARTIAL_UPDATE" || r.status != "ACTIVE" {
				t.Errorf("creative update = restli %q status %q, want PARTIAL_UPDATE ACTIVE", r.restli, r.status)
			}
		}
	}
	if campaignUpdated != 1 {
		t.Errorf("campaign updated %d times, want 1", campaignUpdated)
	}
	if finderCalled != 1 {
		t.Errorf("creatives finder called %d times, want 1", finderCalled)
	}
	if creativeUpdates != 2 {
		t.Errorf("creative updates = %d, want 2 (one per discovered creative)", creativeUpdates)
	}
}

// TestLinkedIn_ToggleStatus_UnsupportedStatusRejected verifies an unsupported run state is
// rejected before any call (no creative discovery needed).
func TestLinkedIn_ToggleStatus_UnsupportedStatusRejected(t *testing.T) {
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, "RUNNING"); err == nil {
		t.Error("expected an error for an unsupported run status")
	}
}

// TestLinkedIn_ToggleStatus_5xxOnMutationIsUnconfirmed: on ACTIVATE the FINDER succeeds, then
// the creative PARTIAL_UPDATE (a MUTATION) 5xxes — the change may have applied, so the outcome
// is Unconfirmed.
func TestLinkedIn_ToggleStatus_5xxOnMutationIsUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"elements":[{"id":"urn:li:sponsoredCreative:900"}],"metadata":{}}`)
			return
		}
		w.WriteHeader(http.StatusBadGateway) // the creative PARTIAL_UPDATE (a mutation) 5xxes
	}))
	defer srv.Close()
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, model.CampaignRunActive)
	if err == nil {
		t.Fatal("expected an error on a 5xx mutation")
	}
	var unconf interface{ Unconfirmed() bool }
	if !errors.As(err, &unconf) || !unconf.Unconfirmed() {
		t.Errorf("a 5xx on a mutating step must be Unconfirmed(), got %T: %v", err, err)
	}
}

// TestLinkedIn_ToggleStatus_ActivateDiscoveryFailureIsClean: on ACTIVATE the FINDER (a READ)
// runs BEFORE any mutation, so a FINDER failure means NOTHING was applied — a clean, definite
// failure, NOT Unconfirmed (which would wrongly tell the caller a change may have landed).
func TestLinkedIn_ToggleStatus_ActivateDiscoveryFailureIsClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives") {
			w.WriteHeader(http.StatusBadGateway) // FINDER read fails before any mutation
			return
		}
		t.Errorf("no mutation should be issued after a failed discovery on activate: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, model.CampaignRunActive)
	if err == nil {
		t.Fatal("expected an error on a failed discovery")
	}
	var unconf interface{ Unconfirmed() bool }
	if errors.As(err, &unconf) && unconf.Unconfirmed() {
		t.Errorf("a pre-mutation discovery failure must NOT be Unconfirmed (nothing applied), got: %v", err)
	}
}

// TestLinkedIn_ToggleStatus_ActivateZeroCreativesNotProvisioned: activating a campaign whose
// creative discovery returns ZERO creatives can never serve — it must be refused before any
// mutation and classified as ErrCampaignNotProvisioned (→ 409), not a 503 platform failure.
func TestLinkedIn_ToggleStatus_ActivateZeroCreativesNotProvisioned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`) // discovery finds NO creatives
			return
		}
		t.Errorf("no mutation should be issued when there are zero creatives to serve: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, model.CampaignRunActive)
	if err == nil {
		t.Fatal("expected an error activating a campaign with zero creatives")
	}
	if !errors.Is(err, domain.ErrCampaignNotProvisioned) {
		t.Errorf("error = %v, want ErrCampaignNotProvisioned (a 409 state error, not 503)", err)
	}
}

// TestLinkedIn_ToggleStatus_NoOrgIDNeeded proves a status update works with a connection
// that has an access token + account id but NO org_id (Dispatch requires org_id; a toggle
// must not) — locking in that contract against a future refactor.
func TestLinkedIn_ToggleStatus_NoOrgIDNeeded(t *testing.T) {
	conn := &model.Connection{
		Provider:             model.ProviderLinkedInAds,
		AccountID:            "123456789",
		EncryptedCredentials: []byte(goodLinkedInCreds), // {"AccessToken":"tok"} — no org_id in ProviderConfig
		Status:               model.StatusActive,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`) // no creatives to cascade
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: conn}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, &model.Campaign{PlatformCampaignID: "555"}, model.CampaignRunPaused); err != nil {
		t.Fatalf("ToggleStatus must work without an org_id: %v", err)
	}
}

// TestLinkedIn_ReadMetrics_UnsupportedWindowIs400 verifies ReadMetrics wraps the platform
// client's window-rejection error with domain.ErrMetricsWindowUnsupported, so brief.go's
// GetCampaignMetrics maps it to 400 (caller input) instead of falling through to 503
// (upstream failure) — LinkedIn's Ad Analytics date-range mapping has no "yesterday" or
// "last_14_days" case, and the platform is never contacted.
func TestLinkedIn_ReadMetrics_UnsupportedWindowIs400(t *testing.T) {
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
	)
	_, err := d.ReadMetrics(
		context.Background(), "proj", model.ProviderLinkedInAds,
		&model.Campaign{PlatformCampaignID: "555"},
		model.MetricsWindowYesterday,
	)
	if err == nil {
		t.Fatal("expected an error for a window LinkedIn cannot map to a date range")
	}
	if !errors.Is(err, domain.ErrMetricsWindowUnsupported) {
		t.Errorf("expected err to wrap domain.ErrMetricsWindowUnsupported (so brief.go maps it to 400), got: %v", err)
	}
	if !errors.Is(err, linkedin.ErrUnsupportedWindow) {
		t.Errorf("expected err to still wrap linkedin.ErrUnsupportedWindow, got: %v", err)
	}
}

// TestLinkedIn_ReadMetrics_HappyPathBuildsURNsAndForwardsID pins the adapter boundary
// Copilot flagged as untested: PlatformCampaignID is persisted BARE (campaignFromLinkedIn
// stores trailingID of the create response's URN), while the Ad Analytics finder requires
// full sponsoredCampaign/sponsoredAccount URNs. Nothing previously asserted that the bare
// id reaches the client and that the client — not the dispatcher — rebuilds the URNs, so a
// regression that sent "555" straight through as the campaign filter, or that double-wrapped
// an already-URN value, would have gone unnoticed. It also covers the connection's account
// id flowing into the account URN and the decoded metrics coming back intact.
func TestLinkedIn_ReadMetrics_HappyPathBuildsURNsAndForwardsID(t *testing.T) {
	// gotQuery is written on the httptest handler's goroutine and read on the test's,
	// so it is guarded -- an unsynchronized capture is a data race under -race even
	// though the read happens after ReadMetrics returns.
	var mu sync.Mutex
	var gotQuery string
	accountReads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// #821: the ad account read that names the cost's currency.
		if r.URL.Path == "/adAccounts/123456789" {
			mu.Lock()
			accountReads++
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":123456789,"currency":"EUR"}`)
			return
		}
		mu.Lock()
		gotQuery = r.URL.RawQuery
		mu.Unlock()
		_, _ = io.WriteString(w, `{"elements":[{"impressions":1000,"clicks":40,"costInLocalCurrency":"25.50","oneClickLeads":3,"oneClickLeadFormOpens":9}]}`)
	}))
	defer srv.Close()

	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 15, 0, 0, 0, 0, time.UTC) }),
	)
	metrics, err := d.ReadMetrics(
		context.Background(), "proj", model.ProviderLinkedInAds,
		&model.Campaign{PlatformCampaignID: "555"},
		model.MetricsWindowLast7Days,
	)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}

	mu.Lock()
	query := gotQuery
	mu.Unlock()

	// The campaign URN must be built from the BARE persisted id, exactly once.
	if !strings.Contains(query, url.QueryEscape("urn:li:sponsoredCampaign:555")) {
		t.Errorf("expected the bare id 555 to be wrapped into a sponsoredCampaign URN, query was: %s", query)
	}
	if strings.Contains(query, url.QueryEscape("urn:li:sponsoredCampaign:urn:li:")) {
		t.Errorf("campaign URN was double-wrapped, query was: %s", query)
	}
	// The account URN comes from the resolved connection, not from the campaign row.
	if !strings.Contains(query, url.QueryEscape("urn:li:sponsoredAccount:123456789")) {
		t.Errorf("expected the connection's account id in a sponsoredAccount URN, query was: %s", query)
	}

	if metrics.Impressions != 1000 || metrics.Clicks != 40 || metrics.CostMicros != 25_500_000 {
		t.Errorf("decoded metrics did not survive the adapter: got %+v", metrics)
	}
	// #820/#821: leads ride through, and the cost names the ad account's currency.
	if metrics.Leads == nil || *metrics.Leads != 3 || metrics.LeadFormOpens == nil || *metrics.LeadFormOpens != 9 {
		t.Errorf("leads = %v / %v, want 3 / 9", metrics.Leads, metrics.LeadFormOpens)
	}
	if metrics.Currency != "EUR" {
		t.Errorf("currency = %q, want EUR", metrics.Currency)
	}
	// The dispatcher caches the client per connection, and the client remembers the account's
	// currency, so a second read does not read the account again.
	again, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds,
		&model.Campaign{PlatformCampaignID: "555"}, model.MetricsWindowLast7Days)
	if err != nil || again.Currency != "EUR" {
		t.Fatalf("second ReadMetrics = %+v, %v", again, err)
	}
	mu.Lock()
	reads := accountReads
	mu.Unlock()
	if reads != 1 {
		t.Errorf("ad account read %d times over two metrics reads, want 1", reads)
	}
	if metrics.Window != model.MetricsWindowLast7Days {
		t.Errorf("expected the requested window echoed back, got %q", metrics.Window)
	}
	if metrics.CampaignID != "555" {
		t.Errorf("expected CampaignID to stay the bare persisted id, got %q", metrics.CampaignID)
	}
}

// TestLinkedIn_ReadMetrics_PreflightErrorsNeverContactPlatform covers the adapter's guard
// branches. Each must fail before any HTTP call: an unprovisioned campaign, a connection
// that is not active, and a connection with no account id would otherwise produce an
// Ad Analytics request with a malformed URN and get an opaque upstream error back.
func TestLinkedIn_ReadMetrics_PreflightErrorsNeverContactPlatform(t *testing.T) {
	inactive := activeLinkedInConn(goodLinkedInCreds)
	inactive.Status = model.StatusInactive
	noAccount := activeLinkedInConn(goodLinkedInCreds)
	noAccount.AccountID = "   "

	cases := []struct {
		name     string
		conn     *model.Connection
		campaign *model.Campaign
		wantSub  string
	}{
		{"unprovisioned campaign", activeLinkedInConn(goodLinkedInCreds), &model.Campaign{PlatformCampaignID: ""}, "no platform campaign ID"},
		{"inactive connection", inactive, &model.Campaign{PlatformCampaignID: "555"}, "not active"},
		{"connection without account id", noAccount, &model.Campaign{PlatformCampaignID: "555"}, "no account id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("the platform must not be contacted when preflight fails")
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			d := NewLinkedInDispatcher(
				fakeConnReader{conn: tc.conn}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 15, 0, 0, 0, 0, time.UTC) }),
			)
			_, err := d.ReadMetrics(
				context.Background(), "proj", model.ProviderLinkedInAds, tc.campaign, model.MetricsWindowLast7Days,
			)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}

// TestLinkedIn_ReadMetrics_UnsupportedWindowBeatsUnusableConnection pins the ORDER of the
// two preflight checks, which the individual tests above cannot: each of them holds the
// other input valid. An unsupported window is a permanent 400 whatever state the
// connection is in, but if credential resolution ran first, a project with an inactive or
// incomplete connection would fail with a connection error that brief.go maps to 503 —
// telling the caller to retry a request that can never succeed. Every combination of an
// unmapped window with an unusable connection must still surface as 400.
func TestLinkedIn_ReadMetrics_UnsupportedWindowBeatsUnusableConnection(t *testing.T) {
	inactive := activeLinkedInConn(goodLinkedInCreds)
	inactive.Status = model.StatusInactive
	noAccount := activeLinkedInConn(goodLinkedInCreds)
	noAccount.AccountID = "   "
	badCreds := activeLinkedInConn(`{"accessToken":""}`)

	conns := map[string]*model.Connection{
		"inactive connection":               inactive,
		"connection without account id":     noAccount,
		"connection with empty accessToken": badCreds,
	}
	for _, window := range []model.MetricsWindow{model.MetricsWindowYesterday, model.MetricsWindowLast14Days} {
		for name, c := range conns {
			t.Run(string(window)+"/"+name, func(t *testing.T) {
				d := NewLinkedInDispatcher(fakeConnReader{conn: c}, identityEncryptor{})
				_, err := d.ReadMetrics(
					context.Background(), "proj", model.ProviderLinkedInAds,
					&model.Campaign{PlatformCampaignID: "555"}, window,
				)
				if err == nil {
					t.Fatal("expected an error")
				}
				if !errors.Is(err, domain.ErrMetricsWindowUnsupported) {
					t.Errorf("window %q with an unusable connection produced %v — the window check must run "+
						"BEFORE credential resolution, or brief.go reports a retryable 503 for a permanent 400", window, err)
				}
			})
		}
	}
}

// LinkedIn's toggle and metrics paths must classify the same four connection defects every
// other adapter classifies, so the endpoint stops answering the default 503 ("transient, retry
// later"). No amount of retrying fixes a credential blob that is not valid JSON, and a 503 both
// offers the user a useless retry affordance and makes user-repairable configuration look like a
// platform outage on a 5xx dashboard.
//
// Which status replaces it depends on the credential SCOPE: a project-owned row answers 409
// ("repair your connection"), and an LF system fallback row answers 500, because the project
// cannot repair a row it does not own. Both scopes are exercised by
// TestLinkedIn_UnusableConnectionIsTaggedOnEveryPath in connection_defect_tagging_test.go.
//
// Covers Dispatch as well as ToggleStatus and ReadMetrics (LFXV2-3196): all three resolve
// through resolveLinkedInCredentials. Dispatch additionally wraps the error in notCreated() to
// release the dispatch claim, which its row below asserts alongside the sentinels.
// A whitespace-padded access token must be trimmed ONCE, in the helper, so both callers get the
// same value. An earlier revision trimmed only for the empty check and returned the raw token:
// ToggleStatus then passed the padded token to NewClient while ReadMetrics trimmed it again, so
// the same stored credential worked on one path and failed upstream on the other — surfacing as
// a retryable 503 for a token that could never work, which is the defect class this PR fixes.
func TestLinkedIn_AccessTokenIsTrimmedOnceInTheHelper(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(`{"AccessToken":"  padded-token  "}`)}, identityEncryptor{})

	_, creds, err := d.resolveLinkedInCredentials(context.Background(), "proj", model.ProviderLinkedInAds, d.creds.existingResolver(""))
	if err != nil {
		t.Fatalf("resolveLinkedInCredentials: %v", err)
	}
	if creds.AccessToken != "padded-token" {
		t.Errorf("AccessToken = %q, want it trimmed — a caller passing this straight to NewClient would send an invalid Authorization header", creds.AccessToken)
	}
}

// Dispatch must ADOPT the trimmed token, not merely test it. Dispatch now resolves through
// resolveLinkedInCredentials, so the helper test above covers the value; this pins it on the
// WIRE for the create path, which once decoded inline. An earlier revision only tested
// TrimSpace(token) == "" and then sent the raw value, so a padded stored credential listed accounts successfully through discovery (which
// shares the helper) and was rejected upstream on create: the same connection working on one
// path and failing on the other, which is the misleading-discovery state the helper exists to
// prevent.
//
// Asserted on the WIRE. An earlier version of this test only checked that Dispatch did not
// reject the padded token as incomplete, which was true BEFORE the fix as well — it passed
// against the defect and proved nothing. The Authorization header is the only observable that
// distinguishes adopting the trim from testing it.
func TestLinkedIn_DispatchAdoptsTheTrimmedAccessToken(t *testing.T) {
	// The handler runs on its own goroutine, so the capture is guarded — an unsynchronized
	// capture is a data race under -race even though the read happens after Dispatch returns.
	var mu sync.Mutex
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if gotAuth == "" {
			gotAuth = r.Header.Get("Authorization")
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "adCampaignGroups"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
		case strings.Contains(r.URL.Path, "adCampaigns"):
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
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(`{"AccessToken":"  padded-token  ","clientId":"c","clientSecret":"s"}`)},
		identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock),
	)
	cfg := json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	mu.Lock()
	auth := gotAuth
	mu.Unlock()

	if auth != "Bearer padded-token" {
		t.Errorf("Authorization = %q, want %q — Dispatch sent the RAW token, so a padded stored credential fails upstream while discovery succeeds", auth, "Bearer padded-token")
	}
}

func TestLinkedIn_UnusableReasonsAreClassified(t *testing.T) {
	cases := []struct {
		name string
		conn *model.Connection
		enc  domain.Encryptor
		want error
	}{
		{
			name: "inactive",
			conn: &model.Connection{Provider: model.ProviderLinkedInAds, AccountID: "1", EncryptedCredentials: []byte(goodLinkedInCreds), Status: model.StatusInactive},
			enc:  identityEncryptor{},
			want: domain.ErrConnectionInactive,
		},
		{
			name: "undecodable credentials",
			conn: activeLinkedInConn(`{"AccessToken":`),
			enc:  identityEncryptor{},
			want: domain.ErrCredentialsUndecodable,
		},
		{
			name: "incomplete credentials",
			conn: activeLinkedInConn(`{"AccessToken":""}`),
			enc:  identityEncryptor{},
			want: domain.ErrCredentialsIncomplete,
		},
		{
			// LinkedIn's client is constructed with a RuntimeConfig naming the account, so an
			// empty account id cannot reach the platform at all. Before this it surfaced as an
			// unclassified error with no path to completion — the caller was told to retry
			// something only a human choosing an account can resolve.
			name: "no account selected",
			conn: &model.Connection{Provider: model.ProviderLinkedInAds, EncryptedCredentials: []byte(goodLinkedInCreds), ProviderConfig: map[string]string{"org_id": "o"}, Status: model.StatusActive},
			enc:  identityEncryptor{},
			want: domain.ErrAccountNotSelected,
		},
	}
	entryPoints := []struct {
		name string
		call func(t *testing.T, d *LinkedInDispatcher) error
	}{
		{"Dispatch", func(t *testing.T, d *LinkedInDispatcher) error {
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, nil)
			if camp != nil {
				t.Errorf("Dispatch returned a campaign %+v alongside a connection defect", camp)
			}
			// Still a pre-create failure: routing through the shared helper must not cost the
			// claim release, or a fixed connection could never be retried.
			if !isNoUpstreamCreate(err) {
				t.Errorf("Dispatch error %v is not NoUpstreamCreate, so the dispatch claim is retained", err)
			}
			return err
		}},
		{"ToggleStatus", func(t *testing.T, d *LinkedInDispatcher) error {
			camp := &model.Campaign{Platform: model.ProviderLinkedInAds, PlatformCampaignID: "777"}
			return d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, camp, model.CampaignRunPaused)
		}},
		{"ReadMetrics", func(t *testing.T, d *LinkedInDispatcher) error {
			camp := &model.Campaign{Platform: model.ProviderLinkedInAds, PlatformCampaignID: "777"}
			_, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds, camp, model.MetricsWindowLast30Days)
			return err
		}},
	}

	for _, ep := range entryPoints {
		for _, tc := range cases {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				d := NewLinkedInDispatcher(fakeConnReader{conn: tc.conn}, tc.enc)
				err := ep.call(t, d)

				if err == nil {
					t.Fatalf("want an error for %s, got nil", tc.name)
				}
				// BOTH sentinels: ErrConnectionNotUsable is what maps the response to 409, and
				// the reason sentinel is what `unusableConnectionReason` reports in the log so
				// an operator learns WHICH defect without the error text being rendered.
				if !errors.Is(err, domain.ErrConnectionNotUsable) {
					t.Errorf("error %v is not tagged ErrConnectionNotUsable, so it falls through to the 503 default", err)
				}
				if !errors.Is(err, tc.want) {
					t.Errorf("error %v does not carry the %v reason sentinel", err, tc.want)
				}
			})
		}
	}
}

// TestLinkedIn_ToggleStatus_ForeignAccountIs409AndNeverMutates pins the account-provenance
// guard on the TOGGLE path. LinkedIn campaign ids are unique only WITHIN a sponsored ad
// account, so once a project's connection is re-pointed the stored id addressed against the
// new account can collide with an unrelated campaign and PAUSE OR ACTIVATE something this
// project does not own. The refusal must be a non-retryable ErrCampaignAccountMismatch (409)
// raised before LinkedIn is contacted at all, and it must sit above BOTH branches.
//
// The ACTIVATE case is what pins the ORDERING: UpdateCampaignAndCreativesStatus discovers the
// campaign's creatives and refuses an activate with none servable
// (ErrCampaignNotProvisioned). Were the guard placed after that call, a foreign-account
// activate would answer "zero creatives" — a fact about the WRONG campaign, obtained by
// contacting LinkedIn. The handler below fails the test on any request for that reason.
//
// Both blob shapes are covered: the explicit accountId the create path stamps, and the legacy
// row that only carries the account in its Campaign Manager URL path.
func TestLinkedIn_ToggleStatus_ForeignAccountIs409AndNeverMutates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"accountId field", `{"campaignId":"555","accountId":"999888777"}`},
		{"legacy url fallback", `{"campaignId":"555","linkedInUrl":"https://www.linkedin.com/campaignmanager/accounts/999888777/campaigns/555"}`},
	} {
		for _, status := range []string{model.CampaignRunPaused, model.CampaignRunActive} {
			t.Run(tc.name+"/status="+status, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					// Covers BOTH the mutation and the creative-discovery GET that precedes it:
					// a campaign in another account must not be described, let alone changed.
					t.Errorf("LinkedIn must not be contacted for a campaign owned by another ad account: %s %s", r.Method, r.URL.Path)
				}))
				defer srv.Close()
				// activeLinkedInConn resolves to account 123456789; the rows record 999888777.
				d := NewLinkedInDispatcher(
					fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
					linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
				)
				camp := &model.Campaign{PlatformCampaignID: "555", Result: json.RawMessage(tc.result)}
				err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, camp, status)
				if err == nil {
					t.Fatal("expected a mismatch error")
				}
				if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
					t.Errorf("error must wrap ErrCampaignAccountMismatch (409), got %T: %v", err, err)
				}
				// The mismatch must be the answer, not a narrower guard that masks it.
				if errors.Is(err, domain.ErrCampaignNotProvisioned) {
					t.Errorf("a foreign-account campaign must answer the mismatch, not a provisioning verdict about another account's campaign: %v", err)
				}
				// Assert the VALUES: a message naming the wrong pair would still satisfy the
				// sentinel check above.
				if !strings.Contains(err.Error(), "999888777") || !strings.Contains(err.Error(), "123456789") {
					t.Errorf("error must name the created account (999888777) and the resolved one (123456789), got %v", err)
				}
			})
		}
	}
}

// TestLinkedIn_ToggleStatus_MatchingOrUnknownAccountStillToggles is the guard's other half: a
// row recording the SAME account, and a legacy row recording none at all, must still toggle.
// Absence means "unknown, proceed" — turning it into a refusal would strand every campaign
// created before the account id was stamped into the result blob.
func TestLinkedIn_ToggleStatus_MatchingOrUnknownAccountStillToggles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"matching accountId", `{"campaignId":"555","accountId":"123456789"}`},
		{"matching url fallback", `{"campaignId":"555","linkedInUrl":"https://www.linkedin.com/campaignmanager/accounts/123456789/campaigns/555"}`},
		{"no provenance recorded", `{"campaignId":"555"}`},
		{"no result blob at all", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotCh := make(chan struct{ method, path, restli, status string }, 8)
			srv := httptest.NewServer(linkedinToggleHandler(t, gotCh, "urn:li:sponsoredCreative:900"))
			defer srv.Close()
			d := NewLinkedInDispatcher(
				fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
			)
			camp := &model.Campaign{PlatformCampaignID: "555"}
			if tc.result != "" {
				camp.Result = json.RawMessage(tc.result)
			}
			if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, camp, model.CampaignRunActive); err != nil {
				t.Fatalf("ToggleStatus must proceed for a matching/unknown account, got %v", err)
			}
			close(gotCh)
			var mutations int
			for r := range gotCh {
				if r.method != http.MethodGet {
					mutations++
				}
			}
			// The point of the half: the guard let the call THROUGH. Asserting only "no error"
			// would also pass if the toggle silently did nothing.
			if mutations == 0 {
				t.Error("a matching/unknown-account campaign must actually be toggled, but no mutation reached LinkedIn")
			}
		})
	}
}

// TestLinkedIn_ReadMetrics_ForeignAccountIs409AndNeverQueries pins the same guard on the READ
// path. The Ad Analytics finder is scoped by the sponsoredAccount URN built from the CURRENT
// connection, so the stored campaign id read under a re-pointed account returns either nothing
// — a false "zero activity" — or an unrelated campaign's numbers rendered as this campaign's
// measurement. The read must fail with ErrCampaignAccountMismatch (409) and never reach
// LinkedIn.
func TestLinkedIn_ReadMetrics_ForeignAccountIs409AndNeverQueries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"accountId field", `{"campaignId":"555","accountId":"999888777"}`},
		{"legacy url fallback", `{"campaignId":"555","linkedInUrl":"https://www.linkedin.com/campaignmanager/accounts/999888777/campaigns/555"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("LinkedIn must not be queried for a campaign owned by another ad account: %s %s", r.Method, r.URL.Path)
			}))
			defer srv.Close()
			d := NewLinkedInDispatcher(
				fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 15, 0, 0, 0, 0, time.UTC) }),
			)
			camp := &model.Campaign{PlatformCampaignID: "555", Result: json.RawMessage(tc.result)}
			got, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds, camp, model.MetricsWindowLast7Days)
			if err == nil {
				t.Fatal("expected a mismatch error")
			}
			if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
				t.Errorf("error must wrap ErrCampaignAccountMismatch (409), got %T: %v", err, err)
			}
			if got != nil {
				t.Errorf("a refused read must return no metrics, got %+v", got)
			}
			if !strings.Contains(err.Error(), "999888777") || !strings.Contains(err.Error(), "123456789") {
				t.Errorf("error must name the created account (999888777) and the resolved one (123456789), got %v", err)
			}
		})
	}
}

// TestLinkedIn_ReadMetrics_MatchingOrUnknownAccountStillReads is the read guard's other half:
// it must not become a wall. A row that cannot PROVE a mismatch must still be read.
func TestLinkedIn_ReadMetrics_MatchingOrUnknownAccountStillReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"matching accountId", `{"campaignId":"555","accountId":"123456789"}`},
		{"matching url fallback", `{"campaignId":"555","linkedInUrl":"https://www.linkedin.com/campaignmanager/accounts/123456789/campaigns/555"}`},
		{"no provenance recorded", `{"campaignId":"555"}`},
		{"unparseable result blob", `not json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var queried bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				queried = true
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"elements":[{"impressions":1000,"clicks":40,"costInLocalCurrency":"25.50"}]}`)
			}))
			defer srv.Close()
			d := NewLinkedInDispatcher(
				fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 15, 0, 0, 0, 0, time.UTC) }),
			)
			camp := &model.Campaign{PlatformCampaignID: "555", Result: json.RawMessage(tc.result)}
			got, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds, camp, model.MetricsWindowLast7Days)
			if err != nil {
				t.Fatalf("ReadMetrics must proceed for a matching/unknown account, got %v", err)
			}
			if got == nil || got.Impressions != 1000 {
				t.Errorf("want the platform's metrics (1000 impressions), got %+v", got)
			}
			mu.Lock()
			defer mu.Unlock()
			if !queried {
				t.Error("a matching/unknown-account campaign must actually be read, but LinkedIn was never queried")
			}
		})
	}
}

// TestLinkedIn_DispatchStampsCreatingAccount closes the loop the guard depends on: it drives a
// REAL create through the client and asserts the persisted Result blob records the account,
// readable by the very function the guard calls.
//
// LinkedIn does have a URL fallback, so a lost stamp would not disable the guard outright —
// but it would silently downgrade every new row to the legacy path, and asserting through
// linkedInCreationAccountID pins reader and writer to the SAME persisted shape either way.
func TestLinkedIn_DispatchStampsCreatingAccount(t *testing.T) {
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
	d := NewLinkedInDispatcher(
		fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	cfg := json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]
	}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	// activeLinkedInConn resolves to account 123456789, so that is what a created row records.
	if got := linkedInCreationAccountID(camp); got != "123456789" {
		t.Errorf("a created row must record its creating account: linkedInCreationAccountID = %q, want %q (blob: %s)", got, "123456789", camp.Result)
	}
}

// TestLinkedIn_ListAccountCampaignMetrics_SystemRowReadsOnlyItsOwnAccounts: since #581 a project
// with no LinkedIn connection of its own is monitored through the LF system row (the read is
// campaign-scoped by the orchestrator, MonitorScopeForAccount), but only on an account that row is
// configured for: its default or a grant. Any other account the shared token happens to reach
// keeps round-16's 404, and LinkedIn is never contacted for it.
func TestLinkedIn_ListAccountCampaignMetrics_SystemRowReadsOnlyItsOwnAccounts(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	reached := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := paths
		paths = nil
		return out
	}
	d := NewLinkedInDispatcher(&scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: grantedSystemRow()}},
		identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	_, err := d.ListAccountCampaignMetrics(context.Background(), "cncf", model.ProviderLinkedInAds, "123456789", 30)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound for an account the system row is not configured for", err)
	}
	if r := reached(); len(r) != 0 {
		t.Fatalf("LinkedIn was contacted for an ungranted account: %v", r)
	}
	for _, account := range []string{"538170226", "500928401"} {
		_, err := d.ListAccountCampaignMetrics(context.Background(), "cncf", model.ProviderLinkedInAds, account, 30)
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrAccountNotManagedByConnection) {
			t.Fatalf("monitor on the system row's account %s was refused: %v", account, err)
		}
		r := reached()
		if len(r) == 0 || !strings.Contains(r[0], account) {
			t.Fatalf("monitor on %s reached %v, want a read of that account", account, r)
		}
	}
}

// TestLinkedIn_ListAccountCampaignMetrics_AccountScope pins the account-scope guard as a
// TABLE over every state the request can be in, not just the mismatch that motivated it.
//
// The upstream is a local stub (linkedin.WithBaseURL), matching how the rest of this file
// drives the client. An earlier version of this test omitted it and so reached the real
// api.linkedin.com: the permitted arms "passed" only because LinkedIn answered 401, which
// makes the test red in CI without egress, flaky with it, and silently dependent on a
// vendor's current auth behaviour. Local review caught it by running with the network
// blocked, where both permitted arms failed.
//
// The permitted arms assert on the PATH the request reached. Stated precisely, because two
// earlier versions of this comment claimed more than the assertion delivers: it proves the
// request WAS issued and carried the matching account. It does NOT discriminate stored-from-
// caller — the guard passes only when the two are equal after trimming, so no assertion on
// this path can tell them apart — and it cannot detect a guard that is missing altogether,
// since "the read proceeds" is equally true with none. The refusal arms carry both of those:
// they assert the stub was never called at all, and mutation confirms they fail when the
// guard call is removed.
func TestLinkedIn_ListAccountCampaignMetrics_AccountScope(t *testing.T) {
	cases := []struct {
		name      string
		stored    *string // nil keeps the fixture's 123456789
		requested string
		// wantErr is the sentinel the guard must answer with, on the arms that refuse.
		wantErr error
		// wantPath, on a permitted arm, is the upstream path fragment the request must
		// reach — proving both that the guard let it through and that it forwarded the
		// STORED account.
		wantPath string
	}{
		{
			name:      "a different account is refused as a request mismatch",
			requested: "999999999",
			wantErr:   domain.ErrAccountNotManagedByConnection,
		},
		{
			name:      "an unselected stored account is an account_not_selected setup state",
			stored:    strPtr("   "),
			requested: "999999999",
			wantErr:   domain.ErrAccountNotSelected,
		},
		{
			name:      "a padded request never reaches the guard — the validator refuses it first",
			requested: "  123456789  ",
			wantErr:   domain.ErrAccountIDMalformed,
		},
		{
			name:      "the connection's own account reaches upstream as that account",
			requested: "123456789",
			wantPath:  "adAccounts/123456789/",
		},
		{
			name:      "whitespace around the STORED account does not make a matching request a mismatch",
			stored:    strPtr("  123456789  "),
			requested: "123456789",
			wantPath:  "adAccounts/123456789/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				if gotPath == "" {
					gotPath = r.URL.Path
				}
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)

			conn := activeLinkedInConn(goodLinkedInCreds)
			if tc.stored != nil {
				conn.AccountID = *tc.stored
			}
			d := NewLinkedInDispatcher(&scopedConnReader{
				rows: map[string]*model.Connection{"cncf": conn},
			}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

			_, err := d.ListAccountCampaignMetrics(context.Background(), "cncf", model.ProviderLinkedInAds, tc.requested, 30)
			if err == nil {
				t.Fatalf("err = nil, want a failure (the stub answers 401)")
			}

			mu.Lock()
			reached := gotPath
			mu.Unlock()

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if reached != "" {
					t.Fatalf("a refused request still reached upstream at %q — the guard must "+
						"refuse before any request is issued", reached)
				}
				return
			}

			if errors.Is(err, domain.ErrAccountNotManagedByConnection) {
				t.Fatalf("the guard refused the connection's OWN account (requested %q): %v", tc.requested, err)
			}
			if !strings.Contains(reached, tc.wantPath) {
				t.Fatalf("reached upstream path %q, want it to contain %q — a permitted read must "+
					"proceed with the account the connection stores", reached, tc.wantPath)
			}
		})
	}
}
