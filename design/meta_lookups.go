// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Lookups for the Meta create form (#550, #834, #835). metaConfig.targeting.customAudiences and
// excludedCustomAudiences take raw Meta custom-audience ids; this read lets a picker offer them.
// It persists nothing.

// MetaCustomAudience is one custom audience of the Meta ad account.
var MetaCustomAudience = Type("meta-custom-audience", func() {
	Attribute("id", String, "The audience id, exactly what metaConfig.targeting.customAudiences and excludedCustomAudiences take", func() {
		Example("23851234567890123")
	})
	Attribute("name", String, "The audience's display name. Not an identifier.", func() { Example("KubeCon NA 2025 registrants") })
	Attribute("subtype", String, "Meta's own kind, verbatim (CUSTOM, WEBSITE, LOOKALIKE, ENGAGEMENT, …)", func() { Example("CUSTOM") })
	Attribute("description", String, "The audience's description. Absent when Meta sent none.", func() { Example("HubSpot upload") })
	Attribute("approximate_count_lower_bound", Int64, "Meta's estimated audience size, lower bound. Absent when Meta reported none.", func() { Example(12000) })
	Attribute("approximate_count_upper_bound", Int64, "Meta's estimated audience size, upper bound. Absent when Meta reported none.", func() { Example(14100) })
	Required("id", "name", "subtype")
})

