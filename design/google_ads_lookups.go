// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Lookups for the Google Ads create form. googleAdsConfig.geoTargets, audienceSegments,
// conversionActions, sharedNegativeKeywordLists and the audience inputs (customAudiences,
// userInterests, demandGenAudience, performanceMaxAudienceSignal) take raw Google ids; these five
// reads let a picker offer them instead of making an operator type them. None persists anything.

// googleAdsGeoSuggestMax caps the suggestions returned. Google's own suggest answer is short;
// the cap keeps the response a picker's worth whatever it sends.
const googleAdsGeoSuggestMax = 50

// GoogleAdsGeoTargetSuggestion is one geo target constant.
var GoogleAdsGeoTargetSuggestion = Type("google-ads-geo-target-suggestion", func() {
	Attribute("id", String, "The numeric geo target constant id, in exactly the form googleAdsConfig.geoTargets and excludedGeoTargets accept. Send it as-is; the geoTargetConstants/{id} resource name is NOT accepted there.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("1026201")
	})
	Attribute("name", String, "Google's display name for the location", func() { Example("Austin") })
	Attribute("canonical_name", String, "Google's fully qualified name, which disambiguates same-named places", func() { Example("Austin,Texas,United States") })
	Attribute("country_code", String, "ISO 3166-1 alpha-2 country of the location, as Google reports it", func() { Example("US") })
	Attribute("target_type", String, "Google's location type label, verbatim (e.g. Country, State, City, Postal Code, DMA Region)", func() { Example("City") })
	Attribute("status", String, "ENABLED, or REMOVAL_PLANNED for a location Google is retiring", func() { Example("ENABLED") })
	Attribute("reach", Int64, "Google's approximate audience estimate. Absent when Google sent none.", func() { Example(2100000) })
	Required("id", "name", "canonical_name", "country_code", "target_type", "status")
})

// GoogleAdsGeoTargetSuggestions is the geo target suggest response.
var GoogleAdsGeoTargetSuggestions = Type("google-ads-geo-target-suggestions", func() {
	Attribute("suggestions", ArrayOf(GoogleAdsGeoTargetSuggestion), "Matching locations in Google's order, filtered to target_types when given, capped at limit")
	Attribute("suggestion_count", Int, "How many suggestions are in `suggestions`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when more matching locations were available than `limit` allowed", func() { Example(false) })
	Required("suggestions", "suggestion_count", "truncated")
})

// GoogleAdsUserList is one Google Ads user list.
var GoogleAdsUserList = Type("google-ads-user-list", func() {
	Attribute("resource_name", String, "customers/{customerId}/userLists/{id}, in exactly the form googleAdsConfig.audienceSegments accepts (Search and Display). A list targets campaigns on its own customer, which by default is the account a Google create for this project uses.", func() {
		Pattern(`^customers/[0-9]+/userLists/[1-9][0-9]{0,18}$`)
		Example("customers/8666746580/userLists/7012345678")
	})
	Attribute("id", String, "The user list id", func() { Example("7012345678") })
	Attribute("name", String, "The list's display name. Not an identifier.", func() { Example("KubeCon NA 2025 registrants") })
	Attribute("type", String, "Google's UserListType, verbatim (e.g. CRM_BASED, RULE_BASED, LOGICAL, SIMILAR)", func() { Example("CRM_BASED") })
	Attribute("membership_status", String, "OPEN (accepting members) or CLOSED, verbatim", func() { Example("OPEN") })
	Attribute("account_status", String, "The list's account_user_list_status (ENABLED or DISABLED), verbatim. Absent when Google sent none.", func() { Example("ENABLED") })
	Attribute("size_for_search", Int64, "Google's estimated Search-network size. Absent when Google sent none, which is not a size of 0.", func() { Example(12000) })
	Attribute("size_range_for_search", String, "Google's bucketed Search-network size, verbatim. Absent when Google sent none.", func() { Example("TEN_THOUSAND_TO_FIFTY_THOUSAND") })
	Attribute("eligible_for_search", Boolean, "Whether Google reports the list usable on Search. An ineligible list will not serve on a Search campaign; this read does not report Display eligibility.", func() { Example(true) })
	Required("resource_name", "id", "name", "type", "membership_status", "eligible_for_search")
})

