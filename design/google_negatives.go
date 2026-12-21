// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads negative keyword edits on a live campaign (G29, #955): a read of the campaign's
// negative keywords and attached shared negative keyword lists, a removal of negative keyword
// criteria, and an attach / detach of shared lists. Kept in its own file and declared by
// googleNegativesMethods() (called from the briefs Service in brief.go), as the search terms read
// is.

// googleSharedListResourcePattern is a shared set resource name, the form
// list-google-ads-shared-negative-keyword-lists returns.
const googleSharedListResourcePattern = `^customers/[0-9]+/sharedSets/[1-9][0-9]{0,18}$`

// GoogleCampaignNegativeKeyword is one negative keyword criterion a campaign holds.
var GoogleCampaignNegativeKeyword = Type("google-campaign-negative-keyword", func() {
	Attribute("criterion_id", String, "Google's criterion id: what remove-google-negative-keywords takes", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("4012345678")
	})
	Attribute("text", String, "The keyword text as Google holds it", func() { Example("free download") })
	Attribute("match_type", String, "The match type", negativeKeywordMatchTypeEnum)
	Required("criterion_id", "text", "match_type")
})

// GoogleCampaignSharedNegativeList is one shared negative keyword list attached to a campaign.
var GoogleCampaignSharedNegativeList = Type("google-campaign-shared-negative-list", func() {
	Attribute("resource_name", String, "customers/{customerId}/sharedSets/{id}: what change-google-shared-negative-lists takes", func() {
		Pattern(googleSharedListResourcePattern)
		Example("customers/8666746580/sharedSets/11223344")
	})
	Attribute("id", String, "The shared set id", func() { Example("11223344") })
	Attribute("name", String, "The list's display name. Not an identifier.", func() { Example("KubeCon brand negatives") })
	Required("resource_name", "id", "name")
})

// GoogleCampaignNegatives is the read's envelope.
var GoogleCampaignNegatives = Type("google-campaign-negatives", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("negative_keywords", ArrayOf(GoogleCampaignNegativeKeyword), "The campaign-level negative keyword criteria the campaign holds now, in Google's order", func() {
		Example([]map[string]any{{"criterion_id": "4012345678", "text": "free download", "match_type": "Broad"}})
	})
	Attribute("shared_negative_lists", ArrayOf(GoogleCampaignSharedNegativeList), "The shared negative keyword lists attached to the campaign now", func() {
		Example([]map[string]any{{"resource_name": "customers/8666746580/sharedSets/11223344", "id": "11223344", "name": "KubeCon brand negatives"}})
	})
	Required("campaign_id", "platform_campaign_id", "negative_keywords", "shared_negative_lists")
})

// GoogleNegativeKeywordRemovalResult is the outcome of one requested removal.
var GoogleNegativeKeywordRemovalResult = Type("google-negative-keyword-removal-result", func() {
	Attribute("criterion_id", String, "The criterion id as requested", func() { Example("4012345678") })
	Attribute("outcome", String, "APPLIED — removed by this request; FAILED — definitely not removed (see error_code); UNCONFIRMED — may have been removed, read the negatives again before retrying. Every item shares one outcome: the mutate is atomic.", func() {
		Enum("APPLIED", "FAILED", "UNCONFIRMED")
		Example("APPLIED")
	})
	Attribute("error_code", String, "Set when FAILED: NOT_SENT (the request never left this service) or REJECTED (Google refused it)", func() {
		Enum("NOT_SENT", "REJECTED")
		Example("REJECTED")
	})
	Required("criterion_id", "outcome")
})

// GoogleNegativeKeywordRemovals is the removal's envelope.
var GoogleNegativeKeywordRemovals = Type("google-negative-keyword-removals", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("results", ArrayOf(GoogleNegativeKeywordRemovalResult), "One entry per requested criterion id, in request order", func() {
		Example([]map[string]any{{"criterion_id": "4012345678", "outcome": "APPLIED"}})
	})
	Attribute("removed_count", Int, "How many results are APPLIED", func() { Example(1) })
	Required("campaign_id", "results", "removed_count")
})

// GoogleSharedNegativeListChangeResult is the outcome of one requested attach or detach.
var GoogleSharedNegativeListChangeResult = Type("google-shared-negative-list-change-result", func() {
	Attribute("resource_name", String, "The shared set as requested", func() { Example("customers/8666746580/sharedSets/11223344") })
	Attribute("action", String, "attach or detach", func() {
		Enum("attach", "detach")
		Example("attach")
	})
	Attribute("outcome", String, "APPLIED — done by this request; ALREADY_PRESENT — an attach of a list the campaign already has, not sent; FAILED — definitely not done (see error_code); UNCONFIRMED — may have been done, read the negatives again before retrying. Every sent item shares one outcome: the mutate is atomic.", func() {
		Enum("APPLIED", "ALREADY_PRESENT", "FAILED", "UNCONFIRMED")
		Example("APPLIED")
	})
	Attribute("error_code", String, "Set when FAILED: NOT_SENT or REJECTED", func() {
		Enum("NOT_SENT", "REJECTED")
		Example("REJECTED")
	})
	Required("resource_name", "action", "outcome")
})

