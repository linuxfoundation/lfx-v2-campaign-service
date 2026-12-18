// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// LinkedIn audience read (get-linkedin-ads-audience, LFXV2-2665): professional demographics for the
// campaigns THIS PROJECT owns on LinkedIn, the sibling of get-meta-ads-audience,
// get-twitter-ads-audience and get-microsoft-ads-audience. Kept in its own file, and its method
// declared by linkedInAdsAudienceMethod() (called from the connections Service in connection.go), so
// the LinkedIn audience contract lives in one place.
//
// The dimensions are LinkedIn's documented Ad Analytics professional-demographic pivots
// (MEMBER_JOB_FUNCTION, MEMBER_SENIORITY, MEMBER_INDUSTRY, MEMBER_COMPANY_SIZE, MEMBER_COUNTRY_V2 —
// learn.microsoft.com/en-us/linkedin/marketing/integrations/ads-reporting/ads-reporting-schema).
// The values are LinkedIn's pivot values VERBATIM (URNs such as urn:li:function:12), and a name this
// service invented would be worse than none. Industry and country values, which have no fixed list
// a client can name them from, may also carry LinkedIn's own name in value_name (#887), looked up
// through adTargetingEntities?q=urns behind LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED.

// linkedInAudienceWindowEnum is the subset of metricsWindowEnum the LinkedIn audience read serves:
// exactly the windows the LinkedIn campaign metrics read maps to an explicit Ad Analytics dateRange
// (linkedin.ValidateMetricsWindow). `yesterday` and `last_14_days` have no mapping there, so the
// decoder refuses them rather than a runtime 400 the design did not declare.
func linkedInAudienceWindowEnum() {
	Enum("today", "last_7_days", "last_30_days", "this_month", "last_month")
}

// linkedInAudienceFunctionExample / linkedInAudienceCountryExample are possible bucket shapes
// (ctr = clicks/impressions), shared by the bucket type's examples and the envelope's so the two
// cannot disagree.
var (
	linkedInAudienceFunctionExample = map[string]any{
		"dimension": "job_function", "value": "urn:li:function:8",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
	linkedInAudienceCountryExample = map[string]any{
		"dimension": "country", "value": "urn:li:geo:103644278", "value_name": "United States",
		"impressions": 7400, "clicks": 185, "cost_micros": 2100000, "ctr": 0.025,
	}
)

// LinkedInAdsAudienceBucket is one LinkedIn professional-demographic pivot value's counters, summed
// across the project's own campaigns.
var LinkedInAdsAudienceBucket = Type("linkedin-ads-audience-bucket", func() {
	Attribute("dimension", String, "Which LinkedIn Ad Analytics professional-demographic pivot this bucket belongs to: job_function (MEMBER_JOB_FUNCTION), seniority (MEMBER_SENIORITY), industry (MEMBER_INDUSTRY), company_size (MEMBER_COMPANY_SIZE) or country (MEMBER_COUNTRY_V2)", func() {
		Enum("job_function", "seniority", "industry", "company_size", "country")
	})
	Attribute("value", String, "LinkedIn's pivot value for this bucket, VERBATIM — a URN such as urn:li:function:8, urn:li:seniority:5, urn:li:industry:4 or urn:li:geo:103644278 (company_size values are passed through as LinkedIn reports them). Never replaced by a name; an industry or country value's name, when looked up, is in value_name. A value outside a conservative charset fails the read rather than being returned.", func() {
		Pattern(`^[A-Za-z0-9][A-Za-z0-9:_.\-]{0,127}$`)
		Example("urn:li:function:8")
	})
	Attribute("value_name", String, "LinkedIn's display name for `value`, from its ad targeting taxonomy (adTargetingEntities?q=urns, LinkedIn's default locale en_US) — set ONLY on industry and country buckets, and only when the deployment enables LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED and LinkedIn names the URN. ABSENT otherwise: on job_function, seniority and company_size buckets (short fixed lists a client names itself), when the flag is off, when LinkedIn does not name the URN, or when the lookup failed — a failed lookup never fails the read. Names are cached per process for 6 hours. Display text only; `value` stays the identifier.", func() {
		MaxLength(200)
		Example("Software Development")
	})
	Attribute("impressions", Int64, "Impressions over the window — APPROXIMATE (LinkedIn's privacy approximation for professional demographics)", func() { Example(9000) })
	Attribute("clicks", Int64, "Clicks over the window — APPROXIMATE", func() { Example(270) })
	Attribute("cost_micros", Int64, "Spend over the window in micro-units of the ad account's own currency (LinkedIn's costInLocalCurrency times 10^6, see account_currency; the same unit the LinkedIn campaign metrics read and account monitor report, #821) — APPROXIMATE, and per LinkedIn not adjusted for over-delivery on a demographic pivot.", func() { Example(2700000) })
	Attribute("ctr", Float64, "Clicks/Impressions after summing across campaigns, 0 when Impressions is 0", func() { Example(0.03) })
	Required("dimension", "value", "impressions", "clicks", "cost_micros", "ctr")
	// TYPE-LEVEL examples so the published bucket is one a response can contain.
	Example("job_function bucket", linkedInAudienceFunctionExample)
	Example("country bucket", linkedInAudienceCountryExample)
})

// LinkedInAdsAudience is the project-scoped LinkedIn professional-demographic read: the sibling
// audience reads' envelope (window, buckets, bucket_count) plus `approximate`, because LinkedIn
// documents every professional-demographic metric as approximate and privacy-thresholded.
//
// There is deliberately NO conversions field. Cost is costInLocalCurrency, the ad account's own
// currency, named by account_currency (#821) — the unit the LinkedIn campaign metrics read and
// account monitor publish.
var LinkedInAdsAudience = Type("linkedin-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover, as UTC calendar days (LinkedIn's Ad Analytics dateRange is UTC) — the same days the LinkedIn campaign metrics read uses for the same window name", linkedInAudienceWindowEnum)
	Attribute("buckets", ArrayOf(LinkedInAdsAudienceBucket), "Every bucket across the five pivots, discriminated by `dimension`. Ordered by dimension (job_function, seniority, industry, company_size, country), then impressions descending, then value. Each dimension covers the same traffic independently, so total within one dimension only — and even then the total is BELOW the campaigns' own totals: LinkedIn drops values with fewer than 3 events, withholds values for ads reaching too few members, and returns only the top 100 values per creative per day.", func() {
		Example([]map[string]any{linkedInAudienceFunctionExample, linkedInAudienceCountryExample})
	})
	Attribute("bucket_count", Int, "How many buckets are in `buckets`, across all dimensions.", func() { Example(2) })
	Attribute("account_currency", String, "ISO 4217 currency of the ad account that cost_micros is denominated in, read from the ad account (#821). ABSENT when LinkedIn was not contacted (the project has no LinkedIn campaigns of its own) or the account's currency could not be read.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("approximate", Boolean, "Always true: LinkedIn documents professional-demographic metrics as APPROXIMATE (privacy protection), privacy-thresholded (values under 3 events dropped, values for ads reaching too few members withheld, top 100 values per creative per day) and delayed 12-24 hours. Present every counter as an estimate, never as an exact measurement, and do not reconcile it against the campaign metrics read.", func() { Example(true) })
	Required("window", "buckets", "bucket_count", "approximate")
	// Type-level so bucket_count equals len(buckets).
	Example(map[string]any{
		"window":           "last_30_days",
		"buckets":          []map[string]any{linkedInAudienceFunctionExample, linkedInAudienceCountryExample},
		"bucket_count":     2,
		"account_currency": "USD",
		"approximate":      true,
	})
})

