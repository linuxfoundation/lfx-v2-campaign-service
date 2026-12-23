// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

// biddingTestCustomer is the account every test here preflights against. It must match the
// customer id a bare conversion-action id is qualified with.
const biddingTestCustomer = "1234567890"

func biddingClient() *Client {
	return &Client{account: AccountConfig{CustomerID: biddingTestCustomer}}
}

// strategyKeys marshals a biddingFields and reports which strategy keys the payload carries.
// Asserting on the MARSHALLED object rather than on the struct is the point: the oneof lives
// in the JSON Google receives, and a pointer field whose tag lost its omitempty would still
// look like a correct struct while sending `"targetSpend":null` beside the real strategy.
func strategyKeys(t *testing.T, f biddingFields) []string {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal bidding fields: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode bidding fields: %v", err)
	}
	var keys []string
	for _, k := range []string{"manualCpc", "targetSpend", "maximizeConversions", "maximizeConversionValue", "targetCpa"} {
		if _, ok := obj[k]; ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// A campaign carries EXACTLY ONE bidding strategy. Google rejects a payload naming two, and
// the rejection lands after the budget mutate — so this is the invariant that costs money
// when it breaks, and it is checked over every strategy rather than over the one a happy-path
// test happens to use.
func TestBiddingPlan_SendsExactlyOneStrategy(t *testing.T) {
	cases := []struct {
		strategy string
		want     string
		in       CampaignInput
	}{
		{biddingManualCPC, "manualCpc", CampaignInput{}},
		{biddingMaximizeClicks, "targetSpend", CampaignInput{}},
		{biddingMaximizeConversions, "maximizeConversions", CampaignInput{}},
		{biddingTargetCPA, "maximizeConversions", CampaignInput{TargetCPA: 25}},
		{biddingMaximizeConversionValue, "maximizeConversionValue", CampaignInput{}},
		{biddingTargetROAS, "maximizeConversionValue", CampaignInput{TargetROAS: 4}},
	}
	for _, tc := range cases {
		t.Run(tc.strategy, func(t *testing.T) {
			in := tc.in
			in.BiddingStrategy = tc.strategy
			plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, in)
			if err != nil {
				t.Fatalf("validateBiddingPlan: %v", err)
			}
			got := strategyKeys(t, plan.fields())
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("payload carries %v, want exactly [%s]", got, tc.want)
			}
		})
	}
}