// GoogleAdsUserLists is the user-list read.
var GoogleAdsUserLists = Type("google-ads-user-lists", func() {
	Attribute("account_id", String, "The Google Ads customer the lists were read from: account_id when given, else the account a Google create for this project uses", func() { Example("8666746580") })
	Attribute("user_lists", ArrayOf(GoogleAdsUserList), "User lists on the customer, sorted by name, capped at 500 (see `truncated`)")
	Attribute("user_list_count", Int, "How many lists are in `user_lists`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when the customer holds more lists than were returned", func() { Example(false) })
	Required("account_id", "user_lists", "user_list_count", "truncated")
})

// GoogleAdsConversionAction is one enabled conversion action on a Google Ads customer.
var GoogleAdsConversionAction = Type("google-ads-conversion-action", func() {
	Attribute("id", String, "The numeric conversion action id, the short form googleAdsConfig.conversionActions accepts (qualified with the campaign's own account).", func() {
		Example("1111111111")
	})
	Attribute("resource_name", String, "customers/{customerId}/conversionActions/{id}, the full form googleAdsConfig.conversionActions accepts. An action belongs to its own customer and cannot be attached to a campaign on another.", func() {
		Example("customers/1234567890/conversionActions/1111111111")
	})
	Attribute("name", String, "The action's display name. Not an identifier.", func() { Example("Event Registrations") })
	Attribute("status", String, "Always ENABLED: only enabled actions are listed", func() { Example("ENABLED") })
	Attribute("type", String, "Google's ConversionActionType, verbatim: how the conversion is measured (e.g. WEBPAGE, UPLOAD_CLICKS)", func() { Example("WEBPAGE") })
	Attribute("category", String, "Google's ConversionActionCategory, verbatim: what the conversion means (e.g. SIGNUP, PURCHASE, LEAD)", func() { Example("SIGNUP") })
	Attribute("origin", String, "Google's ConversionOrigin, verbatim: where the conversion happens (e.g. WEBSITE, APP). Empty when Google does not report it; such an action belongs to no account goal. An account goal is a category and origin pair, so the enabled primary actions sharing both are one account goal: a pick of exactly those bids toward that goal, when the campaign has that goal, and creates no custom goal. If any primary action has an empty category or origin, every pick takes the custom-goal path.", func() {
		Example("WEBSITE")
	})
	Attribute("primary_for_goal", Boolean, "Whether the action counts toward the account's Conversions column and so drives bidding by default. A secondary action is still selectable.", func() { Example(true) })
	Required("id", "resource_name", "name", "status", "type", "category", "origin", "primary_for_goal")
})

// GoogleAdsConversionActions is the conversion-action read.
var GoogleAdsConversionActions = Type("google-ads-conversion-actions", func() {
	Attribute("account_id", String, "The Google Ads customer the actions were read from: the account a Google create for this project uses", func() { Example("1234567890") })
	Attribute("conversion_actions", ArrayOf(GoogleAdsConversionAction), "The customer's enabled conversion actions, sorted by name")
	Attribute("conversion_action_count", Int, "How many actions are in `conversion_actions`", func() { Example(1) })
	Required("account_id", "conversion_actions", "conversion_action_count")
})

// GoogleAdsSharedNegativeKeywordList is one shared negative keyword list (#714).
var GoogleAdsSharedNegativeKeywordList = Type("google-ads-shared-negative-keyword-list", func() {
	Attribute("resource_name", String, "customers/{customerId}/sharedSets/{id}, in exactly the form googleAdsConfig.sharedNegativeKeywordLists accepts (Search only). A list attaches only to campaigns on its own customer, which is the account a Google create for this project uses.", func() {
		Pattern(`^customers/[0-9]+/sharedSets/[1-9][0-9]{0,18}$`)
		Example("customers/8666746580/sharedSets/11223344")
	})
	Attribute("id", String, "The shared set id", func() { Example("11223344") })
	Attribute("name", String, "The list's display name. Not an identifier.", func() { Example("KubeCon brand negatives") })
	Attribute("member_count", Int64, "How many keywords the list holds, as Google reports it. Absent when Google sent none.", func() { Example(177) })
	Attribute("status", String, "Always ENABLED: only enabled lists are listed", func() { Example("ENABLED") })
	Required("resource_name", "id", "name", "status")
})

