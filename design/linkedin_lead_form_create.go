// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// The LinkedIn Lead Gen Form create (#1067, brief item LC12). Goa checks only shape here (enums
// and list sizes); the text limits are applied after trimming by linkedin.NormalizeLeadFormDraft,
// which the service, the dispatcher and the client all run.

// linkedInLeadFormPredefinedFields mirrors linkedin.LeadFormPredefinedFields and
// linkedInLeadFormThankYouCTAs linkedin.LeadFormThankYouCallToActions; a service test pins both.
var (
	linkedInLeadFormPredefinedFields = []any{
		"FIRST_NAME", "LAST_NAME", "PHONE_NUMBER", "EMAIL", "CITY", "STATE", "COUNTRY", "ZIP_CODE",
		"JOB_TITLE", "JOB_FUNCTION", "SENIORITY", "COMPANY_NAME", "COMPANY_SIZE", "INDUSTRY", "DEGREE",
		"FIELD_OF_STUDY", "SCHOOL", "START_DATE", "GRADUATION_DATE", "GENDER", "WORK_EMAIL",
		"LINKEDIN_PROFILE_LINK", "WORK_PHONE_NUMBER",
	}
	linkedInLeadFormThankYouCTAs = []any{"VISIT_COMPANY_WEBSITE", "LEARN_MORE", "VIEW_NOW", "TRY_NOW"}
)

// LinkedInAdsLeadFormQuestion is one question of the form to create.
var LinkedInAdsLeadFormQuestion = Type("linkedin-ads-lead-form-question", func() {
	Attribute("predefined_field", String, "A LinkedIn profile field LinkedIn can prefill. Give this or `type`, not both; each field at most once.", func() {
		Enum(linkedInLeadFormPredefinedFields...)
		Example("EMAIL")
	})
	Attribute("type", String, "A custom question: text or multiple_choice. At most 3 custom questions per form.", func() {
		Enum("text", "multiple_choice")
		Example("text")
	})
	Attribute("question", String, "The prompt shown to the member: 1-100 characters after trimming", func() { Example("Work email") })
	Attribute("options", ArrayOf(String), "multiple_choice only: 2-15 distinct options of 1-100 characters", func() {
		MaxLength(15)
		Example([]string{"Yes", "No"})
	})
	Attribute("max_response_length", Int, "Text questions only: the longest answer accepted, 1-300 (LinkedIn's default is 300)", func() {
		Minimum(1)
		Maximum(300)
		Example(300)
	})
	Attribute("response_required", Boolean, "Whether an answer is required. LinkedIn's default is true.", func() { Example(true) })
	Required("question")
})

// LinkedInAdsLeadFormConsent is one consent checkbox.
var LinkedInAdsLeadFormConsent = Type("linkedin-ads-lead-form-consent", func() {
	Attribute("text", String, "The checkbox text: 1-500 characters after trimming", func() { Example("Email me about KubeCon + CloudNativeCon") })
	Attribute("required", Boolean, "Whether the member must tick it to submit", func() {
		Default(false)
		Example(false)
	})
	Required("text")
})

// LinkedInAdsLeadFormHiddenField is one hidden tracking field.
var LinkedInAdsLeadFormHiddenField = Type("linkedin-ads-lead-form-hidden-field", func() {
	Attribute("name", String, "The field name: 1-250 characters after trimming, distinct ignoring case", func() { Example("utm_campaign") })
	Attribute("value", String, "The value: 1-2,000 characters (this service's cap), static or one of LinkedIn's {{...}} tracking parameters", func() {
		Example("{{CAMPAIGN_NAME}}")
	})
	Required("name", "value")
})

// LinkedInAdsLeadFormThankYou is the post-submission message and button.
var LinkedInAdsLeadFormThankYou = Type("linkedin-ads-lead-form-thank-you", func() {
	Attribute("message", String, "The thank-you message: 1-300 characters after trimming", func() { Example("Thanks! We'll be in touch.") })
	Attribute("landing_page_url", String, "Where the button goes: an https URL of up to 2,000 characters", func() {
		Example("https://events.linuxfoundation.org/kubecon-cloudnativecon-north-america/")
	})
	Attribute("call_to_action", String, "The button label; omitted, VISIT_COMPANY_WEBSITE", func() {
		Enum(linkedInLeadFormThankYouCTAs...)
		Example("VISIT_COMPANY_WEBSITE")
	})
	Required("message", "landing_page_url")
})

