// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// G8 (#869): a keyword's own manual CPC bid, sent as the criterion's cpcBidMicros.

func TestValidateKeywordList_Bids(t *testing.T) {
	cases := []struct {
		name       string
		bids       bool
		in         []Keyword
		wantMicros []int64
		wantErr    string
	}{
		{name: "no bid is unset", bids: true, in: []Keyword{{Text: "k8s", MatchType: "EXACT"}}, wantMicros: []int64{0}},
		{name: "bid converts to micros", bids: true, in: []Keyword{{Text: "k8s", MatchType: "EXACT", CPCBid: 1.25}}, wantMicros: []int64{1250000}},
		{name: "bid below the floor", bids: true, in: []Keyword{{Text: "k8s", MatchType: "EXACT", CPCBid: 0.001}}, wantErr: `keyword "k8s": google-ads: cpc bid must be at least`},
		{name: "bid above the ceiling", bids: true, in: []Keyword{{Text: "k8s", MatchType: "EXACT", CPCBid: 100001}}, wantErr: "exceeds the maximum"},
		{name: "negative list refuses a bid", bids: false, in: []Keyword{{Text: "jobs", MatchType: "BROAD", CPCBid: 1}}, wantErr: "an excluded keyword is never bid"},
		{name: "duplicate with the same bid dedupes", bids: true,
			in:         []Keyword{{Text: "k8s", MatchType: "EXACT", CPCBid: 2}, {Text: "K8S", MatchType: "exact", CPCBid: 2}},
			wantMicros: []int64{2000000}},
		{name: "duplicate with a different bid is refused", bids: true,
			in:      []Keyword{{Text: "k8s", MatchType: "EXACT", CPCBid: 2}, {Text: "k8s", MatchType: "EXACT"}},
			wantErr: "listed twice with different CPC bids"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateKeywordList("keyword", tc.in, maxKeywords, tc.bids)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.wantMicros) {
				t.Fatalf("got %d keywords, want %d", len(got), len(tc.wantMicros))
			}
			for i, kw := range got {
				if kw.cpcBidMicros != tc.wantMicros[i] {
					t.Errorf("keyword %d micros = %d, want %d", i, kw.cpcBidMicros, tc.wantMicros[i])
				}
			}
		})
	}
}

// A keyword with a bid carries cpcBidMicros on its criterion; one without carries no key at
// all, which is the payload every keyword had before G8.
func TestCreateCampaign_SendsKeywordCPCBid(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.Keywords = []Keyword{
		{Text: "kubecon tickets", MatchType: "EXACT", CPCBid: 1.25},
		{Text: "cloud native conference", MatchType: "PHRASE"},
	}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, _, criteria := s.snapshot()
	if len(criteria) != 1 {
		t.Fatalf("got %d criteria mutates, want 1", len(criteria))
	}
	ops := createOps(t, criteria[0])
	if got := ops[0]["cpcBidMicros"]; got != float64(1250000) {
		t.Errorf("bid keyword cpcBidMicros = %v, want 1250000", got)
	}
	if _, present := ops[1]["cpcBidMicros"]; present {
		t.Errorf("keyword without a bid carries cpcBidMicros: %v", ops[1])
	}
}

// A per-group keyword bid reaches that group's criteria.
func TestCreateCampaign_SendsAdGroupKeywordCPCBid(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.AdGroups = []AdGroupSpec{{Name: "Training", Keywords: []Keyword{{Text: "cka exam", MatchType: "EXACT", CPCBid: 3}}}}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, _, criteria := s.snapshot()
	if len(criteria) != 1 {
		t.Fatalf("got %d criteria mutates, want 1", len(criteria))
	}
	if got := createOps(t, criteria[0])[0]["cpcBidMicros"]; got != float64(3000000) {
		t.Errorf("cpcBidMicros = %v, want 3000000", got)
	}
}

// Under any strategy but manual CPC a keyword bid is refused before any request, at campaign
// level and inside an ad group alike.
func TestCreateCampaign_KeywordBidRefusedUnderAutomatedBidding(t *testing.T) {
	for name, mutate := range map[string]func(*CampaignInput){
		"campaign keywords": func(in *CampaignInput) {
			in.Keywords = []Keyword{{Text: "kubecon", MatchType: "EXACT", CPCBid: 1}}
		},
		"ad group keywords": func(in *CampaignInput) {
			in.AdGroups = []AdGroupSpec{{Name: "T", Keywords: []Keyword{{Text: "kubecon", MatchType: "EXACT", CPCBid: 1}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := &parityServer{}
			in := sampleInput()
			in.BiddingStrategy = "maximize-clicks"
			mutate(&in)
			_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), "a keyword CPC bid is ignored by the \"maximize-clicks\"") {
				t.Fatalf("err = %v, want the keyword-bid strategy refusal", err)
			}
			if paths, _, _ := s.snapshot(); len(paths) != 0 {
				t.Errorf("requests sent before the refusal: %v", paths)
			}
		})
	}
}

// A negative keyword with a bid is refused, not sent without it.
func TestCreateCampaign_NegativeKeywordBidRefused(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.NegativeKeywords = []Keyword{{Text: "jobs", MatchType: "BROAD", CPCBid: 1}}
	_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "never bid") {
		t.Fatalf("err = %v, want the negative-keyword bid refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}
