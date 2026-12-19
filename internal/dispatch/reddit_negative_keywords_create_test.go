// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const negKwExtra = `,"keywords":["kubernetes"],"negativeKeywords":[{"text":"  free   jobs ","matchType":"broad"},{"text":"crypto","matchType":"Broad"}]`

// Off (unset, or anything but the exact "true"): the field is a synchronous 400 naming the flag,
// refused again at dispatch, with no Reddit call of any kind.
func TestReddit_NegativeKeywordsAtCreate_GateOff(t *testing.T) {
	for _, flag := range []string{"", "false", "TRUE", " true"} {
		t.Setenv(constants.EnvRedditNegativeKeywordsAtCreateEnabled, flag)
		f := &geoValidatingRedditAPI{}
		d := f.start(t)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(negKwExtra))
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), `invalid campaign config: redditConfig.negativeKeywords: disabled on this deployment (REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED is not "true")`) {
			t.Fatalf("flag %q: PreflightCreate = %v", flag, err)
		}
		_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(negKwExtra))
		requirePreCreate(t, derr)
		if !errors.Is(derr, domain.ErrCreateConfigInvalid) {
			t.Fatalf("flag %q: Dispatch = %v", flag, derr)
		}
		if p := f.seen(); len(p) != 0 {
			t.Fatalf("flag %q: Reddit was called: %v", flag, p)
		}
	}
}

// Whatever the flag, an absent field is no change, and every shape or rule breach is a
// synchronous 400, refused again at dispatch before any Reddit call.
func TestReddit_NegativeKeywordsAtCreate_Refusals(t *testing.T) {
	shape := map[string]string{
		`,"negativeKeywords":null`:                                    "redditConfig.negativeKeywords: must be an array of",
		`,"negativeKeywords":["free"]`:                                "redditConfig.negativeKeywords: must be an array of",
		`,"negativeKeywords":[]`:                                      "redditConfig.negativeKeywords: an empty list is refused",
		`,"NegativeKeywords":[{"text":"free","matchType":"Broad"}]`:   `"NegativeKeywords" is not a config field; use "negativeKeywords"`,
		`,"negativeKeywords":{"text":"free","matchType":"Broad"}`:     "redditConfig.negativeKeywords: must be an array of",
		`,"negativeKeywords":[{"text":7,"matchType":"Broad"}]`:        "redditConfig.negativeKeywords: must be an array of",
		`,"negativeKeywords":[{"text":"free","matchType":["Broad"]}]`: "redditConfig.negativeKeywords: must be an array of",
	}
	rules := map[string]string{
		`,"negativeKeywords":[{"text":"free","matchType":"Broad"}]`:                                                        "redditConfig.negativeKeywords: needs keywords",
		`,"keywords":[" "],"negativeKeywords":[{"text":"free","matchType":"Broad"}]`:                                       "redditConfig.negativeKeywords: needs keywords",
		`,"keywords":["k8s"],"negativeKeywords":[{"text":"free","matchType":"Exact"}]`:                                     "redditConfig.negativeKeywords: negative keyword 0 has a match type the platform does not offer (want one of Broad)",
		`,"keywords":["k8s"],"negativeKeywords":[{"text":"free"}]`:                                                         "has a match type the platform does not offer",
		`,"keywords":["k8s"],"negativeKeywords":[{"text":" ","matchType":"Broad"}]`:                                        "redditConfig.negativeKeywords: negative keyword 0",
		`,"keywords":["k8s"],"negativeKeywords":[{"text":"Free","matchType":"Broad"},{"text":"free","matchType":"broad"}]`: "negative keyword 1 repeats an earlier entry",
		`,"keywords":["k8s"],"subreddits":["r/linux"],"negativeKeywords":[{"text":"free","matchType":"Broad"}]`:            "redditConfig.negativeKeywords: cannot be set with subreddits",
		`,"keywords":["Cloud  Native"],"negativeKeywords":[{"text":"cloud native","matchType":"Broad"}]`:                   "negative keyword 0 is also in keywords",
	}
	var many []string
	for i := range 61 {
		many = append(many, `{"text":"kw`+strings.Repeat("x", i)+`","matchType":"Broad"}`)
	}
	rules[`,"keywords":["k8s"],"negativeKeywords":[`+strings.Join(many, ",")+`]`] = "redditConfig.negativeKeywords: send 1 to 60 negative keywords, got 61"

	for _, flag := range []string{"", "true"} {
		t.Setenv(constants.EnvRedditNegativeKeywordsAtCreateEnabled, flag)
		cases := shape
		if flag == "true" {
			cases = make(map[string]string, len(shape)+len(rules))
			for k, v := range shape {
				cases[k] = v
			}
			for k, v := range rules {
				cases[k] = v
			}
		}
		f := &geoValidatingRedditAPI{}
		d := f.start(t)
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(`,"keywords":["k8s"]`)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("flag %q, absent: PreflightCreate = %v, want not applicable", flag, err)
		}
		for extra, want := range cases {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(extra))
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), want) {
				t.Fatalf("flag %q, %s: PreflightCreate = %v, want %q", flag, extra, err, want)
			}
			if errors.Is(err, domain.ErrNegativeKeywordInvalid) {
				t.Errorf("flag %q, %s: a create refusal is the config's, not the add endpoint's", flag, extra)
			}
			_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(extra))
			requirePreCreate(t, derr)
			if !strings.Contains(derr.Error(), want) {
				t.Fatalf("flag %q, %s: Dispatch = %v", flag, extra, derr)
			}
		}
		if p := f.seen(); len(p) != 0 {
			t.Fatalf("flag %q: Reddit was called: %v", flag, p)
		}
	}
}

// On: the normalized texts reach the ad group's targeting.excluded_keywords beside the keywords.
func TestReddit_NegativeKeywordsAtCreate_Sent(t *testing.T) {
	t.Setenv(constants.EnvRedditNegativeKeywordsAtCreateEnabled, "true")
	f := &geoValidatingRedditAPI{}
	d := f.start(t)
	cfg := redditAudienceCfg(negKwExtra)
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want not applicable (accepted)", err)
	}
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	groups := f.adGroups()
	if len(groups) != 1 {
		t.Fatalf("ad group POSTs = %d, want 1", len(groups))
	}
	tg := targetingOf(t, groups[0])
	if !reflect.DeepEqual(tg["excluded_keywords"], []any{"free jobs", "crypto"}) || !reflect.DeepEqual(tg["keywords"], []any{"kubernetes"}) {
		t.Errorf("targeting = %v, want keywords [kubernetes] and excluded_keywords [free jobs crypto]", tg)
	}
}

// The persisted snapshot sanitizes each text like keywords and leaves an omitted list absent, so a
// snapshot replays through the gate.
func TestReddit_NegativeKeywordsAtCreate_Snapshot(t *testing.T) {
	raw, _ := json.Marshal(redditSnapshotConfig(redditConfig{Keywords: []string{"k8s"}}))
	if strings.Contains(string(raw), "negativeKeywords") {
		t.Fatalf("an omitted list must stay absent: %s", raw)
	}
	snap := redditSnapshotConfig(redditConfig{NegativeKeywords: []redditNegativeKeywordConfig{{Text: "free", MatchType: "Broad"}, {Text: "https://user:pw@evil.example/x", MatchType: "Broad"}}})
	if snap.NegativeKeywords[0] != (redditNegativeKeywordConfig{Text: "free", MatchType: "Broad"}) || strings.Contains(snap.NegativeKeywords[1].Text, "pw") {
		t.Fatalf("snapshot = %v", snap.NegativeKeywords)
	}
}