// MetaCustomAudiences is the custom-audience read.
var MetaCustomAudiences = Type("meta-custom-audiences", func() {
	Attribute("account_id", String, "The Meta ad account the audiences were read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("audiences", ArrayOf(MetaCustomAudience), "Matching audiences sorted by name (ignoring case), capped at 500 (see `truncated`)")
	Attribute("audience_count", Int, "How many audiences are in `audiences`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when more audiences matched than were returned; narrow the search with q", func() { Example(false) })
	Required("account_id", "audiences", "audience_count", "truncated")
})

// metaTargetingSearchKinds are the kinds search-meta-targeting-options serves. Mirrors
// meta.TargetingSearchKinds, which a service test pins.
var metaTargetingSearchKinds = []any{"interest", "behavior", "work_position", "locale", "location", "postal_code", "geo_market"}

// metaTargetingQueryMin and metaTargetingQueryMax mirror meta.MinTargetingQueryLen and
// meta.MaxTargetingQueryLen. Goa applies both to the raw parameter; the service applies them again
// after trimming.
const (
	metaTargetingQueryMin = 2
	metaTargetingQueryMax = 100
)

// metaTargetingQueryPattern requires a non-space character and refuses any control character
// (Unicode category Cc), so the decoder refuses what meta.NormalizeTargetingQuery would.
const metaTargetingQueryPattern = `^\P{Cc}*[^\s\p{Cc}]\P{Cc}*$`

// MetaTargetingOption is one option of the targeting search.
var MetaTargetingOption = Type("meta-targeting-option", func() {
	Attribute("id", String, "The option id, exactly what metaConfig.targeting.interests, behaviors, workPositions, regions, cities, zips or geoMarkets (per the type searched) takes; for locale, the key in decimal, which metaConfig.targeting.locales takes as an integer", func() {
		Example("6003107902433")
	})
	Attribute("name", String, "Meta's display name for the option. Not an identifier.", func() { Example("Kubernetes") })
	Attribute("path", ArrayOf(String), "Meta's category path for the option, outermost first. Absent when Meta sent none.")
	Attribute("description", String, "Meta's description of the option (a work position's subtext, a postal code's main city). Absent when Meta sent none.")
	Attribute("audience_size_lower_bound", Int64, "Meta's estimated audience size, lower bound (interests and behaviors). Absent when Meta reported none.", func() { Example(1200000) })
	Attribute("audience_size_upper_bound", Int64, "Meta's estimated audience size, upper bound (interests and behaviors). Absent when Meta reported none.", func() { Example(1400000) })
	Attribute("coverage", Int64, "Meta's estimated audience size (work positions). Absent when Meta reported none.", func() { Example(56000) })
	Attribute("location_type", String, "Location answers only: region (metaConfig.targeting.regions) or city (metaConfig.targeting.cities)", func() {
		Enum("region", "city")
		Example("city")
	})
	Attribute("country_code", String, "Location, postal_code and geo_market answers only: the ISO country the place is in. Absent when Meta sent none.", func() { Example("US") })
	Attribute("region", String, "Location and postal_code answers only: the place's region name, for its label. Absent when Meta sent none.", func() { Example("Texas") })
	Required("id", "name")
})

// MetaTargetingOptions is the targeting search read.
var MetaTargetingOptions = Type("meta-targeting-options", func() {
	Attribute("type", String, "The type searched, as requested", func() {
		Enum(metaTargetingSearchKinds...)
		Example("interest")
	})
	Attribute("options", ArrayOf(MetaTargetingOption), "The matches, de-duplicated by id (for location, by location_type and id, since a region and a city may share a key): Meta's relevance order for interest and work_position, Meta's listing order for behavior. At most 50. Empty when nothing matches.")
	Attribute("option_count", Int, "How many options are in `options`", func() { Example(1) })
	Required("type", "options", "option_count")
})

// MetaLeadForm is one Instant Form of the connection's Page.
var MetaLeadForm = Type("meta-lead-form", func() {
	Attribute("id", String, "The form id, exactly what metaConfig.leadFormId takes", func() { Example("1234567890123456") })
	Attribute("name", String, "The form's name in Ads Manager. Not an identifier; empty when Meta sent none.", func() { Example("KubeCon NA interest") })
	Attribute("status", String, "Meta's form status, verbatim (ACTIVE, ARCHIVED, DELETED, DRAFT, …). Only an ACTIVE form is accepted by a create.", func() {
		Example("ACTIVE")
	})
	Required("id", "name", "status")
})

// MetaLeadForms is the Instant Form read.
var MetaLeadForms = Type("meta-lead-forms", func() {
	Attribute("page_id", String, "The Facebook Page the forms were read from: the Page of the connection a Meta create for this project uses", func() {
		Example("104000000000001")
	})
	Attribute("forms", ArrayOf(MetaLeadForm), "Every form of the Page, sorted by name (ignoring case), then id")
	Attribute("form_count", Int, "How many forms are in `forms`", func() { Example(1) })
	Required("page_id", "forms", "form_count")
})

// MetaPublisherBlockList is one Publisher Block List of the Meta ad account.
var MetaPublisherBlockList = Type("meta-publisher-block-list", func() {
	Attribute("id", String, "The block list id, exactly what metaConfig.brandSafety.excludedPublisherListIds takes", func() {
		Example("1234567890123456")
	})
	Attribute("name", String, "The block list's name. Not an identifier; empty when Meta sent none.", func() { Example("Gambling sites") })
	Required("id", "name")
})

// MetaPublisherBlockLists is the Publisher Block List read.
var MetaPublisherBlockLists = Type("meta-publisher-block-lists", func() {
	Attribute("account_id", String, "The Meta ad account the block lists were read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("block_lists", ArrayOf(MetaPublisherBlockList), "Every block list of the account, sorted by name (ignoring case), then id", func() {
		Example([]map[string]any{
			{"id": "1234567890123456", "name": "Gambling sites"},
			{"id": "2345678901234567", "name": "Unrelated news"},
		})
	})
	Attribute("block_list_count", Int, "How many block lists are in `block_lists`", func() { Example(2) })
	Required("account_id", "block_lists", "block_list_count")
	Example(map[string]any{
		"account_id": "act_193556282970417",
		"block_lists": []map[string]any{
			{"id": "1234567890123456", "name": "Gambling sites"},
			{"id": "2345678901234567", "name": "Unrelated news"},
		},
		"block_list_count": 2,
	})
})

