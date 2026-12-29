// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func websiteAudience() CustomAudienceSpec {
	return CustomAudienceSpec{Name: "Visitors", Kind: AudienceKindWebsite, RetentionDays: 90, PixelID: "55", URLContains: []string{"example.org/kubecon"}}
}

func lookalikeAudience() CustomAudienceSpec {
	return CustomAudienceSpec{Name: "Like them", Kind: AudienceKindLookalike, OriginAudienceID: "66", Countries: []string{"US"}, RatioPercent: 7}
}

func TestNormalizeCustomAudienceSpec(t *testing.T) {
	website, look := websiteAudience, lookalikeAudience
	engaged := func(kind, event string, days int) CustomAudienceSpec {
		s := CustomAudienceSpec{Name: "n", Kind: kind, Event: event, RetentionDays: days}
		switch kind {
		case AudienceKindInstagram:
			s.InstagramUserID = "77"
		case AudienceKindLeadForm:
			s.LeadFormID = "88"
		}
		return s
	}
	with := func(s CustomAudienceSpec, mut func(*CustomAudienceSpec)) CustomAudienceSpec { mut(&s); return s }
	for name, tc := range map[string]struct {
		in   CustomAudienceSpec
		want string // "" is accepted
	}{
		"website at 180 days":      {in: with(website(), func(s *CustomAudienceSpec) { s.RetentionDays = 180 })},
		"website at 181 days":      {with(website(), func(s *CustomAudienceSpec) { s.RetentionDays = 181 }), "retention_days must be 1 to 180"},
		"website without days":     {with(website(), func(s *CustomAudienceSpec) { s.RetentionDays = 0 }), "retention_days must be"},
		"website without a pixel":  {with(website(), func(s *CustomAudienceSpec) { s.PixelID = "" }), "pixel_id must be a numeric"},
		"pixel path":               {with(website(), func(s *CustomAudienceSpec) { s.PixelID = "1/2" }), "pixel_id must be a numeric"},
		"website without texts":    {with(website(), func(s *CustomAudienceSpec) { s.URLContains = nil }), "url_contains must hold 1 to 10"},
		"eleven texts":             {with(website(), func(s *CustomAudienceSpec) { s.URLContains = strings.Split("abcdefghijk", "") }), "url_contains must hold 1 to 10"},
		"a blank text":             {with(website(), func(s *CustomAudienceSpec) { s.URLContains = []string{"a", " "} }), "url_contains[1] must be 1 to 500"},
		"website with an event":    {with(website(), func(s *CustomAudienceSpec) { s.Event = "page_engaged" }), "event does not apply to a website audience"},
		"website with countries":   {with(website(), func(s *CustomAudienceSpec) { s.Countries = []string{"US"} }), "countries does not apply"},
		"website, empty countries": {with(website(), func(s *CustomAudienceSpec) { s.Countries = []string{} }), "countries does not apply"},
		"website, empty texts":     {with(website(), func(s *CustomAudienceSpec) { s.URLContains = []string{} }), "url_contains must hold 1 to 10"},
		"no name":                  {with(website(), func(s *CustomAudienceSpec) { s.Name = " " }), "name must be 1 to 200"},
		"long name":                {with(website(), func(s *CustomAudienceSpec) { s.Name = strings.Repeat("é", 201) }), "name must be 1 to 200"},
		"control character":        {with(website(), func(s *CustomAudienceSpec) { s.Name = "a\nb" }), "name must not contain control"},
		"long description":         {with(website(), func(s *CustomAudienceSpec) { s.Description = strings.Repeat("d", 501) }), "description must be 0 to 500"},
		"unknown kind":             {CustomAudienceSpec{Name: "n", Kind: "video"}, "kind must be one of"},
		"page at 730 days":         {in: engaged(AudienceKindPage, "page_engaged", 730)},
		"page at 731 days":         {engaged(AudienceKindPage, "page_engaged", 731), "retention_days must be 1 to 730"},
		"page likes":               {engaged(AudienceKindPage, "page_liked", 30), "event must be one of"},
		"page with a form's event": {engaged(AudienceKindPage, "lead_generation_opened", 30), "event must be one of"},
		"page with a pixel":        {with(engaged(AudienceKindPage, "page_engaged", 30), func(s *CustomAudienceSpec) { s.PixelID = "55" }), "pixel_id does not apply"},
		"instagram":                {in: engaged(AudienceKindInstagram, "ig_business_profile_all", 365)},
		"instagram, no account":    {with(engaged(AudienceKindInstagram, "ig_business_profile_all", 365), func(s *CustomAudienceSpec) { s.InstagramUserID = "" }), "instagram_user_id must be"},
		"lead form at 90 days":     {in: engaged(AudienceKindLeadForm, "lead_generation_dropoff", 90)},
		"lead form at 91 days":     {engaged(AudienceKindLeadForm, "lead_generation_dropoff", 91), "retention_days must be 1 to 90"},
		"lead form, no form":       {with(engaged(AudienceKindLeadForm, "lead_generation_dropoff", 9), func(s *CustomAudienceSpec) { s.LeadFormID = "" }), "lead_form_id must be"},
		"lookalike at 20 percent":  {in: with(look(), func(s *CustomAudienceSpec) { s.RatioPercent, s.StartingRatioPercent = 20, 19 })},
		"lookalike at 21 percent":  {with(look(), func(s *CustomAudienceSpec) { s.RatioPercent = 21 }), "ratio_percent must be 1 to 20"},
		"no ratio":                 {with(look(), func(s *CustomAudienceSpec) { s.RatioPercent = 0 }), "ratio_percent must be 1 to 20"},
		"start at the ratio":       {with(look(), func(s *CustomAudienceSpec) { s.StartingRatioPercent = 7 }), "below ratio_percent"},
		"negative start":           {with(look(), func(s *CustomAudienceSpec) { s.StartingRatioPercent = -1 }), "starting_ratio_percent must be"},
		"no origin":                {with(look(), func(s *CustomAudienceSpec) { s.OriginAudienceID = "" }), "origin_audience_id must be"},
		"no countries":             {with(look(), func(s *CustomAudienceSpec) { s.Countries = nil }), "countries must hold 1 to 25"},
		"a country name":           {with(look(), func(s *CustomAudienceSpec) { s.Countries = []string{"USA"} }), "countries[0] must be an ISO 3166-1"},
		"UK":                       {with(look(), func(s *CustomAudienceSpec) { s.Countries = []string{"US", "UK"} }), "countries[1] must be an ISO 3166-1"},
		"an excluded country":      {with(look(), func(s *CustomAudienceSpec) { s.Countries = []string{"cu"} }), "countries[0] is a country Meta ads cannot target"},
		"a country twice":          {with(look(), func(s *CustomAudienceSpec) { s.Countries = []string{"us", "US"} }), "countries[1] is listed twice"},
		"lookalike with days":      {with(look(), func(s *CustomAudienceSpec) { s.RetentionDays = 30 }), "retention_days does not apply"},
	} {
		_, err := NormalizeCustomAudienceSpec(tc.in)
		if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, ErrAudienceInvalid) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// What is sent for each kind, with the read that comes before it.
func TestCreateCustomAudience_Requests(t *testing.T) {
	event := func(source, id, event, seconds string) string {
		return `{"inclusions":{"operator":"or","rules":[{"event_sources":[{"id":"` + id + `","type":"` + source + `"}],"filter":{"filters":[{"field":"event","operator":"eq","value":"` + event + `"}],"operator":"and"},"retention_seconds":` + seconds + `}]}}`
	}
	two := websiteAudience()
	two.Name, two.Description, two.URLContains = " Visitors ", "note", []string{"a.org", " b.org "}
	band := lookalikeAudience()
	band.Countries, band.StartingRatioPercent = []string{"us", "CA"}, 3
	for name, tc := range map[string]struct {
		in   CustomAudienceSpec
		read string // the answer to the read, "" when there is none
		get  string
		want map[string]any
	}{
		"website": {in: two, want: map[string]any{"name": "Visitors", "description": "note", "prefill": true,
			"rule": `{"inclusions":{"operator":"or","rules":[{"event_sources":[{"id":"55","type":"pixel"}],"filter":{"filters":[{"field":"url","operator":"i_contains","value":"a.org"},{"field":"url","operator":"i_contains","value":"b.org"}],"operator":"or"},"retention_seconds":7776000}]}}`}},
		"page": {in: CustomAudienceSpec{Name: "P", Kind: AudienceKindPage, Event: "page_engaged", RetentionDays: 365},
			want: map[string]any{"name": "P", "prefill": true, "rule": event("page", leadFormPageID, "page_engaged", "31536000")}},
		"instagram": {in: CustomAudienceSpec{Name: "I", Kind: AudienceKindInstagram, Event: "ig_business_profile_all", InstagramUserID: "77", RetentionDays: 1},
			want: map[string]any{"name": "I", "prefill": true, "rule": event("ig_business", "77", "ig_business_profile_all", "86400")}},
		"an archived form": {in: CustomAudienceSpec{Name: "L", Kind: AudienceKindLeadForm, Event: "lead_generation_opened", LeadFormID: "88", RetentionDays: 90},
			read: `{"id":"88","page":{"id":"` + leadFormPageID + `"},"status":"ARCHIVED"}`, get: "GET /88?fields=id,page",
			want: map[string]any{"name": "L", "prefill": true, "rule": event("lead", "88", "lead_generation_opened", "7776000")}},
		"lookalike": {in: band, read: `{"id":"66","account_id":"1","subtype":"WEBSITE"}`, get: "GET /66?fields=id,account_id,subtype",
			want: map[string]any{"name": "Like them", "subtype": "LOOKALIKE", "origin_audience_id": "66",
				"lookalike_spec": `{"location_spec":{"geo_locations":{"countries":["US","CA"]}},"ratio":0.07,"starting_ratio":0.03}`}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, tc.read, leadFormReply(200, `{"id":"23851"}`))
			got, err := s.client().CreateCustomAudience(context.Background(), "act_1", tc.in)
			if err != nil || got.ID != "23851" || got.Name != tc.want["name"] {
				t.Fatalf("created %+v, %v", got, err)
			}
			urls := []string{"POST /act_1/customaudiences"}
			if tc.get != "" {
				urls = append([]string{tc.get}, urls...)
			}
			gotURLs, body := s.sent()
			if strings.Join(gotURLs, " | ") != strings.Join(urls, " | ") {
				t.Errorf("requests = %v, want %v", gotURLs, urls)
			}
			var sent map[string]any
			if err := json.Unmarshal([]byte(body), &sent); err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(sent)
			b, _ := json.Marshal(tc.want)
			if string(a) != string(b) {
				t.Errorf("body =\n%s\nwant\n%s", a, b)
			}
		})
	}
}

