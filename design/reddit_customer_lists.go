// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Reddit customer list audiences (#1214): make an empty list, and add or remove people by the SHA-256 hash of their
// email. Goa checks shapes here; the rest is reddit.NormalizeCustomerListName's and CheckCustomerListChange's.

// RedditAdsCustomerList is the list the create made.
var RedditAdsCustomerList = Type("reddit-ads-customer-list", func() {
	Attribute("account_id", String, "The Reddit ad account the list was created on: the account a Reddit create for this project uses", func() { Example("t2_gv9wtbfa") })
	Attribute("id", String, "The new list's id, in the form audience_id, redditConfig.customAudienceIds and excludedCustomAudienceIds accept. Send it as-is.", func() {
		Pattern(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)
		MaxLength(64)
		Example("ca.129482487242828")
	})
	Attribute("name", String, "The list's name as Reddit reported it, or as sent when Reddit echoed none", func() { Example("KubeCon NA registrants") })
	Attribute("status", String, "Reddit's processing status, verbatim; absent when Reddit sent none. A list needs about 1,000 matched people before Reddit can use it.", func() { Example("PENDING") })
	Required("account_id", "id", "name")
})

// RedditAdsCustomerListChanged is the outcome of a change.
var RedditAdsCustomerListChanged = Type("reddit-ads-customer-list-changed", func() {
	Attribute("account_id", String, "The Reddit ad account the list is on", func() { Example("t2_gv9wtbfa") })
	Attribute("audience_id", String, "The list that was changed", func() { Example("ca.129482487242828") })
	Attribute("action", String, "What was done", func() {
		Enum("ADD", "REMOVE")
		Example("ADD")
	})
	Attribute("hashes_sent", Int, "How many hashes were sent. Reddit does not say how many it matched to a person; the size range in list-reddit-ads-custom-audiences shows that later.", func() { Example(1) })
	Required("account_id", "audience_id", "action", "hashes_sent")
})

// redditCustomerListErrors declares the errors and responses both methods share.
func redditCustomerListErrors() {
	Error("NotFound", NotFoundError, "Resource not found")
	authErrors()
	Error("Forbidden", ForbiddenError, "The caller does not hold global_marketing_ops on the project")
	Error("InternalServerError", InternalServerError, "Internal server error")
	Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
}

func redditCustomerListHTTP(path string, success int) {
	HTTP(func() {
		POST(path)
		Header("bearer_token:Authorization")
		connectionAuthErrorResponses()
		Response(success)
		Response("Forbidden", StatusForbidden)
		Response("NotFound", StatusNotFound)
		Response("InternalServerError", StatusInternalServerError)
		Response("ServiceUnavailable", StatusServiceUnavailable)
	})
}

// redditAdsCustomerListMethods declares the customer list create and change in the connections service.
func redditAdsCustomerListMethods() {
	Method("create-reddit-ads-customer-list", func() {
		Description("Create an EMPTY customer list audience on the Reddit ad account a create for this project uses (#1214): " +
			"POST /ad_accounts/{ad_account_id}/custom_audiences with type CUSTOMER_LIST. Add people with " +
			"change-reddit-ads-customer-list, then target or exclude the list with redditConfig.customAudienceIds or " +
			"excludedCustomAudienceIds. global_marketing_ops only: the LF ad account is shared by every foundation. Behind " +
			"REDDIT_CUSTOMER_LISTS_ENABLED, a 400 unless exactly \"true\". Sent once, never retried here: a 503 that cannot " +
			"confirm the create means the list may exist, so check list-reddit-ads-custom-audiences first. Built from Reddit's " +
			"API description and never run live.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("name", String, "The list's name, 3-100 characters after trimming (Reddit's minimum, this service's maximum). No control characters, and no @: a name must not hold an email address.", func() {
				MinLength(3)
				Pattern(`^[^@]*$`)
				Example("KubeCon NA registrants")
			})
			Required("project_id", "name")
		})
		Result(RedditAdsCustomerList)
		redditCustomerListErrors()
		redditCustomerListHTTP("/projects/{project_id}/reddit-ads/customer-lists", StatusCreated)
	})

	Method("change-reddit-ads-customer-list", func() {
		Description("Add people to a Reddit customer list, or remove them (#1214): PATCH /custom_audiences/{audience_id}/users. " +
			"People are named only by the SHA-256 hash of their email, which the caller makes; a plain email is a 400, and so is " +
			"an unknown, repeated or null field. No hash is stored or logged, and who asked is recorded before Reddit is called (503 when it cannot be); only the project, the ad account, the list, the action and " +
			"the count are logged. Adding needs `consent_confirmed` true: the caller states that every person agreed to this " +
			"use, or that the law does not require it. Removing does not. The list must be a customer list of the ad account a " +
			"Reddit create for this project uses, read from Reddit first; otherwise a 400 and nothing is changed. " +
			"global_marketing_ops only. Behind REDDIT_CUSTOMER_LISTS_ENABLED, a 400 unless exactly \"true\". Never retried " +
			"here: after a 503 or a refusal by Reddit (a 400 naming only its status, code and field names) some of the change " +
			"may have been made, so send it again. Built from Reddit's API description and never run live.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("audience_id", String, "The customer list to change (see list-reddit-ads-custom-audiences, type CUSTOMER_LIST)", func() {
				Pattern(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)
				MaxLength(64)
				Example("ca.129482487242828")
			})
			Attribute("action", String, "ADD puts the people on the list, REMOVE takes them off", func() {
				Enum("ADD", "REMOVE")
				Example("ADD")
			})
			Attribute("consent_confirmed", Boolean, "Must be true for ADD: every person agreed to their data being sent to Reddit for advertising, or the law does not require it. Not needed for REMOVE.", func() { Example(true) })
			Attribute("hashed_emails", ArrayOf(String, func() {
				Pattern(metaConversionHashPattern)
				Example("f1904cf1a9d73a55fa5de0ac823c4403ded71afd4c3248d00bdcd0866552bb79")
			}), "1-2,500 different SHA-256 hashes (Reddit's limit), each 64 lower-case hex characters. Before hashing: trim and lower-case the email.", func() {
				MinLength(1)
				MaxLength(2500)
				Example([]string{"f1904cf1a9d73a55fa5de0ac823c4403ded71afd4c3248d00bdcd0866552bb79"})
			})
			Required("project_id", "audience_id", "action", "hashed_emails")
			Example(Val{"project_id": "cncf", "audience_id": "ca.129482487242828", "action": "ADD", "consent_confirmed": true,
				"hashed_emails": []string{"f1904cf1a9d73a55fa5de0ac823c4403ded71afd4c3248d00bdcd0866552bb79"}})
		})
		Result(RedditAdsCustomerListChanged)
		redditCustomerListErrors()
		redditCustomerListHTTP("/projects/{project_id}/reddit-ads/customer-list-changes", StatusOK)
	})
}
