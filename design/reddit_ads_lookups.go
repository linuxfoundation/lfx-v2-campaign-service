// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Lookups for the Reddit create form (#549). redditConfig.customAudienceIds and
// excludedCustomAudienceIds take Reddit custom audience ids; this read lets a picker offer them
// instead of making an operator copy them out of Reddit Ads Manager. The pixel read (#549 gap 10)
// does the same for redditConfig.conversionPixelId. Nothing is persisted.

// RedditAdsCustomAudience is one custom audience on a Reddit ad account.
var RedditAdsCustomAudience = Type("reddit-ads-custom-audience", func() {
	Attribute("id", String, "The audience id, in exactly the form redditConfig.customAudienceIds and excludedCustomAudienceIds accept: 1-64 letters, digits, underscores or single dots between them. Send it as-is.", func() {
		Pattern(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)
		MaxLength(64)
		Example("ca.129482487242828")
	})
	Attribute("name", String, "The audience's display name. Not an identifier; may be empty.", func() { Example("KubeCon NA site visitors 30d") })
	Attribute("type", String, "Reddit's audience type, verbatim (CUSTOMER_LIST, LOOKALIKE, ENGAGEMENT_RETARGETING, PIXEL_RETARGETING, THIRD_PARTY or IN_MARKET); may be empty.", func() { Example("PIXEL_RETARGETING") })
	Attribute("status", String, "Reddit's processing status, verbatim (VALID, SUCCESSFUL, PENDING, EXPIRED, NOT_ENOUGH_MATCHES_ERROR and so on); may be empty. Every audience is listed whatever its status, so a picker can show why one is not usable yet.", func() { Example("VALID") })
	Attribute("size_lower", Int64, "Reddit's lower bound on the matched users. Absent when Reddit sent none, which is not a size of 0.", func() { Example(1000) })
	Attribute("size_upper", Int64, "Reddit's upper bound on the matched users. Absent when Reddit sent none.", func() { Example(5000) })
	Required("id", "name", "type", "status")
})

// RedditAdsCustomAudiences is the custom-audience read.
var RedditAdsCustomAudiences = Type("reddit-ads-custom-audiences", func() {
	Attribute("account_id", String, "The Reddit ad account the audiences were read from: the account a Reddit create for this project uses", func() { Example("t2_gv9wtbfa") })
	Attribute("audiences", ArrayOf(RedditAdsCustomAudience), "The account's custom audiences, sorted by name (ignoring case), then id", func() {
		// Explicit, so the published example has one audience matching audience_count: 1 (Goa's
		// generated one repeated the same id four times).
		Example([]map[string]any{{"id": "67547345732543", "name": "KubeCon NA site visitors 30d", "type": "PIXEL_RETARGETING", "status": "VALID", "size_lower": 1000, "size_upper": 5000}})
	})
	Attribute("audience_count", Int, "How many audiences are in `audiences`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when Reddit still had more pages after the 10 this read follows; the list is then incomplete", func() { Example(false) })
	Required("account_id", "audiences", "audience_count", "truncated")
})

// RedditAdsPixel is one conversion pixel on a Reddit ad account (#549 gap 10).
var RedditAdsPixel = Type("reddit-ads-pixel", func() {
	Attribute("id", String, "The pixel id, in the form redditConfig.conversionPixelId and the connection's conversion_pixel_id take. Send it as-is.", func() {
		Pattern(`^[A-Za-z0-9_]{1,64}$`)
		Example("t2_123456")
	})
	Attribute("name", String, "The pixel's display name. Not an identifier; may be empty.", func() { Example("Snoo's Pixel") })
	Attribute("business_id", String, "The Reddit business that owns the pixel, verbatim. Absent when Reddit sent none.", func() { Example("8f2c5b1e-0000-4000-8000-000000000000") })
	Required("id", "name")
})