// GoogleSharedNegativeListChanges is the attach / detach envelope.
var GoogleSharedNegativeListChanges = Type("google-shared-negative-list-changes", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("results", ArrayOf(GoogleSharedNegativeListChangeResult), "One entry per requested list: the attaches in request order, then the detaches", func() {
		Example([]map[string]any{{"resource_name": "customers/8666746580/sharedSets/11223344", "action": "attach", "outcome": "APPLIED"}})
	})
	Attribute("applied_count", Int, "How many results are APPLIED or ALREADY_PRESENT", func() { Example(1) })
	Required("campaign_id", "results", "applied_count")
})

func googleNegativesMethods() {
	Method("get-google-campaign-negatives", func() {
		Description("Read the negatives of a Google Ads campaign this service created (G29, #955): its " +
			"campaign-level negative keyword criteria and the shared negative keyword lists attached to it, " +
			"read live from GAQL and never persisted. Provenance fails closed and the campaign's customer must " +
			"match the project's connection before Google is read; every row must name this campaign. " +
			"A pure read, so no flag. It does not check that the campaign still exists or is not REMOVED in " +
			"Google Ads: a campaign id Google returns no rows for reads as empty lists, not an error. " +
			"Any other platform is **400**. **409** when the campaign is unprovisioned, " +
			"does not record which customer it was created under (re-dispatch), belongs to a different customer " +
			"than the project's connection, or the connection is unusable. **404** with no connection. **500** " +
			"when the LF system connection is unusable. **503** when Google could not be read or its answer " +
			"could not be trusted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleCampaignNegatives)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-negatives")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("remove-google-negative-keywords", func() {
		Description("Remove negative keyword criteria from a live Google Ads campaign this service created (G29, " +
			"#955). A MUTATION that WIDENS delivery, so OFF until GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED is " +
			"\"true\" (off is **400** before Google is contacted). Guards, all before the mutate: the batch (1 to 60 " +
			"distinct criterion ids), provisioning, provenance (fails closed), the customer against the project's " +
			"connection, then a read of the campaign's live negatives: every id must be a negative KEYWORD criterion " +
			"of THIS campaign, or the request is **400** with nothing removed. One campaignCriteria:mutate of REMOVE " +
			"operations, sent once and atomic, so every item shares one outcome: APPLIED, FAILED (REJECTED or " +
			"NOT_SENT) or UNCONFIRMED. Persists nothing, so no If-Match. **409** as for the read. **503** when the " +
			"read failed, or when the outcome is unconfirmed (read the negatives again before retrying).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("criterion_ids", ArrayOf(String, func() {
				Pattern(`^[1-9][0-9]{0,18}$`)
			}), "The negative keyword criteria to remove, as get-google-campaign-negatives returned them", func() {
				MinLength(1)
				MaxLength(60)
				Example([]string{"4012345678"})
			})
			Required("project_id", "brief_id", "campaign_id", "criterion_ids")
		})
		Result(GoogleNegativeKeywordRemovals)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/negative-keywords/removals")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("change-google-shared-negative-lists", func() {
		Description("Attach or detach shared negative keyword lists on a live Google Ads campaign this service " +
			"created (G29, #955). OFF until GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED is \"true\" (off is **400** " +
			"before Google is contacted). The lists live on the Google Ads customer every foundation shares, so, " +
			"as at create, the caller must hold global_marketing_ops on the project (**403**; **503** when that " +
			"cannot be checked). Guards, all before the mutate: the lists (each customers/{this customer}/sharedSets/{id}, " +
			"no list twice, at least one in all, at most 20 each way), provisioning, provenance (fails closed), " +
			"the customer against the project's connection, then reads: an attached list must be an ENABLED " +
			"NEGATIVE_KEYWORDS shared set of the customer, and a detached list must be attached to THIS campaign, " +
			"or the request is **400** with nothing changed. An attach of a list already attached is ALREADY_PRESENT " +
			"and not sent. More than 20 lists on the campaign afterwards is **409**. One campaignSharedSets:mutate " +
			"carrying every create and remove, sent once and atomic, so every sent item shares one outcome. " +
			"Persists nothing, so no If-Match. **409** otherwise as for the read. **503** when a read failed, or when " +
			"the outcome is unconfirmed (read the negatives again before retrying).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("attach", ArrayOf(String, func() {
				Pattern(googleSharedListResourcePattern)
			}), "Shared negative keyword lists to attach, as list-google-ads-shared-negative-keyword-lists returns them", func() {
				MaxLength(20)
				Example([]string{"customers/8666746580/sharedSets/11223344"})
			})
			Attribute("detach", ArrayOf(String, func() {
				Pattern(googleSharedListResourcePattern)
			}), "Shared negative keyword lists to detach, as get-google-campaign-negatives returns them", func() {
				MaxLength(20)
				Example([]string{"customers/8666746580/sharedSets/55667788"})
			})
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleSharedNegativeListChanges)
		commonBriefErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks global_marketing_ops")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/shared-negative-lists")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
			Response("Forbidden", StatusForbidden)
		})
	})
}