// The DEFAULT payload must be byte-identical to what each channel sent before the strategy
// was selectable. Every Google campaign this service has created was made with one of these
// two, and a changed default would silently re-bid them all — a regression no error message
// would ever announce.
func TestBiddingPlan_DefaultsAreTheLegacyPayloads(t *testing.T) {
	cases := []struct {
		kind string
		want string
	}{
		{campaignKindSearch, `{"manualCpc":{}}`},
		{campaignKindDemandGen, `{"targetSpend":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			plan, err := validateBiddingPlan(tc.kind, biddingTestCustomer, CampaignInput{})
			if err != nil {
				t.Fatalf("validateBiddingPlan: %v", err)
			}
			raw, err := json.Marshal(plan.fields())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(raw) != tc.want {
				t.Errorf("default payload = %s, want %s", raw, tc.want)
			}
		})
	}
}

// The default reaches the real create payload, not just the plan. A preflight that resolved
// the right strategy into a campaignCreate that still hard-coded manualCpc would pass every
// test above.
func TestCampaignCreatePayload_CarriesTheResolvedStrategy(t *testing.T) {
	c := biddingClient()
	in := sampleInput()
	in.BiddingStrategy = biddingTargetCPA
	in.TargetCPA = 12.5
	pf, err := c.preflightCampaignKind(campaignKindSearch, in)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	raw, err := json.Marshal(campaignCreate{biddingFields: pf.bidding.fields()})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := obj["manualCpc"]; ok {
		t.Error("the create payload still carries manualCpc under a target-CPA plan")
	}
	got, ok := obj["maximizeConversions"]
	if !ok {
		t.Fatalf("the create payload carries no maximizeConversions: %s", raw)
	}
	// 12.5 in the account currency is 12_500_000 micros. Asserted exactly because a
	// truncating conversion would bill one micro less on every value float64 cannot hold
	// precisely, which is the bug validateCPCBid's math.Round comment describes.
	if string(got) != `{"targetCpaMicros":12500000}` {
		t.Errorf("maximizeConversions = %s, want {\"targetCpaMicros\":12500000}", got)
	}
}

// An omitted target must be OMITTED, not sent as zero. The two say different things to
// Google — "bid for as many conversions as the budget allows" versus a target of nothing —
// and only omitempty keeps them apart.
func TestBiddingPlan_OmittedTargetsAreAbsentNotZero(t *testing.T) {
	for _, strategy := range []string{biddingMaximizeConversions, biddingMaximizeConversionValue} {
		t.Run(strategy, func(t *testing.T) {
			plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{BiddingStrategy: strategy})
			if err != nil {
				t.Fatalf("validateBiddingPlan: %v", err)
			}
			raw, err := json.Marshal(plan.fields())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(raw), "0") {
				t.Errorf("payload %s carries a zero target; an omitted target must not be sent", raw)
			}
		})
	}
}

// The target-bearing spellings require their target, and the maximize- ones do not. Both
// halves matter: requiring it on `maximize-conversions` would refuse a create Google accepts,
// and accepting its absence on `target-cpa` would create a campaign named after a number the
// caller never gave.
func TestBiddingPlan_TargetRequiredOnlyWhereTheLabelIsTheTarget(t *testing.T) {
	cases := []struct {
		name    string
		in      CampaignInput
		wantErr string
	}{
		{"target-cpa with no CPA", CampaignInput{BiddingStrategy: biddingTargetCPA}, "requires a target CPA"},
		{"target-roas with no ROAS", CampaignInput{BiddingStrategy: biddingTargetROAS}, "requires a target ROAS"},
		{"maximize-conversions with no CPA", CampaignInput{BiddingStrategy: biddingMaximizeConversions}, ""},
		{"maximize-conversion-value with no ROAS", CampaignInput{BiddingStrategy: biddingMaximizeConversionValue}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, tc.in)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("unexpected refusal: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Errorf("accepted, want a refusal mentioning %q", tc.wantErr)
			case tc.wantErr != "" && err != nil && !strings.Contains(err.Error(), tc.wantErr):
				t.Errorf("error %v does not mention %q", err, tc.wantErr)
			}
		})
	}
}

// A target the chosen strategy cannot bid to is REFUSED, not dropped. Dropping it is the
// LFXV2-3283 defect in its worst location: the operator reads "campaign created" and believes
// Google is holding their cost per conversion to a number it has never seen.
func TestBiddingPlan_RefusesATargetTheStrategyCannotCarry(t *testing.T) {
	cases := []struct {
		name string
		in   CampaignInput
	}{
		{"CPA under manual-cpc", CampaignInput{BiddingStrategy: biddingManualCPC, TargetCPA: 20}},
		{"CPA under maximize-clicks", CampaignInput{BiddingStrategy: biddingMaximizeClicks, TargetCPA: 20}},
		{"CPA under a ROAS strategy", CampaignInput{BiddingStrategy: biddingTargetROAS, TargetROAS: 4, TargetCPA: 20}},
		{"ROAS under manual-cpc", CampaignInput{BiddingStrategy: biddingManualCPC, TargetROAS: 4}},
		{"ROAS under a CPA strategy", CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 20, TargetROAS: 4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, tc.in); err == nil {
				t.Error("accepted a target the strategy cannot bid to; it would be silently discarded")
			}
		})
	}
}

// A CPC bid under an automated strategy is refused — including a bid that appears ONLY on a
// per-group override. Checking the campaign-level field alone would accept exactly the
// multi-ad-group create whose bids are the ones Google keeps and never bids.
func TestBiddingPlan_RefusesACPCBidUnderAnAutomatedStrategy(t *testing.T) {
	campaignLevel := CampaignInput{BiddingStrategy: biddingMaximizeConversions, CPCBid: 2.5}
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, campaignLevel); err == nil {
		t.Error("accepted a campaign-level CPC bid under maximize-conversions")
	}
	groupLevel := CampaignInput{
		BiddingStrategy: biddingMaximizeConversions,
		AdGroups:        []AdGroupSpec{{Name: "a"}, {Name: "b", CPCBid: 2.5}},
	}
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, groupLevel); err == nil {
		t.Error("accepted a per-ad-group CPC bid under maximize-conversions")
	}
	// The same bid under the manual strategy is the whole point of the field and must
	// still be accepted — this is the over-refusal the guard above must not commit.
	manual := CampaignInput{BiddingStrategy: biddingManualCPC, CPCBid: 2.5}
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, manual); err != nil {
		t.Errorf("refused a CPC bid under manual CPC, which is what it is for: %v", err)
	}
}

// Demand Gen accepts the four strategies a validateOnly probe on 2026-11-03 accepted (#474)
// and refuses target-roas, which was not probed. A strategy that is VALID but wrong for the
// channel gets a different error from an unknown name, because the two need different fixes.
func TestBiddingPlan_DemandGenAcceptsTheProbedStrategies(t *testing.T) {
	for strategy := range searchBiddingStrategies {
		in := CampaignInput{BiddingStrategy: strategy}
		switch strategy {
		case biddingTargetCPA:
			in.TargetCPA = 20
		case biddingTargetROAS:
			in.TargetROAS = 4
		}
		_, err := validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, in)
		if demandGenBiddingStrategies[strategy] {
			if err != nil {
				t.Errorf("%s refused on Demand Gen, which the probe accepted: %v", strategy, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s accepted on Demand Gen, where it is not verified", strategy)
			continue
		}
		if !strings.Contains(err.Error(), "not supported on") {
			t.Errorf("%s: error %v reads as a typo rather than a channel mismatch", strategy, err)
		}
	}
	want := []string{biddingMaximizeClicks, biddingMaximizeConversionValue, biddingMaximizeConversions, biddingTargetCPA}
	if got := sortedKeys(demandGenBiddingStrategies); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Demand Gen set = %v, want %v", got, want)
	}
}

// The payload is the probed one: a target CPA is the standalone `targetCpa` on Demand Gen
// (Google refuses maximizeConversions.targetCpaMicros there), and the targetless strategies
// keep their empty objects. Search keeps the folded form.
func TestBiddingPlan_DemandGenSendsTheProbedPayload(t *testing.T) {
	cases := []struct {
		in   CampaignInput
		want string
	}{
		{CampaignInput{}, `{"targetSpend":{}}`},
		{CampaignInput{BiddingStrategy: biddingMaximizeConversions}, `{"maximizeConversions":{}}`},
		{CampaignInput{BiddingStrategy: biddingMaximizeConversions, TargetCPA: 25}, `{"targetCpa":{"targetCpaMicros":25000000}}`},
		{CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 12.5}, `{"targetCpa":{"targetCpaMicros":12500000}}`},
		{CampaignInput{BiddingStrategy: biddingMaximizeConversionValue}, `{"maximizeConversionValue":{}}`},
	}
	for _, tc := range cases {
		plan, err := validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, tc.in)
		if err != nil {
			t.Fatalf("%+v: %v", tc.in, err)
		}
		raw, err := json.Marshal(plan.fields())
		if err != nil {
			t.Fatalf("%+v: marshal: %v", tc.in, err)
		}
		if string(raw) != tc.want {
			t.Errorf("%+v: payload %s, want %s", tc.in, raw, tc.want)
		}
	}
	plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 25})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan.fields())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"maximizeConversions":{"targetCpaMicros":25000000}}` {
		t.Errorf("Search target CPA payload %s, want the folded maximizeConversions form", raw)
	}
}

// The target CPA form is chosen per channel from the 2026-11-11 validateOnly probe (#578):
// Display, like Demand Gen, refuses maximizeConversions.targetCpaMicros and takes the
// standalone `targetCpa`, while Search and Performance Max refuse the standalone form and
// take the folded one. Display's targetless and ROAS strategies keep their probed shapes.
func TestBiddingPlan_TargetCPAFormIsPerChannel(t *testing.T) {
	cases := []struct {
		kind string
		in   CampaignInput
		want string
	}{
		{campaignKindDisplay, CampaignInput{BiddingStrategy: biddingMaximizeConversions, TargetCPA: 40}, `{"targetCpa":{"targetCpaMicros":40000000}}`},
		{campaignKindDisplay, CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 12.5}, `{"targetCpa":{"targetCpaMicros":12500000}}`},
		{campaignKindDisplay, CampaignInput{BiddingStrategy: biddingMaximizeConversions}, `{"maximizeConversions":{}}`},
		{campaignKindDisplay, CampaignInput{BiddingStrategy: biddingMaximizeClicks}, `{"targetSpend":{}}`},
		{campaignKindDisplay, CampaignInput{BiddingStrategy: biddingTargetROAS, TargetROAS: 4}, `{"maximizeConversionValue":{"targetRoas":4}}`},
		{campaignKindSearch, CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 25}, `{"maximizeConversions":{"targetCpaMicros":25000000}}`},
		{campaignKindPerformanceMax, CampaignInput{BiddingStrategy: biddingTargetCPA, TargetCPA: 25}, `{"maximizeConversions":{"targetCpaMicros":25000000}}`},
	}
	for _, tc := range cases {
		plan, err := validateBiddingPlan(tc.kind, biddingTestCustomer, tc.in)
		if err != nil {
			t.Fatalf("%s %+v: %v", tc.kind, tc.in, err)
		}
		raw, err := json.Marshal(plan.fields())
		if err != nil {
			t.Fatalf("%s %+v: marshal: %v", tc.kind, tc.in, err)
		}
		if string(raw) != tc.want {
			t.Errorf("%s %+v: payload %s, want %s", tc.kind, tc.in, raw, tc.want)
		}
	}
}