// RedditAdsPixels is the pixel read.
var RedditAdsPixels = Type("reddit-ads-pixels", func() {
	Attribute("account_id", String, "The Reddit ad account the pixels were read from: the account a Reddit create for this project uses", func() { Example("t2_gv9wtbfa") })
	Attribute("pixels", ArrayOf(RedditAdsPixel), "The account's pixels, sorted by name (ignoring case), then id", func() {
		Example([]map[string]any{{"id": "t2_123456", "name": "Snoo's Pixel"}})
	})
	Attribute("pixel_count", Int, "How many pixels are in `pixels`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when Reddit still had more pages after the 10 this read follows; the list is then incomplete", func() { Example(false) })
	Required("account_id", "pixels", "pixel_count", "truncated")
})

// redditRetargetingAudienceTypes, redditRetargetingConversionEvents and
// redditRetargetingTrackingTypes mirror reddit.RetargetingAudienceTypes,
// RetargetingConversionEvents and RetargetingTrackingTypes; an apivalidation test pins the
// agreement (#947).
var (
	redditRetargetingAudienceTypes    = []any{"PIXEL_RETARGETING", "ENGAGEMENT_RETARGETING"}
	redditRetargetingConversionEvents = []any{"PAGE_VISIT", "VIEW_CONTENT", "SEARCH", "ADD_TO_CART", "ADD_TO_WISHLIST", "PURCHASE", "LEAD", "SIGN_UP"}
	redditRetargetingTrackingTypes    = []any{"IMPRESSIONS", "CLICKS", "UPVOTES", "COMMENT_SUBMISSIONS", "VIDEO_WATCHED_50_PERCENT", "VIDEO_WATCHED_100_PERCENT", "VIDEO_STARTED"}
)

// RedditAdsRetargetingAudience is the audience the retargeting create made (#947).
var RedditAdsRetargetingAudience = Type("reddit-ads-retargeting-audience", func() {
	Attribute("account_id", String, "The Reddit ad account the audience was created on: the account a Reddit create for this project uses", func() { Example("t2_gv9wtbfa") })
	Attribute("id", String, "The new audience's id, in exactly the form redditConfig.customAudienceIds and excludedCustomAudienceIds accept. Send it as-is.", func() {
		Pattern(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)
		MaxLength(64)
		Example("ca.129482487242828")
	})
	Attribute("name", String, "The audience's name as Reddit reported it, or as sent when Reddit echoed none", func() { Example("KubeCon NA site visitors 30d") })
	Attribute("type", String, "The audience type as Reddit reported it, or as sent when Reddit echoed none", func() { Example("PIXEL_RETARGETING") })
	Attribute("status", String, "Reddit's processing status, verbatim (a new audience is usually still being built); absent when Reddit sent none", func() { Example("PENDING") })
	Required("account_id", "id", "name", "type")
})

// redditTargetingSearchKinds are the kinds search-reddit-ads-targeting serves. Mirrors
// reddit.TargetingSearchKinds, which a service test pins.
var redditTargetingSearchKinds = []any{"location", "interest"}

// redditTargetingLimitMax mirrors reddit.MaxTargetingSearchLimit. The query's 1-100 character
// bound is not declared here: Goa's MinLength/MaxLength count the raw value, so a padded query
// within the bound after trimming would be refused. reddit.NormalizeTargetingSearch applies it
// after trimming instead.
const redditTargetingLimitMax = 100

// redditTargetingQueryPattern requires a non-space character and refuses any control character,
// like metaTargetingQueryPattern.
const redditTargetingQueryPattern = `^\P{Cc}*[^\s\p{Cc}]\P{Cc}*$`

// RedditAdsTargetingOption is one answer of the Reddit targeting search (#870).
var RedditAdsTargetingOption = Type("reddit-ads-targeting-option", func() {
	Attribute("id", String, "The option id, exactly what the create takes: for location, a geolocation id for "+
		"redditConfig.subCountryGeoTargets or excludedSubCountryGeoTargets (a region US-CA, a city CA:6167865, a DMA "+
		"662), or, for a whole country, the ISO code geoTargets takes; for interest, an interest id for "+
		"redditConfig.interests. Send it as-is.", func() { Example("US-VA") })
	Attribute("name", String, "Reddit's display name for the option. Not an identifier.", func() { Example("Virginia") })
	Attribute("kind", String, "Location answers only: what the id is, read from its shape", func() {
		Enum("country", "region", "dma", "city")
		Example("region")
	})
	Attribute("country", String, "Location answers only: the ISO 3166-1 alpha-2 country the location is in", func() { Example("US") })
	Attribute("region", String, "Location answers only: Reddit's region code for the location (for the US, the state). Absent when Reddit sent none.", func() { Example("VA") })
	Attribute("dma", Int64, "Location answers only: the Nielsen DMA code Reddit gives the location. Absent when Reddit sent none.", func() { Example(511) })
	Required("id", "name")
})

