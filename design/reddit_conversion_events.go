// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Sending website conversions to Reddit (#1213). Goa checks shapes here; the rules between fields, the age of an
// event and the page address are reddit.NormalizeConversionEvents's.

// redditConversionTrackingTypes mirrors reddit.ConversionTrackingTypes; an apivalidation test pins the agreement.
var redditConversionTrackingTypes = append(append([]any{}, redditRetargetingConversionEvents...), "CUSTOM")

// redditConversionEventExample is an event the rules between fields accept; Goa's generated one breaks several.
var redditConversionEventExample = Val{
	"tracking_type": "SIGN_UP", "event_id": "registration-48213", "event_time": "2026-12-29T10:15:00Z",
	"event_source_url": "https://events.linuxfoundation.org/kubecon/register/thanks",
	"click_id":         "3184742045291813272", "value": 599.0, "currency": "USD", "item_count": 1,
}

// RedditAdsConversionEvent is one website conversion to send.
var RedditAdsConversionEvent = Type("reddit-ads-conversion-event", func() {
	Attribute("tracking_type", String, "Reddit's event type. The same as the browser pixel's for the same action.", func() {
		Enum(redditConversionTrackingTypes...)
		Example("SIGN_UP")
	})
	Attribute("custom_event_name", String, "The event's own name, up to 64 characters. Required for CUSTOM and refused otherwise. An @ is a 400.", func() {
		MinLength(1)
		MaxLength(64)
		Example("CfpSubmitted")
	})
	Attribute("event_id", String, "The caller's own id for this action, up to 200 characters (this service's cap), unique in the request. Sent as Reddit's conversion_id, which Reddit counts once, so give the browser pixel the same id and repeat it when sending again. Never an email address or another personal detail; an @ is a 400.", func() {
		MinLength(1)
		MaxLength(200)
		Example("registration-48213")
	})
	Attribute("event_time", String, "When it happened, RFC 3339: less than 7 days ago (this service's cap) and not in the future", func() {
		Format(FormatDateTime)
		Example("2026-12-29T10:15:00Z")
	})
	Attribute("event_source_url", String, "The page it happened on: http or https, up to 2,000 characters (this service's cap), without a query, a fragment, a login or an @, which can hold personal details. Put the click id in click_id.", func() {
		MinLength(1)
		MaxLength(2000)
		Example("https://events.linuxfoundation.org/kubecon/register/thanks")
	})
	Attribute("click_id", String, "The rdt_cid Reddit put on the landing page address (the ad click). Not hashed.", func() {
		Pattern(`^[A-Za-z0-9_.-]+$`)
		MaxLength(500)
		Example("3184742045291813272")
	})
	Attribute("rdt_uuid", String, "The value of the pixel's _rdt_uuid cookie (the browser). Not hashed.", func() {
		Pattern(`^([0-9]{1,20}\.)?[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
		Example("1684189007728.7c73f2ae-a433-4d7b-9838-f467da98f48e")
	})
	Attribute("client_ip_address", String, "The visitor's public IPv4 or IPv6 address, never this caller's own. Not hashed.", func() {
		Format(FormatIP)
		Example("203.0.113.7")
	})
	Attribute("client_user_agent", String, "The visitor's browser user agent, up to 1,000 characters (this service's cap)", func() {
		MinLength(1)
		MaxLength(1000)
		Example("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)")
	})
	hashedAttribute("hashed_email", "person's email address", "trim and lower-case.")
	hashedAttribute("hashed_phone", "person's phone number", "E.164, such as +15554441234.")
	hashedAttribute("hashed_external_id", "caller's own id for the person", "nothing, but always the same way.")
	Attribute("value", Float64, "What the action was worth, 0 or more, in currency. Needs currency.", func() {
		Minimum(0)
		Example(599.0)
	})
	Attribute("currency", String, "The three-letter ISO 4217 code of value, in capitals. Needs value.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("item_count", Int, "How many items the action covered", func() {
		Minimum(0)
		Maximum(2147483647)
		Example(1)
	})
	Attribute("limited_data_use", Boolean, "Ask Reddit to apply Limited Data Use, its setting for US state privacy laws", func() { Example(false) })
	Attribute("data_use_country", String, "The person's ISO 3166-1 country code. Needs limited_data_use.", func() {
		Pattern(`^[A-Z]{2}$`)
		Example("US")
	})
	Attribute("data_use_region", String, "The person's ISO 3166-2 region code, with or without the country. Needs data_use_country.", func() {
		Pattern(`^([A-Z]{2}-)?[A-Z0-9]{1,3}$`)
		Example("US-CA")
	})
	Required("tracking_type", "event_id", "event_time", "event_source_url")
	Example(redditConversionEventExample)
})

// RedditAdsConversionEventsSent is the outcome of the send.
var RedditAdsConversionEventsSent = Type("reddit-ads-conversion-events-sent", func() {
	Attribute("account_id", String, "The Reddit ad account the pixel belongs to: the account a Reddit create for this project uses", func() { Example("t2_gv9wtbfa") })
	Attribute("pixel_id", String, "The pixel the events went to", func() { Example("t2_123456") })
	Attribute("events_sent", Int, "How many events were sent", func() { Example(1) })
	Attribute("events_processed", Int, "How many Reddit says it processed. Absent when its answer gave no count this service can read. Fewer than events_sent means Reddit left some out; it does not say which here.", func() { Example(1) })
	Required("account_id", "pixel_id", "events_sent")
})

// redditAdsConversionEventsMethod declares send-reddit-ads-conversion-events in the connections service.
func redditAdsConversionEventsMethod() {
	Method("send-reddit-ads-conversion-events", func() {
		Description("Send website conversions to a Reddit pixel from a server (#1213), with Reddit's Conversions API " +
			"(POST /pixels/{pixel_id}/conversion_events), so conversions a browser pixel misses still count. The pixel must be " +
			"one the ad account of a Reddit create for this project uses (see list-reddit-ads-pixels). People's contact details " +
			"are taken only as SHA-256 hashes the caller made; a plain value in one of those fields is a 400, and so is an @ in " +
			"an event name, an event id or a page address. The IP address, the browser user agent, the click id and Reddit's " +
			"cookie value are sent as they are. Each event needs click_id, rdt_uuid, client_ip_address or a hashed email, phone " +
			"or external id. Nothing from an event is stored or logged, and who asked is recorded before Reddit is called (503 when it cannot be); only the project, the ad account, the pixel and the counts are " +
			"logged. `consent_confirmed` must be true: the caller states that every person agreed to this use, or that the law " +
			"does not require it. global_marketing_ops only: the shared LF ad account holds every foundation's pixels. Behind " +
			"REDDIT_CONVERSION_EVENTS_ENABLED, a 400 unless exactly \"true\". Sent once, never retried here. After a 503 or a " +
			"refusal by Reddit (a 400 naming only Reddit's status, code and field names) some events may have been taken: send " +
			"the same events again with the same event_id values, and Reddit counts each once. An unknown, repeated or null " +
			"field is a 400. Built from Reddit's API description and never run live.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("pixel_id", String, "The pixel to send to (see list-reddit-ads-pixels)", func() {
				Pattern(`^[A-Za-z0-9_]+$`)
				MaxLength(64)
				Example("t2_123456")
			})
			Attribute("consent_confirmed", Boolean, "Must be true: every person in events agreed to their data being sent to Reddit for advertising, or the law does not require it", func() { Example(true) })
			Attribute("test_id", String, "Show the events on the Events Testing page of Reddit's Events Manager, with the id from that page. Reddit's API description does not say whether they still count, so do not take this for a dry run. Leave out for real conversions.", func() {
				Pattern(`^[A-Za-z0-9_.-]+$`)
				MaxLength(100)
				Example("t2_test123")
			})
			Attribute("events", ArrayOf(RedditAdsConversionEvent), "1-200 events (this service's cap)", func() {
				MinLength(1)
				MaxLength(200)
				Example([]Val{redditConversionEventExample})
			})
			Required("project_id", "pixel_id", "consent_confirmed", "events")
			Example(Val{"project_id": "cncf", "pixel_id": "t2_123456", "consent_confirmed": true, "events": []Val{redditConversionEventExample}})
		})
		Result(RedditAdsConversionEventsSent)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/reddit-ads/conversion-events")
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
