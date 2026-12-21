// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestValidateEntityID(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"2054937812345678901", true}, {"t5_ag", true}, {strings.Repeat("a", 64), true},
		{"", false}, {strings.Repeat("a", 65), false}, {"a/b", false}, {" a", false}, {"a?b", false}, {"a-b", false},
	} {
		if got := ValidateEntityID(tc.id) == nil; got != tc.ok {
			t.Errorf("ValidateEntityID(%q) ok = %v, want %v", tc.id, got, tc.ok)
		}
	}
}

func TestGetEntityStatus(t *testing.T) {
	cases := []struct {
		name, entity, body string
		status             int
		want               EntityStatus
		wantErr            string
		mismatch           bool
	}{
		{name: "ad group", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag1","name":" KubeCon — Communities ","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","configured_status":"ACTIVE"}}`,
			want: EntityStatus{ID: "ag1", Name: "KubeCon — Communities", CampaignID: "t3_c", ConfiguredStatus: "ACTIVE"}},
		{name: "an over-long name is dropped", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag1","name":"` + strings.Repeat("n", maxEntityNameLen+1) + `","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","configured_status":"ACTIVE"}}`,
			want: EntityStatus{ID: "ag1", CampaignID: "t3_c", ConfiguredStatus: "ACTIVE"}},
		{name: "ad", entity: entityAds, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","ad_group_id":"g9","configured_status":"PAUSED"}}`,
			want: EntityStatus{ID: "ag1", CampaignID: "t3_c", AdGroupID: "g9", ConfiguredStatus: "PAUSED"}},
		{name: "an ad's post id", entity: entityAds, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","ad_group_id":"g9","post_id":" t3_old ","configured_status":"PAUSED"}}`,
			want: EntityStatus{ID: "ag1", CampaignID: "t3_c", AdGroupID: "g9", ConfiguredStatus: "PAUSED", PostID: "t3_old"}},
		{name: "a malformed post id is dropped", entity: entityAds, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","ad_group_id":"g9","post_id":"t3_old\u003cscript\u003e","configured_status":"PAUSED"}}`,
			want: EntityStatus{ID: "ag1", CampaignID: "t3_c", AdGroupID: "g9", ConfiguredStatus: "PAUSED"}},
		{name: "an over-long post id is dropped", entity: entityAds, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","ad_group_id":"g9","post_id":"` + strings.Repeat("p", maxEntityIDLen+1) + `","configured_status":"PAUSED"}}`,
			want: EntityStatus{ID: "ag1", CampaignID: "t3_c", AdGroupID: "g9", ConfiguredStatus: "PAUSED"}},
		{name: "another account", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"t2_other","campaign_id":"t3_c","configured_status":"ACTIVE"}}`, mismatch: true},
		{name: "no account", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag1","campaign_id":"t3_c","configured_status":"ACTIVE"}}`, mismatch: true},
		{name: "another id", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag2","ad_account_id":"` + testAccount.AccountID + `"}}`, wantErr: "does not describe"},
		{name: "duplicated key", entity: entityAdGroups, status: http.StatusOK,
			body: `{"data":{"id":"ag1","ad_account_id":"t2_other","ad_account_id":"` + testAccount.AccountID + `"}}`, wantErr: "ag1"},
		{name: "404", entity: entityAds, status: http.StatusNotFound, body: `{}`, wantErr: "404"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := budgetTestClient(t, tc.status, tc.body)
			var got *EntityStatus
			var err error
			if tc.entity == entityAds {
				got, err = c.GetAdStatus(context.Background(), "ag1")
			} else {
				got, err = c.GetAdGroupStatus(context.Background(), "ag1")
			}
			if reqs := seen(); len(reqs) != 1 || !strings.HasPrefix(reqs[0], "GET /api/v3/"+tc.entity+"/ag1") {
				t.Fatalf("requests = %v", reqs)
			}
			switch {
			case tc.mismatch:
				if !errors.Is(err, ErrEntityAccountMismatch) {
					t.Fatalf("want an account mismatch, got %v", err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want an error containing %q, got %v", tc.wantErr, err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if got.ID != tc.want.ID || got.Name != tc.want.Name || got.CampaignID != tc.want.CampaignID || got.AdGroupID != tc.want.AdGroupID || got.ConfiguredStatus != tc.want.ConfiguredStatus || got.PostID != tc.want.PostID {
					t.Fatalf("got %+v, want %+v", got, tc.want)
				}
			}
		})
	}
}

