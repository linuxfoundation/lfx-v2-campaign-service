// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// G12 (#916): a responsive search ad headline counting down to the event.

// The decision table for resolveHeadlineCountdown: Google's tag syntax, the 8-character rendered
// width against the 30-character limit, and the date and marker rules.
func TestResolveHeadlineCountdown(t *testing.T) {
	today := time.Date(2026, 12, 19, 23, 0, 0, 0, time.FixedZone("x", -5*3600)) // 2026-12-20 04:00 UTC
	cases := []struct {
		name    string
		in      *HeadlineCountdown
		want    string
		wantErr string
	}{
		{name: "none", in: nil, want: ""},
		{name: "defaults", in: &HeadlineCountdown{EventStartDate: "2027-03-10"},
			want: "Starts in {COUNTDOWN(2027-03-10 00:00:00,5)}"},
		{name: "own text, days and global", in: &HeadlineCountdown{EventStartDate: " 2027-03-10 ", Text: " Doors open in {COUNTDOWN}! ", DaysBefore: 14, Global: true},
			want: "Doors open in {GLOBAL_COUNTDOWN(2027-03-10 00:00:00,14)}!"},
		// 22 characters of text + 8 for the countdown = 30, the limit: accepted, although the
		// headline as sent is far longer than 30.
		{name: "exactly 30 with the countdown", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "KubeCon Europe starts {COUNTDOWN}"},
			want: "KubeCon Europe starts {COUNTDOWN(2027-03-10 00:00:00,5)}"},
		{name: "31 with the countdown", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "KubeCon Europe starts! {COUNTDOWN}"},
			wantErr: "is 31 characters with the countdown"},
		// CJK counts double: 11 ideographs = 22, + 8 = 30.
		{name: "CJK at the limit", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "开源峰会开幕倒计时还有{COUNTDOWN}"},
			want: "开源峰会开幕倒计时还有{COUNTDOWN(2027-03-10 00:00:00,5)}"},
		{name: "CJK over", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "开源峰会开幕倒计时还有天{COUNTDOWN}"},
			wantErr: "over the 30-character headline limit"},
		{name: "no marker", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "Starts soon"},
			wantErr: "exactly once"},
		{name: "two markers", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "{COUNTDOWN} {COUNTDOWN}"},
			wantErr: "exactly once"},
		{name: "stray brace", in: &HeadlineCountdown{EventStartDate: "2027-03-10", Text: "{KeyWord} {COUNTDOWN}"},
			wantErr: "outside {COUNTDOWN}"},
		{name: "no date", in: &HeadlineCountdown{}, wantErr: "needs the event start date"},
		{name: "bad format", in: &HeadlineCountdown{EventStartDate: "2027/03/10"}, wantErr: "not in YYYY-MM-DD format"},
		{name: "not a date", in: &HeadlineCountdown{EventStartDate: "2027-02-30"}, wantErr: "not a valid calendar date"},
		// today is 2026-12-20 in UTC, whatever the caller's zone says.
		{name: "today in UTC", in: &HeadlineCountdown{EventStartDate: "2026-12-20"}, wantErr: "is not after today (2026-12-20 UTC)"},
		{name: "tomorrow in UTC", in: &HeadlineCountdown{EventStartDate: "2026-12-21"},
			want: "Starts in {COUNTDOWN(2026-12-21 00:00:00,5)}"},
		{name: "negative days", in: &HeadlineCountdown{EventStartDate: "2027-03-10", DaysBefore: -1}, wantErr: "must be positive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveHeadlineCountdown(tc.in, today)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got != tc.want {
				t.Errorf("headline = %q, want %q", got, tc.want)
			}
		})
	}
}

// The countdown goes after the ad's own lines, unpinned, so pins keep their lines and an ad with
// 15 headlines has no room for it.
func TestApplyHeadlineCountdown(t *testing.T) {
	ad := adPlan{headlines: []string{"A", "B", "C"}, headlinePins: []string{"HEADLINE_1", "", ""}}
	if err := applyHeadlineCountdown(&ad, "In {COUNTDOWN(2027-03-10 00:00:00,5)}"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"HEADLINE_1", "", "", ""}; !reflect.DeepEqual(ad.headlinePins, want) {
		t.Errorf("pins = %q, want %q", ad.headlinePins, want)
	}
	if len(ad.headlines) != 4 || len(ad.copyNotes) != 1 {
		t.Errorf("headlines = %q, notes = %q", ad.headlines, ad.copyNotes)
	}

	full := adPlan{headlines: make([]string, maxHeadlines)}
	if err := applyHeadlineCountdown(&full, "In {COUNTDOWN(2027-03-10 00:00:00,5)}"); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Errorf("err = %v, want the full-ad refusal", err)
	}
	// Every headline position pinned: Google serves only pinned lines there, so the countdown never shows.
	pinned := adPlan{headlines: []string{"A", "B", "C", "D"}, headlinePins: []string{"HEADLINE_1", "HEADLINE_2", "HEADLINE_3", ""}}
	if err := applyHeadlineCountdown(&pinned, "In {COUNTDOWN(2027-03-10 00:00:00,5)}"); err == nil || !strings.Contains(err.Error(), "would never show") {
		t.Errorf("err = %v, want the every-position-pinned refusal", err)
	}
	untouched := adPlan{headlines: []string{"A"}}
	if err := applyHeadlineCountdown(&untouched, ""); err != nil || len(untouched.headlines) != 1 || untouched.headlinePins != nil {
		t.Errorf("no countdown changed the ad: %+v, %v", untouched, err)
	}
}