// A target ROAS is refused on Demand Gen under maximize-conversion-value as well as under
// target-roas: only the targetless maximizeConversionValue was probed there.
func TestBiddingPlan_DemandGenRefusesTargetROAS(t *testing.T) {
	_, err := validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingMaximizeConversionValue, TargetROAS: 4})
	if err == nil || !strings.Contains(err.Error(), "a target ROAS is not supported on "+campaignKindDemandGen) {
		t.Errorf("err = %v, want the Demand Gen target ROAS refusal", err)
	}
	_, err = validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingTargetROAS, TargetROAS: 4})
	if err == nil || !strings.Contains(err.Error(), "target ROAS was not probed on this channel") {
		t.Errorf("err = %v, want the channel refusal naming the unprobed target ROAS", err)
	}
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingMaximizeConversionValue, TargetROAS: 4}); err != nil {
		t.Errorf("Search must keep its target ROAS: %v", err)
	}
	// Under a strategy that carries no target at all, the Demand Gen refusal still answers
	// first: the generic "choose maximize-conversion-value or target-roas" would send the
	// caller to a strategy that refuses the same target here — two round trips for one fix.
	for _, strategy := range []string{biddingMaximizeClicks, biddingMaximizeConversions, biddingTargetCPA} {
		in := CampaignInput{BiddingStrategy: strategy, TargetROAS: 4}
		if strategy == biddingTargetCPA {
			in.TargetCPA = 25
		}
		_, err := validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, in)
		if err == nil || !strings.Contains(err.Error(), "a target ROAS is not supported on "+campaignKindDemandGen) || strings.Contains(err.Error(), "choose one of those strategies") {
			t.Errorf("%s + target ROAS: err = %v, want the Demand Gen refusal, not the generic one", strategy, err)
		}
	}
}