func TestSetEntityStatus(t *testing.T) {
	body := `{"data":{"id":"ad1","ad_account_id":"` + testAccount.AccountID + `","campaign_id":"t3_c","ad_group_id":"g1","configured_status":"ACTIVE"}}`
	c, seen := budgetTestClient(t, http.StatusOK, body)
	if err := c.SetEntityStatus(context.Background(), &EntityStatus{ID: "ad1"}, StatusPaused); !errors.Is(err, errStatusNotRead) {
		t.Fatalf("a status not read must not be written: %v", err)
	}
	st, err := c.GetAdStatus(context.Background(), "ad1")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetEntityStatus(context.Background(), st, "RUNNING"); err == nil {
		t.Fatal("an unknown status must be refused")
	}
	if err := c.SetEntityStatus(context.Background(), st, StatusPaused); err != nil {
		t.Fatal(err)
	}
	reqs := seen()
	if len(reqs) != 2 || reqs[1] != `PATCH /api/v3/ads/ad1 {"data":{"configured_status":"PAUSED"}}` {
		t.Fatalf("want one read then one PATCH, got %v", reqs)
	}
}

func TestSetEntityStatus_5xxIsUnconfirmed(t *testing.T) {
	c, _ := budgetWriteTestClient(t, http.StatusBadGateway, `{}`)
	st := &EntityStatus{ID: "ag1", entity: entityAdGroups, path: "/ad_groups/ag1"}
	err := c.SetEntityStatus(context.Background(), st, StatusPaused)
	if err == nil || !IsOutcomeUnconfirmed(err) {
		t.Fatalf("a 5xx on the PATCH must be unconfirmed, got %v", err)
	}
}

func TestActivateCampaignTreeHolding_SkipsTheHeldEntities(t *testing.T) {
	c, seen := budgetWriteTestClient(t, http.StatusOK, `{"data":{}}`)
	err := c.ActivateCampaignTreeHolding(context.Background(), "t3_c", []string{"g1", "g2"}, []string{"a1", "a2", "a3"}, []string{"g2"}, []string{"a1"})
	if err != nil {
		t.Fatal(err)
	}
	var patched []string
	for _, r := range seen() {
		if strings.HasPrefix(r, "PATCH ") {
			patched = append(patched, strings.Fields(r)[1])
		}
	}
	want := []string{"/api/v3/ads/a2", "/api/v3/ads/a3", "/api/v3/ad_groups/g1", "/api/v3/campaigns/t3_c"}
	if strings.Join(patched, ",") != strings.Join(want, ",") {
		t.Fatalf("patched %v, want %v", patched, want)
	}
	if err := c.ActivateCampaignTreeHolding(context.Background(), "t3_c", nil, []string{"a1"}, nil, nil); err == nil {
		t.Fatal("activating with no ad group must be refused")
	}
}

// A refusal that answers a status PATCH retried after a 429 cannot speak for the 429'd attempt,
// which may have applied: it is UNCONFIRMED. Without a retried 429 the same refusal is definite.
func TestSetEntityStatus_RefusalAfterARetried429IsUnconfirmed(t *testing.T) {
	st := &EntityStatus{ID: "ag1", entity: entityAdGroups, path: "/ad_groups/ag1"}
	c, calls := throttledThenClient(t, http.StatusBadRequest, `{"error":"bad"}`)
	err := c.SetEntityStatus(context.Background(), st, StatusPaused)
	if err == nil || !IsOutcomeUnconfirmed(err) {
		t.Fatalf("want UNCONFIRMED, got %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("want the 429 retried once (2 attempts), got %d", n)
	}

	c2, _ := budgetWriteTestClient(t, http.StatusBadRequest, `{"error":"bad"}`)
	if err := c2.SetEntityStatus(context.Background(), st, StatusPaused); err == nil || IsOutcomeUnconfirmed(err) {
		t.Fatalf("a refusal with no retried 429 must be definite, got %v", err)
	}

	c3, _ := throttledThenClient(t, http.StatusOK, `{"data":{"id":"ag1"}}`)
	if err := c3.SetEntityStatus(context.Background(), st, StatusPaused); err != nil {
		t.Fatalf("a success after a retried 429 is a success: %v", err)
	}
}