// LinkedInAdsLeadFormCreated is the form the create built.
var LinkedInAdsLeadFormCreated = Type("linkedin-ads-lead-form-created", func() {
	Attribute("account_id", String, "The LinkedIn ad account the form was created on: the account a LinkedIn create for this project uses", func() { Example("512345678") })
	Attribute("id", String, "The new form's numeric id, in exactly the form linkedInConfig.leadGenForm takes", func() { Example("6755260984438374400") })
	Attribute("urn", String, "urn:li:adForm:{id}; linkedInConfig.leadGenForm also accepts it", func() { Example("urn:li:adForm:6755260984438374400") })
	Attribute("name", String, "The form's name as sent", func() { Example("KubeCon NA CFP interest") })
	Attribute("state", String, "Always DRAFT: a form is published with the campaign that uses it", func() { Example("DRAFT") })
	Required("account_id", "id", "urn", "name", "state")
})

// linkedInAdsLeadFormCreateMethod declares create-linkedin-ads-lead-form in the connections
// service, beside the lead form picker.
func linkedInAdsLeadFormCreateMethod() {
	Method("create-linkedin-ads-lead-form", func() {
		Description("Build a LinkedIn Lead Gen Form, in DRAFT, on the ad account a LinkedIn create for this project uses " +
			"(#1067), with LinkedIn POST /rest/leadForms (rw_ads), so its id can go into linkedInConfig.leadGenForm without " +
			"Campaign Manager. A privacy policy link (https) is required. Every input is checked against LinkedIn's " +
			"documented limits before anything is sent (headline 1-60, description up to 160, privacy text up to 2,000, " +
			"up to 5 consents of up to 500, 1-12 questions with at most 3 custom, prompts up to 100, 2-15 options, up to 20 " +
			"hidden fields with names up to 250, thank-you message up to 300); anything outside is a 400 and nothing is " +
			"sent. Credentials and account_id resolve as for list-linkedin-ads-lead-forms. The form is made on an ad " +
			"account shared by every project without its own connection, so the route is gated on global_marketing_ops of " +
			"{project_id} at the gateway (marketing-ops-write-api), and the service checks the same role itself (403 " +
			"without it, 503 when it cannot be checked). Off (400, before the body is read) unless " +
			"LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED is \"true\". Not idempotent and never retried: an unclear result is a 503 " +
			"saying the form may have been created; check list-linkedin-ads-lead-forms before trying again. A definite " +
			"refusal by LinkedIn is a 400 naming only LinkedIn's status and error code; its 403 is a 400 naming the rw_ads " +
			"permission and the non-VIEWER ad account role the connection needs. Nothing is persisted in this service.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			linkedInLookupAccountAttr()
			Attribute("name", String, "The form's name in Campaign Manager: 1-256 characters after trimming (this service's cap)", func() {
				Example("KubeCon NA CFP interest")
			})
			Attribute("locale", String, "The form's language and country; omitted, en_US. A non-English form serves only campaigns in that language.", func() {
				Pattern(`^[a-z]{2}_[A-Z]{2}$`)
				Example("en_US")
			})
			Attribute("headline", String, "The offer headline: 1-60 characters after trimming", func() { Example("Hear when the KubeCon CFP opens") })
			Attribute("description", String, "The offer details: up to 160 characters", func() { Example("One email when the call for proposals opens.") })
			Attribute("privacy_policy_url", String, "The privacy policy link: an https URL of up to 2,000 characters", func() {
				Example("https://www.linuxfoundation.org/legal/privacy-policy")
			})
			Attribute("legal_disclaimer", String, "Custom privacy text: 1-2,000 characters", func() { Example("You can unsubscribe at any time.") })
			Attribute("consents", ArrayOf(LinkedInAdsLeadFormConsent), "Up to 5 consent checkboxes", func() { MaxLength(5) })
			Attribute("questions", ArrayOf(LinkedInAdsLeadFormQuestion), "1-12 questions, at most 3 of them custom", func() {
				MinLength(1)
				MaxLength(12)
			})
			Attribute("hidden_fields", ArrayOf(LinkedInAdsLeadFormHiddenField), "Up to 20 hidden tracking fields", func() { MaxLength(20) })
			Attribute("thank_you", LinkedInAdsLeadFormThankYou, "The message and button shown after submitting; omit for none")
			Required("project_id", "name", "headline", "privacy_policy_url", "questions")
		})
		Result(LinkedInAdsLeadFormCreated)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/linkedin-ads/lead-form-drafts")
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
