// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const assetLinkPrefix = "customers/1234567890/campaignAssets/777~"

func sitelinkRow(asset, text, url string) string {
	return `{"campaign":{"id":"777"},"campaignAsset":{"resourceName":"` + assetLinkPrefix + asset + `~SITELINK","fieldType":"SITELINK","status":"ENABLED","source":"ADVERTISER"},` +
		`"asset":{"id":"` + asset + `","finalUrls":["` + url + `"],"sitelinkAsset":{"linkText":"` + text + `"}}}`
}

func calloutRow(asset, text, status, source string) string {
	return `{"campaign":{"id":"777"},"campaignAsset":{"resourceName":"` + assetLinkPrefix + asset + `~CALLOUT","fieldType":"CALLOUT","status":"` + status + `","source":"` + source + `"},` +
		`"asset":{"id":"` + asset + `","calloutAsset":{"calloutText":"` + text + `"}}}`
}

var testAssetTags = AssetURLTags{EventSlug: "kubecon-na-2027", Project: "cncf", CampaignName: "CNCF | KubeCon NA | Search"}

// taggedSitelinkURL is the destination a sitelink to raw carries once tagged as the change
// tags it, so a test can seed a current link that matches a request.
func taggedSitelinkURL(t *testing.T, raw string) string {
	t.Helper()
	plan, err := PlanAssetChange("SEARCH", &CampaignAssetState{}, AssetChange{Set: map[string]bool{AssetTypeSitelinks: true},
		Sitelinks: []Sitelink{{Text: "x", FinalURL: raw}}}, testAssetTags)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return plan.creates[0].FinalURLs[0]
}

func mustReadAssets(t *testing.T, rows ...string) *CampaignAssetState {
	t.Helper()
	c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + strings.Join(rows, ",") + `]}` })
	st, err := c.ListCampaignExtensionAssets(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListCampaignExtensionAssets: %v", err)
	}
	return st
}