// MetaAccountSpendingLimit is the ad account spending limit read.
var MetaAccountSpendingLimit = Type("meta-account-spending-limit", func() {
	Attribute("account_id", String, "The Meta ad account the limit was read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("currency", String, "The account's ISO 4217 currency. Every amount is in whole units of it.", func() { Example("USD") })
	Attribute("spending_limit", Float64, "The most the account may spend before Meta stops all its ads. Absent when the account has no limit.", func() { Example(50000.0) })
	Attribute("amount_spent", Float64, "What the account has spent towards the limit; without a limit, its total spend", func() { Example(41250.5) })
	Attribute("amount_remaining", Float64, "The limit less the amount spent, never below 0. Absent when the account has no limit.", func() { Example(8749.5) })
	Required("account_id", "currency", "amount_spent")
})

// MetaInstagramAccount is one Instagram account of the Meta ad account.
var MetaInstagramAccount = Type("meta-instagram-account", func() {
	Attribute("id", String, "The Instagram account id, what metaConfig.instagramUserId takes", func() { Example("17841400000000001") })
	Attribute("username", String, "The account's Instagram username. Not an identifier; empty when Meta sent none.", func() { Example("linuxfoundation") })
	Required("id", "username")
})

// MetaInstagramAccounts is the Instagram account read.
var MetaInstagramAccounts = Type("meta-instagram-accounts", func() {
	Attribute("account_id", String, "The Meta ad account the Instagram accounts were read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("instagram_accounts", ArrayOf(MetaInstagramAccount), "Every Instagram account Meta lists for the ad account, sorted by username (ignoring case), then id", func() {
		Example([]map[string]any{
			{"id": "17841400000000001", "username": "cncf"},
			{"id": "17841400000000002", "username": "linuxfoundation"},
		})
	})
	Attribute("instagram_account_count", Int, "How many accounts are in `instagram_accounts`", func() { Example(2) })
	Required("account_id", "instagram_accounts", "instagram_account_count")
	Example(map[string]any{
		"account_id": "act_193556282970417",
		"instagram_accounts": []map[string]any{
			{"id": "17841400000000001", "username": "cncf"},
			{"id": "17841400000000002", "username": "linuxfoundation"},
		},
		"instagram_account_count": 2,
	})
})

// MetaPage is one Facebook Page the Meta ad account can advertise with. It never carries the Page's
// access token.
var MetaPage = Type("meta-page", func() {
	Attribute("id", String, "The Facebook Page id", func() { Example("104000000000002") })
	Attribute("name", String, "The Page's name. Not an identifier; empty when Meta sent none.", func() { Example("The Linux Foundation") })
	Attribute("is_published", Boolean, "Whether the Page is published. Absent when Meta did not report it, which means unknown, not false.", func() { Example(true) })
	Attribute("connected", Boolean, "True when this is the Page of the Meta connection this project uses (`page_id`)", func() { Example(true) })
	Required("id", "name", "connected")
})

// MetaPages is the Page read.
var MetaPages = Type("meta-pages", func() {
	Attribute("account_id", String, "The Meta ad account the Pages were read for: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("page_id", String, "The Page of the Meta connection this project uses. Absent when the connection has none. When no row is `connected`, Meta did not list this Page for the ad account.", func() {
		Example("104000000000002")
	})
	Attribute("pages", ArrayOf(MetaPage), "Every Page Meta lists for the ad account, sorted by name (ignoring case), then id", func() {
		Example([]map[string]any{
			{"id": "104000000000001", "name": "Cloud Native Computing Foundation", "is_published": true, "connected": false},
			{"id": "104000000000002", "name": "The Linux Foundation", "is_published": true, "connected": true},
		})
	})
	Attribute("page_count", Int, "How many Pages are in `pages`", func() { Example(2) })
	Required("account_id", "pages", "page_count")
	Example(map[string]any{
		"account_id": "act_193556282970417",
		"page_id":    "104000000000002",
		"pages": []map[string]any{
			{"id": "104000000000001", "name": "Cloud Native Computing Foundation", "is_published": true, "connected": false},
			{"id": "104000000000002", "name": "The Linux Foundation", "is_published": true, "connected": true},
		},
		"page_count": 2,
	})
})

// MetaPixel is one pixel (AdsPixel) of the Meta ad account.
var MetaPixel = Type("meta-pixel", func() {
	Attribute("id", String, "The pixel id, exactly what metaConfig.pixelId takes", func() { Example("1234567890123456") })
	Attribute("name", String, "The pixel's name in Events Manager. Not an identifier; empty when Meta sent none.", func() {
		Example("LF events site")
	})
	Attribute("last_fired_time", String, "When the pixel last fired, in UTC. Absent when Meta reported none (a pixel that never fired).", func() {
		Format(FormatDateTime)
		Example("2026-12-01T17:30:00Z")
	})
	Required("id", "name")
})

// MetaPixels is the pixel read.
var MetaPixels = Type("meta-pixels", func() {
	Attribute("account_id", String, "The Meta ad account the pixels were read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("pixels", ArrayOf(MetaPixel), "Every pixel of the account, sorted by name (ignoring case), then id", func() {
		Example([]map[string]any{
			{"id": "1234567890123456", "name": "LF events site", "last_fired_time": "2026-12-01T17:30:00Z"},
			{"id": "2345678901234567", "name": "Training site"},
		})
	})
	Attribute("pixel_count", Int, "How many pixels are in `pixels`", func() { Example(2) })
	Required("account_id", "pixels", "pixel_count")
	Example(map[string]any{
		"account_id": "act_193556282970417",
		"pixels": []map[string]any{
			{"id": "1234567890123456", "name": "LF events site", "last_fired_time": "2026-12-01T17:30:00Z"},
			{"id": "2345678901234567", "name": "Training site"},
		},
		"pixel_count": 2,
	})
})