// Anything but the connection's own form or audience stops before the create.
func TestCreateCustomAudience_StopsAfterTheRead(t *testing.T) {
	form := CustomAudienceSpec{Name: "L", Kind: AudienceKindLeadForm, Event: "lead_generation_opened", LeadFormID: "88", RetentionDays: 90}
	const refused, unread = "refused", "unread"
	for name, tc := range map[string]struct {
		in         CustomAudienceSpec
		read, want string
	}{
		"another Page's form":        {form, `{"id":"88","page":{"id":"9"}}`, refused},
		"a form without a Page":      {form, `{"id":"88"}`, unread},
		"another form":               {form, `{"id":"89","page":{"id":"` + leadFormPageID + `"}}`, unread},
		"another account's audience": {lookalikeAudience(), `{"id":"66","account_id":"2","subtype":"CUSTOM"}`, refused},
		"no account":                 {lookalikeAudience(), `{"id":"66","subtype":"CUSTOM"}`, refused},
		"not an audience":            {lookalikeAudience(), `{"id":"66","account_id":"1"}`, refused},
		"another audience":           {lookalikeAudience(), `{"id":"67","account_id":"1","subtype":"CUSTOM"}`, refused},
		"not an object":              {lookalikeAudience(), `[]`, unread},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, tc.read, leadFormReply(200, `{"id":"1"}`))
			_, err := s.client().CreateCustomAudience(context.Background(), "act_1", tc.in)
			_, isRefusal := domain.AsPreflightRefusal(err)
			var nc *CustomAudienceNotCreatedError
			if isRefusal != (tc.want == refused) || errors.As(err, &nc) != (tc.want == unread) {
				t.Errorf("err = %v, want %s", err, tc.want)
			}
			if _, posts := s.counts(); posts != 0 || IsOutcomeUnconfirmed(err) {
				t.Errorf("%d POSTs, err %v", posts, err)
			}
		})
	}
}