func rsaHeadlineTexts(t *testing.T, rsa map[string]any) []string {
	t.Helper()
	var out []string
	assets, _ := rsa["headlines"].([]any)
	for _, a := range assets {
		m, _ := a.(map[string]any)
		s, _ := m["text"].(string)
		out = append(out, s)
	}
	return out
}

// Through CreateCampaign: the countdown is the last headline of the sent ad, unpinned beside a
// pinned line. The parity client's clock is 2026-01-01.
func TestCreateCampaign_SendsCountdownHeadline(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.Headlines = []string{"KubeCon NA", "Register now", "Cloud native"}
	in.HeadlinePins = []TextPin{{Text: "KubeCon NA", PinnedField: "HEADLINE_1"}}
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2026-11-10"}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads, _ := s.snapshot()
	rsa := rsaOf(t, createOps(t, ads[0])[0])
	want := []string{"KubeCon NA", "Register now", "Cloud native", "Starts in {COUNTDOWN(2026-11-10 00:00:00,5)}"}
	if got := rsaHeadlineTexts(t, rsa); !reflect.DeepEqual(got, want) {
		t.Errorf("headlines = %q, want %q", got, want)
	}
	if got, _ := rsaPins(t, rsa, "headlines"); !reflect.DeepEqual(got, []string{"HEADLINE_1", "", "", ""}) {
		t.Errorf("headline pins = %q", got)
	}
}

// Every AdSpec ad gets the campaign's countdown too, padded copy included.
func TestCreateCampaign_CountdownOnEveryAdSpec(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2026-11-10", Text: "Opens in {COUNTDOWN}", DaysBefore: 10}
	in.AdGroups = []AdGroupSpec{{
		Name: "Training",
		Ads:  []AdSpec{{Headlines: []string{"Train with us", "Hands-on labs", "Certify"}}, {}},
	}}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads, _ := s.snapshot()
	ops := createOps(t, ads[0])
	if len(ops) != 2 {
		t.Fatalf("ad ops = %d, want 2", len(ops))
	}
	for i, op := range ops {
		got := rsaHeadlineTexts(t, rsaOf(t, op))
		if last := got[len(got)-1]; last != "Opens in {COUNTDOWN(2026-11-10 00:00:00,10)}" {
			t.Errorf("ad %d last headline = %q", i+1, last)
		}
	}
}

func TestCreateCampaign_PastCountdownRefusedBeforeAnyRequest(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2025-12-31"}
	_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "not after today") {
		t.Fatalf("err = %v, want the past-date refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}

func TestCreateCampaign_FullAdCountdownRefusedBeforeAnyRequest(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	for i := range maxHeadlines {
		in.Headlines = append(in.Headlines, "Headline "+string(rune('A'+i)))
	}
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2026-11-10"}
	_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Fatalf("err = %v, want the full-ad refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}

func TestCreateDemandGenCampaign_RefusesCountdown(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2026-11-10"}
	_, err := newParityClient(t, s).CreateDemandGenCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "countdown headline is not supported") {
		t.Fatalf("err = %v, want the off-Search refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}

// An AdSpec whose pins fill every headline position is refused before any request.
func TestCreateCampaign_CountdownWithEveryPositionPinnedRefusedBeforeAnyRequest(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.HeadlineCountdown = &HeadlineCountdown{EventStartDate: "2026-11-10"}
	in.AdGroups = []AdGroupSpec{{
		Name: "Training",
		Ads: []AdSpec{{
			Headlines:    []string{"Train with us", "Hands-on labs", "Certify"},
			HeadlinePins: []TextPin{{Text: "Train with us", PinnedField: "HEADLINE_1"}, {Text: "Hands-on labs", PinnedField: "HEADLINE_2"}, {Text: "Certify", PinnedField: "HEADLINE_3"}},
		}},
	}}
	_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "would never show") {
		t.Fatalf("err = %v, want the every-position-pinned refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}
