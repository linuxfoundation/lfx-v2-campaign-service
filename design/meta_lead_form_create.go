// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// The Meta Instant Form create (#1149). Goa checks only shape here (enums and list sizes); the text
// limits are applied after trimming by meta.NormalizeLeadFormSpec, which the service, the dispatcher
// and the client all run.

// metaLeadFormPredefinedFields mirrors meta.LeadFormPredefinedFields and metaLeadFormLocales
// meta.LeadFormLocales; a decoder test pins both.
var (
	metaLeadFormPredefinedFields = []any{
		"EMAIL", "FULL_NAME", "FIRST_NAME", "LAST_NAME", "PHONE", "WORK_EMAIL", "WORK_PHONE_NUMBER",
		"COMPANY_NAME", "JOB_TITLE", "CITY", "STATE", "COUNTRY", "ZIP", "POST_CODE",
	}
	metaLeadFormLocales = []any{
		"EN_US", "EN_GB", "DE_DE", "ES_ES", "ES_LA", "FR_FR", "IT_IT", "JA_JP", "KO_KR", "PT_BR", "PT_PT",
		"NL_NL", "PL_PL", "SV_SE", "ZH_CN", "ZH_HK", "ZH_TW", "AR_AR", "CS_CZ", "DA_DK", "EL_GR", "FI_FI",
		"HE_IL", "HI_IN", "HU_HU", "ID_ID", "NB_NO", "RO_RO", "RU_RU", "TH_TH", "TR_TR", "VI_VN",
	}
)

// MetaAdsLeadFormQuestion is one question of the form to create.
var MetaAdsLeadFormQuestion = Type("meta-ads-lead-form-question", func() {
	Attribute("predefined_field", String, "A profile field Meta words and can prefill. Give this or `type`, not both; each field at most once.", func() {
		Enum(metaLeadFormPredefinedFields...)
		Example("EMAIL")
	})
	Attribute("type", String, "A custom question: text or multiple_choice. At most 3 custom questions per form (this service's cap).", func() {
		Enum("text", "multiple_choice")
		Example("text")
	})
	Attribute("label", String, "The custom question: 1-100 characters after trimming (this service's cap). Required with `type`, refused with `predefined_field`.", func() {
		Example("What would you like to speak about?")
	})
	Attribute("options", ArrayOf(String), "multiple_choice only: 2-15 distinct options of 1-100 characters (this service's caps)", func() {
		MaxLength(15)
		Example([]string{"Yes", "No"})
	})
	// Without it the generated example sets every field at once, which the create refuses.
	Example(Val{"predefined_field": "EMAIL"})
})

// MetaAdsLeadFormIntro is the screen before the questions.
var MetaAdsLeadFormIntro = Type("meta-ads-lead-form-intro", func() {
	Attribute("title", String, "The headline: 1-60 characters after trimming (this service's cap)", func() { Example("Hear when the KubeCon CFP opens") })
	Attribute("style", String, "How the content is laid out; omitted, PARAGRAPH_STYLE", func() {
		Enum("PARAGRAPH_STYLE", "LIST_STYLE")
		Example("PARAGRAPH_STYLE")
	})
	Attribute("content", ArrayOf(String), "1-5 lines of 1-300 characters (this service's caps)", func() {
		MinLength(1)
		MaxLength(5)
		Example([]string{"One email when the call for proposals opens."})
	})
	Attribute("button_text", String, "The button to the questions: 1-30 characters (this service's cap)", func() { Example("Continue") })
	Required("title", "content")
})

// MetaAdsLeadFormConsent is one consent checkbox, always shown unticked.
var MetaAdsLeadFormConsent = Type("meta-ads-lead-form-consent", func() {
	Attribute("text", String, "The checkbox text: 1-500 characters after trimming (this service's cap). The box is always shown unticked.", func() {
		Example("Email me about KubeCon + CloudNativeCon")
	})
	Attribute("required", Boolean, "Whether the person must tick it to submit. Omitted, false (always sent, since Meta's own default is true).", func() {
		Default(false)
		Example(false)
	})
	Required("text")
})

// MetaAdsLeadFormDisclaimer is the custom disclaimer and its consent checkboxes.
var MetaAdsLeadFormDisclaimer = Type("meta-ads-lead-form-disclaimer", func() {
	Attribute("title", String, "The disclaimer's title: 1-60 characters after trimming (this service's cap)", func() { Example("Staying in touch") })
	Attribute("body", String, "The disclaimer's text: 1-2,000 characters after trimming (this service's cap)", func() { Example("You can unsubscribe at any time.") })
	Attribute("consents", ArrayOf(MetaAdsLeadFormConsent), "Up to 5 consent checkboxes (this service's cap)", func() { MaxLength(5) })
	Required("title", "body")
})