func TestCreateCustomAudience_FailedRead(t *testing.T) {
	for body, definite := range map[string]bool{
		`{"error":{"message":"CANARY","code":100,"error_subcode":33}}`: true,
		`{"error":{"message":"CANARY","code":80003}}`:                  false,
	} {
		srv := newLeadFormCreateServer(t, "", nil)
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(body))
		})
		_, err := srv.client().CreateCustomAudience(context.Background(), "act_1", lookalikeAudience())
		var nc *CustomAudienceNotCreatedError
		if !errors.As(err, &nc) || nc.Definite != definite || IsOutcomeUnconfirmed(err) || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}

// Only Meta's definite refusal says no audience exists, the create is never sent twice, and Meta's text is
// never in the error.
func TestCreateCustomAudience_Outcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		body        string
		unconfirmed bool
	}{
		"refused":               {400, `{"error":{"message":"CANARY","code":100}}`, false},
		"audience rate limit":   {400, `{"error":{"message":"CANARY","code":80003,"error_subcode":2446079}}`, true},
		"too many requests":     {429, `{"error":{"message":"CANARY","code":4}}`, true},
		"server error":          {500, `CANARY`, true},
		"no id":                 {200, `{"message":"CANARY"}`, true},
		"an id that is not one": {200, `{"id":"CANARY"}`, true},
		"two ids":               {200, `{"id":"1","id":"2"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, "", leadFormReply(tc.status, tc.body))
			_, err := s.client().CreateCustomAudience(context.Background(), "act_1", websiteAudience())
			if err == nil || IsOutcomeUnconfirmed(err) != tc.unconfirmed || strings.Contains(err.Error(), "CANARY") {
				t.Errorf("err = %v, want unconfirmed %v", err, tc.unconfirmed)
			}
			if _, posts := s.counts(); posts != 1 {
				t.Errorf("%d POSTs, want 1", posts)
			}
		})
	}
	s := newLeadFormCreateServer(t, "", leadFormReply(200, `{"id":"1"}`))
	for _, id := range []string{"", "1", "act_1/x"} {
		if _, err := s.client().CreateCustomAudience(context.Background(), id, websiteAudience()); err == nil {
			t.Errorf("account %q was accepted", id)
		}
	}
	if _, posts := s.counts(); posts != 0 {
		t.Errorf("%d POSTs for an unusable account", posts)
	}
}
