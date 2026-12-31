// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// LinkedIn picker reads (#552): the ad segments linkedInConfig.targeting names and the conversion
// rules linkedInConfig.conversions names, live from the ad account a LinkedIn create for the
// project uses. Gated on global_marketing_ops by the marketing-ops-api gateway rule, like the
// Google pickers, because the LF system account is the fallback of every project without its own
// LinkedIn connection.

// LinkedInAdsAudienceSegment is one ad segment of the audience picker read.
var LinkedInAdsAudienceSegment = Type("linkedin-ads-audience-segment", func() {
	Attribute("id", String, "The ad segment's numeric id", func() { Example("16182906") })
	Attribute("urn", String, "urn:li:adSegment:{id}, in exactly the form linkedInConfig.targeting takes", func() {
		Example("urn:li:adSegment:16182906")
	})
	Attribute("name", String, "The segment's display name. Not an identifier.", func() { Example("KubeCon site visitors 90d") })
	Attribute("type", String, "LinkedIn's AdSegmentType, verbatim (BULK, RETARGETING, MARKET_AUTOMATION, BUSINESS_OBJECTIVE_BASED_AUDIENCE, or another LinkedIn adds)", func() {
		Example("RETARGETING")
	})
	Attribute("status", String, "LinkedIn's AdSegmentStatus, verbatim. EXPIRED and FAILED segments are not listed; BUILDING, UPDATING and ARCHIVED ones are, and only READY serves today.", func() {
		Example("READY")
	})
	Attribute("facet", String, "The linkedInConfig.targeting key the segment goes under: dynamicSegments for RETARGETING, audienceMatchingSegments for BULK, MARKET_AUTOMATION and BUSINESS_OBJECTIVE_BASED_AUDIENCE. Absent for any other type, which this service does not classify.", func() {
		Enum("audienceMatchingSegments", "dynamicSegments")
		Example("dynamicSegments")
	})
	Attribute("approximate_member_count", Int64, "LinkedIn's approximate member count. Absent when LinkedIn reported none; a campaign's audience can differ widely once other facets apply.", func() {
		Example(48000)
	})
	Required("id", "urn", "name", "type", "status")
})

