// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditConnOn is activeRedditConn configured for accountID.
func redditConnOn(accountID string) *model.Connection {
	c := activeRedditConn(goodRedditCreds)
	c.AccountID = accountID
	return c
}

// The audience and keyword reads resolve their credential by the account monitor's rule, keyed on
// the one account the scope records: the project's own connection when it is configured for that
// account, else the LF system row when THAT is, so campaigns created on the LF system account can
// be read by the project that owns them. A scope that records two or more accounts gets the
// provenance 409 before any credential is looked up, whatever the entries' order; one account plus
// an unrecorded entry resolves by that account and gets the 409 too; one that records no account
// at all resolves the project's own connection only.
func TestReddit_ReportReads_ResolveByTheScopesRecordedAccount(t *testing.T) {
	onOther := model.ProjectCampaignScope{PlatformCampaignID: "t3_o", Result: json.RawMessage(`{"accountId":"t2_other"}`)}
	unrecorded := model.ProjectCampaignScope{PlatformCampaignID: "t3_u"}
	for _, tc := range []struct {
		name    string
		rows    map[string]*model.Connection
		scope   []model.ProjectCampaignScope
		want    error  // nil: the read is served
		account string // the account every report must address when served
	}{
		{"only the LF system connection, on the recorded account", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, redditScope("t3_c"), nil, "t2_acct"},
		{"own connection re-pointed elsewhere, system on the recorded account", map[string]*model.Connection{"proj": redditConnOn("t2_mine"), model.SystemProjectID: redditConnOn("t2_acct")}, redditScope("t3_c"), nil, "t2_acct"},
		{"own connection on the recorded account", map[string]*model.Connection{"proj": redditConnOn("t2_acct"), model.SystemProjectID: redditConnOn("t2_sys")}, redditScope("t3_c"), nil, "t2_acct"},
		// A scope on two accounts is the 409 whatever the entries' order (PR review on #706: keying
		// on the first recorded account let the foreign-first order end in a 404), and whatever
		// the connection's state.
		{"scope records two accounts, system's first", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, append(redditScope("t3_c"), onOther), domain.ErrCampaignAccountMismatch, ""},
		{"scope records two accounts, the foreign one first", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, append([]model.ProjectCampaignScope{onOther}, redditScope("t3_c")...), domain.ErrCampaignAccountMismatch, ""},
		{"scope records two accounts, no connection anywhere", map[string]*model.Connection{}, append([]model.ProjectCampaignScope{onOther}, redditScope("t3_c")...), domain.ErrCampaignAccountMismatch, ""},
		{"scope records two accounts and an unrecorded entry", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, []model.ProjectCampaignScope{onOther, unrecorded, redditScope("t3_c")[0]}, domain.ErrCampaignProvenanceMixed, ""},
		{"one entry unrecorded, system only", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, append(redditScope("t3_c"), unrecorded), domain.ErrCampaignProvenanceUnknown, ""},
		{"the unrecorded entry first, system only", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, append([]model.ProjectCampaignScope{unrecorded}, redditScope("t3_c")...), domain.ErrCampaignProvenanceUnknown, ""},
		{"scope records no account, system only", map[string]*model.Connection{model.SystemProjectID: redditConnOn("t2_acct")}, []model.ProjectCampaignScope{unrecorded}, domain.ErrNotFound, ""},
		{"neither connection on the recorded account", map[string]*model.Connection{"proj": redditConnOn("t2_mine"), model.SystemProjectID: redditConnOn("t2_sys")}, redditScope("t3_c"), domain.ErrCampaignAccountMismatch, ""},
	} {
		for _, read := range []struct {
			name string
			call func(d *RedditDispatcher) (any, error)
		}{
			{"audience", func(d *RedditDispatcher) (any, error) {
				return d.ReadRedditAudienceInsights(context.Background(), "proj", model.ProviderRedditAds, model.MetricsWindowLast30Days, tc.scope, nil)
			}},
			{"keywords", func(d *RedditDispatcher) (any, error) {
				return d.ReadRedditKeywordPerformance(context.Background(), "proj", model.ProviderRedditAds, model.MetricsWindowLast30Days, tc.scope)
			}},
		} {
			t.Run(tc.name+"/"+read.name, func(t *testing.T) {
				t.Setenv(constants.EnvRedditMetricsEnabled, "true")
				s := newRedditAudienceServer(t)
				_, err := read.call(s.dispatcher(&scopedConnReader{rows: tc.rows}))
				reqs := s.requests()
				if tc.want != nil {
					if !errors.Is(err, tc.want) {
						t.Errorf("error = %v, want it to wrap %v", err, tc.want)
					}
					if len(reqs) != 0 {
						t.Errorf("a refused read contacted Reddit: %v", reqs)
					}
					return
				}
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if len(reqs) == 0 {
					t.Fatal("no report was requested")
				}
				for _, p := range reqs {
					if p != "POST /api/v3/ad_accounts/"+tc.account+"/reports" {
						t.Errorf("request %q, want only account %s", p, tc.account)
					}
				}
			})
		}
	}
}

func TestRedditScopeRecordedAccounts(t *testing.T) {
	rec := func(account string) model.ProjectCampaignScope {
		return model.ProjectCampaignScope{PlatformCampaignID: "t3_c", Result: json.RawMessage(`{"accountId":"` + account + `"}`)}
	}
	for _, tc := range []struct {
		name  string
		scope []model.ProjectCampaignScope
		want  []string
	}{
		{"empty", nil, nil},
		{"one account", []model.ProjectCampaignScope{rec("t2_a"), rec(" t2_a ")}, []string{"t2_a"}},
		{"two accounts, first-seen order", []model.ProjectCampaignScope{rec("t2_b"), rec("t2_a"), rec("t2_b")}, []string{"t2_b", "t2_a"}},
		{"an unrecorded entry first", []model.ProjectCampaignScope{{PlatformCampaignID: "t3_u"}, rec("t2_a")}, []string{"t2_a"}},
		{"none recorded", []model.ProjectCampaignScope{{PlatformCampaignID: "t3_u"}}, nil},
		{"unreadable result", []model.ProjectCampaignScope{{PlatformCampaignID: "t3_c", Result: json.RawMessage(`{`)}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := redditScopeRecordedAccounts(tc.scope); !slices.Equal(got, tc.want) {
				t.Errorf("redditScopeRecordedAccounts = %q, want %q", got, tc.want)
			}
		})
	}
}