func TestListCampaignExtensionAssets_ReadsLinksAndQueryShape(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[` + sitelinkRow("501", "Agenda", "https://e.example.org/a") + `,` + calloutRow("601", "Free Wi-Fi", "ENABLED", "AUTOMATICALLY_CREATED") + `,` +
			`{"campaign":{"id":"777"},"campaignAsset":{"resourceName":"` + assetLinkPrefix + `701~STRUCTURED_SNIPPET","fieldType":"STRUCTURED_SNIPPET","status":"PAUSED"},` +
			`"asset":{"id":"701","structuredSnippetAsset":{"header":"Topics","values":["A","B","C"]}}}]}`
	})
	st, err := c.ListCampaignExtensionAssets(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListCampaignExtensionAssets: %v", err)
	}
	if len(st.Links) != 3 || st.Automatic() != 1 {
		t.Fatalf("links = %+v", st.Links)
	}
	if s := st.OfType("SITELINK"); len(s) != 1 || s[0].Sitelink.Text != "Agenda" || s[0].Sitelink.FinalURL != "https://e.example.org/a" || s[0].AssetID != "501" {
		t.Errorf("sitelink = %+v", s)
	}
	if got := st.DisabledTypes(); len(got) != 1 || got[0] != AssetTypeStructuredSnippets {
		t.Errorf("DisabledTypes = %v, want the paused snippet's type", got)
	}
	_, body := last()
	for _, want := range []string{"FROM campaign_asset", "campaign.id = 777", "campaign_asset.field_type IN ('SITELINK', 'CALLOUT', 'STRUCTURED_SNIPPET')", "campaign_asset.status != 'REMOVED'", "campaign_asset.source"} {
		if !strings.Contains(body, want) {
			t.Errorf("query %s lacks %q", body, want)
		}
	}
}

func TestListCampaignExtensionAssets_RefusesUntrustworthyRows(t *testing.T) {
	for name, row := range map[string]string{
		"other campaign": strings.Replace(sitelinkRow("501", "Agenda", "https://e.example.org/a"), `"id":"777"`, `"id":"778"`, 1),
		"call link":      `{"campaign":{"id":"777"},"campaignAsset":{"resourceName":"` + assetLinkPrefix + `501~CALL","fieldType":"CALL","status":"ENABLED"},"asset":{"id":"501"}}`,
		"other asset":    strings.Replace(sitelinkRow("501", "Agenda", "https://e.example.org/a"), `"asset":{"id":"501"`, `"asset":{"id":"502"`, 1),
		"other account":  strings.Replace(sitelinkRow("501", "Agenda", "https://e.example.org/a"), "customers/1234567890", "customers/999", 1),
		"no text":        sitelinkRow("501", "", "https://e.example.org/a"),
		"removed":        calloutRow("601", "Free Wi-Fi", "REMOVED", "ADVERTISER"),
		"no status":      calloutRow("601", "Free Wi-Fi", "", "ADVERTISER"),
		"repeat":         calloutRow("601", "Free Wi-Fi", "ENABLED", "ADVERTISER") + `,` + calloutRow("601", "Free Wi-Fi", "ENABLED", "ADVERTISER"),
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + row + `]}` })
			if _, err := c.ListCampaignExtensionAssets(context.Background(), "777"); err == nil {
				t.Fatal("want an error for an untrustworthy row")
			}
		})
	}
}

// An edited sitelink is a new asset and link plus the old link's removal; an unchanged one is
// kept; a type not sent is not touched; Google's own links are never removed.
func TestPlanAssetChange_DiffsAgainstCurrent(t *testing.T) {
	kept := taggedSitelinkURL(t, "https://e.example.org/agenda")
	cur := mustReadAssets(t,
		sitelinkRow("501", "Agenda", kept),
		sitelinkRow("502", "Venue", taggedSitelinkURL(t, "https://e.example.org/venue")),
		calloutRow("601", "Free Wi-Fi", "ENABLED", "ADVERTISER"),
		calloutRow("602", "Auto", "ENABLED", "AUTOMATICALLY_CREATED"),
	)
	plan, err := PlanAssetChange("SEARCH", cur, AssetChange{
		Set: map[string]bool{AssetTypeSitelinks: true},
		Sitelinks: []Sitelink{
			{Text: "Agenda", FinalURL: "https://e.example.org/agenda"},
			{Text: "Venue and hotels", FinalURL: "https://e.example.org/venue"},
		},
	}, testAssetTags)
	if err != nil {
		t.Fatalf("PlanAssetChange: %v", err)
	}
	if plan.Added() != 1 || plan.creates[0].SitelinkAsset.LinkText != "Venue and hotels" || plan.fieldTypes[0] != "SITELINK" {
		t.Errorf("creates = %+v", plan.creates)
	}
	if len(plan.remove) != 1 || plan.remove[0] != assetLinkPrefix+"502~SITELINK" {
		t.Errorf("remove = %v, want only the old Venue link", plan.remove)
	}
	if !strings.Contains(plan.creates[0].FinalURLs[0], "utm_content=sitelink-kubecon-na-2027") || !strings.Contains(plan.creates[0].FinalURLs[0], "utm_source=google") {
		t.Errorf("new sitelink URL %s is not tagged as at create", plan.creates[0].FinalURLs[0])
	}
	// A clear of callouts removes the advertiser's callout and leaves Google's.
	plan, err = PlanAssetChange("SEARCH", cur, AssetChange{Set: map[string]bool{AssetTypeCallouts: true}}, testAssetTags)
	if err != nil || plan.Added() != 0 || len(plan.remove) != 1 || plan.remove[0] != assetLinkPrefix+"601~CALLOUT" {
		t.Fatalf("clear callouts: plan = %+v err = %v", plan, err)
	}
	// The same lists again send nothing.
	plan, err = PlanAssetChange("SEARCH", cur, AssetChange{Set: map[string]bool{AssetTypeSitelinks: true, AssetTypeCallouts: true},
		Sitelinks: []Sitelink{{Text: "Agenda", FinalURL: "https://e.example.org/agenda"}, {Text: "Venue", FinalURL: "https://e.example.org/venue"}},
		Callouts:  []string{"Free Wi-Fi"}}, testAssetTags)
	if err != nil || !plan.Empty() {
		t.Fatalf("unchanged: plan = %+v err = %v", plan, err)
	}
	if !plan.Matches(cur) {
		t.Fatal("the current state does not match an empty plan")
	}
}

// A sitelink read back (its tagged URL) and sent again unchanged sends nothing; keeping its text
// with a new description is a new asset and link plus the old link's removal.
func TestPlanAssetChange_RoundTripAndSameTextEdit(t *testing.T) {
	tagged := taggedSitelinkURL(t, "https://e.example.org/agenda")
	cur := mustReadAssets(t, sitelinkRow("501", "Agenda", tagged))
	set := map[string]bool{AssetTypeSitelinks: true}
	plan, err := PlanAssetChange("SEARCH", cur, AssetChange{Set: set, Sitelinks: []Sitelink{{Text: "Agenda", FinalURL: cur.Links[0].Sitelink.FinalURL}}}, testAssetTags)
	if err != nil || !plan.Empty() {
		t.Fatalf("round trip: plan = %+v err = %v, want nothing sent", plan, err)
	}
	plan, err = PlanAssetChange("SEARCH", cur, AssetChange{Set: set, Sitelinks: []Sitelink{{Text: "Agenda", Description1: "Every session", Description2: "Plan your days", FinalURL: tagged}}}, testAssetTags)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Added() != 1 || plan.creates[0].SitelinkAsset.Description1 != "Every session" || len(plan.remove) != 1 || plan.remove[0] != assetLinkPrefix+"501~SITELINK" {
		t.Fatalf("same-text edit: plan = %+v", plan)
	}
}

func TestPlanAssetChange_RefusesWhatTheCreatePathRefuses(t *testing.T) {
	cur := &CampaignAssetState{}
	for name, tc := range map[string]struct {
		channel string
		change  AssetChange
		want    string
	}{
		"display":            {"DISPLAY", AssetChange{Set: map[string]bool{AssetTypeSitelinks: true}}, "does not change"},
		"callouts on dg":     {"DEMAND_GEN", AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: []string{"Free"}}, "takes only sitelinks"},
		"clear snippets dg":  {"DEMAND_GEN", AssetChange{Set: map[string]bool{AssetTypeStructuredSnippets: true}}, "takes only sitelinks"},
		"nothing named":      {"SEARCH", AssetChange{Set: map[string]bool{}}, "at least one"},
		"over-long callout":  {"SEARCH", AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: []string{strings.Repeat("x", 26)}}, "exceeding"},
		"duplicate sitelink": {"PERFORMANCE_MAX", AssetChange{Set: map[string]bool{AssetTypeSitelinks: true}, Sitelinks: []Sitelink{{Text: "A", FinalURL: "https://e.example.org"}, {Text: "a", FinalURL: "https://e.example.org/b"}}}, "more than once"},
		"two snippet values": {"SEARCH", AssetChange{Set: map[string]bool{AssetTypeStructuredSnippets: true}, StructuredSnippets: []StructuredSnippet{{Header: "Topics", Values: []string{"A", "B"}}}}, "at least 3"},
		"21 callouts":        {"SEARCH", AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: make([]string, 21)}, "at most 20"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanAssetChange(tc.channel, cur, tc.change, testAssetTags); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// A paused link of a type being changed is refused; a paused link of another type is not.
func TestPlanAssetChange_RefusesAPausedLinkOfTheChangedType(t *testing.T) {
	cur := mustReadAssets(t, calloutRow("601", "Free Wi-Fi", "PAUSED", "ADVERTISER"))
	if _, err := PlanAssetChange("SEARCH", cur, AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: []string{"Free"}}, testAssetTags); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("err = %v, want the paused callouts refused", err)
	}
	if _, err := PlanAssetChange("SEARCH", cur, AssetChange{Set: map[string]bool{AssetTypeSitelinks: true}}, testAssetTags); err != nil {
		t.Fatalf("sitelinks beside a paused callout: %v", err)
	}
}

func TestPlanAssetChange_MatchesOnlyThePlannedReRead(t *testing.T) {
	cur := mustReadAssets(t, calloutRow("601", "Old", "ENABLED", "ADVERTISER"))
	plan, err := PlanAssetChange("SEARCH", cur, AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: []string{"New"}}, testAssetTags)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Matches(cur) {
		t.Error("the old state matched")
	}
	if !plan.Matches(mustReadAssets(t, calloutRow("603", "New", "ENABLED", "ADVERTISER"), calloutRow("604", "Auto", "ENABLED", "AUTOMATICALLY_CREATED"))) {
		t.Error("the planned state did not match")
	}
	if plan.Matches(mustReadAssets(t, calloutRow("603", "New", "PAUSED", "ADVERTISER"))) {
		t.Error("a paused new callout matched")
	}
	if plan.Matches(mustReadAssets(t, calloutRow("603", "New", "ENABLED", "ADVERTISER"), calloutRow("601", "Old", "ENABLED", "ADVERTISER"))) {
		t.Error("a re-read still holding the old callout matched")
	}
}

func calloutChangePlan(t *testing.T) AssetChangePlan {
	t.Helper()
	plan, err := PlanAssetChange("SEARCH", mustReadAssets(t, calloutRow("601", "Old", "ENABLED", "ADVERTISER")),
		AssetChange{Set: map[string]bool{AssetTypeCallouts: true}, Callouts: []string{"New"}}, testAssetTags)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// One googleAds:mutate: the asset by temporary id, its link, then the old link's removal.
func TestUpdateCampaignExtensionAssets_SendsAddsBeforeRemovesInOneMutate(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"mutateOperationResponses":[{"assetResult":{"resourceName":"customers/1234567890/assets/900"}},` +
			`{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `900~CALLOUT"}},` +
			`{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `601~CALLOUT"}}]}`
	})
	if err := c.UpdateCampaignExtensionAssets(context.Background(), "777", calloutChangePlan(t)); err != nil {
		t.Fatalf("UpdateCampaignExtensionAssets: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "googleAds:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"mutateOperations":[{"assetOperation":{"create":{"resourceName":"customers/1234567890/assets/-1","calloutAsset":{"calloutText":"New"}}}},` +
		`{"campaignAssetOperation":{"create":{"campaign":"customers/1234567890/campaigns/777","asset":"customers/1234567890/assets/-1","fieldType":"CALLOUT"}}},` +
		`{"campaignAssetOperation":{"remove":"` + assetLinkPrefix + `601~CALLOUT"}}]}`
	if body != want {
		t.Errorf("body =\n%s\nwant\n%s", body, want)
	}
}

func TestUpdateCampaignExtensionAssets_MismatchedAcknowledgementIsUnconfirmed(t *testing.T) {
	asset := `{"assetResult":{"resourceName":"customers/1234567890/assets/900"}}`
	link := `{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `900~CALLOUT"}}`
	removed := `{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `601~CALLOUT"}}`
	for name, resp := range map[string]string{
		"short":         `{"mutateOperationResponses":[` + asset + `,` + link + `]}`,
		"other account": `{"mutateOperationResponses":[{"assetResult":{"resourceName":"customers/1/assets/900"}},` + link + `,` + removed + `]}`,
		"wrong link":    `{"mutateOperationResponses":[` + asset + `,{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `900~SITELINK"}},` + removed + `]}`,
		"wrong remove":  `{"mutateOperationResponses":[` + asset + `,` + link + `,{"campaignAssetResult":{"resourceName":"` + assetLinkPrefix + `1~CALLOUT"}}]}`,
		"malformed":     `{"mutateOperationResponses":`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return resp })
			if err := c.UpdateCampaignExtensionAssets(context.Background(), "777", calloutChangePlan(t)); !IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want unconfirmed", err)
			}
		})
	}
}