// LinkedInAdsAudienceSegments is the audience picker read.
var LinkedInAdsAudienceSegments = Type("linkedin-ads-audience-segments", func() {
	Attribute("account_id", String, "The LinkedIn ad account the segments were read from: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("audiences", ArrayOf(LinkedInAdsAudienceSegment), "The account's targetable segments, sorted by name (ignoring case)")
	Attribute("audience_count", Int, "How many segments are in `audiences`", func() { Example(1) })
	Attribute("truncated", Boolean, "Always false: the read never truncates (more than 1000 segments fails it with 503). Kept for shape parity with the Google audience picker.", func() { Example(false) })
	Required("account_id", "audiences", "audience_count", "truncated")
})

// LinkedInAdsConversionRule is one conversion rule of the conversion picker read.
var LinkedInAdsConversionRule = Type("linkedin-ads-conversion-rule", func() {
	Attribute("id", String, "The conversion rule's numeric id, in exactly the form linkedInConfig.conversions takes", func() { Example("104012") })
	Attribute("urn", String, "urn:lla:llaPartnerConversion:{id}", func() { Example("urn:lla:llaPartnerConversion:104012") })
	Attribute("name", String, "The rule's display name. Not an identifier.", func() { Example("KubeCon registration") })
	Attribute("type", String, "LinkedIn's conversion type, verbatim (e.g. REGISTRATION, LEAD, PURCHASE); empty when LinkedIn sent none", func() { Example("REGISTRATION") })
	Attribute("enabled", Boolean, "Whether the rule is enabled; false when LinkedIn did not say", func() { Example(true) })
	Required("id", "urn", "name", "type", "enabled")
})

// LinkedInAdsConversionRules is the conversion picker read.
var LinkedInAdsConversionRules = Type("linkedin-ads-conversion-rules", func() {
	Attribute("account_id", String, "The LinkedIn ad account the rules were read from: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("conversions", ArrayOf(LinkedInAdsConversionRule), "The account's conversion rules, enabled or not, sorted by name (ignoring case)")
	Attribute("conversion_count", Int, "How many rules are in `conversions`", func() { Example(1) })
	Required("account_id", "conversions", "conversion_count")
})

// LinkedInAdsLeadForm is one Lead Gen Form of the lead form picker read (#664).
var LinkedInAdsLeadForm = Type("linkedin-ads-lead-form", func() {
	Attribute("id", String, "The form's numeric id, in exactly the form linkedInConfig.leadGenForm takes", func() { Example("6755260984438374400") })
	Attribute("urn", String, "urn:li:adForm:{id}, the creative's leadgenCallToAction destination; linkedInConfig.leadGenForm also accepts it", func() {
		Example("urn:li:adForm:6755260984438374400")
	})
	Attribute("name", String, "The form's name in Campaign Manager. Not an identifier; empty when LinkedIn sent none.", func() { Example("KubeCon NA CFP interest") })
	Attribute("state", String, "LinkedIn's form state, verbatim: DRAFT or PUBLISHED (ARCHIVED forms are not listed, and a create refuses one)", func() {
		Example("PUBLISHED")
	})
	Required("id", "urn", "name", "state")
})

// LinkedInAdsLeadForms is the lead form picker read (#664).
var LinkedInAdsLeadForms = Type("linkedin-ads-lead-forms", func() {
	Attribute("account_id", String, "The LinkedIn ad account the forms were read from: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("forms", ArrayOf(LinkedInAdsLeadForm), "The account's forms that are not archived, sorted by name (ignoring case), then id")
	Attribute("form_count", Int, "How many forms are in `forms`", func() { Example(1) })
	Required("account_id", "forms", "form_count")
})

// LinkedInAdsCampaignGroup is one campaign group of the campaign group picker read (#1066).
var LinkedInAdsCampaignGroup = Type("linkedin-ads-campaign-group", func() {
	Attribute("id", String, "The group's numeric id, in exactly the form linkedInConfig.campaignGroupId takes", func() { Example("635427866") })
	Attribute("urn", String, "urn:li:sponsoredCampaignGroup:{id}; linkedInConfig.campaignGroupId also accepts it", func() {
		Example("urn:li:sponsoredCampaignGroup:635427866")
	})
	Attribute("name", String, "The group's name in Campaign Manager. Not an identifier.", func() { Example("KubeCon NA 2026 | Always on") })
	Attribute("status", String, "LinkedIn's group status, verbatim: ACTIVE, PAUSED or DRAFT (no other is listed, and a create refuses any other)", func() {
		Example("ACTIVE")
	})
	Attribute("start", String, "The group's run schedule start, RFC 3339 UTC. A create refuses a group starting after the campaign. Absent when LinkedIn sent none.", func() {
		Format(FormatDateTime)
		Example("2026-11-01T00:00:00Z")
	})
	Attribute("end", String, "The group's run schedule end, RFC 3339 UTC. Absent for a group with no end. A create ending later widens it, which also lets the group's other campaigns without their own end run longer.", func() {
		Format(FormatDateTime)
		Example("2027-03-31T00:00:00Z")
	})
	Required("id", "urn", "name", "status")
})

// LinkedInAdsCampaignGroups is the campaign group picker read (#1066).
var LinkedInAdsCampaignGroups = Type("linkedin-ads-campaign-groups", func() {
	Attribute("account_id", String, "The LinkedIn ad account the groups were read from: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("campaign_groups", ArrayOf(LinkedInAdsCampaignGroup), "The account's ACTIVE, PAUSED and DRAFT campaign groups, sorted by name (ignoring case), then id")
	Attribute("campaign_group_count", Int, "How many groups are in `campaign_groups`", func() { Example(1) })
	Required("account_id", "campaign_groups", "campaign_group_count")
})

// linkedInTypeaheadFacets are the facets search-linkedin-ads-targeting-entities serves: the
// linkedInConfig.targeting facets LinkedIn's typeahead finder supports, plus locations for
// linkedInConfig.geoTargets, then (#1047) the list facets served by LinkedIn's adTargetingFacet
// finder. Mirrors linkedin.TypeaheadFacetKeys and linkedin.ListTargetingFacetKeys, which a service
// test pins.
var linkedInTypeaheadFacets = []any{"degrees", "employers", "employersPast", "fieldsOfStudy", "followedCompanies", "groups", "industries",
	"interests", "locations", "schools", "skills", "titles", "titlesPast",
	"buyerGroups", "companyCategory", "growthRate", "memberBehaviors"}

// linkedInTypeaheadQueryMax mirrors linkedin.MaxTypeaheadQueryLen, and linkedInTypeaheadQueryMin
// linkedin.MinTypeaheadQueryLen. Goa applies both to the raw parameter; the service applies them
// again after trimming.
const (
	linkedInTypeaheadQueryMax = 100
	linkedInTypeaheadQueryMin = 2
)

// linkedInTypeaheadQueryPattern requires a non-space character and refuses any control character
// (Unicode category Cc), so the decoder refuses what linkedin.NormalizeTypeaheadQuery would.
const linkedInTypeaheadQueryPattern = `^\P{Cc}*[^\s\p{Cc}]\P{Cc}*$`

// LinkedInAdsTargetingEntity is one entity of the targeting typeahead read.
var LinkedInAdsTargetingEntity = Type("linkedin-ads-targeting-entity", func() {
	Attribute("urn", String, "The entity's URN, in exactly the form the facet takes: a value of linkedInConfig.targeting.<facet>, or for locations the urn of a linkedInConfig.geoTargets entry", func() {
		Example("urn:li:skill:17")
	})
	Attribute("name", String, "LinkedIn's display name for the entity (en_US). Not an identifier; for locations, the label of the geoTargets entry.", func() {
		Example("Kubernetes")
	})
	Required("urn", "name")
})

// LinkedInAdsTargetingEntities is the targeting typeahead read.
var LinkedInAdsTargetingEntities = Type("linkedin-ads-targeting-entities", func() {
	Attribute("facet", String, "The facet searched, as requested", func() {
		Enum(linkedInTypeaheadFacets...)
		Example("skills")
	})
	Attribute("entities", ArrayOf(LinkedInAdsTargetingEntity), "The matches, in LinkedIn's order (relevance for a typeahead facet), de-duplicated by urn. Empty when nothing matches.")
	Attribute("entity_count", Int, "How many entities are in `entities`", func() { Example(1) })
	Required("facet", "entities", "entity_count")
})

const linkedInLookupCommon = "Credentials resolve as for a LinkedIn create: the project's own connection, or the shared LF " +
	"system account when it has none (or when the deployment forces the LF account), so the ids are on the account the " +
	"create sends them to. The LF system account is the fallback of every project without its own connection, so " +
	"the read can list resources built for other foundations; it is therefore gated on global_marketing_ops of " +
	"{project_id} (the LF marketing team), not campaign_manager, which also admits a foundation's executive director. " +
	"The read pages LinkedIn's finder 100 at a time and never truncates: more than 1000 entries, a page that repeats " +
	"an earlier one, or an entry of another ad account fails it with 503. account_id (optional, #581) names the " +
	"account to list instead: the resolved account itself, or, while LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED is on, one " +
	"of the LF system account's operator-installed grants (the accounts linkedInConfig.adAccountId may name); any " +
	"other account is a 400. " +
	"A pure read: nothing is persisted."

// linkedInLookupAccountAttr is the optional account_id both pickers take (#581).
func linkedInLookupAccountAttr() {
	Attribute("account_id", String, "The LinkedIn ad account to list. Optional: omitted, the account a create for this project uses; otherwise that account or, while LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED is on, one of the LF system account's granted accounts.", func() {
		Pattern(`^[0-9]+$`)
		MaxLength(64)
		Example("500928401")
	})
}

// LinkedInAdsAdoptableCampaign is one campaign of the adoption candidate list (#581).
var LinkedInAdsAdoptableCampaign = Type("linkedin-ads-adoptable-campaign", func() {
	Attribute("id", String, "The LinkedIn campaign id, in exactly the form adopt-campaign's platform_campaign_id takes", func() { Example("312345678") })
	Attribute("name", String, "The campaign's name in Campaign Manager. Not an identifier.", func() { Example("KubeCon NA 2026 — Registrations") })
	Attribute("status", String, "LinkedIn's campaign status, verbatim: ACTIVE or PAUSED (only those are listed)", func() { Example("ACTIVE") })
	Attribute("recorded_in_project", Boolean, "true when this project already has a live campaign row for this campaign id (adopted or created here), so its monitor already shows it. false does not mean adoptable: a campaign bound in ANOTHER project is still refused by adopt-campaign (409).", func() { Example(false) })
	Required("id", "name", "status", "recorded_in_project")
})

// LinkedInAdsAdoptableCampaigns is the adoption candidate list (#581).
var LinkedInAdsAdoptableCampaigns = Type("linkedin-ads-adoptable-campaigns", func() {
	Attribute("account_id", String, "The LinkedIn ad account the campaigns were read from", func() { Example("500928401") })
	Attribute("campaigns", ArrayOf(LinkedInAdsAdoptableCampaign), "The account's ACTIVE and PAUSED campaigns, in the order LinkedIn returned them")
	Attribute("adoptable_count", Int, "How many campaigns are in `campaigns`", func() { Example(1) })
	Required("account_id", "campaigns", "adoptable_count")
})

// LinkedInAdsSelectableAccount is one account linkedInConfig.adAccountId may name (#581).
var LinkedInAdsSelectableAccount = Type("linkedin-ads-selectable-account", func() {
	Attribute("account_id", String, "The LinkedIn ad account, in exactly the form linkedInConfig.adAccountId takes", func() { Example("500928401") })
	Attribute("org_id", String, "The organization page a campaign created in this account is authored by: the connection's org for the default account, the grant's org for a grant. Empty when the connection stores none.", func() { Example("12893459") })
	Attribute("label", String, "Display text: the connection's label for the default account, the operator-set grant label otherwise. Not an identifier.", func() { Example("CNCF") })
	Attribute("default", Boolean, "true for the account a create uses when linkedInConfig.adAccountId is omitted", func() { Example(false) })
	Required("account_id", "org_id", "label", "default")
})

// LinkedInAdsCreateAccount reports the LinkedIn ad account a create for the project resolves to (#581).
var LinkedInAdsCreateAccount = Type("linkedin-ads-create-account", func() {
	Attribute("account_id", String, "The ad account a LinkedIn create for this project is sent to when linkedInConfig.adAccountId is omitted", func() { Example("538170226") })
	Attribute("org_id", String, "The organization page that create's posts are authored by. Empty when the connection stores none.", func() { Example("208777") })
	Attribute("label", String, "The resolved connection's label. Not an identifier.", func() { Example("Linux Foundation system account") })
	Attribute("source", String, "Which connection a create resolves to: `project` (the project's own LinkedIn connection) or `system` (the LF system connection, the fallback for a project with none, or every project while the deployment forces the system account)", func() {
		Enum("project", "system")
		Example("system")
	})
	Attribute("status", String, "The resolved connection's stored status. A create is refused unless it is `active`.", func() { Example("active") })
	Attribute("account_selection_enabled", Boolean, "Whether LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED is on, so linkedInConfig.adAccountId may name one of the LF system account's granted accounts", func() { Example(true) })
	Attribute("selectable_accounts", ArrayOf(LinkedInAdsSelectableAccount), "The accounts linkedInConfig.adAccountId may name, the default first. Only the default unless source is `system` and account selection is on, when the system account's grants follow it. While account selection is on, naming any account requires global_marketing_ops of the project.")
	Required("account_id", "org_id", "label", "source", "status", "account_selection_enabled", "selectable_accounts")
})

// linkedInAdsLookupMethods declares the LinkedIn picker reads inside the connections service.
func linkedInAdsLookupMethods() {
	Method("list-linkedin-ads-audiences", func() {
		Description("List the ad segments (matched and retargeting audiences) on the LinkedIn ad account a create " +
			"for this project uses, live from LinkedIn's Ad Segments finder, for picking " +
			"linkedInConfig.targeting audienceMatchingSegments and dynamicSegments (#552). EXPIRED and FAILED " +
			"segments are left out. " + linkedInLookupCommon)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Required("project_id")
		})
		Result(LinkedInAdsAudienceSegments)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/audiences")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-linkedin-ads-conversions", func() {
		Description("List the conversion rules on the LinkedIn ad account a create for this project uses, live from " +
			"LinkedIn's Conversions finder, for picking linkedInConfig.conversions (#552). Disabled rules are " +
			"listed with enabled false. " + linkedInLookupCommon)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Required("project_id")
		})
		Result(LinkedInAdsConversionRules)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/conversions")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-linkedin-ads-lead-forms", func() {
		Description("List the Lead Gen Forms on the LinkedIn ad account a create for this project uses, live from " +
			"LinkedIn's Lead Forms owner finder (GET /rest/leadForms?q=owner), for picking linkedInConfig.leadGenForm " +
			"on a linkedInConfig.objective \"lead_generation\" create (#664). Forms are built in Campaign Manager; " +
			"ARCHIVED forms are left out. Off (400) unless the deployment sets LINKEDIN_ADS_LEAD_GEN_ENABLED to " +
			"\"true\", the flag that gates linkedInConfig.leadGenForm. " + linkedInLookupCommon)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Required("project_id")
		})
		Result(LinkedInAdsLeadForms)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/lead-forms")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-linkedin-ads-campaign-groups", func() {
		Description("List the campaign groups on the LinkedIn ad account a create for this project uses, live from " +
			"LinkedIn's campaign group search finder, for picking linkedInConfig.campaignGroupId (#1066). Only ACTIVE, " +
			"PAUSED and DRAFT groups are listed. Off (400) unless the deployment sets " +
			"LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED to \"true\", the flag that gates " +
			"linkedInConfig.campaignGroupId. " + linkedInLookupCommon)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Required("project_id")
		})
		Result(LinkedInAdsCampaignGroups)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/campaign-groups")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-linkedin-ads-adoptable-campaigns", func() {
		Description("List the ACTIVE and PAUSED campaigns in one of the LF system LinkedIn account's addressable ad " +
			"accounts (its default account or an operator-installed grant), as candidates for adopt-campaign with " +
			"account_id (#581), so a campaign built by hand in Campaign Manager can be bound to a brief and shown in " +
			"this project's monitor. Read through the LF system LinkedIn connection, whatever connection the project " +
			"has. Gated on global_marketing_ops of {project_id} by the marketing-ops-api gateway rule, because it lists " +
			"campaigns of every foundation in the account. Answers 400 unless LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED is " +
			"on, and 400 for an account the system row cannot address (nothing is sent). A missing or unusable LF system " +
			"LinkedIn connection is 500, an operator's fault, and so is an expired or revoked LF system token or a " +
			"rejected LF application credential, or the LF row's credential cannot be decrypted: only an operator can " +
			"repair the LF row. A transient LinkedIn " +
			"failure is 503. The campaign list pages LinkedIn's search finder 100 at a time, up to 50 pages, and fails with 503 beyond " +
			"that or on a page it cannot trust: a repeated key, a campaign without a valid id, a non-blank name or an " +
			"ACTIVE or PAUSED status, or a campaign listed twice. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "The LinkedIn ad account to list: the LF system account's default account or one of its grants", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(64)
				Example("500928401")
			})
			Required("project_id", "account_id")
		})
		Result(LinkedInAdsAdoptableCampaigns)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/adoptable-campaigns")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-linkedin-ads-create-account", func() {
		Description("Report the LinkedIn ad account and organization a create for {project_id} actually uses, and the " +
			"accounts linkedInConfig.adAccountId may name (#581), so the Implement tab can show the real account instead " +
			"of a list the create ignores. Resolved exactly as a create resolves: the project's own LinkedIn connection, " +
			"else the LF system connection (also for every project while the deployment forces the system account). A " +
			"database read of stored, non-secret ids: nothing is sent to LinkedIn, so the answer says nothing about the " +
			"account's billing or serving state. Gated on campaign_manager of {project_id}, like the connection's own " +
			"accounts read. 404 when neither the project nor the LF system account has a LinkedIn connection, or the " +
			"project disconnected its own; 500 when the LF system connection the project falls back to is unusable. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(LinkedInAdsCreateAccount)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/create-account")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("search-linkedin-ads-targeting-entities", func() {
		Description("Search LinkedIn's targeting taxonomy by name, live from LinkedIn's Ad Targeting Entities " +
			"typeahead finder (GET /rest/adTargetingEntities?q=typeahead), for picking linkedInConfig.targeting " +
			"values (skills, groups, titles, interests, industries, employers, and with #1015 schools, degrees, " +
			"fieldsOfStudy, titlesPast, employersPast and followedCompanies, whatever their deployment gate) " +
			"and linkedInConfig.geoTargets " +
			"(locations) by name instead of by URN (#585). The list facets memberBehaviors, buyerGroups, " +
			"companyCategory and growthRate (#1047) are read whole from the adTargetingFacet finder " +
			"(q=adTargetingFacet), which LinkedIn recommends for them: query is optional for them and, when " +
			"given, filters the cached list by name locally; every other facet requires query. Only URNs of the shape a create accepts for the facet " +
			"are returned. The answer is LinkedIn's own taxonomy, the same for every token, and names nothing any " +
			"ad account holds, so it is gated on campaign_manager of {project_id} like every other project read, " +
			"and a project with no LinkedIn connection of its own reads through the shared LF system credential, " +
			"as a create would. No ad account need be selected. Typeahead answers are cached for up to six hours by " +
			"facet and query, which serves a repeated identical search, not a new prefix; a list facet is read " +
			"once per six hours and filtered from the cache. A 429 from LinkedIn is not " +
			"retried and answers 503. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("facet", String, "The targeting facet to search. locations answers linkedInConfig.geoTargets; the rest are linkedInConfig.targeting keys.", func() {
				Enum(linkedInTypeaheadFacets...)
				Example("skills")
			})
			Attribute("query", String, "Text to match against entity names: 2 to 100 characters, no control "+
				"characters. Required for every facet but the list facets (memberBehaviors, buyerGroups, "+
				"companyCategory, growthRate), where it is optional and filters the whole list by name. "+
				"The limits apply to the value as sent, and surrounding space is then trimmed, so the "+
				"trimmed text must still be at least 2 characters. For a typeahead facet every distinct query "+
				"is a LinkedIn call on a shared rate limit (only a repeated identical search is served from "+
				"cache), so callers should debounce keystrokes rather than search on each one; a list facet's "+
				"query never calls LinkedIn.", func() {
				MinLength(linkedInTypeaheadQueryMin)
				MaxLength(linkedInTypeaheadQueryMax)
				Pattern(linkedInTypeaheadQueryPattern)
				Example("kubernetes")
			})
			Required("project_id", "facet")
		})
		Result(LinkedInAdsTargetingEntities)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/linkedin-ads/targeting-entities")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("facet")
			Param("query")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}

