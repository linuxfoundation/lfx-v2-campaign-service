// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// #786: a convention-named campaign's identity is a label, not a name suffix.

const (
	idBase   = "Events | KubeCon EU 2027 | EMEA | Conversions | Intent | DG Display | CNCF | MoFU"
	idSuffix = "e9292fed3858-demand-gen-3"
	idLabel  = "lfx:e9292fed-3858-4a8b-9c1d-000000000001:demand-gen:3"
	// idLabelResource is the account's copy of idLabel in the fakes below.
	idLabelResource = "customers/1234567890/labels/77"
	idCampaignID    = "24433950855"
)

func identityInput() CampaignInput {
	return CampaignInput{NameBase: idBase, NameSuffix: idSuffix, IdentityLabel: idLabel, Project: "p", EventName: "e"}
}

// The campaign's own name is the convention name alone; the budget and ad group keep the suffix,
// and the pre-#786 name is still known for the lookup.
func TestComposeName_IdentityLabelGivesCleanCampaignName(t *testing.T) {
	in := identityInput()
	cases := map[string]string{
		CampaignKindDemandGen:                idBase,
		CampaignKindSearch:                   idBase,
		budgetKindFor(CampaignKindDemandGen): idBase + " | " + budgetKindFor(CampaignKindDemandGen) + " | " + idSuffix,
		"Ad Group":                           idBase + " | Ad Group | " + idSuffix,
	}
	for kind, want := range cases {
		if got := ComposeName(kind, in); got != want {
			t.Errorf("ComposeName(%q) = %q, want %q", kind, got, want)
		}
	}
	if got := strings.Count(ComposeName(CampaignKindDemandGen, in), "|"); got != 7 {
		t.Errorf("campaign name has %d delimiters, want 7 (8 segments)", got)
	}
	if got, want := legacyCampaignName(CampaignKindDemandGen, in), idBase+" | "+idSuffix; got != want {
		t.Errorf("legacyCampaignName = %q, want %q", got, want)
	}
	// Without a convention name the label changes nothing.
	legacy := CampaignInput{Project: "CNCF", EventName: "KubeCon", NameSuffix: "brief-1", IdentityLabel: idLabel}
	if got := ComposeName(CampaignKindSearch, legacy); got != "LFX | "+CampaignKindSearch+" | CNCF | KubeCon | brief-1" {
		t.Errorf("legacy ComposeName = %q", got)
	}
}

func TestIdentityFor_RefusesABadLabel(t *testing.T) {
	for name, label := range map[string]string{
		"no prefix":   "e9292fed:demand-gen:1",
		"prefix only": "lfx:",
		"too long":    "lfx:" + strings.Repeat("a", maxLabelNameRunes),
		"newline":     "lfx:a\nb",
	} {
		in := identityInput()
		in.IdentityLabel = label
		if _, err := identityFor(CampaignKindDemandGen, in); err == nil {
			t.Errorf("%s: identityFor accepted %q", name, label)
		}
	}
	if id, err := identityFor(CampaignKindDemandGen, identityInput()); err != nil || id.label != idLabel || id.legacyName != idBase+" | "+idSuffix {
		t.Errorf("identityFor = %+v, %v", id, err)
	}
}

// A convention name ending in a brief-id suffix segment could equal another brief's pre-#786
// name, which the legacy lookup would then meet, so it is refused before anything is read.
func TestIdentityFor_RefusesASuffixShapedLastSegment(t *testing.T) {
	for _, last := range []string{
		"e9292fed3858", "E9292FED3858", "e9292fed3858-demand-gen", "e9292fed3858-3", "e9292fed3858-demand-gen-3",
		// The full brief id that ends a name composed without campaignName, bare and on a later slot.
		"e9292fed-3858-4a8b-9c1d-000000000001", "E9292FED-3858-4A8B-9C1D-000000000001", "e9292fed-3858-4a8b-9c1d-000000000001-2",
	} {
		in := identityInput()
		in.NameBase = idBase + " | " + last
		_, err := identityFor(CampaignKindDemandGen, in)
		var refusal *domain.PreflightRefusal
		if !errors.As(err, &refusal) {
			t.Errorf("last segment %q: err = %v, want a PreflightRefusal", last, err)
		}
	}
	for _, last := range []string{"BoFU", "e9292fed385", "2026-12-17", "e9292fed3858x", "e9292fed-3858-4a8b-9c1d-00000000000"} {
		in := identityInput()
		in.NameBase = idBase + " | " + last
		if _, err := identityFor(CampaignKindDemandGen, in); err != nil {
			t.Errorf("last segment %q: err = %v, want none", last, err)
		}
	}
}