// GoogleAdsSharedNegativeKeywordLists is the shared negative keyword list read.
var GoogleAdsSharedNegativeKeywordLists = Type("google-ads-shared-negative-keyword-lists", func() {
	Attribute("account_id", String, "The Google Ads customer the lists were read from: the account a Google create for this project uses", func() { Example("8666746580") })
	Attribute("lists", ArrayOf(GoogleAdsSharedNegativeKeywordList), "The customer's ENABLED NEGATIVE_KEYWORDS shared sets, sorted by name, capped at 500 (see `truncated`). Each resource_name is in exactly the form googleAdsConfig.sharedNegativeKeywordLists accepts (Search only).")
	Attribute("list_count", Int, "How many lists are in `lists`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when the customer holds more enabled negative keyword lists than were returned", func() { Example(false) })
	Required("account_id", "lists", "list_count", "truncated")
})

// GoogleAdsAudienceResource is one entry of the audience read (#496).
var GoogleAdsAudienceResource = Type("google-ads-audience-resource", func() {
	Attribute("resource_name", String, "customers/{customerId}/{customAudiences|combinedAudiences|audiences|userInterests|customInterests}/{id}, in exactly the form the create inputs accept: a custom_audience in googleAdsConfig.customAudiences (Display), an audience in demandGenAudience or performanceMaxAudienceSignal, a user_interest in userInterests (Display), a custom_interest in customAffinities (Display, campaign-level or a displayAdGroups entry), a combined_audience in combinedAudiences (Display, campaign-level or a displayAdGroups entry). The customer is the account a Google create for this project uses.", func() {
		Example("customers/8666746580/customAudiences/123")
	})
	Attribute("id", String, "The entry's numeric id (user_interest_id for a user_interest)", func() { Example("123") })
	Attribute("name", String, "The entry's display name. Not an identifier.", func() { Example("CNCF KubeCon NA") })
	Attribute("type", String, "The kind that was read, echoing the type parameter", func() {
		Enum("custom_audience", "combined_audience", "audience", "user_interest", "custom_interest")
		Example("custom_audience")
	})
	Attribute("subtype", String, "Google's own classification, verbatim: custom_audience.type (AUTO, INTEREST, PURCHASE_INTENT, SEARCH), custom_interest.type (always CUSTOM_AFFINITY) or user_interest.taxonomy_type (AFFINITY, IN_MARKET). Absent for combined_audience and audience, which have none.", func() { Example("SEARCH") })
	Attribute("status", String, "Always ENABLED for custom_audience, combined_audience, audience and custom_interest: only enabled entries are listed. Absent for user_interest, which has no status in Google Ads.", func() { Example("ENABLED") })
	Attribute("description", String, "The entry's description. Absent when Google sent none, and always for user_interest.", func() { Example("People searching for KubeCon") })
	Required("resource_name", "id", "name", "type")
})

// GoogleAdsAudienceResources is the audience read.
var GoogleAdsAudienceResources = Type("google-ads-audience-resources", func() {
	Attribute("account_id", String, "The Google Ads customer the entries were read from: the account a Google create for this project uses", func() { Example("8666746580") })
	Attribute("type", String, "The kind that was read", func() {
		Enum("custom_audience", "combined_audience", "audience", "user_interest", "custom_interest")
		Example("custom_audience")
	})
	Attribute("audiences", ArrayOf(GoogleAdsAudienceResource), "Matching entries sorted by name (ignoring case), capped at 500 (see `truncated`)")
	Attribute("audience_count", Int, "How many entries are in `audiences`", func() { Example(1) })
	Attribute("truncated", Boolean, "True when more entries matched than were returned; narrow the search with q", func() { Example(false) })
	Required("account_id", "type", "audiences", "audience_count", "truncated")
})