// LinkedInTargetingUpdate is update-campaign-targeting's targeting (#666): linkedInConfig.targeting's
// shape, validated by the same rules (linkedin.ValidateTargeting) in the service.
var LinkedInTargetingUpdate = Type("linkedin-targeting-update", func() {
	Attribute("include", ArrayOf(MapOf(String, ArrayOf(String))), "ANDed clauses, each an object of ORed facets: {<facet>: [urn, ...]}. Facets: skills, groups, industries, titles, seniorities, jobFunctions, employers, staffCountRanges, interfaceLocales, interests, audienceMatchingSegments, dynamicSegments; with LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED (#1015) also schools, degrees, fieldsOfStudy, titlesPast, employersPast and followedCompanies; with LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED (#1047) also memberBehaviors, buyerGroups, companyCategory and growthRate.", func() {
		MinLength(1)
		MaxLength(10)
	})
	Attribute("exclude", MapOf(String, ArrayOf(String)), "ORed exclusions: {<facet>: [urn, ...]}. groups and interfaceLocales are include-only.")
	Required("include")
	// An explicit, valid example: Goa's generated one invents facet names and values, which
	// ValidateTargeting refuses (cs#688 review).
	Example(map[string]any{
		"include": []map[string][]string{
			{"skills": {"urn:li:skill:17"}},
			{"seniorities": {"urn:li:seniority:5", "urn:li:seniority:6"}},
		},
		"exclude": map[string][]string{"employers": {"urn:li:organization:1337"}},
	})
})

