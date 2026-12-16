// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// ─── Email configuration (natural-language email, Phase B) ───
//
// One brief's complete email configuration -- sender, copy, audience, mandatory and extra
// suppressions, footer, schedule, template -- built from a plain-words instruction by a
// connected model (cmd/campaign-mcp) and checked here deterministically, so nothing depends on
// the model being right. The lifecycle is resolve -> validate -> approve -> stage, and stage
// only ever leaves a HubSpot DRAFT: the schedule is recorded and shown, never applied, and a
// human sends in HubSpot.
//
// The routes live under /projects/{p}/briefs/{b}/..., which the gateway already routes and
// authorizes (httproute `(briefs|jobs|hubspot)(/.*)?`, ruleset `/briefs/**`), so no chart
// change comes with them. Called once from brief.go's Service block, like wizardMethods.

// EmailConfigSenderInput is who the email is from, as the caller states it.
var EmailConfigSenderInput = Type("email-config-sender-input", func() {
	Attribute("from_name", String, "Sender name recipients see", func() { MaxLength(256) })
	Attribute("reply_to", String, "Reply-to address; HubSpot also shows it as the from address", func() {
		Format(FormatEmail)
	})
})

// EmailConfigCopyInput is the email's words, as the caller states them.
var EmailConfigCopyInput = Type("email-config-copy-input", func() {
	Attribute("subject", String, "Subject line", func() { MaxLength(512) })
	Attribute("preview_text", String, "Inbox preview text", func() { MaxLength(512) })
	Attribute("body_html", String, "Body HTML assembled from generate-email-copy's sections; required for every email", func() {
		MaxLength(200000)
	})
})

// EmailConfigAudienceInput is who receives it. There is NO mandatory-suppression field: the
// standard suppressions are server-set on every resolve, so no caller can supply or shrink them.
var EmailConfigAudienceInput = Type("email-config-audience-input", func() {
	Attribute("kind", String, "Who the email goes to", func() {
		Enum("subscribers", "registrants", "lists")
	})
	Attribute("newsletter_brand", String, "Newsletter brand whose subscribers receive it (kind subscribers)", func() { MaxLength(200) })
	Attribute("registrants_edition", String, "Event edition with a year, e.g. \"Open Source Summit Japan 2026\" (kind registrants)", func() { MaxLength(200) })
	Attribute("include_list_ids", ArrayOf(String, func() { MaxLength(200) }), "HubSpot list ids to send to: for kind lists, or the id of a candidate chosen for a list question", func() { MaxLength(50) })
	Attribute("include_list_names", ArrayOf(String, func() { MaxLength(200) }), "HubSpot list names to send to (kind lists); each must match one list", func() {
		MaxLength(10)
	})
	Attribute("suppress_current_registrants", Boolean, "Keep the edition's current registrants out of an event promotion; defaults on for an event brief before the event")
	Attribute("extra_suppression_list_ids", ArrayOf(String, func() { MaxLength(200) }), "Further HubSpot lists to exclude, on top of the mandatory set", func() {
		MaxLength(50)
	})
	Attribute("extra_exclusions_confirmed", Boolean, "The operator answered the extra-exclusions question, including with none")
})

// EmailConfigFooterInput is the footer, as the caller states it.
var EmailConfigFooterInput = Type("email-config-footer-input", func() {
	Attribute("sent_by_org", String, "\"Sent by\" organisation on an event email's footer; omit for the standard footer", func() {
		MaxLength(256)
	})
})

// EmailConfigScheduleInput is when the operator wants it sent. Recorded only.
var EmailConfigScheduleInput = Type("email-config-schedule-input", func() {
	Attribute("send_at", String, "Intended send time, RFC 3339 with an offset. Recorded and shown, never applied", func() {
		Format(FormatDateTime)
	})
	Attribute("timezone", String, "IANA time zone the operator spoke in, for the summary", func() { MaxLength(64) })
})

