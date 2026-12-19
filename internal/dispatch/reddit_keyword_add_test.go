// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func enableRedditKeywordAdd(t *testing.T) {
	t.Helper()
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	t.Setenv(constants.EnvRedditKeywordAddEnabled, "true")
}

func addRedditKeywords(s *redditKWTStub, c *model.Campaign, keywords ...string) ([]model.KeywordTargetingOutcome, error) {
	return s.d.AddKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, c, keywords)
}

// Both gates must be exactly "true"; anything else refuses before any request.
func TestReddit_AddKeywordTargeting_NeedsBothGates(t *testing.T) {
	for _, tc := range []struct{ writes, add string }{{"true", ""}, {"", "true"}, {"true", "TRUE"}} {
		t.Run(fmt.Sprintf("writes=%q add=%q", tc.writes, tc.add), func(t *testing.T) {
			t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, tc.writes)
			t.Setenv(constants.EnvRedditKeywordAddEnabled, tc.add)
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)})
			_, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf")
			if !errors.Is(err, domain.ErrKeywordTargetingUnsupported) || s.count() != 0 {
				t.Fatalf("want ErrKeywordTargetingUnsupported with zero requests, got %v after %d", err, s.count())
			}
		})
	}
}

// A new keyword is appended after those read; one already targeted (ignoring case and repeated
// whitespace) is ALREADY_PRESENT and not resent; the re-read confirms.
func TestReddit_AddKeywordTargeting_AppendsThenConfirms(t *testing.T) {
	enableRedditKeywordAdd(t)
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{"data":{"id":"t5_ag"}}`},
		kwtReply{http.StatusOK, redditTargetingBody(`["Cloud Native"]`)},
		kwtReply{http.StatusOK, redditTargetingBody(`["Cloud Native","ebpf"]`)},
	)
	out, err := addRedditKeywords(s, redditBudgetCampaign(), " ebpf ", "cloud   native")
	if err != nil {
		t.Fatalf("AddKeywordTargeting: %v", err)
	}
	if len(out) != 2 || out[0].Keyword != "ebpf" || out[0].Outcome != model.KeywordOutcomeApplied ||
		out[1].Outcome != model.KeywordOutcomeAlreadyPresent || out[0].CriterionID != "" || out[1].CriterionID != "" {
		t.Fatalf("outcomes = %+v", out)
	}
	p := s.patches()
	if len(p) != 1 || p[0].Path != redditBidAdGroupPath {
		t.Fatalf("want one PATCH of the ad group, got %+v", p)
	}
	if got := string(sentTargeting(t, p[0].Body)["keywords"]); got != `["Cloud Native","ebpf"]` {
		t.Errorf("keywords sent = %s", got)
	}
}

func TestReddit_AddKeywordTargeting_AllAlreadyPresentWritesNothing(t *testing.T) {
	enableRedditKeywordAdd(t)
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes","ebpf"]`)})
	out, err := addRedditKeywords(s, redditBudgetCampaign(), "EBPF", "kubernetes")
	if err != nil || len(out) != 2 || out[0].Outcome != model.KeywordOutcomeAlreadyPresent || out[1].Outcome != model.KeywordOutcomeAlreadyPresent {
		t.Fatalf("AddKeywordTargeting = %+v, %v", out, err)
	}
	if len(s.patches()) != 0 {
		t.Fatal("nothing to add, but a PATCH was sent")
	}
}