// Performance Max accepts the four CONVERSION-based strategies and refuses manual
// CPC, because the channel has no manual bidding at all. Written as its own test
// rather than a table shared with Demand Gen — a shared table that drifted would make
// the two channels' sets look like one rule, and they are two.
func TestBiddingPlan_PerformanceMaxRefusesManualBidding(t *testing.T) {
	for strategy := range searchBiddingStrategies {
		in := CampaignInput{BiddingStrategy: strategy}
		switch strategy {
		case biddingTargetCPA:
			in.TargetCPA = 20
		case biddingTargetROAS:
			in.TargetROAS = 4
		}
		_, err := validateBiddingPlan(campaignKindPerformanceMax, biddingTestCustomer, in)
		if strategy == biddingManualCPC || strategy == biddingMaximizeClicks {
			if err == nil {
				t.Errorf("%s accepted on Performance Max; the channel bids only toward conversions", strategy)
				continue
			}
			if !strings.Contains(err.Error(), "not supported on") {
				t.Errorf("%s: error %v reads as a typo rather than a channel mismatch", strategy, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s refused on Performance Max, but it is one of the four conversion strategies: %v", strategy, err)
		}
	}
}

// Video is the narrowest of the four sets, and narrow ON PURPOSE: nothing has been run
// against the live API for VIDEO_ACTION, so the set is the two strategies Google's published
// documentation names and nothing else. Pinning it here is what keeps a later widening
// honest — a strategy added to videoBiddingStrategies without a recorded validateOnly call
// fails this test, which is the whole point.
func TestBiddingPlan_VideoAcceptsOnlyTheDocumentedPair(t *testing.T) {
	for strategy := range knownBiddingStrategies {
		in := CampaignInput{BiddingStrategy: strategy}
		switch strategy {
		case biddingTargetCPA:
			in.TargetCPA = 20
		case biddingTargetROAS:
			in.TargetROAS = 4
		}
		_, err := validateBiddingPlan(campaignKindVideo, biddingTestCustomer, in)
		if strategy == biddingMaximizeConversions || strategy == biddingTargetCPA {
			if err != nil {
				t.Errorf("%s refused on Video, but it is one of the two strategies VIDEO_ACTION documents: %v", strategy, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s accepted on Video; this client has not verified it there, and an unverified strategy fails AFTER the budget mutate", strategy)
			continue
		}
		if !strings.Contains(err.Error(), "not supported on") {
			t.Errorf("%s: error %v reads as a typo rather than a channel mismatch", strategy, err)
		}
	}
}

// Display's set was live-verified (#578), and its one refusal, manual CPC, is this client's
// own: off on the deployment unless GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED (C9). The message says
// that, and claims neither an unverified set nor a Google refusal that never happened.
func TestBiddingPlan_DisplayManualCPCRefusalNamesTheClientLimitation(t *testing.T) {
	_, err := validateBiddingPlan(campaignKindDisplay, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingManualCPC})
	if err == nil {
		t.Fatal("accepted manual CPC on Display")
	}
	if !strings.Contains(err.Error(), "manual CPC is off on this deployment (GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED), not refused by Google") {
		t.Errorf("refusal %v does not name the client limitation", err)
	}
	for _, wrong := range []string{"NOT yet verified", "were rejected AFTER the budget was created"} {
		if strings.Contains(err.Error(), wrong) {
			t.Errorf("refusal %v says %q, which is not true of Display", err, wrong)
		}
	}
}

// The refusal must say WHY, and the unverified channels' why is not the other channels'.
// Demand Gen's, Performance Max's and (#578) Display's sets were settled by a live
// validateOnly mutate; claiming that for Video would make this client assert a check it
// never ran. Display's one refusal is this client's own limitation and says so.
// The second half of this test is the regression guard: the unverified clause must not have
// been swapped IN for the channels that earned the verified one.
func TestBiddingPlan_UnverifiedRefusalsDoNotClaimLiveVerification(t *testing.T) {
	const (
		verified   = "which is the only combination verified against the live API"
		unverified = "this client has NOT yet verified it against the live API"
	)

	// Keyed by channel so a new unverified channel is added in one place, and so the
	// listed-set check below runs against that channel's own set rather than a copy.
	unverifiedChannels := map[string]map[string]bool{
		campaignKindVideo: videoBiddingStrategies,
	}
	for kind, allowed := range unverifiedChannels {
		// manualCpc is refused: Video has no manual bidding at all.
		_, err := validateBiddingPlan(kind, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingManualCPC})
		if err == nil {
			t.Fatalf("accepted manual CPC on %s", kind)
		}
		if !strings.Contains(err.Error(), unverified) {
			t.Errorf("the %s refusal %v does not say the set is unverified", kind, err)
		}
		if strings.Contains(err.Error(), verified) {
			t.Errorf("the %s refusal %v claims a live validateOnly call that was never made", kind, err)
		}

		// The listed set is the channel's own, not the union — an over-wide list sends the
		// caller to a strategy the very next call refuses. Asked with an UNKNOWN name
		// rather than the refused one above: a channel-mismatch error echoes the strategy
		// it refused, so that name is in the text whether or not the list carries it.
		_, err = validateBiddingPlan(kind, biddingTestCustomer, CampaignInput{BiddingStrategy: "maximise-clicks"})
		if err == nil {
			t.Fatalf("accepted an unknown bidding strategy on %s", kind)
		}
		for name := range knownBiddingStrategies {
			listed := strings.Contains(err.Error(), name)
			if want := allowed[name]; listed != want {
				t.Errorf("strategy %q on %s: listed=%v, allowed=%v — the list must be exactly the channel's set", name, kind, listed, want)
			}
		}
	}

	// Demand Gen's verified clause is its own (#474): its set came from validateOnly
	// probes, and it names the strategy that was not probed.
	for kind, clause := range map[string]string{campaignKindDemandGen: "the set verified by validateOnly probes", campaignKindPerformanceMax: verified} {
		_, err := validateBiddingPlan(kind, biddingTestCustomer, CampaignInput{BiddingStrategy: biddingManualCPC})
		if err == nil {
			t.Fatalf("accepted manual CPC on %s", kind)
		}
		if !strings.Contains(err.Error(), clause) {
			t.Errorf("%s lost its live-verification clause when the unverified channels gained their own: %v", kind, err)
		}
		if strings.Contains(err.Error(), unverified) {
			t.Errorf("%s picked up the unverified clause, which is false for it: %v", kind, err)
		}
	}
}

// Conversion actions are ACCEPTED on every channel (#436), one kind per subtest so a fence
// re-added for any one of them fails by name. They reach Google as a campaign-level
// conversion goal after the create (conversion_goal.go), so the plan must CARRY them, and
// the create payload must NOT: campaign.selective_optimization is App-campaign only.
func TestValidateConversionActions_AcceptedOnEveryKind(t *testing.T) {
	for _, kind := range []string{campaignKindSearch, campaignKindVideo, campaignKindDisplay, campaignKindDemandGen, campaignKindPerformanceMax} {
		t.Run(kind, func(t *testing.T) {
			plan, err := validateBiddingPlan(kind, biddingTestCustomer, CampaignInput{ConversionActions: []string{"555"}})
			if err != nil {
				t.Fatalf("refused conversion actions on %s: %v", kind, err)
			}
			if len(plan.conversionActions) != 1 || !strings.HasSuffix(plan.conversionActions[0], "/conversionActions/555") {
				t.Fatalf("plan carries %v, want the one action the caller named", plan.conversionActions)
			}
			raw, err := json.Marshal(plan.fields())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(raw), "selectiveOptimization") {
				t.Errorf("create payload %s carries selectiveOptimization, which Google takes on App campaigns only", raw)
			}
		})
	}
}

// A device BID ADJUSTMENT is refused under an automated strategy and a device EXCLUSION is
// not, and this test is written around that distinction because collapsing the two is the
// likely "simplification": a flat `len(in.DeviceBidModifiers) > 0` check passes the refusal
// half of this test and fails the exclusion half, which is the point.
//
// The channels run here are the ones that reach the guard with an automated strategy BY
// DEFAULT. Keying the old rule on Performance Max read as if automated bidding were a
// Performance Max property; Video and Display bid to conversions out of the box, so the
// adjustment is dropped on the floor there too.
func TestBiddingPlan_DeviceAdjustmentRefusedUnderAutomatedBidding(t *testing.T) {
	for _, kind := range []string{campaignKindVideo, campaignKindDisplay} {
		t.Run(kind, func(t *testing.T) {
			in := CampaignInput{DeviceBidModifiers: []DeviceBidModifier{{Device: "TABLET", BidModifier: 0.7}}}
			_, err := validateBiddingPlan(kind, biddingTestCustomer, in)
			if err == nil {
				t.Fatal("accepted a device bid adjustment under an automated strategy; Google stores it and never bids it, so the operator gets no adjustment and no signal")
			}
			// The message has to carry the escape, or the refusal just blocks the operator:
			// zeroing the modifier excludes the device, and manual-cpc bids by device.
			if !strings.Contains(err.Error(), biddingManualCPC) {
				t.Errorf("refusal %q does not name the strategy that would honour the adjustment", err)
			}

			// The EXCLUSION on the same channel must still pass. 0 is the -100% opt-out, and
			// Google honours a device exclusion under automated bidding exactly as under
			// manual — refusing it would be an over-refusal of a create Google would take.
			in.DeviceBidModifiers[0].BidModifier = 0
			if _, err := validateBiddingPlan(kind, biddingTestCustomer, in); err != nil {
				t.Errorf("refused a device EXCLUSION on %s; 0 is the -100%% opt-out and is honoured under automated bidding: %v", kind, err)
			}
		})
	}

	// And a SEARCH campaign left on its manual default still takes the adjustment, so the
	// guard is reading the strategy rather than refusing the field outright.
	in := CampaignInput{DeviceBidModifiers: []DeviceBidModifier{{Device: "TABLET", BidModifier: 0.7}}}
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, in); err != nil {
		t.Errorf("refused a device bid adjustment on manual-cpc Search, where Google bids it: %v", err)
	}
}