// EmailConfigTemplateInput names the HubSpot email to clone.
var EmailConfigTemplateInput = Type("email-config-template-input", func() {
	Attribute("source_email_id", String, "HubSpot marketing email id to clone; omit to inherit the brand's newest issue or the event's last send", func() { MaxLength(64) })
})

// EmailConfigurationInput is everything a caller may state. A field present here replaces what
// an earlier resolve stated; an absent one keeps it; clear withdraws it. Status, missing questions,
// provenance and the mandatory suppressions are absent by construction.
var EmailConfigurationInput = Type("email-configuration-input", func() {
	Attribute("instruction", String, "The operator's own words, kept for the record", func() { MaxLength(4000) })
	Attribute("sender", EmailConfigSenderInput)
	Attribute("copy", EmailConfigCopyInput)
	Attribute("audience", EmailConfigAudienceInput)
	Attribute("footer", EmailConfigFooterInput)
	Attribute("schedule", EmailConfigScheduleInput)
	Attribute("template", EmailConfigTemplateInput)
	// clear withdraws earlier statements. An absent field keeps what an earlier resolve stated,
	// and "send it empty" cannot withdraw it: resolve ignores an empty or blank value and an
	// empty array is dropped on the wire. So withdrawal is explicit, by the field's input path.
	Attribute("clear", ArrayOf(String, func() {
		Enum("sender.from_name", "sender.reply_to", "copy.subject", "copy.preview_text", "copy.body_html",
			"audience.kind", "audience.newsletter_brand", "audience.registrants_edition",
			"audience.include_list_ids", "audience.include_list_names", "audience.suppress_current_registrants",
			"audience.extra_suppression_list_ids", "audience.extra_exclusions_confirmed",
			"footer.sent_by_org", "schedule.send_at", "schedule.timezone", "template.source_email_id")
	}), "Input fields to withdraw from what was stated before; applied before the rest of this input")
})

func emailConfigProvenanceAttr() {
	Attribute("provenance", String, "Where the value came from", func() {
		Enum("given", "inherited", "default")
	})
}

// EmailConfigCandidate is one answer the server offers to an open question.
var EmailConfigCandidate = Type("email-config-candidate", func() {
	Attribute("id", String, "Value to send back in the named field")
	Attribute("label", String, "What to show the operator")
	Attribute("detail", String, "Further context, such as a list size or a send date")
	Required("id", "label")
})

// EmailConfigQuestion is one thing the server still needs. Relay it verbatim.
var EmailConfigQuestion = Type("email-config-question", func() {
	Attribute("field", String, "Input field that answers it, e.g. copy.subject or audience.newsletter_brand")
	Attribute("question", String, "The question to put to the operator, verbatim")
	Attribute("required", Boolean, "Whether validate blocks until it is answered")
	Attribute("candidates", ArrayOf(EmailConfigCandidate), "Answers to choose from, when the server found several")
	Required("field", "question", "required")
})

// The resolved sections are named types, not inline attributes, so the generated Go types are
// named structs a service can build.
var EmailConfigSenderResolved = Type("email-config-sender-resolved", func() {
	Attribute("from_name", String)
	Attribute("reply_to", String)
	emailConfigProvenanceAttr()
})

var EmailConfigCopyResolved = Type("email-config-copy-resolved", func() {
	Attribute("subject", String)
	Attribute("preview_text", String)
	Attribute("body_html", String)
	emailConfigProvenanceAttr()
})

var EmailConfigAudienceResolved = Type("email-config-audience-resolved", func() {
	Attribute("kind", String)
	Attribute("newsletter_brand", String)
	Attribute("registrants_edition", String)
	Attribute("include_list_ids", ArrayOf(String))
	Attribute("include_list_names", ArrayOf(String))
	Attribute("mandatory_suppression_list_ids", ArrayOf(String), "Server-set standard suppressions; cannot be changed by any caller")
	Attribute("mandatory_suppression_list_names", ArrayOf(String))
	Attribute("suppress_current_registrants", Boolean)
	Attribute("extra_suppression_list_ids", ArrayOf(String))
	Attribute("extra_suppression_list_names", ArrayOf(String))
	Attribute("extra_exclusions_confirmed", Boolean)
	Required("suppress_current_registrants", "extra_exclusions_confirmed")
})