// RedditAdsTargetingOptions is the targeting search read.
var RedditAdsTargetingOptions = Type("reddit-ads-targeting-options", func() {
	Attribute("type", String, "The type searched, as requested", func() {
		Enum(redditTargetingSearchKinds...)
		Example("location")
	})
	Attribute("options", ArrayOf(RedditAdsTargetingOption), "The matches, de-duplicated by id, at most `limit`. Locations: "+
		"regions, DMAs and the country whose name matched, in Reddit's order, then the cities Reddit matched; with no "+
		"query, the country's listing in Reddit's order. Postal codes are never listed. Interests: sorted by name "+
		"ignoring case, then id. Empty when nothing matches.", func() {
		// Explicit, so the published example has one option matching option_count: 1 (Goa's
		// generated one repeated the same option).
		Example([]map[string]any{{"id": "US-VA", "name": "Virginia", "kind": "region", "country": "US", "region": "VA"}})
	})
	Attribute("option_count", Int, "How many options are in `options`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when more options matched than `limit`, or, for type=location only, Reddit still had more "+
		"pages after the 10 this read follows; narrow the query. An interest list still paging at that cap is not "+
		"truncated but fails the read (503), because it is cached", func() { Example(false) })
	Required("type", "options", "option_count", "truncated")
})