// RedditTargetingUpdate is update-campaign-targeting's reddit_targeting (#903). A nil member is
// left as Reddit holds it; the service applies reddit.NormalizeTargetingUpdate's rules.
var RedditTargetingUpdate = Type("reddit-targeting-update", func() {
	Attribute("communities", ArrayOf(String), "Subreddits the subreddit ad group (or the single ad group) targets, replacing the current ones: names, an optional r/ prefix stripped, case-insensitive duplicates dropped. 1 to 100 (the service enforces at least one); cannot be cleared.", func() {
		MaxLength(100)
		Example([]string{"kubernetes", "golang"})
	})
	Attribute("interests", ArrayOf(String, func() {
		MaxLength(100)
		Example("technology_v3")
	}), "Reddit interest ids (or, with REDDIT_TARGETING_RESOLUTION_ENABLED, names) for the subreddit ad group (or the single ad group), replacing the current ones. 0 to 200 entries of at most 100 characters each; an empty list clears them.", func() {
		// No omitempty: a generated client must send an empty list (a clear) as [], and a nil
		// one goes as null, which the service reads as absent.
		Meta("struct:tag:json", "interests")
		MaxLength(200)
		Example([]string{"technology_v3"})
	})
	Attribute("geolocations", ArrayOf(String), "Locations every ad group targets, replacing the current ones: ISO 3166-1 alpha-2 countries, and (with REDDIT_SUBCOUNTRY_GEO_ENABLED) Reddit region, city or DMA ids such as US-CA, CA:6167865, 662. At least one (the service enforces it).", func() {
		MaxLength(300)
		Example([]string{"US", "CA"})
	})
	Attribute("excluded_geolocations", ArrayOf(String), "Locations every ad group excludes, replacing the current ones: countries (REDDIT_TARGETING_EXCLUSIONS_ENABLED) or region, city or DMA ids inside a country targeted as a whole (REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED). An empty list clears them.", func() {
		// No omitempty, for interests' reason.
		Meta("struct:tag:json", "excluded_geolocations")
		MaxLength(100)
		Example([]string{"FR"})
	})
	Example(map[string]any{
		"communities":  []string{"kubernetes", "golang"},
		"geolocations": []string{"US", "CA"},
	})
})

