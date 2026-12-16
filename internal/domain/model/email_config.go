// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"time"
)

// EmailConfigStatus is where an email configuration has got to. The values match the CHECK
// constraint in migration 000066 and the enum in design/brief_email_config.go; all three are
// the same list and must change together.
type EmailConfigStatus string

// The lifecycle. Any resolve moves a row back to draft, so an approval can never outlive a
// change to what was approved.
const (
	// EmailConfigDraft: resolved, possibly with open questions. Nothing has been checked.
	EmailConfigDraft EmailConfigStatus = "draft"
	// EmailConfigValidated: every check passed at the row's current version.
	EmailConfigValidated EmailConfigStatus = "validated"
	// EmailConfigApproved: a human approved exactly this version. The only state stage accepts.
	EmailConfigApproved EmailConfigStatus = "approved"
	// EmailConfigStaged: a HubSpot DRAFT was created from it. Not sent: a human sends in HubSpot.
	EmailConfigStaged EmailConfigStatus = "staged"
)

// StatusOrDefault treats the empty string as draft, matching the column's DEFAULT.
func (c *EmailConfiguration) StatusOrDefault() EmailConfigStatus {
	if c.Status == "" {
		return EmailConfigDraft
	}
	return c.Status
}

// Provenance says where a configuration field's value came from. It is shown in the summary
// so the operator can tell what they said from what the service filled in.
type Provenance string

// The provenances a field can carry.
const (
	ProvenanceGiven     Provenance = "given"     // stated in the instruction or the input
	ProvenanceInherited Provenance = "inherited" // read from the template being cloned
	ProvenanceDefault   Provenance = "default"   // the service's documented default
)

// Audience kinds an email configuration can resolve.
const (
	AudienceKindSubscribers = "subscribers" // a newsletter brand's subscriber lists
	AudienceKindRegistrants = "registrants" // an event edition's registration list
	AudienceKindLists       = "lists"       // HubSpot lists named by id or by name
)

// Footer modes.
const (
	// FooterSentByOrg is an event email's standard footer with a "sent by" organisation.
	FooterSentByOrg = "sent_by_org"
	// FooterKeepTemplateChrome is a newsletter's: the previous issue's header and footer.
	FooterKeepTemplateChrome = "keep_template_chrome"
)

// EmailConfigSender is who the email is from.
type EmailConfigSender struct {
	FromName   string     `json:"from_name,omitempty"`
	ReplyTo    string     `json:"reply_to,omitempty"`
	Provenance Provenance `json:"provenance,omitempty"`
}

// EmailConfigCopy is the email's words. Body HTML is stored because nothing else persists it:
// generated copy is otherwise only ever held by the UI between generation and staging.
type EmailConfigCopy struct {
	Subject     string     `json:"subject,omitempty"`
	PreviewText string     `json:"preview_text,omitempty"`
	BodyHTML    string     `json:"body_html,omitempty"`
	Provenance  Provenance `json:"provenance,omitempty"`
}

// EmailConfigAudience is who receives it and who is kept out.
type EmailConfigAudience struct {
	Kind               string `json:"kind,omitempty"`
	NewsletterBrand    string `json:"newsletter_brand,omitempty"`
	RegistrantsEdition string `json:"registrants_edition,omitempty"`
	// IncludeListIDs are the send lists; IncludeListNames are their names, for the summary.
	IncludeListIDs   []string `json:"include_list_ids,omitempty"`
	IncludeListNames []string `json:"include_list_names,omitempty"`
	// MandatorySuppressionListIDs is SERVER-SET from the standard suppression terms on every
	// resolve. No input type carries it, so no caller can shrink it.
	MandatorySuppressionListIDs   []string `json:"mandatory_suppression_list_ids,omitempty"`
	MandatorySuppressionListNames []string `json:"mandatory_suppression_list_names,omitempty"`
	// SuppressCurrentRegistrants keeps the edition's registrants out of an event promotion.
	SuppressCurrentRegistrants bool     `json:"suppress_current_registrants,omitempty"`
	ExtraSuppressionListIDs    []string `json:"extra_suppression_list_ids,omitempty"`
	ExtraSuppressionListNames  []string `json:"extra_suppression_list_names,omitempty"`
	// ExtraExclusionsConfirmed records that the operator answered the extra-exclusions
	// question, including with "none", so it is asked once.
	ExtraExclusionsConfirmed bool `json:"extra_exclusions_confirmed,omitempty"`
}

// EmailConfigFooter is which footer the draft carries.
type EmailConfigFooter struct {
	Mode       string     `json:"mode,omitempty"`
	SentByOrg  string     `json:"sent_by_org,omitempty"`
	Provenance Provenance `json:"provenance,omitempty"`
}

