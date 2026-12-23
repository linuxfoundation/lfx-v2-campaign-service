// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// G13: a Display campaign's frequency cap, sent as one CAMPAIGN-level IMPRESSION entry.

func TestValidateFrequencyCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		cap  *FrequencyCap
		unit string // the FrequencyCapTimeUnit sent, when accepted
		want string // the refusal, when refused
	}{
		{"no cap anywhere", campaignKindSearch, nil, "", ""},
		{"day", campaignKindDisplay, &FrequencyCap{Impressions: 3, TimeUnit: "day"}, "DAY", ""},
		{"week", campaignKindDisplay, &FrequencyCap{Impressions: 1, TimeUnit: "week"}, "WEEK", ""},
		{"month at the ceiling", campaignKindDisplay, &FrequencyCap{Impressions: 1000, TimeUnit: "month"}, "MONTH", ""},
		{"demand gen waits on the probe", campaignKindDemandGen, &FrequencyCap{Impressions: 3, TimeUnit: "day"}, "", "frequencyCap is not enabled on DemandGen Campaign on this deployment"},
		{"search", campaignKindSearch, &FrequencyCap{Impressions: 3, TimeUnit: "day"}, "", "frequencyCap is not supported on Search Campaign"},
		{"performance max", campaignKindPerformanceMax, &FrequencyCap{Impressions: 3, TimeUnit: "day"}, "", "frequencyCap is not supported"},
		{"video", campaignKindVideo, &FrequencyCap{Impressions: 3, TimeUnit: "day"}, "", "frequencyCap is not supported"},
		{"zero, or missing", campaignKindDisplay, &FrequencyCap{TimeUnit: "day"}, "", "impressions 0 is out of range; use 1 to 1000"},
		{"negative", campaignKindDisplay, &FrequencyCap{Impressions: -1, TimeUnit: "day"}, "", "out of range"},
		{"over the ceiling", campaignKindDisplay, &FrequencyCap{Impressions: 1001, TimeUnit: "day"}, "", "impressions 1001 is out of range"},
		{"missing unit", campaignKindDisplay, &FrequencyCap{Impressions: 3}, "", "timeUnit must be one of day, week or month"},
		{"unknown unit", campaignKindDisplay, &FrequencyCap{Impressions: 3, TimeUnit: "hour"}, "", "timeUnit must be one of"},
		{"enum spelling", campaignKindDisplay, &FrequencyCap{Impressions: 3, TimeUnit: "DAY"}, "", "timeUnit must be one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateFrequencyCap(tc.kind, tc.cap, false)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tc.cap == nil {
				if got != nil {
					t.Fatalf("caps = %+v, want nil for no cap", got)
				}
				return
			}
			want := frequencyCapEntry{Key: frequencyCapKey{Level: "CAMPAIGN", EventType: "IMPRESSION", TimeUnit: tc.unit, TimeLength: 1}, Cap: tc.cap.Impressions}
			if len(got) != 1 || got[0] != want {
				t.Fatalf("caps = %+v, want [%+v]", got, want)
			}
		})
	}
}

// The cap reaches the Display campaign create as frequencyCaps, and a step says so.
func TestCreateDisplayCampaign_FrequencyCapOnTheCampaign(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.FrequencyCap = &FrequencyCap{Impressions: 4, TimeUnit: "week"}
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	want := `"frequencyCaps":[{"key":{"level":"CAMPAIGN","eventType":"IMPRESSION","timeUnit":"WEEK","timeLength":1},"cap":4}]`
	if got := rig.sent("campaigns:mutate"); len(got) != 1 || !strings.Contains(got[0], want) {
		t.Errorf("campaign create = %v, want %s", got, want)
	}
	if !containsStep(res.Steps, "Frequency cap: at most 4 impressions per user per week") {
		t.Errorf("steps = %v, want the frequency cap line", res.Steps)
	}
}

// Left out, the campaign create carries no frequencyCaps at all — the payload every Display
// create sent before G13 — and no step.
func TestCreateDisplayCampaign_NoFrequencyCapByDefault(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	res, err := c.CreateDisplayCampaign(context.Background(), displayInput(base))
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if got := rig.sent("campaigns:mutate"); len(got) != 1 || strings.Contains(got[0], "frequencyCaps") {
		t.Errorf("campaign create = %v, want no frequencyCaps", got)
	}
	for _, s := range res.Steps {
		if strings.HasPrefix(s, "Frequency cap") {
			t.Errorf("steps = %v, want no frequency cap line by default", res.Steps)
		}
	}
}

// A cap off Display is refused by the shared preflight, before anything is sent.
func TestValidateCampaignInputKind_FrequencyCapOffDisplay(t *testing.T) {
	c := NewClient(testCreds(), testAccount())
	in := demandGenInput()
	in.FrequencyCap = &FrequencyCap{Impressions: 3, TimeUnit: "day"}
	err := c.ValidateCampaignInputKind(CampaignKindDemandGen, in)
	if err == nil || !strings.Contains(err.Error(), "frequencyCap is not enabled on DemandGen Campaign") {
		t.Fatalf("err = %v, want the Demand Gen refusal", err)
	}
}

func cappedResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.FrequencyCap = &FrequencyCap{Impressions: 3, TimeUnit: "day"}
	return in
}

// A resume whose campaign carries the brief's cap goes ahead.
func TestCreateDisplayCampaign_ResumeKeepsAMatchingFrequencyCap(t *testing.T) {
	acct := stuckAccount(t, cappedResumeInput)
	if acct.frequencyCaps == "" {
		t.Fatal("the create sent no frequencyCaps")
	}
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), cappedResumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !s.searched("campaign.frequency_caps") {
		t.Error("the resume must read the campaign's frequency caps when the brief asks for one")
	}
}

// The resume writes no campaign field, so a campaign without the brief's cap (or with another
// one) is not finished: it would serve uncapped.
func TestCreateDisplayCampaign_ResumeRefusesAnotherFrequencyCap(t *testing.T) {
	for name, caps := range map[string]string{
		"none":    "",
		"another": `[{"key":{"level":"CAMPAIGN","eventType":"IMPRESSION","timeUnit":"WEEK","timeLength":1},"cap":3}]`,
	} {
		t.Run(name, func(t *testing.T) {
			acct := stuckAccount(t, cappedResumeInput)
			acct.frequencyCaps = caps
			s, c, base := newResumeServer(t, acct, displayImages(t))
			res, err := c.CreateDisplayCampaign(context.Background(), cappedResumeInput(base))
			assertResumeRefused(t, res, err, s, "frequency cap is not this brief's")
		})
	}
}

// Without a cap in the brief the resume does not read one, so its reads are the ones it made
// before G13.
func TestCreateDisplayCampaign_ResumeWithoutACapReadsNone(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), resumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if s.searched("frequency_caps") {
		t.Error("a brief without a cap must not read the campaign's frequency caps")
	}
}