// MetaTargetingUpdate is update-campaign-targeting's meta_targeting (#981). A nil member is absent
// (left as Meta holds it); an empty list clears one.
var MetaTargetingUpdate = Type("meta-targeting-update", func() {
	Attribute("ad_set_id", String, "The ad set to change (#1163), one this service created for the campaign. Required on a campaign with several ad sets (409 without it); omit it on any other. It is not itself a change.", func() {
		Pattern(`^[1-9][0-9]*$`)
		MaxLength(32)
		Example("120210000000000888")
	})
	Attribute("age_min", Int, "Lowest age targeted, 18 to 65. 18 is Meta's default.", func() {
		Minimum(18)
		Maximum(65)
		Example(25)
	})
	Attribute("age_max", Int, "Highest age targeted, 18 to 65. 65 is Meta's default and means 65 and over.", func() {
		Minimum(18)
		Maximum(65)
		Example(54)
	})
	Attribute("genders", ArrayOf(String, func() {
		Enum("male", "female")
	}), "Genders targeted: male, female. Both, or an empty list, is everyone.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "genders")
		MaxLength(2)
		Example([]string{"female"})
	})
	Attribute("custom_audiences", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Custom audience ids of the ad account to include, lookalikes too. Requires global_marketing_ops, an empty list included.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "custom_audiences")
		MaxLength(25)
		Example([]string{"120210000000001"})
	})
	Attribute("excluded_custom_audiences", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Custom audience ids of the ad account to exclude. Requires global_marketing_ops, an empty list included.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "excluded_custom_audiences")
		MaxLength(25)
		Example([]string{"120210000000002"})
	})
	Attribute("advantage_audience", Boolean, "Advantage+ audience: true lets Meta reach beyond the audience below; false keeps to it. While true, age_min is at most 25 and age_max 65. Turning it on for an ad set that targets custom audiences needs custom_audiences in the same request.", func() {
		Example(false)
	})
	Attribute("locales", ArrayOf(Int, func() {
		Minimum(1)
	}), "Meta language keys. An empty list is every language.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "locales")
		MaxLength(50)
		Example([]int{6, 24})
	})
	Attribute("interests", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Meta interest ids. A person matching any listed interest, behavior or work position qualifies.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "interests")
		MaxLength(25)
		Example([]string{"6003107902433"})
	})
	Attribute("behaviors", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Meta behavior ids.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "behaviors")
		MaxLength(25)
		Example([]string{"6002714895372"})
	})
	Attribute("work_positions", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Meta work position ids.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "work_positions")
		MaxLength(25)
		Example([]string{"105763692790962"})
	})
	Attribute("countries", ArrayOf(String, func() {
		Pattern(`^[A-Za-z]{2}$`)
	}), "Countries targeted, ISO 3166-1 alpha-2. An empty list is accepted only while a region or city remains.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "countries")
		MaxLength(300)
		Example([]string{"US", "CA"})
	})
	Attribute("regions", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Meta region keys, none inside a targeted country.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "regions")
		MaxLength(25)
		Example([]string{"3847"})
	})
	Attribute("cities", ArrayOf(String, func() {
		Pattern(`^[1-9][0-9]*$`)
	}), "Meta city keys, none inside a targeted country or region.", func() {
		// No omitempty: an empty list is a clear and must be sent as [].
		Meta("struct:tag:json", "cities")
		MaxLength(25)
		Example([]string{"2418779"})
	})
	Example(map[string]any{
		"age_min":   25,
		"interests": []string{"6003107902433"},
		"countries": []string{"US", "CA"},
	})
})

