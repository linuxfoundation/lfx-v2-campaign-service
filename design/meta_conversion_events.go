// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Sending website conversions to Meta (#1211). Goa checks shapes here; the rules between fields, the age of an
// event and the page address are meta.NormalizeConversionEvents's.

const metaConversionHashPattern = `^[0-9a-f]{64}$`

// hashedAttribute declares one optional SHA-256 hash.
func hashedAttribute(name, what, rule string) {
	Attribute(name, String, "SHA-256 hash of the "+what+", as 64 lower-case hex characters. Before hashing: "+rule, func() {
		Pattern(metaConversionHashPattern)
		Example("f1904cf1a9d73a55fa5de0ac823c4403ded71afd4c3248d00bdcd0866552bb79")
	})
}

// hashedListAttribute declares an optional list of SHA-256 hashes.
func hashedListAttribute(name, what, rule string) {
	Attribute(name, ArrayOf(String, func() {
		Pattern(metaConversionHashPattern)
		Example("f1904cf1a9d73a55fa5de0ac823c4403ded71afd4c3248d00bdcd0866552bb79")
	}), "SHA-256 hashes of the "+what+", up to 5 (this service's cap), each 64 lower-case hex characters. Before hashing: "+rule, func() {
		MaxLength(5)
	})
}

// MetaAdsConversionEvent is one website conversion to send.
var MetaAdsConversionEvent = Type("meta-ads-conversion-event", func() {
	Attribute("event_name", String, "Meta's standard event name, such as Purchase, Lead or CompleteRegistration, or a custom one. The same as the browser pixel's for the same action. An @ is a 400.", func() {
		MinLength(1)
		MaxLength(50)
		Example("CompleteRegistration")
	})
	Attribute("event_id", String, "The caller's own id for this action, up to 200 characters (this service's cap). Meta keeps one copy of an event_name and event_id, so give the browser pixel the same id and repeat it when sending again. Never an email address or another personal detail; an @ is a 400.", func() {
		MinLength(1)
		MaxLength(200)
		Example("registration-48213")
	})
	Attribute("event_time", String, "When it happened, RFC 3339: less than 7 days ago and not in the future", func() {
		Format(FormatDateTime)
		Example("2026-12-29T10:15:00Z")
	})
	Attribute("event_source_url", String, "The page it happened on: http or https, up to 2,000 characters (this service's cap), without a query, a fragment, a login or an @, which can hold personal details", func() {
		MinLength(1)
		MaxLength(2000)
		Example("https://events.linuxfoundation.org/kubecon/register/thanks")
	})
	Attribute("client_user_agent", String, "The visitor's browser user agent, which Meta requires for a website event. Up to 1,000 characters (this service's cap).", func() {
		MinLength(1)
		MaxLength(1000)
		Example("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)")
	})
	Attribute("client_ip_address", String, "The visitor's public IPv4 or IPv6 address, never this caller's own. Not hashed, as Meta requires.", func() {
		Format(FormatIP)
		Example("203.0.113.7")
	})
	Attribute("fbc", String, "The value of Meta's _fbc cookie (the ad click). Not hashed.", func() {
		Pattern(`^fb\.[0-9]+\.[0-9]+\.[A-Za-z0-9_.-]+$`)
		MaxLength(500)
		Example("fb.1.1554763741205.AbCdEfGhIjKlMnOp")
	})
	Attribute("fbp", String, "The value of Meta's _fbp cookie (the browser). Not hashed.", func() {
		Pattern(`^fb\.[0-9]+\.[0-9]+\.[A-Za-z0-9_.-]+$`)
		MaxLength(500)
		Example("fb.1.1558571054389.1098115397")
	})
	hashedListAttribute("hashed_emails", "person's email addresses", "trim and lower-case.")
	hashedListAttribute("hashed_phones", "person's phone numbers", "digits only, with the country code and no leading zeros.")
	hashedListAttribute("hashed_external_ids", "caller's own ids for the person", "nothing, but always the same way.")
	hashedAttribute("hashed_first_name", "person's first name", "lower-case, no punctuation.")
	hashedAttribute("hashed_last_name", "person's last name", "lower-case, no punctuation.")
	hashedAttribute("hashed_city", "city", "lower-case, no punctuation or spaces.")
	hashedAttribute("hashed_state", "state", "the two-letter code in lower case in the US; elsewhere lower-case, no punctuation or spaces.")
	hashedAttribute("hashed_zip", "postal code", "lower-case, no spaces or dash; the first five digits in the US.")
	hashedAttribute("hashed_country", "country", "the two-letter ISO 3166-1 code in lower case.")
	Attribute("value", Float64, "What the action was worth, 0 or more, in currency. Needs currency. Required for a Purchase.", func() {
		Minimum(0)
		Example(599.0)
	})
	Attribute("currency", String, "The three-letter ISO 4217 code of value, in capitals. Needs value.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("limited_data_use", Boolean, "Ask Meta to apply Limited Data Use, its setting for US state privacy laws. Needs client_ip_address, from which Meta takes the state.", func() { Example(false) })
	Required("event_name", "event_id", "event_time", "event_source_url", "client_user_agent")
})

// MetaAdsConversionEventsSent is the outcome of the send.
var MetaAdsConversionEventsSent = Type("meta-ads-conversion-events-sent", func() {
	Attribute("account_id", String, "The Meta ad account the pixel belongs to: the account a Meta create for this project uses", func() { Example("act_193556282970417") })
	Attribute("pixel_id", String, "The pixel the events went to", func() { Example("1234567890123456") })
	Attribute("events_sent", Int, "How many events were sent", func() { Example(1) })
	Attribute("events_received", Int, "How many Meta says it received. Fewer than events_sent means Meta left some out; it does not say which here.", func() { Example(1) })
	Required("account_id", "pixel_id", "events_sent", "events_received")
})

// metaAdsConversionEventsMethod declares send-meta-ads-conversion-events in the connections service.
func metaAdsConversionEventsMethod() {
	Method("send-meta-ads-conversion-events", func() {
		Description("Send website conversions to a Meta pixel from a server (#1211), with Meta's Conversions API " +
			"(POST /{pixel_id}/events), so conversions a browser pixel misses still count. The pixel must be one the ad " +
			"account of a Meta create for this project uses (see list-meta-pixels). People's contact details are taken only " +
			"as SHA-256 hashes the caller made; a plain value in one of those fields is a 400, and so is an @ in an event name, an event id or a page address. The browser user agent, IP address and Meta's two " +
			"cookie values are sent as they are, as Meta requires. Each event needs client_ip_address, fbc, fbp or a hashed " +
			"email, phone or external id. Nothing from an event is stored or logged; only the project, the pixel and the " +
			"counts are logged. Who asked is recorded before Meta is called, a 503 when it cannot be. `consent_confirmed` must be true: the caller states that every person agreed to this use, or " +
			"that the law does not require it. global_marketing_ops only: the shared LF ad account holds every foundation's " +
			"pixels. Behind META_CONVERSION_EVENTS_ENABLED, a 400 unless exactly \"true\". Sent once, never retried here. " +
			"After a 503 or a refusal by Meta (a 400 naming only Meta's status and codes) some events may have been taken: " +
			"send the same events again with the same event_id values within 48 hours, and Meta counts each once. An unknown, " +
			"repeated or null field is a 400. Built from Meta's documentation and never run live.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("pixel_id", String, "The pixel to send to (see list-meta-pixels)", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(20)
				Example("1234567890123456")
			})
			Attribute("consent_confirmed", Boolean, "Must be true: every person in events agreed to their data being sent to Meta for advertising, or the law does not require it", func() { Example(true) })
			Attribute("test_event_code", String, "Show the events in the pixel's Test events page in Meta Events Manager, with the code from that page. Not a dry run: Meta still uses these events for targeting and measurement. Leave out for real conversions.", func() {
				Pattern(`^[A-Za-z0-9_-]+$`)
				MaxLength(50)
				Example("TEST12345")
			})
			Attribute("events", ArrayOf(MetaAdsConversionEvent), "1-200 events (this service's cap)", func() {
				MinLength(1)
				MaxLength(200)
			})
			Required("project_id", "pixel_id", "consent_confirmed", "events")
			Example(Val{"project_id": "cncf", "pixel_id": "1234567890123456", "consent_confirmed": true, "events": []Val{{
				"event_name": "CompleteRegistration", "event_id": "registration-48213", "event_time": "2026-12-29T10:15:00Z",
				"event_source_url":  "https://events.linuxfoundation.org/kubecon/register/thanks",
				"client_user_agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)", "fbp": "fb.1.1558571054389.1098115397",
				"value": 599.0, "currency": "USD",
			}}})
		})
		Result(MetaAdsConversionEventsSent)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/meta-ads/conversion-events")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("Forbidden", StatusForbidden)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