// identityAccount is a fake account for the identity lookups. byName maps a campaign name to the
// live campaign id holding it; labels are the label names on idCampaignID (an empty name renders
// a row with no label name). Every mutate is recorded and refused, so a test fails if a lookup
// writes anything.
type identityAccount struct {
	byName map[string]string
	labels []string

	mu       sync.Mutex
	mutates  []string
	searches []string
}

func (a *identityAccount) client(t *testing.T) *Client {
	t.Helper()
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "googleAds:search") {
			a.mu.Lock()
			a.mutates = append(a.mutates, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			a.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var q struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &q)
		a.mu.Lock()
		a.searches = append(a.searches, q.Query)
		a.mu.Unlock()
		rows := []json.RawMessage{}
		switch {
		case bytes.Contains(raw, []byte(campaignByNameQueryMarker)):
			for name, id := range a.byName {
				if lit, _ := gaqlStringLiteral(name); strings.Contains(q.Query, "campaign.name = "+lit+" ") {
					rows = append(rows, lookupRow(id, name, StatusPaused))
				}
			}
		case strings.Contains(q.Query, "FROM campaign_label WHERE campaign.id = "):
			for _, l := range a.labels {
				if l == "" {
					rows = append(rows, json.RawMessage(`{"campaign":{"id":"`+idCampaignID+`"},"label":{"resourceName":"customers/1234567890/labels/9"}}`))
					continue
				}
				rows = append(rows, json.RawMessage(`{"campaign":{"id":"`+idCampaignID+`"},"label":{"resourceName":"customers/1234567890/labels/9","name":`+jsonQuote(l)+`}}`))
			}
		case strings.Contains(q.Query, "campaign.id = "+idCampaignID):
			// GetCampaignSettings for the campaign found: live, on existingCampaignBudgetID.
			rows = append(rows, json.RawMessage(`{"campaign":{"resourceName":"customers/1234567890/campaigns/`+idCampaignID+`","id":"`+idCampaignID+`","status":"PAUSED","advertisingChannelType":"SEARCH"},"campaignBudget":{"id":"`+existingCampaignBudgetID+`","amountMicros":"5000000","period":"DAILY","deliveryMethod":"STANDARD","explicitlyShared":false}}`))
		default:
			t.Errorf("unexpected search: %s", q.Query)
		}
		_ = json.NewEncoder(w).Encode(searchResponse{Results: rows})
	})
	return existingCampaignClient(t, srv)
}

func (a *identityAccount) recordedMutates() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.mutates...)
}