// LinkedInTargetingRead is get-campaign-targeting's targeting (#851): update-campaign-targeting's
// targeting shape without its request bounds, because it describes what LinkedIn serves, which an
// edit in Campaign Manager may have put outside them (`editable` says so).
var LinkedInTargetingRead = Type("linkedin-targeting-read", func() {
	Attribute("include", ArrayOf(MapOf(String, ArrayOf(String))), "ANDed clauses other than the location clause, in LinkedIn's order, each an object of ORed facets: {<facet>: [urn, ...]}. Includes any interfaceLocales clause, so sending it back keeps the interface language.")
	Attribute("exclude", MapOf(String, ArrayOf(String)), "ORed exclusions: {<facet>: [urn, ...]}, without the staff employer exclusions listed in employer_exclusions. Absent when nothing else is excluded.")
	Required("include")
	Example(map[string]any{
		"include": []map[string][]string{
			{"skills": {"urn:li:skill:17"}, "groups": {"urn:li:group:3990648"}},
			{"jobFunctions": {"urn:li:function:8"}},
		},
		"exclude": map[string][]string{"seniorities": {"urn:li:seniority:1"}},
	})
})

// RedditTargetingRead is get-campaign-targeting's reddit_targeting (#912): the four members
// update-campaign-targeting's reddit_targeting writes, as Reddit holds them on the ad groups the
// create recorded, in the form that member accepts, with what the editor needs to warn and to
// disable a member the update would refuse.
var RedditTargetingRead = Type("reddit-targeting-read", func() {
	Attribute("communities", ArrayOf(String), "Subreddits the subreddit ad group (or the single ad group) targets, as names without r/, in Reddit's order and spelling (case-insensitive duplicates dropped). Empty when there is no such ad group or it targets none.", func() {
		Example([]string{"kubernetes", "golang"})
	})
	Attribute("interests", ArrayOf(String), "Reddit interest ids the subreddit ad group (or the single ad group) targets, in Reddit's order. Empty when there is no such ad group or it targets none.", func() {
		Example([]string{"technology_v3"})
	})
	Attribute("geolocations", ArrayOf(String), "Locations the ad groups target, upper-cased: ISO 3166-1 alpha-2 countries and Reddit region, city or DMA ids. The union over every recorded ad group, in first-seen order; geolocations_differ says whether they disagree.", func() {
		Example([]string{"US", "CA"})
	})
	Attribute("excluded_geolocations", ArrayOf(String), "Locations the ad groups exclude, upper-cased, as geolocations is built. Empty when none is excluded.", func() {
		Example([]string{"FR"})
	})
	Attribute("geolocations_differ", Boolean, "True when the recorded ad groups do not all target the same geolocations: geolocations is their union, and sending it back writes the union to every ad group.")
	Attribute("excluded_geolocations_differ", Boolean, "True when the recorded ad groups do not all exclude the same geolocations, as for geolocations_differ.")
	Attribute("communities_editable", Boolean, "Whether update-campaign-targeting would accept communities sent back unchanged (false when the campaign has no subreddit or single ad group, or that ad group targets no community).")
	Attribute("interests_editable", Boolean, "Whether update-campaign-targeting would accept interests sent back unchanged (false when the campaign has no subreddit or single ad group).")
	Attribute("geolocations_editable", Boolean, "Whether update-campaign-targeting would accept geolocations sent back unchanged.")
	Attribute("excluded_geolocations_editable", Boolean, "Whether update-campaign-targeting would accept excluded_geolocations sent back unchanged.")
	Attribute("not_editable_reasons", MapOf(String, String), "For each member whose *_editable is false, keyed by its name (communities, interests, geolocations, excluded_geolocations), why. Absent when every member is editable.", func() {
		Example(map[string]string{"communities": "this campaign has only a keyword ad group (its subreddit ad group was not created), so communities and interests have no ad group to go to; change them in Reddit Ads Manager"})
	})
	Required("communities", "interests", "geolocations", "excluded_geolocations", "geolocations_differ", "excluded_geolocations_differ",
		"communities_editable", "interests_editable", "geolocations_editable", "excluded_geolocations_editable")
})