// The DEFAULT differs per channel and is the thing most likely to be copied wrong:
// Demand Gen defaults to clicks (the strategy it was created with before #474 widened its
// set), Performance Max and Video to conversions, Search manually.
func TestBiddingPlan_DefaultsAreChannelSpecific(t *testing.T) {
	for kind, want := range map[string]string{
		campaignKindSearch:         biddingManualCPC,
		campaignKindDemandGen:      biddingMaximizeClicks,
		campaignKindPerformanceMax: biddingMaximizeConversions,
		campaignKindVideo:          biddingMaximizeConversions,
		campaignKindDisplay:        biddingMaximizeConversions,
	} {
		if got := defaultBiddingStrategy(kind); got != want {
			t.Errorf("defaultBiddingStrategy(%s) = %q, want %q", kind, got, want)
		}
	}
}

// An unknown name lists what IS supported, sorted. Sorted because map iteration order is
// randomized, and a supported-values list that reshuffles between two identical calls reads
// as two different errors to anyone diffing logs.
func TestBiddingPlan_UnknownStrategyListsTheSupportedSetInOrder(t *testing.T) {
	_, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{BiddingStrategy: "maximise-conversions"})
	if err == nil {
		t.Fatal("accepted an unknown bidding strategy")
	}
	want := strings.Join([]string{
		biddingManualCPC, biddingMaximizeClicks, biddingMaximizeConversionValue,
		biddingMaximizeConversions, biddingTargetCPA, biddingTargetROAS,
	}, ", ")
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error %v does not list the supported set as %q", err, want)
	}
}