func TestFindOwnCampaign(t *testing.T) {
	legacyName := idBase + " | " + idSuffix
	cases := []struct {
		name        string
		acct        *identityAccount
		wantID      string
		wantName    string
		wantRefusal bool
	}{
		{name: "free name", acct: &identityAccount{}},
		{
			name:   "pre-#786 suffixed name, unlabelled, is this row's campaign",
			acct:   &identityAccount{byName: map[string]string{legacyName: idCampaignID}},
			wantID: idCampaignID, wantName: legacyName,
		},
		{
			name:   "pre-#786 suffixed name carrying this slot's label",
			acct:   &identityAccount{byName: map[string]string{legacyName: idCampaignID}, labels: []string{idLabel}},
			wantID: idCampaignID, wantName: legacyName,
		},
		{
			name:        "pre-#786 suffixed name carrying another slot's label of this brief",
			acct:        &identityAccount{byName: map[string]string{legacyName: idCampaignID}, labels: []string{"lfx:e9292fed-3858-4a8b-9c1d-000000000001:demand-gen:2"}},
			wantRefusal: true,
		},
		{
			name:        "pre-#786 suffixed name carrying another brief's label",
			acct:        &identityAccount{byName: map[string]string{legacyName: idCampaignID}, labels: []string{"lfx:0000aaaa-0000-0000-0000-000000000002:search:1"}},
			wantRefusal: true,
		},
		{
			name:   "clean name carrying this slot's label",
			acct:   &identityAccount{byName: map[string]string{idBase: idCampaignID}, labels: []string{"Q1", idLabel}},
			wantID: idCampaignID, wantName: idBase,
		},
		{
			name:        "clean name carrying another slot's label",
			acct:        &identityAccount{byName: map[string]string{idBase: idCampaignID}, labels: []string{"lfx:e9292fed-3858-4a8b-9c1d-000000000001:demand-gen:2"}},
			wantRefusal: true,
		},
		{
			name:        "clean name on a hand-built campaign",
			acct:        &identityAccount{byName: map[string]string{idBase: idCampaignID}, labels: []string{"Q1"}},
			wantRefusal: true,
		},
		{
			// No claim by inference: even this slot's own campaign whose label step failed is
			// refused, and the refusal names the label an operator can attach.
			name:        "clean name, unlabelled",
			acct:        &identityAccount{byName: map[string]string{idBase: idCampaignID}},
			wantRefusal: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.acct.client(t)
			id, name, err := c.FindOwnCampaign(context.Background(), CampaignKindDemandGen, identityInput())
			if tc.wantRefusal {
				var refusal *domain.PreflightRefusal
				if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "already used by campaign "+idCampaignID) || !strings.Contains(err.Error(), "attach the label "+idLabel) {
					t.Fatalf("err = %v, want a refusal naming campaign %s and label %s", err, idCampaignID, idLabel)
				}
			} else if err != nil {
				t.Fatalf("FindOwnCampaign: %v", err)
			}
			if id != tc.wantID || name != tc.wantName {
				t.Errorf("FindOwnCampaign = (%q, %q), want (%q, %q)", id, name, tc.wantID, tc.wantName)
			}
			if got := tc.acct.recordedMutates(); len(got) != 0 {
				t.Errorf("mutates = %v, want none: the lookup only reads", got)
			}
		})
	}
}

// A label row that cannot say which label it is cannot support "no LFX label" either.
func TestFindOwnCampaign_IncompleteLabelRowFails(t *testing.T) {
	acct := &identityAccount{byName: map[string]string{idBase: idCampaignID}, labels: []string{""}}
	_, _, err := acct.client(t).FindOwnCampaign(context.Background(), CampaignKindDemandGen, identityInput())
	var refusal *domain.PreflightRefusal
	if err == nil || errors.As(err, &refusal) || !strings.Contains(err.Error(), "no label name") {
		t.Fatalf("err = %v, want the unreadable-row failure, not a refusal or an absence", err)
	}
}

// A retry of a pre-#786 row meeting its own suffixed campaign reports it under THAT name, with
// its budget, and writes nothing.
func TestCreateCampaign_LegacyNameIsReportedTaken(t *testing.T) {
	legacyName := idBase + " | " + idSuffix
	acct := &identityAccount{byName: map[string]string{legacyName: idCampaignID}}
	in := sampleInput()
	in.NameBase, in.NameSuffix, in.IdentityLabel = idBase, idSuffix, idLabel
	res, err := acct.client(t).CreateCampaign(context.Background(), in)
	if res == nil || err == nil {
		t.Fatalf("CreateCampaign = (%v, %v), want the campaign_name_taken partial", res, err)
	}
	if outcome, _ := CreateOutcome(res, err); outcome != domain.CreateOutcomeCampaignNameTaken {
		t.Errorf("outcome = %q, want %q", outcome, domain.CreateOutcomeCampaignNameTaken)
	}
	if res.CampaignName != legacyName || res.CampaignBudgetID != existingCampaignBudgetID {
		t.Errorf("partial = (%q, budget %q), want (%q, %s)", res.CampaignName, res.CampaignBudgetID, legacyName, existingCampaignBudgetID)
	}
	if got := acct.recordedMutates(); len(got) != 0 {
		t.Errorf("mutates = %v, want none", got)
	}
}