// MetaTargetingRef is one id a Meta targeting names, with Meta's name for it (#1248).
var MetaTargetingRef = Type("meta-targeting-ref", func() {
	Attribute("id", String, "The id (for a region or city, the key) update-campaign-targeting takes.", func() { Example("6003107902433") })
	Attribute("name", String, "Meta's name for it. Absent when Meta reports none.", func() { Example("Kubernetes") })
	Required("id")
})

// MetaAdSetTargetingRead is one ad set of get-campaign-targeting's meta_targeting (#1248): the members
// update-campaign-targeting's meta_targeting writes, as Meta holds them. No request bounds, because an
// edit in Ads Manager may have put a list outside them.
var MetaAdSetTargetingRead = Type("meta-ad-set-targeting-read", func() {
	Attribute("ad_set_id", String, "The ad set: send it as meta_targeting.ad_set_id when the campaign has several.", func() { Example("120210000000000888") })
	Attribute("name", String, "The name the create gave one of several ad sets. Absent for a campaign's only one.", func() { Example("Europe") })
	Attribute("age_min", Int, "Lowest age targeted; 18 when Meta reports none.", func() { Example(25) })
	Attribute("age_max", Int, "Highest age targeted; 65, meaning 65 and over, when Meta reports none.", func() { Example(65) })
	Attribute("genders", ArrayOf(String), "Genders targeted: male or female. Empty is everyone.", func() { Example([]string{"female"}) })
	Attribute("custom_audiences", ArrayOf(MetaTargetingRef), "Custom audiences included.")
	Attribute("excluded_custom_audiences", ArrayOf(MetaTargetingRef), "Custom audiences excluded.")
	Attribute("advantage_audience", Boolean, "Whether Advantage+ audience is on. Absent when the ad set does not say.")
	Attribute("locales", ArrayOf(Int), "Meta language keys. Empty is every language.", func() { Example([]int{6}) })
	Attribute("interests", ArrayOf(MetaTargetingRef), "Interests. When not_editable_reasons says the detailed targeting is narrowed, the interests of every group together.")
	Attribute("behaviors", ArrayOf(MetaTargetingRef), "Behaviors, as for interests.")
	Attribute("work_positions", ArrayOf(MetaTargetingRef), "Work positions, as for interests.")
	Attribute("countries", ArrayOf(String), "Countries targeted, ISO 3166-1 alpha-2.", func() { Example([]string{"US", "CA"}) })
	Attribute("regions", ArrayOf(MetaTargetingRef), "Regions targeted.")
	Attribute("cities", ArrayOf(MetaTargetingRef), "Cities targeted. A radius around one is not reported.")
	Attribute("not_editable_reasons", MapOf(String, String), "Why, for each member that cannot be changed, keyed by its name: update-campaign-targeting would refuse any change to it, or Meta reports it in an unknown shape, when it is also left empty above. Absent when there is none.", func() {
		Example(map[string]string{"interests": "this ad set's detailed targeting is narrowed; change it in Meta Ads Manager"})
	})
	Attribute("clear_only_reasons", MapOf(String, String), "Why, for each member update-campaign-targeting would only let be cleared, keyed by its name: send [] for a list, 18 for age_min, 65 for age_max or false for advantage_audience, and no other value. A member is never in both maps. Absent when there is none.", func() {
		Example(map[string]string{"cities": "meta_targeting.cities is disabled on this deployment (META_REGION_TARGETING_ENABLED is not \"true\")"})
	})
	Required("ad_set_id", "age_min", "age_max", "genders", "custom_audiences", "excluded_custom_audiences", "locales", "interests", "behaviors",
		"work_positions", "countries", "regions", "cities")
})