// redditAdsLookupMethods declares the Reddit create-form reads inside the connections service,
// next to googleAdsLookupMethods, so they share its security scheme and error types.
func redditAdsLookupMethods() {
	Method("list-reddit-ads-custom-audiences", func() {
		Description("List the custom audiences on the Reddit ad account a Reddit create for this project uses, live " +
			"from Reddit Ads API v3 GET /ad_accounts/{ad_account_id}/custom_audiences, for picking " +
			"redditConfig.customAudienceIds and excludedCustomAudienceIds (#549). Follows Reddit's pagination for at " +
			"most 10 pages; `truncated` is set when more remained. Sorted by name, ignoring case. Credentials resolve as " +
			"for a create: the project's own Reddit connection, or the LF system account when the deployment forces it. " +
			"The Reddit ad account is shared by every foundation, so the response lists EVERY foundation's audiences; " +
			"like list-google-ads-audiences it is therefore gated on global_marketing_ops of {project_id} (the LF " +
			"marketing team), not campaign_manager, which also admits a foundation's executive director. Disabled " +
			"(400 not supported) unless REDDIT_CUSTOM_AUDIENCES_ENABLED is \"true\": the read is built from Reddit's " +
			"public OpenAPI document and has not been exercised against a live ad account. An answer this service " +
			"cannot believe (no data list, an unusable or repeated id) is 503 with nothing partial. A pure read: " +
			"nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(RedditAdsCustomAudiences)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/reddit-ads/custom-audiences")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-reddit-ads-pixels", func() {
		Description("List the conversion pixels on the Reddit ad account a Reddit create for this project uses, live " +
			"from Reddit Ads API v3 GET /ad_accounts/{ad_account_id}/pixels (list_pixels_by_ad_account), for picking " +
			"redditConfig.conversionPixelId (#549 gap 10). Follows Reddit's pagination for at most 10 pages; `truncated` " +
			"is set when more remained. Sorted by name, ignoring case, then id. Credentials resolve as for a create: the " +
			"project's own Reddit connection, or the LF system account when the deployment forces it. The Reddit ad " +
			"account is shared by every foundation, so the response lists EVERY foundation's pixels; like " +
			"list-reddit-ads-custom-audiences it is therefore gated on global_marketing_ops of {project_id}, not " +
			"campaign_manager. Disabled (400 not supported) unless REDDIT_PIXEL_LIST_ENABLED is \"true\": the read is " +
			"built from Reddit's public OpenAPI document and has not been exercised against a live ad account. An " +
			"answer this service cannot believe (no data list, an unusable or repeated id) is 503 with nothing partial. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(RedditAdsPixels)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/reddit-ads/pixels")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("create-reddit-ads-retargeting-audience", func() {
		Description("Create a Reddit custom audience on the ad account a Reddit create for this project uses (#947), " +
			"with Reddit Ads API v3 POST /ad_accounts/{ad_account_id}/custom_audiences (create_custom_audience), so its " +
			"id can go into redditConfig.customAudienceIds or excludedCustomAudienceIds. Two types: PIXEL_RETARGETING, " +
			"website visitors who fired one of `conversion_events` within `lookback_window_days` (1-90) on the " +
			"connection's conversion pixel (the pixel is always the connection's conversion_pixel_id, never the " +
			"caller's; a connection without one is a 400); and ENGAGEMENT_RETARGETING, people who engaged " +
			"(`tracking_types`) with the listed campaigns (`campaign_ids`, 1-500 of this ad account's campaigns, which " +
			"Reddit checks) within `lookback_window_days` (1-180). Customer lists have their own method, create-reddit-ads-customer-list. " +
			"Every input is checked before Reddit is contacted, and a request that fails a check sends nothing. " +
			"Credentials resolve as for a create: the project's own Reddit connection, or the LF system account when the " +
			"deployment forces it. The ad account is shared by every foundation, so like list-reddit-ads-custom-audiences " +
			"it is gated on global_marketing_ops of {project_id}, not campaign_manager. Disabled (400 not supported) " +
			"unless REDDIT_AUDIENCE_CREATE_ENABLED is \"true\": the create is built from Reddit's public OpenAPI " +
			"document and has not been exercised against a live ad account. Not idempotent and never retried: a 503 " +
			"says whether the audience may have been created, and the caller should then check " +
			"list-reddit-ads-custom-audiences before trying again. A definite refusal by Reddit is a 400 naming only " +
			"Reddit's error code and refused fields. Nothing is persisted in this service.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// No MinLength/MaxLength: Goa would count the untrimmed value; the platform bounds it
			// after trimming, like the targeting search query.
			Attribute("name", String, "The audience name: 1-100 characters after trimming, no control characters", func() {
				Example("KubeCon NA site visitors 30d")
			})
			Attribute("type", String, "The audience type", func() {
				Enum(redditRetargetingAudienceTypes...)
				Example("PIXEL_RETARGETING")
			})
			Attribute("lookback_window_days", Int, "How many days back an action counts: 1-90 for PIXEL_RETARGETING, 1-180 for ENGAGEMENT_RETARGETING", func() {
				Minimum(1)
				Maximum(180)
				Example(30)
			})
			Attribute("conversion_events", ArrayOf(String, func() {
				Enum(redditRetargetingConversionEvents...)
			}), "PIXEL_RETARGETING only (required there, refused otherwise): the conversion events, distinct, at least one", func() {
				MaxLength(len(redditRetargetingConversionEvents))
				Example([]string{"PAGE_VISIT", "SIGN_UP"})
			})
			Attribute("tracking_types", ArrayOf(String, func() {
				Enum(redditRetargetingTrackingTypes...)
			}), "ENGAGEMENT_RETARGETING only (required there, refused otherwise): the engagement types, distinct, at least one", func() {
				MaxLength(len(redditRetargetingTrackingTypes))
				Example([]string{"CLICKS", "UPVOTES"})
			})
			Attribute("campaign_ids", ArrayOf(String, func() {
				Pattern(`^[A-Za-z0-9_]{1,64}$`)
			}), "ENGAGEMENT_RETARGETING only (required there, refused otherwise): 1-500 distinct Reddit campaign ids on this ad account", func() {
				MaxLength(500)
				Example([]string{"1227626377556566459"})
			})
			// A WHOLE-PAYLOAD example, because the attribute examples above combine into a
			// PIXEL_RETARGETING body carrying tracking_types and campaign_ids too, which
			// reddit.NormalizeRetargetingAudience refuses (those are ENGAGEMENT_RETARGETING only).
			Example(map[string]any{
				"project_id":           "cncf",
				"name":                 "KubeCon NA site visitors 30d",
				"type":                 "PIXEL_RETARGETING",
				"lookback_window_days": 30,
				"conversion_events":    []string{"PAGE_VISIT", "SIGN_UP"},
			})
			Required("project_id", "name", "type", "lookback_window_days")
		})
		Result(RedditAdsRetargetingAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/reddit-ads/retargeting-audiences")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusCreated)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("search-reddit-ads-targeting", func() {
		Description("Search Reddit's targeting taxonomy for the Reddit create form (#870), so a picker offers Reddit " +
			"locations and interests by name instead of making an operator type Reddit ids. type=location reads Reddit " +
			"Ads API v3 GET /targeting/geolocations (list_geolocations) for `country`: with a query, once with " +
			"cities_search=<query> for the cities Reddit matches and once with only country, whose regions, DMAs and " +
			"country entry are kept when their name contains the query, ignoring case (Reddit has no region-name " +
			"search), merged and de-duplicated by id; with no query, the country's listing. postal_code is never sent " +
			"and postal-code entries are never returned. Each read follows Reddit's pagination (a next page must keep " +
			"the same country and cities_search) for at most 10 pages; a location read still paging there returns what " +
			"it read with `truncated` set. type=interest reads GET /targeting/interests (list_interests), " +
			"the same for every ad account, once per 10 minutes per replica, and keeps the interests whose name " +
			"contains the query, ignoring case; an interest list still paging at the 10-page cap fails the read (503), " +
			"because a cut list would be cached. The answer is Reddit's own taxonomy and names nothing any ad account " +
			"holds, so like search-meta-targeting-options it is gated on campaign_manager of {project_id}, and " +
			"credentials resolve as for a create (the project's own Reddit connection, or the LF system account). An " +
			"answer this service cannot believe (a duplicated key, no data list, an unusable or repeated id, a name " +
			"with control characters, a location outside the country asked for, a next page that changes the filters) is 503 with nothing partial. Off " +
			"(400 not supported) unless REDDIT_TARGETING_LOOKUP_ENABLED is \"true\": the read is built from Reddit's " +
			"public OpenAPI document and has not been exercised against a live ad account. The query is never logged " +
			"or echoed. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("type", String, "What to search: location (geolocations in `country`) or interest.", func() {
				Enum(redditTargetingSearchKinds...)
				Example("location")
			})
			Attribute("country", String, "The ISO 3166-1 alpha-2 country to search, any case. Required for location; refused for interest.", func() {
				Pattern(`^[A-Za-z]{2}$`)
				Example("US")
			})
			Attribute("query", String, "Optional text to match against option names, ignoring case: 1 to 100 characters "+
				"after trimming, no control characters. A location query is two Reddit calls on a shared rate limit, so "+
				"callers should debounce keystrokes.", func() {
				// No MinLength/MaxLength: they would count the untrimmed value (see redditTargetingLimitMax).
				Pattern(redditTargetingQueryPattern)
				Example("virginia")
			})
			// No Default(): with one, Goa makes the field a non-pointer and its generated client
			// always sends limit, so an unset Limit goes out as limit=0 and is refused. The service
			// applies the default instead, as for suggest-google-ads-geo-targets.
			Attribute("limit", Int, "Most options to return (1-100). Defaults to 25 when omitted.", func() {
				Minimum(1)
				Maximum(redditTargetingLimitMax)
				Example(25)
			})
			Required("project_id", "type")
		})
		Result(RedditAdsTargetingOptions)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/reddit-ads/targeting-search")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("type")
			Param("country")
			Param("query")
			Param("limit")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
