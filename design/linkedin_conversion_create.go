// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// The LinkedIn conversion rule create (#1073, brief item LC13). Goa checks the enums and the list
// sizes (an absent url_match_rules is allowed, so its outer minimum is the service's); the rest (the windows, the value against value_type and the account's currency, the
// match values) is checked by linkedin.NormalizeConversionRuleDraft, which the service, the
// dispatcher and the client all run. The enums mirror the platform's lists; a service test pins
// them.

// LinkedInAdsConversionValue is a conversion rule's monetary value.
var LinkedInAdsConversionValue = Type("linkedin-ads-conversion-value", func() {
	Attribute("amount", String, "A positive decimal, such as 25.00", func() { Example("25.00") })
	Attribute("currency_code", String, "ISO 4217; must be the ad account's own currency", func() { Example("USD") })
	Required("amount", "currency_code")
})

// LinkedInAdsConversionURLRule is one URL match rule.
var LinkedInAdsConversionURLRule = Type("linkedin-ads-conversion-url-rule", func() {
	Attribute("match_type", String, "How the page URL is matched", func() {
		Enum("EXACT", "STARTS_WITH", "CONTAINS")
		Example("STARTS_WITH")
	})
	Attribute("match_value", String, "The URL without its protocol: 1-500 characters (this service's cap)", func() {
		Example("events.linuxfoundation.org/kubecon-cloudnativecon-north-america/register")
	})
	Required("match_type", "match_value")
})

// LinkedInAdsConversionRuleCreated is the rule the create made.
var LinkedInAdsConversionRuleCreated = Type("linkedin-ads-conversion-rule-created", func() {
	Attribute("account_id", String, "The LinkedIn ad account the rule was created on: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("id", String, "The new rule's numeric id, in exactly the form linkedInConfig.conversions takes", func() { Example("104012") })
	Attribute("urn", String, "urn:lla:llaPartnerConversion:{id}", func() { Example("urn:lla:llaPartnerConversion:104012") })
	Attribute("name", String, "The rule's name as sent", func() { Example("KubeCon NA registration page") })
	Attribute("type", String, "The conversion type as sent", func() { Example("KEY_PAGE_VIEW") })
	Attribute("enabled", Boolean, "Whether the rule was created enabled", func() { Example(true) })
	Required("account_id", "id", "urn", "name", "type", "enabled")
})

// linkedInAdsConversionCreateMethod declares create-linkedin-ads-conversion-rule in the
// connections service, beside the conversion picker.
func linkedInAdsConversionCreateMethod() {
	Method("create-linkedin-ads-conversion-rule", func() {
		Description("Create a LinkedIn conversion rule on the ad account a LinkedIn create for this project uses (#1073), " +
			"with LinkedIn POST /rest/conversions, so its id can go into linkedInConfig.conversions without Campaign " +
			"Manager. Checked before anything is sent: the type, the attribution type, both windows (1, 7 or 30 days), " +
			"value_type (a value is required with FIXED, refused with NO_VALUE, optional with DYNAMIC; its currency must " +
			"be the ad account's, read first) and the URL rules (no protocol); anything else is a 400 and nothing is " +
			"created. Credentials and account_id resolve as for list-linkedin-ads-conversions. The rule is made on an ad " +
			"account shared by every project without its own connection, so the route is gated on global_marketing_ops of " +
			"{project_id} at the gateway (marketing-ops-write-api), and the service checks the same role itself (403 " +
			"without it, 503 when it cannot be checked). Off (400, before the body is read) unless " +
			"LINKEDIN_ADS_CONVERSION_CREATE_ENABLED is \"true\". Not idempotent and never retried: an unclear result is a " +
			"503 saying the rule may have been created; check list-linkedin-ads-conversions before trying again. A definite " +
			"refusal by LinkedIn is a 400 naming only LinkedIn's status and error code. Nothing is persisted in this service.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Attribute("name", String, "The rule's name in Campaign Manager: 1-256 characters after trimming (this service's cap)", func() {
				Example("KubeCon NA registration page")
			})
			Attribute("type", String, "The conversion type", func() {
				Enum("ADD_TO_CART", "DOWNLOAD", "INSTALL", "KEY_PAGE_VIEW", "LEAD", "PURCHASE", "SIGN_UP", "OTHER")
				Example("KEY_PAGE_VIEW")
			})
			Attribute("attribution_type", String, "Omitted, LAST_TOUCH_BY_CAMPAIGN (LinkedIn's default)", func() {
				Enum("LAST_TOUCH_BY_CAMPAIGN", "LAST_TOUCH_BY_CONVERSION")
				Example("LAST_TOUCH_BY_CAMPAIGN")
			})
			Attribute("post_click_window_days", Int, "1, 7 or 30; omitted, 30 (LinkedIn's default)", func() {
				Enum(1, 7, 30)
				Example(30)
			})
			Attribute("view_through_window_days", Int, "1, 7 or 30; omitted, 7 (LinkedIn's default)", func() {
				Enum(1, 7, 30)
				Example(7)
			})
			Attribute("value_type", String, "NO_VALUE, FIXED (value required) or DYNAMIC (value optional, the fallback when an event carries none)", func() {
				Enum("NO_VALUE", "FIXED", "DYNAMIC")
				Example("NO_VALUE")
			})
			Attribute("value", LinkedInAdsConversionValue, "The value counted per conversion; see value_type")
			Attribute("url_match_rules", ArrayOf(ArrayOf(LinkedInAdsConversionURLRule), func() {
				MinLength(1)
				MaxLength(10)
			}),
				"Page URL rules: any group matches (OR), all rules in a group must match (AND). 1-10 groups of 1-10 rules; omit for an event-specific rule. An empty list sent over HTTP is refused by the service (Goa would apply a minimum to an absent list too); the generated Go client omits an empty list, which then reads as absent", func() {
					MaxLength(10)
				})
			Attribute("enabled", Boolean, "Omitted, true (LinkedIn's default)", func() { Example(true) })
			Required("project_id", "name", "type", "value_type")
			// A complete example the checks accept: the attribute examples alone would pair
			// NO_VALUE with a value.
			Example("A key page view rule with no value", func() {
				Value(map[string]any{
					"project_id":               "cncf",
					"name":                     "KubeCon NA registration page",
					"type":                     "KEY_PAGE_VIEW",
					"attribution_type":         "LAST_TOUCH_BY_CAMPAIGN",
					"post_click_window_days":   30,
					"view_through_window_days": 7,
					"value_type":               "NO_VALUE",
					"url_match_rules": []any{[]any{map[string]any{
						"match_type": "STARTS_WITH", "match_value": "events.linuxfoundation.org/kubecon-cloudnativecon-north-america/register",
					}}},
					"enabled": true,
				})
			})
		})
		Result(LinkedInAdsConversionRuleCreated)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/linkedin-ads/conversion-rules")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Response(StatusCreated)
			Response("Forbidden", StatusForbidden)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