// MetaTargetingRead is get-campaign-targeting's meta_targeting (#1248).
var MetaTargetingRead = Type("meta-targeting-read", func() {
	Attribute("ad_sets", ArrayOf(MetaAdSetTargetingRead), "The ad sets this service created for the campaign, in create order: one, or up to 5.")
	Required("ad_sets")
})

// LinkedInCampaignTargeting is get-campaign-targeting's result (#851). The type keeps its name;
// a Reddit row (#912) fills reddit_targeting, and a Meta row (#1248) meta_targeting, instead of the
// LinkedIn members, which is why those
// are optional (every LinkedIn readback still carries them).
var LinkedInCampaignTargeting = Type("linkedin-campaign-targeting", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The platform's campaign id: the LinkedIn campaign id LinkedIn echoed, or the Reddit or Meta campaign id the row records.", func() { Example("777") })
	Attribute("version", Int64, "The campaign row's version: send it as If-Match on update-campaign-targeting.", func() { Example(3) })
	Attribute("etag", String, "ETag header value (mirrors version)")
	Attribute("geo_targets", ArrayOf(String), "The location clause's urn:li:geo:<id> URNs, in LinkedIn's order: update-campaign-targeting's geo_targets.", func() {
		Example([]string{"urn:li:geo:103644278"})
	})
	Attribute("location_facet", String, "The facet LinkedIn matches the locations by: locations (recent or permanent location) or profileLocations (permanent location only).", func() {
		Enum("locations", "profileLocations")
		Example("locations")
	})
	Attribute("targeting", LinkedInTargetingRead, "The rest of the targeting: update-campaign-targeting's targeting.")
	Attribute("interface_locales", ArrayOf(String), "The interface languages the targeting names (interfaceLocales values in include), e.g. urn:li:locale:en_US. Absent when no clause names one; an update then adds urn:li:locale:en_US.", func() {
		Example([]string{"urn:li:locale:en_US"})
	})
	Attribute("campaign_locale", String, "The campaign's locale as <language>_<COUNTRY> (every create sends en_US). Absent when LinkedIn does not report it.", func() { Example("en_US") })
	Attribute("employer_exclusions", ArrayOf(String), "The staff employer exclusions the create recorded. Every update merges them into exclude.employers, so they are reported here and left out of targeting.exclude. Absent when the row records none (an update then answers 409).", func() {
		Example([]string{"urn:li:organization:208777"})
	})
	Attribute("editable", Boolean, "Whether update-campaign-targeting would accept geo_targets and targeting sent back unchanged with the returned version: the deployment gate, the row and campaign state, and the targeting rules all allow it. On a Reddit or Meta row: whether at least one member can be changed.")
	Attribute("not_editable_reason", String, "Why it would not, when editable is false.")
	Attribute("reddit_targeting", RedditTargetingRead, "REDDIT ONLY (#912): the Reddit campaign's audience members in update-campaign-targeting's reddit_targeting shape. Present on a Reddit row, which carries none of geo_targets, location_facet, targeting, interface_locales, campaign_locale or employer_exclusions; absent on a LinkedIn row, which always carries geo_targets, location_facet and targeting.")
	Attribute("meta_targeting", MetaTargetingRead, "META ONLY (#1248): the audience of each ad set this service created for the campaign, in update-campaign-targeting's meta_targeting members. Present on a Meta row, which carries none of the LinkedIn or Reddit members.")
	Required("campaign_id", "platform_campaign_id", "version", "editable")
})