// MetaAdsLeadFormThankYou is the screen after submitting.
var MetaAdsLeadFormThankYou = Type("meta-ads-lead-form-thank-you", func() {
	Attribute("title", String, "The headline: 1-60 characters after trimming (this service's cap)", func() { Example("Thanks, you're on the list") })
	Attribute("message", String, "The text: 1-300 characters (this service's cap)", func() { Example("We'll be in touch.") })
	Attribute("button_type", String, "VIEW_WEBSITE (needs button_text and website_url) or NONE (takes neither)", func() {
		Enum("VIEW_WEBSITE", "NONE")
		Example("VIEW_WEBSITE")
	})
	Attribute("button_text", String, "The button label: 1-30 characters (this service's cap)", func() { Example("See the event") })
	Attribute("website_url", String, "Where the button goes: an https URL of up to 2,000 characters (this service's cap)", func() {
		Example("https://events.linuxfoundation.org/kubecon-cloudnativecon-north-america/")
	})
	Required("title", "button_type")
})

// MetaAdsLeadFormCreated is the form the create built.
var MetaAdsLeadFormCreated = Type("meta-ads-lead-form-created", func() {
	Attribute("page_id", String, "The Facebook Page the form was created on: the Page of the connection a Meta create for this project uses", func() { Example("102938475610293") })
	Attribute("id", String, "The new form's numeric id, in exactly the form metaConfig.leadFormId takes", func() { Example("1234567890123456") })
	Attribute("name", String, "The form's name as sent", func() { Example("KubeCon NA CFP interest") })
	Required("page_id", "id", "name")
})

// metaAdsLeadFormCreateMethod declares create-meta-ads-lead-form in the connections service.
func metaAdsLeadFormCreateMethod() {
	Method("create-meta-ads-lead-form", func() {
		Description("Build a Meta Instant Form on the Facebook Page of the connection a Meta create for this project uses " +
			"(#1149), with Meta POST /{page_id}/leadgen_forms, so its id can go into metaConfig.leadFormId without opening " +
			"Meta. The form is LIVE as soon as it is made: Meta has no draft or validate-only mode, and a form can be " +
			"archived in Meta but never edited or deleted. A privacy policy link (https) and at least one of EMAIL, " +
			"WORK_EMAIL, PHONE and WORK_PHONE_NUMBER are required; consent boxes are always shown unticked; the form is " +
			"always hidden from people the ad did not target. Every input is checked before anything is sent, and anything " +
			"outside the limits is a 400. Meta documents one length limit (link text, 70); every other limit is this " +
			"service's own. The Page comes from the connection and cannot be named. The connection's credential first reads " +
			"the Page's own access token, used for this one request and never kept; a connection whose user lacks the " +
			"ADVERTISE task, or a Page that has not accepted Meta's lead ads terms, is a 400 with nothing sent. The Page is " +
			"shared by every project without its own connection, so the route is gated on global_marketing_ops of " +
			"{project_id} at the gateway (marketing-ops-write-api), and the service checks the same role itself (403 without " +
			"it, 503 when it cannot be checked). Off (400, before the body is read) unless META_LEAD_FORM_CREATE_ENABLED is " +
			"\"true\". Not idempotent and never retried: an unclear result is a 503 saying the form may have been created; " +
			"check list-meta-lead-forms before trying again. A definite refusal by Meta is a 400 naming only Meta's status " +
			"and codes. Built from Meta's documentation and never run live. Nothing is persisted in this service.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("name", String, "The form's name in Meta: 1-256 characters after trimming (this service's cap)", func() {
				Example("KubeCon NA CFP interest")
			})
			Attribute("locale", String, "The form's language, one of Meta's form locales; omitted, EN_US", func() {
				Enum(metaLeadFormLocales...)
				Example("EN_US")
			})
			Attribute("privacy_policy_url", String, "The privacy policy link: an https URL of up to 2,000 characters (this service's cap)", func() {
				Example("https://www.linuxfoundation.org/legal/privacy-policy")
			})
			Attribute("privacy_policy_link_text", String, "The text of that link: 1-70 characters (Meta's limit)", func() { Example("Privacy policy") })
			Attribute("questions", ArrayOf(MetaAdsLeadFormQuestion), "1-12 questions, at most 3 of them custom (this service's caps), including at least one contact field", func() {
				MinLength(1)
				MaxLength(12)
				Example([]Val{
					{"predefined_field": "EMAIL"},
					{"type": "multiple_choice", "label": "Will you submit a talk?", "options": []string{"Yes", "No"}},
				})
			})
			Attribute("intro", MetaAdsLeadFormIntro, "The screen before the questions; omit for none")
			Attribute("disclaimer", MetaAdsLeadFormDisclaimer, "A custom disclaimer with consent checkboxes; omit for none")
			Attribute("thank_you", MetaAdsLeadFormThankYou, "The screen after submitting; omit to send none")
			Attribute("follow_up_url", String, "Meta's follow_up_action_url: an https URL of up to 2,000 characters (this service's cap)", func() {
				Example("https://events.linuxfoundation.org/kubecon-cloudnativecon-north-america/")
			})
			Attribute("optimized_for_quality", Boolean, "Meta's is_optimized_for_quality; omitted, false", func() {
				Default(false)
				Example(false)
			})
			Required("project_id", "name", "privacy_policy_url", "questions")
		})
		Result(MetaAdsLeadFormCreated)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/meta-ads/lead-form-creations")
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