// MetaCustomConversion is one custom conversion of the Meta ad account.
var MetaCustomConversion = Type("meta-custom-conversion", func() {
	Attribute("id", String, "The custom conversion's Meta id", func() { Example("3456789012345678") })
	Attribute("name", String, "The custom conversion's name. Not an identifier; empty when Meta sent none.", func() {
		Example("Event registration")
	})
	Attribute("custom_event_type", String, "The event the custom conversion counts as, in Meta's own words (PURCHASE, LEAD, OTHER, ...). A value this service does not know is returned as it is. Absent when Meta sent none, or a value that is not an upper-case token of at most 64 characters.", func() {
		Example("COMPLETE_REGISTRATION")
	})
	Attribute("pixel_id", String, "The pixel that sends the events. Absent when Meta sent no pixel.", func() { Example("1234567890123456") })
	Attribute("last_fired_time", String, "When the custom conversion last fired, in UTC. Absent when Meta reported none.", func() {
		Format(FormatDateTime)
		Example("2026-12-01T17:30:00Z")
	})
	Attribute("is_archived", Boolean, "Whether the custom conversion is archived. Absent when Meta did not say, which is unknown, not false.", func() { Example(false) })
	Attribute("is_unavailable", Boolean, "Whether Meta reports the custom conversion as unavailable. Absent when Meta did not say, which is unknown, not false.", func() { Example(false) })
	Required("id", "name")
})

// MetaCustomConversions is the custom conversion read.
var MetaCustomConversions = Type("meta-custom-conversions", func() {
	Attribute("account_id", String, "The Meta ad account the custom conversions were read from: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("custom_conversions", ArrayOf(MetaCustomConversion), "Every custom conversion of the account, archived and unavailable ones included, sorted by name (ignoring case), then id", func() {
		Example([]map[string]any{
			{"id": "3456789012345678", "name": "Event registration", "custom_event_type": "COMPLETE_REGISTRATION", "pixel_id": "1234567890123456", "last_fired_time": "2026-12-01T17:30:00Z", "is_archived": false, "is_unavailable": false},
			{"id": "4567890123456789", "name": "Old sponsor form", "custom_event_type": "LEAD", "is_archived": true, "is_unavailable": false},
		})
	})
	Attribute("custom_conversion_count", Int, "How many custom conversions are in `custom_conversions`", func() { Example(2) })
	Required("account_id", "custom_conversions", "custom_conversion_count")
	Example(map[string]any{
		"account_id": "act_193556282970417",
		"custom_conversions": []map[string]any{
			{"id": "3456789012345678", "name": "Event registration", "custom_event_type": "COMPLETE_REGISTRATION", "pixel_id": "1234567890123456", "last_fired_time": "2026-12-01T17:30:00Z", "is_archived": false, "is_unavailable": false},
			{"id": "4567890123456789", "name": "Old sponsor form", "custom_event_type": "LEAD", "is_archived": true, "is_unavailable": false},
		},
		"custom_conversion_count": 2,
	})
})

