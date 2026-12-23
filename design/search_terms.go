// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Search terms read (get-campaign-search-terms, #935): Google row G21. Kept in its own file and
// declared by searchTermsMethod() (called from the briefs Service in brief.go), as the
// per-creative read is.

// searchTermRowExample is a possible row, shared by the row type's example and the envelope's so
// the two cannot disagree.
var searchTermRowExample = map[string]any{
	"search_term": "kubernetes conference 2027", "ad_group_id": "176216228", "status": "NONE",
	"added": false, "excluded": false, "impressions": 420, "clicks": 31,
	"cost_micros": 58400000, "conversions": 2.5,
}

// SearchTermRow is one search term's delivery in one ad group over the window (in the whole
// campaign for Performance Max, whose rows carry no ad group and no status, #1022).
var SearchTermRow = Type("search-term-row", func() {
	Attribute("search_term", String, "The query a person searched that triggered the campaign's ad (search_term_view.search_term, or campaign_search_term_view.search_term for Performance Max), as Google reported it.", func() {
		Example("kubernetes conference 2027")
	})
	Attribute("ad_group_id", String, "Google's id of the ad group the term triggered an ad in. A term that triggered ads in two ad groups is two rows. ABSENT on Performance Max rows, which Google reports per campaign (named in the envelope's `missing_fields`).", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("176216228")
	})
	Attribute("status", String, "Google's targeting status of the term (search_term_view.status): ADDED (already a keyword), EXCLUDED (matches a negative keyword), ADDED_EXCLUDED (both), NONE (neither). UNKNOWN when Google returned no status or one outside this list. ABSENT on Performance Max rows: campaign_search_term_view reports no status (named in `missing_fields`).", func() {
		Enum("ADDED", "EXCLUDED", "ADDED_EXCLUDED", "NONE", "UNKNOWN")
		Example("NONE")
	})
	Attribute("added", Boolean, "True when the term is already a targeted keyword (status ADDED or ADDED_EXCLUDED). ABSENT when `status` is.", func() { Example(false) })
	Attribute("excluded", Boolean, "True when the term already matches a negative keyword (status EXCLUDED or ADDED_EXCLUDED); adding it as a negative again changes nothing. ABSENT when `status` is.", func() { Example(false) })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(420) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(31) })
	Attribute("cost_micros", Int64, "Cost over the window in micro-units of the Google Ads customer's own currency, named by `currency`", func() { Example(58400000) })
	Attribute("conversions", Float64, "Google's conversions over the window. Fractional under data-driven attribution.", func() { Example(2.5) })
	Required("search_term", "impressions", "clicks", "cost_micros", "conversions")
	Example(searchTermRowExample)
})

// CampaignSearchTerms is the read's envelope.
var CampaignSearchTerms = Type("campaign-search-terms", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("days", Int, "The trailing days read, as requested", func() { Example(30) })
	Attribute("window_start", String, "First UTC day of the window, inclusive", func() {
		Format(FormatDate)
		Example("2026-11-20")
	})
	Attribute("window_end", String, "Last UTC day of the window (today), inclusive", func() {
		Format(FormatDate)
		Example("2026-12-19")
	})
	Attribute("currency", String, "ISO 4217 currency of `cost_micros`, the Google Ads customer's own (customer.currency_code). ABSENT when Google did not name one on every row, including when there are no rows.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("source", String, "The Google view read: search_term_view (one row per ad group and term), or campaign_search_term_view for a Performance Max campaign (one row per term; search_term_view holds no Performance Max data).", func() {
		Enum("search_term_view", "campaign_search_term_view")
		Example("search_term_view")
	})
	Attribute("missing_fields", ArrayOf(String), "Row fields `source` does not report, so they are absent from every row rather than zero or false. Empty for search_term_view; [ad_group_id, status, added, excluded] for campaign_search_term_view.", func() {
		Example([]string{})
	})
	Attribute("terms", ArrayOf(SearchTermRow), "The campaign's search terms with activity in the window, by impressions descending; at most 200. Google does not report every query (it withholds low-volume ones), so these need not add up to the campaign's totals. Empty for a campaign type that has no search terms (Display, Demand Gen).", func() {
		// Explicit, because Goa's fabricated example repeats the row, and the same term twice in
		// one ad group is a response this read refuses.
		Example([]map[string]any{searchTermRowExample})
	})
	Attribute("truncated", Boolean, "True when the campaign had more than 200 search terms in the window; `terms` holds the 200 with the most impressions.", func() { Example(false) })
	Required("campaign_id", "platform_campaign_id", "platform", "days", "window_start", "window_end", "read_at", "source", "missing_fields", "terms", "truncated")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z", "source": "search_term_view", "missing_fields": []string{},
		"terms": []map[string]any{searchTermRowExample}, "truncated": false,
	})
})

// searchTermsMethod declares get-campaign-search-terms inside the briefs Service.
func searchTermsMethod() {
	Method("get-campaign-search-terms", func() {
		Description("Read the SEARCH TERMS of one Google Ads campaign (#935, row G21): the queries that triggered its " +
			"ads, each (except on Performance Max) with its ad group, Google's targeting status (already a keyword, already excluded, both or " +
			"neither), impressions, clicks, cost and conversions, over the same trailing `days` window as the " +
			"account monitor (UTC days, today included). One GAQL search_term_view query filtered on the campaign's " +
			"Google id, after a check that Google still holds the campaign ENABLED or PAUSED. A Performance Max " +
			"campaign is read from campaign_search_term_view instead (#1022): its rows have no ad group and no status, " +
			"which `missing_fields` names. Every returned row " +
			"must name this campaign, because the Google Ads customer is shared across foundations. A pure read: " +
			"nothing is persisted and nothing but the read is sent to Google, so there is no feature flag. To stop " +
			"the campaign serving on a term, add it with add-negative-keywords. " +
			"Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
			"provisioned, does not record the customer it was created under (re-dispatch), belongs to a different " +
			"customer than the project's connection, or the connection has no ad account selected or is not usable. " +
			"**404** with no connection, or when Google holds no ENABLED or PAUSED campaign with this id. **500** " +
			"when the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when " +
			"Google could not be read or its answer could not be trusted (a campaign with no channel type, a row for " +
			"another campaign, a row missing its term or a canonical ad group id, the same term twice in one ad group " +
			"or twice in a Performance Max campaign, or an unreadable or negative metric).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// No Default(), for the reason creativePerformanceMethod gives: the service applies it.
			Attribute("days", Int, "Trailing days to read (7-90), the account monitor's `days`. Defaults to 30 when omitted.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignSearchTerms)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/search-terms")
			Header("bearer_token:Authorization")
			Param("days")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