var EmailConfigFooterResolved = Type("email-config-footer-resolved", func() {
	Attribute("mode", String, "sent_by_org for an event email, keep_template_chrome for a newsletter")
	Attribute("sent_by_org", String)
	emailConfigProvenanceAttr()
})

var EmailConfigScheduleResolved = Type("email-config-schedule-resolved", func() {
	Attribute("send_at", String)
	Attribute("timezone", String)
	Attribute("recorded_only", Boolean, "Always true: the schedule is never applied in HubSpot")
	Required("recorded_only")
})

var EmailConfigTemplateResolved = Type("email-config-template-resolved", func() {
	Attribute("source_email_id", String)
	Attribute("name", String)
	emailConfigProvenanceAttr()
})

// EmailConfigResolved is the resolved configuration. The sender, copy, footer and template
// sections carry a provenance; the audience's mandatory suppressions are server-set by
// definition, and the schedule is only ever what was stated.
var EmailConfigResolved = Type("email-config-resolved", func() {
	Attribute("sender", EmailConfigSenderResolved)
	Attribute("copy", EmailConfigCopyResolved)
	Attribute("audience", EmailConfigAudienceResolved)
	Attribute("footer", EmailConfigFooterResolved)
	Attribute("schedule", EmailConfigScheduleResolved)
	Attribute("template", EmailConfigTemplateResolved)
	Required("sender", "copy", "audience", "footer", "schedule", "template")
})

// EmailConfiguration is the stored configuration and where it stands.
var EmailConfiguration = Type("email-configuration", func() {
	Attribute("id", String, "Configuration UUID", func() { Format(FormatUUID) })
	Attribute("brief_id", String, "Brief UUID", func() { Format(FormatUUID) })
	Attribute("status", String, "Lifecycle position; any resolve returns it to draft", func() {
		Enum("draft", "validated", "approved", "staged")
	})
	Attribute("version", Int64, "Optimistic-concurrency version; approve and stage must echo the current one")
	Attribute("instruction", String, "The operator's own words")
	Attribute("config", EmailConfigResolved)
	Attribute("missing", ArrayOf(EmailConfigQuestion), "Open questions; validate blocks while a required one is open")
	Attribute("warnings", ArrayOf(String), "Advisory lines to show the operator")
	Attribute("summary", ArrayOf(String), "One line per decision, for the operator to approve")
	Attribute("approved_at", String, "When it was approved", func() { Format(FormatDateTime) })
	Attribute("approved_by", String, "Who approved it, from their token")
	Attribute("staged_job_id", String, "Campaign-creation job that staged the draft", func() { Format(FormatUUID) })
	Required("id", "brief_id", "status", "version", "config", "missing", "warnings", "summary")
})

// EmailConfigCount is the send lists' distinct-recipient count.
var EmailConfigCount = Type("email-config-count", func() {
	// Mirrors AudiencePreviewCount's semantics (design/audience_builder.go), which this is read from.
	Attribute("exact", Boolean, "True when the union was counted in full")
	Attribute("count", Int,
		"Union size. COUNTED only when exact is true; when exact is false this mirrors estimate "+
			"(an upper bound), or is 0 when no reliable total exists. Read `exact` before trusting it.")
	Attribute("estimate", Int, "Upper bound on the union size (the sum of list sizes) when exact is false; 0 when no reliable total exists")
	Attribute("reason", String, "Why the count is exact or bounded; absent when the count was not requested")
	Required("exact", "count", "estimate")
})

// EmailConfigQA is the audience QA's verdict and findings.
var EmailConfigQA = Type("email-config-qa", func() {
	Attribute("overall", String, "Overall QA verdict", audienceQaVerdictEnum)
	Attribute("findings", ArrayOf(String))
	Required("overall")
})