// Case and surrounding whitespace are the caller's, not the contract's: a strategy arrives
// from a form or a JSON config and " Maximize-Conversions " is the same request.
func TestBiddingPlan_NormalizesCaseAndWhitespace(t *testing.T) {
	plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{BiddingStrategy: "  Maximize-Conversions "})
	if err != nil {
		t.Fatalf("validateBiddingPlan: %v", err)
	}
	if plan.strategy != biddingMaximizeConversions {
		t.Errorf("strategy = %q, want %q", plan.strategy, biddingMaximizeConversions)
	}
}

// NaN and Inf are rejected before any ordered comparison. Every comparison against NaN is
// false, so a NaN target slips past BOTH bounds and then rounds to a garbage int64 — the same
// trap validateCPCBid documents.
func TestBiddingPlan_RejectsNonFiniteTargets(t *testing.T) {
	inf := math.Inf(1)
	nan := math.NaN()
	for _, v := range []float64{nan, inf, -inf} {
		if _, err := validateTargetCPA(v); err == nil {
			t.Errorf("validateTargetCPA(%v) accepted a non-finite target", v)
		}
		if _, err := validateTargetROAS(v); err == nil {
			t.Errorf("validateTargetROAS(%v) accepted a non-finite target", v)
		}
	}
}