func TestUpdateCampaignExtensionAssets_DefiniteRefusalIsRefused(t *testing.T) {
	c := newRefusingClient(t)
	err := c.UpdateCampaignExtensionAssets(context.Background(), "777", calloutChangePlan(t))
	if !errors.Is(err, ErrAssetsRefused) || IsOutcomeUnconfirmed(err) {
		t.Fatalf("err = %v, want ErrAssetsRefused", err)
	}
}

func TestUpdateCampaignExtensionAssets_EmptyPlanSendsNothing(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string { return `{}` })
	if err := c.UpdateCampaignExtensionAssets(context.Background(), "777", AssetChangePlan{}); err != nil {
		t.Fatal(err)
	}
	if path, _ := last(); path != "" {
		t.Fatalf("an empty plan sent %s", path)
	}
}

// A sitelink that already names its utm_campaign keeps it byte for byte, even when the brief's
// HubSpot token differs (the campaign may have been created with an envelope token), so an
// unchanged round trip sends nothing; a new sitelink with none takes the brief's token.
func TestPlanAssetChange_KeepsASitelinksOwnCampaignTag(t *testing.T) {
	tags := testAssetTags
	tags.HSToken = "52245355-New%20Token"
	created := "https://e.example.org/agenda?utm_campaign=1111-Old%20Token&utm_content=sitelink-kubecon-na-2027&utm_medium=paid-search&utm_source=google&utm_term=t"
	cur := mustReadAssets(t, sitelinkRow("501", "Agenda", created))
	set := map[string]bool{AssetTypeSitelinks: true}
	plan, err := PlanAssetChange("SEARCH", cur, AssetChange{Set: set, Sitelinks: []Sitelink{{Text: "Agenda", FinalURL: created}}}, tags)
	if err != nil || !plan.Empty() {
		t.Fatalf("round trip: plan = %+v err = %v, want nothing sent", plan, err)
	}
	plan, err = PlanAssetChange("SEARCH", cur, AssetChange{Set: set, Sitelinks: []Sitelink{
		{Text: "Agenda", FinalURL: created}, {Text: "Venue", FinalURL: "https://e.example.org/venue"}}}, tags)
	if err != nil || plan.Added() != 1 || !strings.Contains(plan.creates[0].FinalURLs[0], "utm_campaign=52245355-New%20Token") {
		t.Fatalf("new sitelink: plan = %+v err = %v, want it tagged with the brief's token", plan, err)
	}
}