// EmailConfigValidation is validate's answer. 200 whether or not it passed: a configuration that
// is not yet sendable is a normal state, and blocking names what to fix.
var EmailConfigValidation = Type("email-config-validation", func() {
	Attribute("ok", Boolean, "True when nothing blocks approval")
	Attribute("blocking", ArrayOf(String), "Why it cannot be approved yet; fix each, never by removing a suppression")
	Attribute("count", EmailConfigCount, "Distinct recipients across the send lists, before suppressions")
	Attribute("qa", EmailConfigQA, "Audience QA verdict; advisory")
	Attribute("configuration", EmailConfiguration)
	Required("ok", "blocking", "configuration")
})

// EmailConfigStaged is stage's answer.
var EmailConfigStaged = Type("email-config-staged", func() {
	Attribute("job_id", String, "Campaign-creation job; poll get-job for the draft URL and warnings", func() { Format(FormatUUID) })
	Attribute("configuration", EmailConfiguration)
	Attribute("note", String, "What staging did and did not do")
	Required("job_id", "configuration", "note")
})

func emailConfigVersionPayload() {
	bearerToken()
	projectSlugAttr()
	briefIDAttr()
	Attribute("config_version", Int64, "The configuration version the caller read; a different current version is refused with 409", func() {
		Minimum(1)
	})
	Required("project_id", "brief_id", "config_version")
}

// emailConfigMethods declares the five email-configuration methods. Called once, from inside
// brief.go's Service block.
func emailConfigMethods() {
	Method("get-email-configuration", func() {
		Description("Read a brief's email configuration.")
		Payload(func() {
			bearerToken()
			projectSlugAttr()
			briefIDAttr()
			Required("project_id", "brief_id")
		})
		Result(EmailConfiguration)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/email-config")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("resolve-email-configuration", func() {
		Description("Resolve a brief's email configuration from what the caller states, merged onto what earlier resolves stated (clear withdraws a statement): inherit what the template carries, apply the mandatory suppressions, and return what is still missing as questions with candidates. Reads HubSpot, never writes it. Any resolve returns the configuration to draft and clears an earlier approval.")
		Payload(func() {
			bearerToken()
			projectSlugAttr()
			briefIDAttr()
			Attribute("input", EmailConfigurationInput)
			Required("project_id", "brief_id", "input")
		})
		Result(EmailConfiguration)
		commonBriefErrors()
		HTTP(func() {
			// An action, not a replace: it merges onto earlier statements and recomputes the rest,
			// so it is a POST like validate, approve and stage, and API Design Rule 4 (a PUT
			// replace requires If-Match) does not apply to it.
			POST("/projects/{project_id}/briefs/{brief_id}/email-config/resolve")
			Header("bearer_token:Authorization")
			Body("input")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("validate-email-configuration", func() {
		Description("Check a brief's email configuration without writing HubSpot: open questions, the brief's approval, the template and every list readable, no list both sent to and suppressed, the mandatory suppressions current, and the same pre-create checks staging runs. Also returns the recipient count and an advisory audience QA. Passing moves it to validated.")
		Payload(func() {
			bearerToken()
			projectSlugAttr()
			briefIDAttr()
			Required("project_id", "brief_id")
		})
		Result(EmailConfigValidation)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/email-config/validate")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("approve-email-configuration", func() {
		Description("Approve the validated configuration at exactly config_version. The approver is the caller's token, never a payload field. 409 when the configuration is not validated or has moved on, the brief is not approved, or the brief's details changed since resolve.")
		Payload(emailConfigVersionPayload)
		Result(EmailConfiguration)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/email-config/approve")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("stage-email-configuration", func() {
		Description("Stage the approved configuration as a HubSpot DRAFT: record the audience (creating the standing suppression and registrants lists when needed), then clone the template and apply the sender, subject, copy, footer and lists. Never sends and never schedules: the schedule is recorded only, and a human sends in HubSpot. 409 unless approved at config_version.")
		Payload(emailConfigVersionPayload)
		Result(EmailConfigStaged)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/email-config/stage")
			Header("bearer_token:Authorization")
			Response(StatusAccepted)
			briefErrorResponses()
		})
	})
}