// The attach is confirmed only by the CampaignLabel name of the exact pair asked for.
func TestAttachCampaignLabel_RequiresTheExactPair(t *testing.T) {
	campaign := "customers/1234567890/campaigns/" + idCampaignID
	for answer, wantErr := range map[string]bool{
		"customers/1234567890/campaignLabels/" + idCampaignID + "~77": false,
		"customers/1234567890/campaignLabels/999~77":                  true,
		"customers/1234567890/campaignLabels/" + idCampaignID + "~78": true,
		"customers/1234567890/campaignLabels/" + idCampaignID:         true,
	} {
		srv := demandGenTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"`+answer+`"}]}`)
		})
		err := existingCampaignClient(t, srv).attachCampaignLabel(context.Background(), campaign, idLabelResource)
		if (err != nil) != wantErr {
			t.Errorf("answer %q: err = %v, want error %v", answer, err, wantErr)
		}
	}
}

// A create meeting a clean name held by someone else's campaign writes nothing and is refused
// pre-create, so the claim is released and the operator sees which campaign holds the name.
func TestCreateCampaign_NameHeldByAnotherCampaignIsRefusedBeforeAnyWrite(t *testing.T) {
	acct := &identityAccount{byName: map[string]string{idBase: idCampaignID}}
	c := acct.client(t)
	in := sampleInput()
	in.NameBase, in.NameSuffix, in.IdentityLabel = idBase, idSuffix, idLabel
	res, err := c.CreateCampaign(context.Background(), in)
	if res != nil {
		t.Fatalf("res = %+v, want a pre-create (nil, err)", res)
	}
	var refusal *domain.PreflightRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want an operator-safe refusal", err)
	}
	if got := acct.recordedMutates(); len(got) != 0 {
		t.Errorf("mutates = %v, want none", got)
	}
}

// With an identity label, Google's DUPLICATE_CAMPAIGN_NAME after a clean pre-write check is not
// put down to an earlier attempt: a removed campaign may hold the name.
func TestDuplicateCampaignNameHint(t *testing.T) {
	if got := duplicateCampaignNameHint(campaignIdentity{}); !strings.Contains(got, "a prior attempt likely created it") {
		t.Errorf("legacy hint = %q", got)
	}
	if got := duplicateCampaignNameHint(campaignIdentity{label: idLabel}); !strings.Contains(got, "a removed campaign may still hold it") {
		t.Errorf("identity hint = %q", got)
	}
}

// ensureIdentityLabel's read-back decides whether a created campaign gets its label: every
// arm that may have created the label reads it back, and only a label that is really absent
// (or a read that fails) fails the step.
func TestEnsureIdentityLabel(t *testing.T) {
	labelRow := `{"label":{"resourceName":"` + idLabelResource + `","name":` + jsonQuote(idLabel) + `,"status":"ENABLED"}}`
	cases := []struct {
		name string
		// lookups answers the label searches in order (the last answer repeats); a value of
		// "500" answers 500.
		lookups    []string
		mutateCode int
		mutateBody string
		want       string
		wantErr    string
		wantCreate bool
	}{
		{name: "already in the account", lookups: []string{labelRow}, want: idLabelResource},
		{name: "created", lookups: []string{""}, mutateCode: 200, mutateBody: `{"results":[{"resourceName":"` + idLabelResource + `"}]}`, want: idLabelResource, wantCreate: true},
		{name: "create refused but the label exists", lookups: []string{"", labelRow}, mutateCode: 400, want: idLabelResource, wantCreate: true},
		{name: "2xx without a resource name, label found", lookups: []string{"", labelRow}, mutateCode: 200, mutateBody: `{"results":[]}`, want: idLabelResource, wantCreate: true},
		{name: "create refused and no label", lookups: []string{""}, mutateCode: 400, wantErr: "no such label exists", wantCreate: true},
		{name: "2xx without a resource name, read-back fails", lookups: []string{"", "500"}, mutateCode: 200, mutateBody: `{}`, wantErr: "the create answered 2xx without a usable label resource name", wantCreate: true},
		{name: "two enabled labels of the name", lookups: []string{labelRow[:len(labelRow)-2] + `}},` + strings.Replace(labelRow, "/labels/77", "/labels/78", 1)}, wantErr: "two enabled labels"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				n       int
				created bool
			)
			srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				mu.Lock()
				defer mu.Unlock()
				if strings.HasSuffix(r.URL.Path, "/labels:mutate") {
					created = true
					w.WriteHeader(tc.mutateCode)
					_, _ = io.WriteString(w, tc.mutateBody)
					return
				}
				answer := tc.lookups[min(n, len(tc.lookups)-1)]
				n++
				if answer == "500" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, `{"results":[`+answer+`]}`)
			})
			got, err := existingCampaignClient(t, srv).ensureIdentityLabel(context.Background(), idLabel)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "%!") {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("ensureIdentityLabel = (%q, %v), want %q", got, err, tc.want)
			}
			if created != tc.wantCreate {
				t.Errorf("labels:mutate sent = %v, want %v", created, tc.wantCreate)
			}
		})
	}
}