// googleAdsLookupMethods declares the five reads inside the connections service. Called from
// that service's DSL so they share its security scheme and error types.
func googleAdsLookupMethods() {
	Method("suggest-google-ads-geo-targets", func() {
		Description("Search Google Ads geo target constants by place name or postal code, live from Google's " +
			"GeoTargetConstantService.SuggestGeoTargetConstants, for picking googleAdsConfig.geoTargets. " +
			"Returns Google's public location table, not data any ad account holds, so a project with no " +
			"Google Ads connection of its own reads through the shared LF system credential, exactly as " +
			"GET .../connection-google-ads/accounts does. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("q", String, "Place name or postal code to search for", func() {
				MinLength(1)
				MaxLength(100)
				Pattern(`\S`)
				Example("Austin")
			})
			Attribute("country_code", String, "Optional ISO 3166-1 alpha-2 country to search within", func() {
				Pattern(`^[A-Za-z]{2}$`)
				Example("US")
			})
			Attribute("target_types", ArrayOf(String, func() { MinLength(1); MaxLength(40); Pattern(`[A-Za-z0-9]`) }), "Optional location types to keep (e.g. City, Postal Code). Matched ignoring case, spaces, underscores and hyphens, so postal_code matches Postal Code.", func() {
				MaxLength(10)
				Example([]string{"Postal Code"})
			})
			// No Default(): with one, Goa makes the field a non-pointer and its generated client
			// always sends limit, so an unset Limit goes out as limit=0 and is refused. The service
			// applies the default instead.
			Attribute("limit", Int, "Maximum suggestions to return (1-50). Defaults to 20 when omitted.", func() {
				Minimum(1)
				Maximum(googleAdsGeoSuggestMax)
				Example(20)
			})
			Required("project_id", "q")
		})
		Result(GoogleAdsGeoTargetSuggestions)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/geo-targets")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("q")
			Param("country_code")
			Param("target_types")
			Param("limit")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-google-ads-user-lists", func() {
		Description("List the Google Ads user lists (audiences) on a customer, live from GAQL on user_list, for " +
			"picking googleAdsConfig.audienceSegments (Search observed lists, and Display). account_id names the " +
			"customer; omitted, the customer a Google create for this project uses is read. Credentials resolve as " +
			"for a create: the project's own connection, or the shared LF system credential when it has none (or " +
			"when the deployment forces the LF account), so the resource names are on the account the create " +
			"uses. The Google Ads customer is shared by every foundation, so the response lists EVERY foundation's " +
			"user lists (HubSpot CRM lists, website visitor lists and the rest), not only this project's; like " +
			"list-google-ads-conversion-actions and list-google-ads-audiences it is therefore gated on " +
			"global_marketing_ops of {project_id} (the LF marketing team), not campaign_manager, which also admits " +
			"a foundation's executive director. On the LF system credential account_id may only repeat the account a " +
			"create uses; any other customer is refused with 400 before Google is called. An account_id the " +
			"project's own credential cannot reach is refused by Google and " +
			"answered 503, like the account monitor. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "Optional Google Ads customer to read (digits only). Defaults to the account a Google create for this project uses.", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(64)
				Example("8666746580")
			})
			Required("project_id")
		})
		Result(GoogleAdsUserLists)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/user-lists")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-google-ads-conversion-actions", func() {
		Description("List the ENABLED conversion actions on the Google Ads customer a Google create for this " +
			"project uses, live from GAQL on conversion_action, for picking googleAdsConfig.conversionActions. " +
			"Credentials resolve as for a create: the project's own connection, or the shared LF system " +
			"credential when it has none (or when the deployment forces the LF account). " +
			"The Google Ads customer is shared by every foundation, so the response lists EVERY " +
			"foundation's conversion action names, not only this project's. So, unlike every other " +
			"endpoint, it is gated on global_marketing_ops of {project_id} (the LF marketing team), not " +
			"campaign_manager, which also admits a foundation's executive director. {project_id} selects which " +
			"project's connection supplies the credential. More than 500 enabled actions on the customer fails the read with 503 " +
			"rather than truncating it, and that 503 does not clear on retry: the account itself holds " +
			"more actions than this endpoint publishes. " +
			"A pure read: the only upstream call is googleAds:search, and nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(GoogleAdsConversionActions)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/conversion-actions")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-google-ads-shared-negative-keyword-lists", func() {
		Description("List the ENABLED shared negative keyword lists (shared sets of type NEGATIVE_KEYWORDS) on the " +
			"Google Ads customer a Google create for this project uses, live from GAQL on shared_set, for picking " +
			"googleAdsConfig.sharedNegativeKeywordLists (#714). Each resource_name is in exactly the form that field " +
			"accepts; the field is honoured on Search creates only. " +
			"Credentials resolve as for a create: the project's own connection, or the shared LF system " +
			"credential when it has none (or when the deployment forces the LF account). " +
			"The Google Ads customer is shared by every foundation, so the response lists EVERY " +
			"foundation's negative keyword lists, not only this project's; like list-google-ads-conversion-actions " +
			"it is therefore gated on global_marketing_ops of {project_id} (the LF marketing team), not " +
			"campaign_manager, which also admits a foundation's executive director. Sorted by name, capped at 500 " +
			"with `truncated` set when the customer holds more. " +
			"A pure read: the only upstream call is googleAds:search, and nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(GoogleAdsSharedNegativeKeywordLists)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/shared-negative-keyword-lists")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-google-ads-audiences", func() {
		Description("List the custom audiences, combined audiences, Audience resources, user interests or custom interests " +
			"(one type per call) on the Google Ads customer a Google create for this project uses, live from GAQL on " +
			"custom_audience, combined_audience, audience, user_interest or custom_interest, for the audience pickers " +
			"(#496; custom_interest, #517, is Google's legacy custom affinity segment, the resource " +
			"customAffinities takes). Only usable entries are " +
			"listed: custom_audience, combined_audience, audience and custom_interest with status ENABLED; custom_interest " +
			"additionally with type CUSTOM_AFFINITY (Google refuses a CUSTOM_INTENT one in a customAffinity criterion); audience additionally with " +
			"scope CUSTOMER (an ASSET_GROUP-scoped Audience belongs to one asset group); user_interest restricted to " +
			"the AFFINITY and IN_MARKET taxonomies. q keeps entries whose " +
			"name contains it, ignoring case. Sorted by name, capped at 500 after the q filter, with `truncated` set " +
			"when more matched; the AFFINITY and IN_MARKET taxonomy is about a thousand entries, more than the cap, so a picker should search it " +
			"with q; the user_interest list is cached for 6 hours per account, so repeated searches do not reach Google. More than 10000 entries of one type on the customer fails the read with 503. " +
			"Credentials resolve as for a create: the project's own connection, or the shared LF system " +
			"credential when it has none (or when the deployment forces the LF account). The Google Ads customer " +
			"is shared by every foundation, so the response lists EVERY foundation's audiences, not only this " +
			"project's; like list-google-ads-conversion-actions it is therefore gated on global_marketing_ops " +
			"of {project_id} (the LF marketing team), not campaign_manager, which also admits a foundation's " +
			"executive director. A pure read: the only upstream call is googleAds:search, and nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("type", String, "Which kind to list", func() {
				Enum("custom_audience", "combined_audience", "audience", "user_interest", "custom_interest")
				Example("custom_audience")
			})
			Attribute("q", String, "Optional case-insensitive name substring to keep", func() {
				MinLength(1)
				MaxLength(100)
				Pattern(`\S`)
				Example("KubeCon")
			})
			Required("project_id", "type")
		})
		Result(GoogleAdsAudienceResources)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/audiences")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("type")
			Param("q")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