// A split create (#804) is addressed at its keyword ad group, never its subreddit one.
func TestReddit_AddKeywordTargeting_SplitCreateWritesTheKeywordAdGroup(t *testing.T) {
	enableRedditKeywordAdd(t)
	kwGroup := func(keywords string) string {
		return strings.Replace(redditTargetingBody(keywords), `"id":"t5_ag"`, `"id":"t5_k"`, 1)
	}
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`},
		kwtReply{http.StatusOK, kwGroup(`["kubernetes"]`)},
		kwtReply{http.StatusOK, kwGroup(`["kubernetes","ebpf"]`)},
	)
	c := redditBudgetCampaign()
	c.Result = []byte(`{"accountId":"t2_acct","adGroupId":"t5_c","adGroups":[{"id":"t5_c","targeting":"communities"},{"id":"t5_k","targeting":"keywords"}]}`)
	out, err := addRedditKeywords(s, c, "ebpf")
	if err != nil || len(out) != 1 || out[0].Outcome != model.KeywordOutcomeApplied {
		t.Fatalf("AddKeywordTargeting = %+v, %v", out, err)
	}
	if p := s.patches(); len(p) != 1 || p[0].Path != "/api/v3/ad_groups/t5_k" {
		t.Fatalf("want one PATCH of the keyword ad group, got %+v", p)
	}
}

// A campaign with no keyword ad group is refused and nothing is written: its one recorded ad group
// is the subreddit one (refused before any request), or it targets no keyword when read.
func TestReddit_AddKeywordTargeting_RefusesWithoutAKeywordAdGroup(t *testing.T) {
	enableRedditKeywordAdd(t)
	t.Run("recorded subreddit ad group", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`[]`)})
		c := redditBudgetCampaign()
		c.Result = []byte(`{"accountId":"t2_acct","adGroupId":"t5_ag","adGroups":[{"id":"t5_ag","targeting":"communities"}]}`)
		_, err := addRedditKeywords(s, c, "ebpf")
		if !errors.Is(err, domain.ErrNoKeywordAdGroup) || !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) || s.count() != 0 {
			t.Fatalf("want ErrNoKeywordAdGroup with zero requests, got %v after %d", err, s.count())
		}
	})
	t.Run("one ad group targeting no keyword", func(t *testing.T) {
		for _, kw := range []string{`[]`, `null`, `[null]`} {
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(kw)})
			_, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf")
			if !errors.Is(err, domain.ErrNoKeywordAdGroup) || len(s.patches()) != 0 {
				t.Fatalf("keywords %s: want ErrNoKeywordAdGroup with no PATCH, got %v", kw, err)
			}
		}
	})
}

func TestReddit_AddKeywordTargeting_CapIsRefusedBeforeTheWrite(t *testing.T) {
	enableRedditKeywordAdd(t)
	many := make([]string, reddit.MaxKeywords)
	for i := range many {
		many[i] = fmt.Sprintf("%q", fmt.Sprintf("k%d", i))
	}
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`[` + strings.Join(many, ",") + `]`)})
	_, err := addRedditKeywords(s, redditBudgetCampaign(), "new")
	if !errors.Is(err, domain.ErrKeywordTargetingLimit) || len(s.patches()) != 0 {
		t.Fatalf("want ErrKeywordTargetingLimit with no PATCH, got %v", err)
	}
}

// Outcomes when the write does not apply cleanly: Reddit's refusal is FAILED REJECTED per item;
// a re-read that does not show the keywords written is UNCONFIRMED — an error when every item rode
// on the write, per item when some were already present.
func TestReddit_AddKeywordTargeting_WriteOutcomes(t *testing.T) {
	enableRedditKeywordAdd(t)
	t.Run("reddit refuses", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusBadRequest, `{"error":"bad"}`}, kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)})
		out, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf")
		if err != nil || len(out) != 1 || out[0].Outcome != model.KeywordOutcomeFailed || out[0].ErrorCode != model.KeywordTargetingErrRejected {
			t.Fatalf("AddKeywordTargeting = %+v, %v", out, err)
		}
	})
	t.Run("re-read differs, every item new", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`},
			kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)},
			kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)},
		)
		out, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf")
		var u interface{ Unconfirmed() bool }
		if out != nil || !errors.As(err, &u) || !u.Unconfirmed() {
			t.Fatalf("want an UNCONFIRMED error, got %+v, %v", out, err)
		}
	})
	t.Run("re-read differs, one already present", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`},
			kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)},
			kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes"]`)},
		)
		out, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf", "kubernetes")
		if err != nil || len(out) != 2 || out[0].Outcome != model.KeywordOutcomeUnconfirmed || out[1].Outcome != model.KeywordOutcomeAlreadyPresent {
			t.Fatalf("AddKeywordTargeting = %+v, %v", out, err)
		}
	})
}

// What the add cannot prove is refused with no PATCH, exactly as the removal refuses it: no
// recorded creation account (before any request), and an ad group reported under another campaign
// or another account.
func TestReddit_AddKeywordTargeting_RefusesWhatItCannotProve(t *testing.T) {
	enableRedditKeywordAdd(t)
	t.Run("provenance unknown", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["a"]`)})
		c := redditBudgetCampaign()
		c.Result = json.RawMessage(`{"adGroupId":"t5_ag"}`)
		_, err := addRedditKeywords(s, c, "ebpf")
		if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) || s.count() != 0 {
			t.Fatalf("want ErrCampaignProvenanceUnknown with zero requests, got %v after %d", err, s.count())
		}
	})
	for name, get := range map[string]string{
		"ad group of another campaign":   `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_other","targeting":{"keywords":["a"]}}}`,
		"ad group under another account": `{"data":{"id":"t5_ag","ad_account_id":"t2_other","campaign_id":"t3_c","targeting":{"keywords":["a"]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, get})
			_, err := addRedditKeywords(s, redditBudgetCampaign(), "ebpf")
			if !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) || len(s.patches()) != 0 {
				t.Fatalf("want ErrKeywordTargetingUnaddressable with no PATCH, got %v", err)
			}
		})
	}
}