// linkedInAdsAudienceMethod declares get-linkedin-ads-audience inside the connections Service.
func linkedInAdsAudienceMethod() {
	Method("get-linkedin-ads-audience", func() {
		Description("Read LinkedIn professional demographics — job function, seniority, industry, company " +
			"size and country — for this project's own campaigns, live from LinkedIn's Ad Analytics API. " +
			"Scoped to the campaigns this service holds for the project, NOT to the connected ad account, " +
			"and read with the project's own connection when it is bound to the account those campaigns record " +
			"(a campaign that records no account is accepted there), otherwise with the LF system credential " +
			"when that account is its default or a grant, on which every campaign must record that account (409 otherwise). LinkedIn serves MEMBER_* pivots only through its " +
			"single-pivot Analytics finder, so the read issues one Ad Analytics request per (pivot, " +
			"campaign), each filtered to that one campaign and that account, and sums the answers; " +
			"at most 10 campaigns (50 requests), because the account is shared across foundations and " +
			"the read must fit one request budget. A pure read-through; nothing is persisted. A project with no " +
			"LinkedIn campaigns of its own receives an empty `buckets` array and LinkedIn is not " +
			"contacted. All five pivots must load or the request fails (503). Values are LinkedIn URNs, " +
			"verbatim; industry and country buckets may also carry value_name (see the bucket type). Every counter is APPROXIMATE (see `approximate`): LinkedIn drops " +
			"values under 3 events, withholds values for ads reaching too few members, keeps only the " +
			"top 100 values per creative per day, and delays demographics 12-24 hours. Cost is in the " +
			"ad account's own currency (costInLocalCurrency), named by account_currency. No conversions. Not gated: LinkedIn has no metrics feature flag.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_30_days when omitted. yesterday and last_14_days are not available on LinkedIn.", linkedInAudienceWindowEnum)
			Required("project_id")
		})
		Result(LinkedInAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