// metaAdsLookupMethods declares the Meta create-form reads inside the connections service, beside
// googleAdsLookupMethods, so they share its security scheme and error types.
func metaAdsLookupMethods() {
	Method("list-meta-custom-audiences", func() {
		Description("List the custom audiences (lookalikes included) of the Meta ad account a Meta create for " +
			"this project uses, live from the ad account's customaudiences edge, for picking " +
			"metaConfig.targeting.customAudiences and excludedCustomAudiences (#550). Credentials resolve as for a " +
			"create, so every id is one the create accepts. q keeps audiences whose name contains it, ignoring " +
			"case. Sorted by name, capped at 500 after the q filter, with `truncated` set when more matched. More " +
			"than 2000 audiences on the account fails the read with 503 rather than truncating it, and that 503 " +
			"does not clear on retry. The Meta ad account is shared by every foundation, so the response lists " +
			"EVERY foundation's audiences, not only this project's; like list-google-ads-audiences it is " +
			"therefore gated on global_marketing_ops of {project_id} (the LF marketing team), not " +
			"campaign_manager, which also admits a foundation's executive director. A pure read: nothing is " +
			"persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("q", String, "Optional case-insensitive name substring to keep", func() {
				MinLength(1)
				MaxLength(100)
				Pattern(`\S`)
				Example("KubeCon")
			})
			Required("project_id")
		})
		Result(MetaCustomAudiences)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/custom-audiences")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("q")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("search-meta-targeting-options", func() {
		Description("Search Meta's targeting taxonomy by name, live from Meta's Targeting Search " +
			"(GET /search: type=adinterest for interest, type=adTargetingCategory&class=behaviors for behavior, " +
			"type=adworkposition for work_position, type=adlocale for locale, type=adgeolocation with " +
			"location_types region and city for location, zip for postal_code, or geo_market for geo_market), for picking metaConfig.targeting.interests, behaviors, " +
			"workPositions, locales, regions, cities, zips and geoMarkets by name instead of by key (#550). A location search keeps " +
			"regions and cities only (countries go in geoTargets as ISO codes) and says which each one is in " +
			"location_type. Meta serves behaviors as one browse of the whole " +
			"class, so a behavior search keeps the options whose name contains the query, ignoring case. The answer " +
			"is Meta's own taxonomy, the same for every token, and names nothing any ad account holds, so it is gated " +
			"on campaign_manager of {project_id} like every other project read, and a project with no Meta connection " +
			"of its own reads through the shared LF system credential, as a create would. No ad account need be " +
			"selected. Answers are cached for up to an hour by type and query (behaviors by type), which serves a " +
			"repeated identical search, not a new prefix. A throttle from Meta is not retried and answers 503. Off " +
			"(400) unless the deployment sets META_TARGETING_SEARCH_ENABLED to \"true\". A pure read: nothing is " +
			"persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("type", String, "What to search: interest (metaConfig.targeting.interests), behavior (behaviors), work_position (workPositions), locale (locales), location (regions and cities), postal_code (zips) or geo_market (geoMarkets, US metro areas).", func() {
				Enum(metaTargetingSearchKinds...)
				Example("interest")
			})
			Attribute("query", String, "Text to match against option names: 2 to 100 characters, no control "+
				"characters. The limits apply to the value as sent, and surrounding space is then trimmed, so the "+
				"trimmed text must still be at least 2 characters. Every distinct interest, work_position, locale, location, postal_code or geo_market query "+
				"is a Meta call on a shared rate limit (only a repeated identical search is served from cache), so "+
				"callers should debounce keystrokes rather than search on each one.", func() {
				MinLength(metaTargetingQueryMin)
				MaxLength(metaTargetingQueryMax)
				Pattern(metaTargetingQueryPattern)
				Example("kubernetes")
			})
			Required("project_id", "type", "query")
		})
		Result(MetaTargetingOptions)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/targeting-search")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("type")
			Param("query")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-meta-lead-forms", func() {
		Description("List the Instant Forms (lead forms) of the Facebook Page on the Meta connection a Meta create " +
			"for this project uses, live from the Page's leadgen_forms edge, for picking metaConfig.leadFormId " +
			"(#550). Credentials and the Page resolve as for a create, so every id is one the create can read. Every " +
			"status is listed (only ACTIVE passes a create), sorted by name ignoring case, then id. The read walks at " +
			"most 1000 forms; more fails it with 503 rather than truncating, and that 503 does not clear on retry. " +
			"The forms belong to the Page of the shared LF connection for every project without its own, so the " +
			"response can list other foundations' forms; like list-meta-custom-audiences it is gated on " +
			"global_marketing_ops of {project_id}, not campaign_manager. Off (400) unless the deployment sets " +
			"META_LEAD_FORMS_ENABLED to \"true\", the flag that gates metaConfig.leadFormId. A pure read: nothing " +
			"is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaLeadForms)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/lead-forms")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-meta-publisher-block-lists", func() {
		Description("List the Publisher Block Lists of the Meta ad account a Meta create for this project uses, live " +
			"from the ad account's publisher_block_lists edge (id, name), for picking " +
			"metaConfig.brandSafety.excludedPublisherListIds (#835). Credentials resolve as for a create. Sorted by " +
			"name ignoring case, then id. The read walks at most 500 lists; more fails it with 503 rather than " +
			"truncating. The Meta ad account is shared by every foundation, so the response lists EVERY " +
			"foundation's block lists; like list-meta-custom-audiences it is gated on global_marketing_ops of " +
			"{project_id}, not campaign_manager. Off (400) unless the deployment sets META_BRAND_SAFETY_ENABLED to " +
			"\"true\", the flag that gates metaConfig.brandSafety. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaPublisherBlockLists)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/publisher-block-lists")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-meta-pixels", func() {
		Description("List the pixels of the Meta ad account a Meta create for this project uses, live from the ad " +
			"account's adspixels edge (id, name, last_fired_time), for picking metaConfig.pixelId (#834). " +
			"Credentials resolve as for a create, so every id is a pixel of the account the create runs on. Sorted " +
			"by name ignoring case, then id. The read walks at most 500 pixels; more fails it with 503 rather than " +
			"truncating, and that 503 does not clear on retry. The Meta ad account is shared by every foundation, " +
			"so the response lists EVERY foundation's pixels; like list-meta-custom-audiences it is gated on " +
			"global_marketing_ops of {project_id}, not campaign_manager. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaPixels)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/pixels")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-meta-instagram-accounts", func() {
		Description("List the Instagram accounts of the Meta ad account a Meta create for this project uses, live " +
			"from the ad account's instagram_accounts edge (id, username), for picking metaConfig.instagramUserId " +
			"(#1130). Credentials resolve as for a create. Sorted by username ignoring case, then id. An account " +
			"connected only to the Facebook Page may be missing, so an empty list does not prove there is none. The " +
			"read walks at most 500 accounts; more fails it with 503 rather than truncating, and that 503 does not " +
			"clear on retry. The Meta ad account is shared by every foundation, so the response lists EVERY " +
			"foundation's Instagram accounts; like list-meta-custom-audiences it is gated on global_marketing_ops of " +
			"{project_id}, not campaign_manager. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaInstagramAccounts)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/instagram-accounts")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
	Method("list-meta-custom-conversions", func() {
		Description("List the custom conversions of the Meta ad account a Meta create for this project uses, live from " +
			"the ad account's customconversions edge (id, name, custom_event_type, pixel, last_fired_time, " +
			"is_archived, is_unavailable) (#1138). Credentials resolve as for a create. Archived and unavailable " +
			"custom conversions are listed with their state, not left out, and a value Meta did not report is absent. " +
			"Sorted by name ignoring case, then id. The read walks at most 500 custom conversions; more fails it with " +
			"503 rather than truncating, and that 503 does not clear on retry. The Meta ad account is shared by every " +
			"foundation, so the response lists EVERY foundation's custom conversions; like list-meta-pixels it is " +
			"gated on global_marketing_ops of {project_id}, not campaign_manager. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaCustomConversions)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/custom-conversions")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-meta-pages", func() {
		Description("List the Facebook Pages the Meta ad account a Meta create for this project uses can advertise " +
			"with, live from the ad account's promote_pages edge (id, name, is_published) (#1148). Credentials " +
			"resolve as for a create. `connected` marks the Page of the connection this project uses, which " +
			"`page_id` also returns, so a connected Page that Meta did not list is visible. An unpublished Page is " +
			"listed with its state; Meta's reference does not say whether the edge includes unpublished Pages. The " +
			"edge is taken from Meta's reference and is not verified against a live account. Sorted by name " +
			"ignoring case, then id. The read walks at most 500 Pages; more fails it with 503 rather than " +
			"truncating, and that 503 does not clear on retry. The Meta ad account is shared by every foundation, " +
			"so the response lists EVERY foundation's Pages; like list-meta-custom-audiences it is gated on " +
			"global_marketing_ops of {project_id}, not campaign_manager. Page access tokens are never requested or " +
			"returned. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaPages)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/pages")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-meta-account-spending-limit", func() {
		Description("Read the spending limit of the Meta ad account a Meta create for this project uses (#1036), live from " +
			"the ad account's spend_cap and amount_spent: the limit, what was spent towards it and what is left, in whole " +
			"units of the account's currency. At the limit Meta stops every campaign on the account. No limit set leaves " +
			"spending_limit and amount_remaining out. Credentials resolve as for a create. 503 when Meta's answer is not " +
			"usable, a currency this service does not convert included. The Meta ad account is shared by every foundation, " +
			"so the figures cover EVERY foundation's campaigns; like list-meta-custom-audiences it is gated on " +
			"global_marketing_ops of {project_id}, not campaign_manager. A pure read: nothing is persisted, and the limit " +
			"can only be changed in Meta Ads Manager.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(MetaAccountSpendingLimit)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/spending-limit")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
