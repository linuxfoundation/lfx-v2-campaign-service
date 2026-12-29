// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// The Meta custom audience create (#1207). Goa checks shape and ranges here; which fields go with which
// kind, and the limits after trimming, are meta.NormalizeCustomAudienceSpec's.

// metaAudienceKinds and metaAudienceEvents mirror meta.AudienceKinds and meta.AudienceEvents; a decoder
// test pins both.
var (
	metaAudienceKinds  = []any{"website", "page", "instagram", "lead_form", "lookalike"}
	metaAudienceEvents = []any{
		"page_engaged", "page_visited", "page_post_interaction", "page_cta_clicked", "page_messaged", "page_or_post_save",
		"ig_business_profile_all", "ig_business_profile_visit", "ig_business_profile_engaged", "ig_user_messaged_business", "ig_business_profile_ad_saved",
		"lead_generation_opened", "lead_generation_dropoff", "lead_generation_submitted",
	}
)

// MetaAdsCustomAudienceCreated is the audience the create made.
var MetaAdsCustomAudienceCreated = Type("meta-ads-custom-audience-created", func() {
	Attribute("account_id", String, "The Meta ad account the audience is in: the account a Meta create for this project uses", func() { Example("act_193556282970417") })
	Attribute("id", String, "The new audience's id, exactly what metaConfig.targeting.customAudiences and excludedCustomAudiences take", func() { Example("23851234567890123") })
	Attribute("name", String, "The audience's name as sent, trimmed", func() { Example("KubeCon site visitors, 90 days") })
	Required("account_id", "id", "name")
})

// metaAdsCustomAudienceCreateMethod declares create-meta-ads-custom-audience in the connections service.
func metaAdsCustomAudienceCreateMethod() {
	Method("create-meta-ads-custom-audience", func() {
		Description("Make a Meta custom audience in the ad account a Meta create for this project uses (#1207), with Meta " +
			"POST /act_{id}/customaudiences, so its id can go into metaConfig.targeting.customAudiences without opening Meta. " +
			"`kind` decides the other fields, and one that does not apply is a 400. " +
			"website: `pixel_id`, `url_contains` and `retention_days` (1-180). " +
			"page: `event` (page_*) and `retention_days` (1-730), for the connection's Facebook Page. " +
			"instagram: `instagram_user_id`, `event` (ig_*) and `retention_days` (1-730). " +
			"lead_form: `lead_form_id` of a form on the connection's Page, active or not, `event` (lead_generation_*) and `retention_days` (1-90). " +
			"lookalike: `origin_audience_id` of an audience in the same ad account, `countries` and `ratio_percent`, with an optional " +
			"`starting_ratio_percent`. People who already matched are included. Meta fills the audience after the create, a " +
			"lookalike within hours, and needs at least 100 people in a lookalike's origin. No personal data is sent. " +
			"global_marketing_ops only: the shared LF ad account holds every foundation's pixels and audiences. Behind " +
			"META_AUDIENCE_CREATE_ENABLED, a 400 unless exactly \"true\". Not idempotent and never retried: an unclear result is a " +
			"503 saying the audience may have been created; check list-meta-custom-audiences before trying again. A definite " +
			"refusal by Meta is a 400 naming only Meta's status and codes; one cause is an ad account that has not accepted Meta's " +
			"Custom Audience terms. Built from Meta's documentation and never run live. Nothing is persisted in this service.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("name", String, "The audience's name in Meta: 1-200 characters after trimming (this service's cap)", func() {
				MinLength(1)
				Example("KubeCon site visitors, 90 days")
			})
			Attribute("description", String, "A note shown in Meta: up to 500 characters (this service's cap)", func() { Example("Made in LFX for KubeCon NA") })
			Attribute("kind", String, "Who the audience holds", func() {
				Enum(metaAudienceKinds...)
				Example("website")
			})
			Attribute("retention_days", Int, "How many days someone stays in the audience after they last matched. Required for every kind but lookalike.", func() {
				Minimum(1)
				Maximum(730)
				Example(90)
			})
			Attribute("pixel_id", String, "website: the Meta pixel on the site (see list-meta-pixels)", func() { Example("1234567890123456") })
			Attribute("url_contains", ArrayOf(String), "website: people who opened a page whose address contains any of these texts, ignoring case. 1-10 texts of 1-500 characters (this service's caps). For the whole site, give its domain.", func() {
				// No MinLength: Goa would apply it to an absent list too. The service refuses an empty one.
				MaxLength(10)
				Example([]string{"events.linuxfoundation.org/kubecon"})
			})
			Attribute("event", String, "page, instagram and lead_form: what the person did, as Meta names it. page_engaged and ig_business_profile_all are any interaction; lead_generation_dropoff opened the form without submitting it.", func() {
				Enum(metaAudienceEvents...)
				Example("page_engaged")
			})
			Attribute("instagram_user_id", String, "instagram: the Instagram business account (see list-meta-instagram-accounts)", func() { Example("17841400000000000") })
			Attribute("lead_form_id", String, "lead_form: the Instant Form (see list-meta-lead-forms)", func() { Example("1234567890123456") })
			Attribute("origin_audience_id", String, "lookalike: the custom audience to resemble (see list-meta-custom-audiences)", func() { Example("23851234567890123") })
			Attribute("countries", ArrayOf(String), "lookalike: 1-25 ISO 3166-1 alpha-2 country codes to find people in (the number is this service's cap). GB, not UK; a country this service never targets with Meta ads, such as CU or RU, is a 400.", func() {
				MaxLength(25)
				Example([]string{"US", "CA"})
			})
			Attribute("ratio_percent", Int, "lookalike: how much of those countries' population to take, closest first", func() {
				Minimum(1)
				Maximum(20)
				Example(1)
			})
			Attribute("starting_ratio_percent", Int, "lookalike: leave out the closest part up to this percentage, which must be below ratio_percent. Omit to start from the closest.", func() {
				Minimum(1)
				Maximum(19)
				Example(1)
			})
			Required("project_id", "name", "kind")
			// Without it the generated example sets every field at once, which the create refuses.
			Example(Val{"name": "KubeCon site visitors, 90 days", "kind": "website", "pixel_id": "1234567890123456",
				"url_contains": []string{"events.linuxfoundation.org/kubecon"}, "retention_days": 90, "project_id": "cncf"})
		})
		Result(MetaAdsCustomAudienceCreated)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/meta-ads/custom-audience-creations")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusCreated)
			Response("Forbidden", StatusForbidden)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