// The bounds are GOOGLE's documented ones, reproduced rather than tightened. 400 is a
// plausible mis-spelling of 400% but it is also a ratio Google accepts, so refusing it would
// refuse a create upstream would have taken — the over-refusal these guards must never
// commit. Only a value above the documented ceiling can be refused on evidence.
func TestValidateTargetROAS_Bounds(t *testing.T) {
	if _, err := validateTargetROAS(400); err != nil {
		t.Errorf("refused 400, a ratio inside Google's documented range: %v", err)
	}
	if _, err := validateTargetROAS(maxTargetROAS + 1); err == nil {
		t.Error("accepted a ratio above Google's documented ceiling")
	}
	if _, err := validateTargetROAS(minTargetROAS / 2); err == nil {
		t.Error("accepted a ratio below Google's documented floor")
	}
	if got, err := validateTargetROAS(4); err != nil || got != 4 {
		t.Errorf("validateTargetROAS(4) = (%v, %v), want (4, nil) — it is a ratio and must pass through unscaled", got, err)
	}
	if got, err := validateTargetROAS(0); err != nil || got != 0 {
		t.Errorf("validateTargetROAS(0) = (%v, %v), want (0, nil): 0 is UNSET, not an error", got, err)
	}
}

// Both spellings of a conversion action resolve to the same resource name, so a caller can
// paste an id off the Google Ads UI or feed back what ListConversionActions returned.
func TestValidateConversionActions_AcceptsBothSpellings(t *testing.T) {
	got, err := validateConversionActions(biddingTestCustomer, []string{
		"  987654321 ",
		"customers/" + biddingTestCustomer + "/conversionActions/111222333",
	})
	if err != nil {
		t.Fatalf("validateConversionActions: %v", err)
	}
	want := []string{
		"customers/" + biddingTestCustomer + "/conversionActions/987654321",
		"customers/" + biddingTestCustomer + "/conversionActions/111222333",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("action %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// A resource name owned by ANOTHER customer is refused, not rewritten. Rewriting it would
// point the campaign at an id that does not exist on this account, and Google would say so
// only after the budget mutate.
func TestValidateConversionActions_RefusesAForeignAccountsAction(t *testing.T) {
	_, err := validateConversionActions(biddingTestCustomer, []string{"customers/9999999999/conversionActions/1"})
	if err == nil {
		t.Fatal("accepted a conversion action belonging to another customer")
	}
	if !strings.Contains(err.Error(), "9999999999") {
		t.Errorf("error %v does not name the foreign customer", err)
	}
}

// The id must be a positive int64 in canonical form, in both spellings: past int64, 0 and a
// leading zero name no conversion action ("0555" would also slip past the de-dupe as a second
// spelling of 555), and Google would say so only at the conversion goal write, after the
// budget and campaign exist. The int64 maximum is accepted: the check bounds the id, it does
// not refuse a long one.
func TestValidateConversionActions_RequiresACanonicalID(t *testing.T) {
	resource := func(id string) string {
		return "customers/" + biddingTestCustomer + "/conversionActions/" + id
	}
	for _, id := range []string{"9223372036854775808", "0", "0555"} {
		for _, action := range []string{id, resource(id)} {
			_, err := validateConversionActions(biddingTestCustomer, []string{action})
			if err == nil || !strings.Contains(err.Error(), "positive canonical id") {
				t.Errorf("%q: err = %v, want the canonical-id refusal", action, err)
			}
		}
	}
	const maxID = "9223372036854775807"
	got, err := validateConversionActions(biddingTestCustomer, []string{maxID, resource(maxID)})
	if err != nil || len(got) != 1 || got[0] != resource(maxID) {
		t.Errorf("got %v, err = %v; want [%s]", got, err, resource(maxID))
	}
}

// Duplicates are DEDUPLICATED, not refused: naming the same conversion twice is a harmless
// paste, and it would otherwise name a different goal for the same set (conversion_goal.go).
func TestValidateConversionActions_DeduplicatesAcrossSpellings(t *testing.T) {
	got, err := validateConversionActions(biddingTestCustomer, []string{
		"555",
		"customers/" + biddingTestCustomer + "/conversionActions/555",
		"555",
	})
	if err != nil {
		t.Fatalf("validateConversionActions: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("got %v, want one entry: the same action named three ways is one action", got)
	}
}

func TestValidateConversionActions_RefusesMalformedAndEmpty(t *testing.T) {
	cases := [][]string{
		{""},
		{"   "},
		{"not-an-id"},
		{"customers/123/conversionActions/"},
		{"customers/" + biddingTestCustomer + "/conversionActions/abc"},
		{"customers/" + biddingTestCustomer + "/campaigns/555"},
	}
	for _, tc := range cases {
		if _, err := validateConversionActions(biddingTestCustomer, tc); err == nil {
			t.Errorf("accepted %q, which cannot address a conversion action", tc)
		}
	}
}

// The cap counts DISTINCT actions: 101 entries naming 100 (one repeated in the other spelling)
// pass, 101 distinct are refused, and the walk stops there — a malformed entry after the
// 101st distinct one is never reached.
func TestValidateConversionActions_CapCountsDistinctActions(t *testing.T) {
	distinct := make([]string, maxConversionActions+1)
	for i := range distinct {
		distinct[i] = fmt.Sprint(1000 + i)
	}
	atCap := append(append([]string(nil), distinct[:maxConversionActions]...),
		"customers/"+biddingTestCustomer+"/conversionActions/"+distinct[0])
	got, err := validateConversionActions(biddingTestCustomer, atCap)
	if err != nil || len(got) != maxConversionActions {
		t.Fatalf("got %d action(s), err = %v; want %d entries naming %d distinct accepted",
			len(got), err, len(atCap), maxConversionActions)
	}
	const want = "more than 100 distinct conversion actions; the maximum is 100"
	for name, in := range map[string][]string{
		"101 distinct":           distinct,
		"101 distinct, then bad": append(append([]string(nil), distinct...), "not-an-id"),
	} {
		if _, err := validateConversionActions(biddingTestCustomer, in); err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
}

// No actions named means no goal: the plan carries none, so the campaign inherits the
// account's conversion goals, as every campaign created before #436 does.
func TestBiddingPlan_NoConversionActionsMeansNoGoal(t *testing.T) {
	plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, CampaignInput{})
	if err != nil {
		t.Fatalf("validateBiddingPlan: %v", err)
	}
	if len(plan.conversionActions) != 0 {
		t.Errorf("plan carries %v with no actions named", plan.conversionActions)
	}
}

// The whole preflight refuses before anything is paid for — the same guarantee
// ValidateCampaignInputKind relies on, so adoption refuses exactly what create refuses.
func TestPreflight_RefusesABadBiddingPlanBeforeAnyMutate(t *testing.T) {
	c := biddingClient()
	in := sampleInput()
	in.BiddingStrategy = biddingTargetCPA // no TargetCPA supplied
	if _, err := c.preflightCampaignKind(campaignKindSearch, in); err == nil {
		t.Fatal("the preflight accepted target-cpa with no target")
	}
	if err := c.ValidateCampaignInputKind(campaignKindSearch, in); err == nil {
		t.Error("the adoption guard accepted what create refuses")
	}
}

// The supported set a rejection advertises is the set that applies on THIS channel, not every
// name the package knows. Listing all of them answered a Demand Gen typo with names the very
// next guard refuses, so the caller fixed the typo from the list and earned a second error for
// it — one mistake, two round trips.
func TestBiddingPlan_UnknownStrategyAdvertisesOnlyTheChannelsSet(t *testing.T) {
	_, err := validateBiddingPlan(campaignKindDemandGen, biddingTestCustomer, CampaignInput{BiddingStrategy: "maximise-clicks"})
	if err == nil {
		t.Fatal("accepted an unknown bidding strategy")
	}
	if !strings.Contains(err.Error(), "supported on "+campaignKindDemandGen+":") {
		t.Errorf("error %v does not name the channel whose set it is listing", err)
	}
	for name := range searchBiddingStrategies {
		listed := strings.Contains(err.Error(), name)
		if allowed := demandGenBiddingStrategies[name]; listed != allowed {
			t.Errorf("strategy %q: listed=%v, allowed on %s=%v — the list must be exactly the channel's set", name, listed, campaignKindDemandGen, allowed)
		}
	}
}

// knownBiddingStrategies is the UNION, not an alias of the Search set: aliasing reads correctly
// only while Search stays a superset of every other channel, and the first strategy a channel
// accepts that Search does not would be rejected as an unknown NAME — an over-refusal of a
// create Google would have taken.
func TestKnownBiddingStrategies_CoversEveryChannelsSet(t *testing.T) {
	for _, set := range []map[string]bool{searchBiddingStrategies, demandGenBiddingStrategies, performanceMaxBiddingStrategies, videoBiddingStrategies, displayBiddingStrategies} {
		for name := range set {
			if !knownBiddingStrategies[name] {
				t.Errorf("strategy %q is accepted by some channel but is not a known name", name)
			}
		}
	}
}