// EmailConfigSchedule is when the operator wants it sent. RECORDED ONLY: the HubSpot client has
// no scheduling call, and a human sends the draft.
type EmailConfigSchedule struct {
	SendAt       string `json:"send_at,omitempty"` // RFC 3339 with an offset
	Timezone     string `json:"timezone,omitempty"`
	RecordedOnly bool   `json:"recorded_only"`
}

// EmailConfigTemplate is the HubSpot email the draft is cloned from.
type EmailConfigTemplate struct {
	SourceEmailID string     `json:"source_email_id,omitempty"`
	Name          string     `json:"name,omitempty"`
	Provenance    Provenance `json:"provenance,omitempty"`
}

// EmailConfigStated is everything the caller has stated across every resolve of this
// configuration, merged: a later resolve that answers one question does not have to restate the
// rest. A field absent from an input keeps its earlier value, a present one replaces it, and the
// input's clear list withdraws it.
// Everything else in EmailConfigBody is recomputed from this on every resolve, so inherited,
// default and mandatory values follow the template and HubSpot rather than going stale.
type EmailConfigStated struct {
	FromName                   string   `json:"from_name,omitempty"`
	ReplyTo                    string   `json:"reply_to,omitempty"`
	Subject                    string   `json:"subject,omitempty"`
	PreviewText                string   `json:"preview_text,omitempty"`
	BodyHTML                   string   `json:"body_html,omitempty"`
	Kind                       string   `json:"kind,omitempty"`
	NewsletterBrand            string   `json:"newsletter_brand,omitempty"`
	RegistrantsEdition         string   `json:"registrants_edition,omitempty"`
	IncludeListIDs             []string `json:"include_list_ids,omitempty"`
	IncludeListNames           []string `json:"include_list_names,omitempty"`
	SuppressCurrentRegistrants *bool    `json:"suppress_current_registrants,omitempty"`
	ExtraSuppressionListIDs    []string `json:"extra_suppression_list_ids,omitempty"`
	ExtraExclusionsConfirmed   bool     `json:"extra_exclusions_confirmed,omitempty"`
	SentByOrg                  string   `json:"sent_by_org,omitempty"`
	SendAt                     string   `json:"send_at,omitempty"`
	Timezone                   string   `json:"timezone,omitempty"`
	SourceEmailID              string   `json:"source_email_id,omitempty"`
}

// EmailConfigBody is the resolved configuration, stored whole in the config column.
type EmailConfigBody struct {
	Stated EmailConfigStated `json:"stated"`
	// PortalID is the HubSpot portal the template and every list id were resolved in, read from
	// the token that resolved them. Validate and stage refuse a different portal: the same ids
	// in another portal name other resources than the ones the operator approved.
	PortalID string `json:"portal_id,omitempty"`
	// BriefBasis fingerprints the brief fields the template and lists were chosen from (delivery
	// type, stage, event name, dates, newsletter brand, first reference email). Approving or
	// re-approving the brief does not change it, and neither does an edit to any other detail.
	BriefBasis string              `json:"brief_basis,omitempty"`
	Sender     EmailConfigSender   `json:"sender"`
	Copy       EmailConfigCopy     `json:"copy"`
	Audience   EmailConfigAudience `json:"audience"`
	Footer     EmailConfigFooter   `json:"footer"`
	Schedule   EmailConfigSchedule `json:"schedule"`
	Template   EmailConfigTemplate `json:"template"`
}

// EmailConfigCandidate is one answer the server offers to an open question.
type EmailConfigCandidate struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

// EmailConfigQuestion is one thing the server still needs. The text is generated here, from
// the field, so a model relaying it never invents its own questions.
type EmailConfigQuestion struct {
	Field      string                 `json:"field"`
	Question   string                 `json:"question"`
	Required   bool                   `json:"required"`
	Candidates []EmailConfigCandidate `json:"candidates,omitempty"`
}

// EmailConfiguration is one brief's email configuration -- migration 000066's row.
type EmailConfiguration struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	BriefID   string `json:"brief_id"`

	Status      EmailConfigStatus     `json:"status"`
	Instruction string                `json:"instruction,omitempty"`
	Config      EmailConfigBody       `json:"config"`
	Missing     []EmailConfigQuestion `json:"missing"`
	Warnings    []string              `json:"warnings"`
	// Validation is the last validate's result, kept as raw JSON: it is written and read back
	// whole by the service and never queried.
	Validation json.RawMessage `json:"validation,omitempty"`

	ApprovedAt      *time.Time `json:"approved_at,omitempty"`
	ApprovedBy      *Actor     `json:"approved_by,omitempty"`
	ApprovedVersion *int64     `json:"approved_version,omitempty"`

	StagedJobID string     `json:"staged_job_id,omitempty"`
	StagedAt    *time.Time `json:"staged_at,omitempty"`

	Version   int64     `json:"version"`
	CreatedBy *Actor    `json:"created_by,omitempty"`
	UpdatedBy *Actor    `json:"updated_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
