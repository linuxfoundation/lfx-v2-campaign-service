// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	_ "embed"
	"html"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
)

// The natural-language email tools (Phase B). The connected model reads the guidance, extracts
// what the operator said, and the campaign service resolves, validates, approves and stages
// deterministically. Approval needs confirm=true, which the guidance allows only on the
// operator's explicit yes; staging creates a HubSpot DRAFT and never sends or schedules.

//go:embed guidance/email_configuration.md
var emailGuidance string

// stageJobPollInterval and stageJobPollLimit bound how long stage_email_draft waits for the
// draft's URL. The job runs on; a caller that times out polls nothing and reports the job id.
const (
	stageJobPollInterval = 2 * time.Second
	stageJobPollLimit    = 90 * time.Second
)

// ─── shapes ───

// EmailConfigInputArgs is what the caller states. Every field is optional; an absent field keeps
// what an earlier resolve stated, a present one replaces it, and clear withdraws it.
type EmailConfigInputArgs struct {
	ProjectID   string  `json:"project_id" jsonschema:"Project slug, e.g. tlf. Must be the slug: the standing suppression list is named from it."`
	BriefID     string  `json:"brief_id" jsonschema:"The brief id from find_brief."`
	Instruction *string `json:"instruction,omitempty" jsonschema:"The operator's own words, kept for the record."`
	Sender      *struct {
		FromName *string `json:"from_name,omitempty" jsonschema:"Sender name recipients see."`
		ReplyTo  *string `json:"reply_to,omitempty" jsonschema:"Reply-to address."`
	} `json:"sender,omitempty" jsonschema:"Who the email is from. Omit to inherit the template's sender."`
	Copy *struct {
		Subject     *string `json:"subject,omitempty" jsonschema:"Subject line."`
		PreviewText *string `json:"preview_text,omitempty" jsonschema:"Inbox preview text (generate_email_copy's preheader)."`
		BodyHTML    *string `json:"body_html,omitempty" jsonschema:"Body HTML from generate_email_copy. Required for every email."`
	} `json:"copy,omitempty" jsonschema:"The email's words."`
	Audience *struct {
		Kind                       *string  `json:"kind,omitempty" jsonschema:"subscribers, registrants or lists."`
		NewsletterBrand            *string  `json:"newsletter_brand,omitempty" jsonschema:"Newsletter brand, for kind subscribers."`
		RegistrantsEdition         *string  `json:"registrants_edition,omitempty" jsonschema:"Event edition with its year, for kind registrants."`
		IncludeListIDs             []string `json:"include_list_ids,omitempty" jsonschema:"HubSpot list ids to send to, for kind lists, or a chosen candidate's id."`
		IncludeListNames           []string `json:"include_list_names,omitempty" jsonschema:"HubSpot list names to send to, for kind lists."`
		SuppressCurrentRegistrants *bool    `json:"suppress_current_registrants,omitempty" jsonschema:"Only when the operator says so; the server defaults it."`
		ExtraSuppressionListIDs    []string `json:"extra_suppression_list_ids,omitempty" jsonschema:"Further lists to exclude, as chosen from the server's candidates."`
		ExtraExclusionsConfirmed   *bool    `json:"extra_exclusions_confirmed,omitempty" jsonschema:"true once the operator answered the extra-exclusions question, including with none."`
	} `json:"audience,omitempty" jsonschema:"Who receives it. The standard suppressions are server-set and cannot be supplied."`
	Footer *struct {
		SentByOrg *string `json:"sent_by_org,omitempty" jsonschema:"Sending organisation on an event email's footer. Omit for the standard footer."`
	} `json:"footer,omitempty"`
	Schedule *struct {
		SendAt   *string `json:"send_at,omitempty" jsonschema:"RFC 3339 with an offset, e.g. 2026-12-15T09:00:00-08:00. Recorded, never applied."`
		Timezone *string `json:"timezone,omitempty" jsonschema:"The operator's IANA time zone."`
	} `json:"schedule,omitempty"`
	Template *struct {
		SourceEmailID *string `json:"source_email_id,omitempty" jsonschema:"HubSpot email id to clone; only from a question's candidates or the operator."`
	} `json:"template,omitempty"`
	Clear []string `json:"clear,omitempty" jsonschema:"Input fields to withdraw from earlier answers, by path, e.g. audience.include_list_names or schedule.send_at. Sending a field empty changes nothing."`
}

// EmailConfigRef names one brief's configuration.
type EmailConfigRef struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug."`
	BriefID   string `json:"brief_id" jsonschema:"The brief id from find_brief."`
}

// EmailConfigCandidateOut is one answer the server offers.
type EmailConfigCandidateOut struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

// EmailConfigQuestionOut is one open question. Relay it verbatim.
type EmailConfigQuestionOut struct {
	Field      string                    `json:"field"`
	Question   string                    `json:"question"`
	Required   bool                      `json:"required"`
	Candidates []EmailConfigCandidateOut `json:"candidates,omitempty"`
}

// EmailConfigOut is the configuration as the server holds it.
type EmailConfigOut struct {
	ID           string                   `json:"id"`
	BriefID      string                   `json:"brief_id"`
	Status       string                   `json:"status"`
	Version      int64                    `json:"version"`
	Missing      []EmailConfigQuestionOut `json:"missing"`
	Warnings     []string                 `json:"warnings"`
	Summary      []string                 `json:"summary"`
	FromName     string                   `json:"from_name,omitempty"`
	ReplyTo      string                   `json:"reply_to,omitempty"`
	Subject      string                   `json:"subject,omitempty"`
	SendTo       []string                 `json:"send_to,omitempty"`
	Mandatory    []string                 `json:"mandatory_suppressions,omitempty"`
	Extra        []string                 `json:"extra_exclusions,omitempty"`
	TemplateName string                   `json:"template,omitempty"`
	SendAt       string                   `json:"send_at,omitempty"`
	ApprovedBy   string                   `json:"approved_by,omitempty"`
	StagedJobID  string                   `json:"staged_job_id,omitempty"`
	// StagedJob is the staged draft job's outcome, read once when the configuration has a
	// staged job: how an operator recovers the draft URL after a stage whose answer was lost.
	StagedJob *StagedJobOut `json:"staged_job,omitempty"`
}

// StagedJobOut is a staged draft job's outcome as get_email_configuration reports it.
type StagedJobOut struct {
	JobStatus string   `json:"job_status"`
	DraftURL  string   `json:"draft_url,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// EmailValidationOut is validate's answer.
type EmailValidationOut struct {
	OK         bool     `json:"ok"`
	Blocking   []string `json:"blocking"`
	Count      *int     `json:"recipient_count,omitempty"`
	CountExact bool     `json:"recipient_count_exact"`
	// CountEstimate and CountReason say why a count is not exact -- an unavailable total reads
	// Exact:false, Count:0, which without the reason looks like an empty audience.
	CountEstimate *int           `json:"recipient_count_estimate,omitempty"`
	CountReason   string         `json:"recipient_count_reason,omitempty"`
	QAOverall     string         `json:"qa_overall,omitempty"`
	QAFindings    []string       `json:"qa_findings,omitempty"`
	Configuration EmailConfigOut `json:"configuration"`
}

// ApproveEmailConfigArgs is approve's input.
type ApproveEmailConfigArgs struct {
	ProjectID     string `json:"project_id" jsonschema:"Project slug."`
	BriefID       string `json:"brief_id" jsonschema:"The brief id."`
	ConfigVersion int64  `json:"config_version" jsonschema:"The version validate_email_configuration returned."`
	Confirm       bool   `json:"confirm" jsonschema:"Must be true, and only after the operator explicitly approved this configuration in the conversation."`
}

// StageEmailDraftArgs is stage's input.
type StageEmailDraftArgs struct {
	ProjectID     string `json:"project_id" jsonschema:"Project slug."`
	BriefID       string `json:"brief_id" jsonschema:"The brief id."`
	ConfigVersion int64  `json:"config_version" jsonschema:"The version approve_email_configuration returned."`
}

// StageEmailDraftOut is stage's answer.
type StageEmailDraftOut struct {
	JobID     string   `json:"job_id"`
	JobStatus string   `json:"job_status"`
	DraftURL  string   `json:"draft_url,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Error     string   `json:"error,omitempty"`
	SendAt    string   `json:"send_at,omitempty"`
	Note      string   `json:"note"`
}

// GenerateEmailCopyArgs is generate_email_copy's input.
type GenerateEmailCopyArgs struct {
	ProjectID string  `json:"project_id" jsonschema:"Project slug."`
	BriefID   string  `json:"brief_id" jsonschema:"The brief id."`
	Stage     *string `json:"stage,omitempty" jsonschema:"Override the brief's stage."`
	Variant   *string `json:"variant,omitempty" jsonschema:"Optional copy variant."`
}

// GenerateEmailCopyOut is the generated copy, with the body assembled as HTML.
type GenerateEmailCopyOut struct {
	Subject   string `json:"subject"`
	Preheader string `json:"preheader"`
	BodyHTML  string `json:"body_html"`
}

// GuidanceOut is the procedure.
type GuidanceOut struct {
	Guidance string `json:"guidance"`
}

// ─── registration ───

// RegisterReadEmailGuidance registers read_email_guidance.
func RegisterReadEmailGuidance(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolReadEmailGuidance,
		Description: "Read this FIRST when the operator describes an email in plain words. Returns the procedure for turning the instruction " +
			"into an approved HubSpot draft with the other email tools. Read-only.",
		Annotations: &mcp.ToolAnnotations{Title: "Read the email procedure", ReadOnlyHint: true},
	}, handleReadEmailGuidance)
}

func handleReadEmailGuidance(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, GuidanceOut, error) {
	out := GuidanceOut{Guidance: emailGuidance}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: emailGuidance}}}, out, nil
}

// RegisterGetEmailConfiguration registers get_email_configuration.
func RegisterGetEmailConfiguration(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolGetEmailConfig,
		Description: "Read a brief's email configuration: its status, current version, open questions, warnings and summary. " +
			"Use it after a 409 to get the current version. Read-only.",
		Annotations: &mcp.ToolAnnotations{Title: "Read an email configuration", ReadOnlyHint: true},
	}, handleGetEmailConfiguration)
}

func handleGetEmailConfiguration(ctx context.Context, _ *mcp.CallToolRequest, args EmailConfigRef) (*mcp.CallToolResult, EmailConfigOut, error) {
	var out EmailConfigOut
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolGetEmailConfig, projectID)
	defer k.done()
	res, err := c.Briefs.GetEmailConfiguration(k.ctx, &briefs.GetEmailConfigurationPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID,
	})
	if err != nil {
		return k.fail("failed to read the email configuration", err), out, nil
	}
	out = fromEmailConfig(res)
	if out.StagedJobID != "" {
		// One read, no polling: the job's state now, so a lost stage answer is recoverable here.
		sj := &StagedJobOut{JobStatus: "unknown"}
		if job, jerr := c.Briefs.GetJob(k.ctx, &briefs.GetJobPayload{BearerToken: c.bearer(), ProjectID: projectID, JobID: out.StagedJobID}); jerr == nil && job != nil {
			sj.JobStatus = job.Status
			if job.Status != "queued" && job.Status != "running" {
				sj.DraftURL, sj.Warnings, sj.Error = stageJobOutcome(job)
			}
		} else {
			sj.Error = "the staged job could not be read just now; read the configuration again"
		}
		out.StagedJob = sj
	}
	k.ok("version", out.Version)
	return jsonResult(out), out, nil
}

// RegisterResolveEmailConfiguration registers resolve_email_configuration.
func RegisterResolveEmailConfiguration(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolResolveEmailConfig,
		Description: "Resolve a brief's email configuration from what the operator stated. The server fills in what it can (template, inherited sender, " +
			"subscriber or registration lists, the mandatory standard suppressions, footer) and returns missing[] questions to relay verbatim. " +
			"Call again with each answer; earlier answers are kept, and clear withdraws one. Reads HubSpot, never writes it. Returns the configuration to draft.",
		Annotations: &mcp.ToolAnnotations{Title: "Resolve an email configuration", ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, handleResolveEmailConfiguration)
}

// RegisterValidateEmailConfiguration registers validate_email_configuration.
func RegisterValidateEmailConfiguration(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolValidateEmailConfig,
		Description: "Check the configuration without writing HubSpot: open questions, the brief's approval, every list and the template readable, " +
			"no list both sent to and excluded, the mandatory suppressions current, and staging's own pre-checks. Returns the recipient count and " +
			"an advisory audience QA. On ok it moves to validated and returns the version to approve.",
		Annotations: &mcp.ToolAnnotations{Title: "Validate an email configuration", ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, handleValidateEmailConfiguration)
}

// RegisterApproveEmailConfiguration registers approve_email_configuration.
func RegisterApproveEmailConfiguration(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolApproveEmailConfig,
		Description: "Approve the validated configuration at config_version, as the operator. Call ONLY after showing the summary and receiving the " +
			"operator's explicit yes in this conversation; confirm must be true. The approver recorded is the operator's token.",
		// Destructive so MCP clients put the call to the operator before running it: approval is
		// the step that lets stage write HubSpot, and the server cannot see who said yes.
		Annotations: &mcp.ToolAnnotations{Title: "Approve an email configuration", ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: false},
	}, handleApproveEmailConfiguration)
}

// RegisterStageEmailDraft registers stage_email_draft.
func RegisterStageEmailDraft(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolStageEmailDraft,
		Description: "Stage the APPROVED configuration as a HubSpot DRAFT: record the audience, replacing the brief's current one (it may create the standing suppression and " +
			"registrants lists), clone the template and apply sender, subject, copy, footer and lists. Never sends, never schedules. Waits up to " +
			"90 seconds for the draft URL and warnings. Not idempotent: a second call for one approval is refused.",
		// Destructive, like attach_audience_lists: staging records a new audience row that
		// replaces the brief's current one.
		Annotations: &mcp.ToolAnnotations{Title: "Stage the email draft", ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: false},
	}, handleStageEmailDraft)
}

// RegisterGenerateEmailCopy registers generate_email_copy.
func RegisterGenerateEmailCopy(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolGenerateEmailCopy,
		Description: "Generate the email's subject, preheader and body for a brief with the service's model. Pass subject, preheader " +
			"(as copy.preview_text) and body_html to resolve_email_configuration. Writes nothing.",
		Annotations: &mcp.ToolAnnotations{Title: "Generate email copy", ReadOnlyHint: true},
	}, handleGenerateEmailCopy)
}

// ─── handlers ───

func handleResolveEmailConfiguration(ctx context.Context, _ *mcp.CallToolRequest, args EmailConfigInputArgs) (*mcp.CallToolResult, EmailConfigOut, error) {
	var out EmailConfigOut
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolResolveEmailConfig, projectID)
	defer k.done()
	res, err := c.Briefs.ResolveEmailConfiguration(k.ctx, &briefs.ResolveEmailConfigurationPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID, Input: toEmailConfigInput(args),
	})
	if err != nil {
		return k.fail("failed to resolve the email configuration", err), out, nil
	}
	out = fromEmailConfig(res)
	k.ok("missing", len(out.Missing), "version", out.Version)
	return jsonResult(out), out, nil
}

func handleValidateEmailConfiguration(ctx context.Context, _ *mcp.CallToolRequest, args EmailConfigRef) (*mcp.CallToolResult, EmailValidationOut, error) {
	var out EmailValidationOut
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolValidateEmailConfig, projectID)
	defer k.done()
	res, err := c.Briefs.ValidateEmailConfiguration(k.ctx, &briefs.ValidateEmailConfigurationPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID,
	})
	if err != nil {
		return k.fail("failed to validate the email configuration", err), out, nil
	}
	out = EmailValidationOut{OK: res.OK, Blocking: append([]string{}, res.Blocking...), Configuration: fromEmailConfig(res.Configuration)}
	if res.Count != nil {
		n, est := res.Count.Count, res.Count.Estimate
		out.Count, out.CountExact = &n, res.Count.Exact
		if !res.Count.Exact {
			out.CountEstimate, out.CountReason = &est, deref(res.Count.Reason)
		}
	}
	if res.Qa != nil {
		out.QAOverall, out.QAFindings = res.Qa.Overall, res.Qa.Findings
	}
	k.ok("ok", out.OK, "blocking", len(out.Blocking))
	return jsonResult(out), out, nil
}

func handleApproveEmailConfiguration(ctx context.Context, _ *mcp.CallToolRequest, args ApproveEmailConfigArgs) (*mcp.CallToolResult, EmailConfigOut, error) {
	var out EmailConfigOut
	// Refused before any request: an approval is the operator's, and the guidance allows
	// confirm=true only on their explicit yes.
	if !args.Confirm {
		return toolError("not approved: approve_email_configuration needs confirm=true, given only after the operator explicitly approved the summary in this conversation"), out, nil
	}
	if args.ConfigVersion < 1 {
		return toolError("invalid request: config_version is required; use the version validate_email_configuration returned"), out, nil
	}
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolApproveEmailConfig, projectID)
	defer k.done()
	res, err := c.Briefs.ApproveEmailConfiguration(k.ctx, &briefs.ApproveEmailConfigurationPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID, ConfigVersion: args.ConfigVersion,
	})
	if err != nil {
		return k.fail("failed to approve the email configuration", err), out, nil
	}
	out = fromEmailConfig(res)
	k.ok("version", out.Version)
	return jsonResult(out), out, nil
}

func handleStageEmailDraft(ctx context.Context, _ *mcp.CallToolRequest, args StageEmailDraftArgs) (*mcp.CallToolResult, StageEmailDraftOut, error) {
	var out StageEmailDraftOut
	if args.ConfigVersion < 1 {
		return toolError("invalid request: config_version is required; use the version approve_email_configuration returned"), out, nil
	}
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolStageEmailDraft, projectID)
	defer k.done()
	res, err := c.Briefs.StageEmailConfiguration(k.ctx, &briefs.StageEmailConfigurationPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID, ConfigVersion: args.ConfigVersion,
	})
	if err != nil {
		// No answer is not "nothing was queued": the service may have claimed the row and queued
		// the draft job before the response was lost. Never call it a plain failure, which the
		// guidance treats as a safe re-approve; send the model to the stored outcome instead.
		if isTransportFailure(err) {
			k.fail("failed to stage the email draft", err)
			return toolError("the stage was not confirmed: no answer came back (" + transportReason(err) + "), so a draft job may or may not have been queued. " +
				"Do not approve or stage again yet: read the configuration with get_email_configuration. " + stageRecoveryGuide), out, nil
		}
		return k.fail("failed to stage the email draft", err), out, nil
	}
	out = StageEmailDraftOut{JobID: res.JobID, JobStatus: "queued", Note: res.Note}
	if res.Configuration != nil && res.Configuration.Config != nil && res.Configuration.Config.Schedule != nil {
		out.SendAt = deref(res.Configuration.Config.Schedule.SendAt)
	}
	pollStageJob(k, c, projectID, &out)
	k.ok("job_status", out.JobStatus)
	if out.Error != "" {
		// A failed or reused job is not a staged draft: report it as a failure, with the details.
		res := jsonResult(out)
		res.IsError = true
		return res, out, nil
	}
	return jsonResult(out), out, nil
}

// pollStageJob waits for the job to finish, within the call's deadline and stageJobPollLimit,
// and copies the draft's URL, warnings and error. A job still running when the wait ends is
// reported as such: the draft is still being made and the job id is how to find it.
func pollStageJob(k *call, c *Clients, projectID string, out *StageEmailDraftOut) {
	deadline := time.Now().Add(stageJobPollLimit)
	for time.Now().Before(deadline) {
		job, err := c.Briefs.GetJob(k.ctx, &briefs.GetJobPayload{BearerToken: c.bearer(), ProjectID: projectID, JobID: out.JobID})
		if err == nil && job != nil {
			out.JobStatus = job.Status
			if job.Status != "queued" && job.Status != "running" {
				out.DraftURL, out.Warnings, out.Error = stageJobOutcome(job)
				return
			}
		}
		select {
		case <-k.ctx.Done():
			return
		case <-time.After(stageJobPollInterval):
		}
	}
}

// stageRecoveryGuide is how to read the configuration after a stage whose answer was lost.
// "staged" alone does not mean queued: stage claims the row before it attaches and creates the job,
// and writes the job id last.
const stageRecoveryGuide = "If it is staged with a staged_job, the job was queued: report its status and, once finished, the draft URL. " +
	"If it is staged with no staged_job, the stage is still running or its job id was not recorded: read it again in a minute; " +
	"if it is still staged with no staged_job after ten minutes, ask the operator to check HubSpot for a draft for this brief, " +
	"and only when there is none, resolve again. If it is validated at a newer version, the stage failed before a job was queued: " +
	"show the summary and approve again only on the operator's yes. If it is still approved at the same version, nothing happened and staging again is safe."

// stageJobOutcome reads a finished staging job: the draft URL, its warnings, and the error. A
// reused draft is an error: the job handed back a draft another request created for this brief,
// the dispatcher never ran, and none of the approved configuration was applied.
func stageJobOutcome(job *briefs.JobPollResponse) (draftURL string, warnings []string, errText string) {
	for _, r := range job.Result {
		if r == nil || r.Platform != "hubspot" {
			continue
		}
		draftURL = deref(r.HubspotURL)
		warnings = append(warnings, r.Warnings...)
		if r.Error != nil {
			errText = *r.Error
		}
		if r.Reused != nil && *r.Reused {
			errText = "the job reused a HubSpot draft that already existed for this brief, so this configuration was NOT applied to it. " +
				"Check that draft in HubSpot; it holds whatever the other request wrote."
		}
	}
	if job.Error != nil && errText == "" {
		errText = *job.Error
	}
	return draftURL, warnings, errText
}

func handleGenerateEmailCopy(ctx context.Context, _ *mcp.CallToolRequest, args GenerateEmailCopyArgs) (*mcp.CallToolResult, GenerateEmailCopyOut, error) {
	var out GenerateEmailCopyOut
	c, projectID, briefID, errRes := emailConfigTarget(args.ProjectID, args.BriefID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolGenerateEmailCopy, projectID)
	defer k.done()
	res, err := c.Briefs.GenerateEmailCopy(k.ctx, &briefs.GenerateEmailCopyPayload{
		BearerToken: c.bearer(), ProjectID: projectID, BriefID: briefID, Stage: args.Stage, Variant: args.Variant,
	})
	if err != nil {
		return k.fail("failed to generate the email copy", err), out, nil
	}
	out = GenerateEmailCopyOut{Subject: res.Subject, Preheader: res.Preheader, BodyHTML: sectionsHTML(res.Sections)}
	k.ok("sections", len(res.Sections))
	return jsonResult(out), out, nil
}

// ─── helpers ───

func emailConfigTarget(projectID, briefID string) (*Clients, string, string, *mcp.CallToolResult) {
	c, errRes := clientsOrError()
	if errRes != nil {
		return nil, "", "", errRes
	}
	pid, errRes := requireProjectID(projectID)
	if errRes != nil {
		return nil, "", "", errRes
	}
	bid := strings.TrimSpace(briefID)
	if bid == "" {
		return nil, "", "", toolError("invalid request: brief_id is required; find it with find_brief")
	}
	return c, pid, bid, nil
}

func toEmailConfigInput(a EmailConfigInputArgs) *briefs.EmailConfigurationInput {
	in := &briefs.EmailConfigurationInput{Instruction: a.Instruction, Clear: a.Clear}
	if a.Sender != nil {
		in.Sender = &briefs.EmailConfigSenderInput{FromName: a.Sender.FromName, ReplyTo: a.Sender.ReplyTo}
	}
	if a.Copy != nil {
		in.Copy = &briefs.EmailConfigCopyInput{Subject: a.Copy.Subject, PreviewText: a.Copy.PreviewText, BodyHTML: a.Copy.BodyHTML}
	}
	if a.Audience != nil {
		in.Audience = &briefs.EmailConfigAudienceInput{
			Kind: a.Audience.Kind, NewsletterBrand: a.Audience.NewsletterBrand, RegistrantsEdition: a.Audience.RegistrantsEdition,
			IncludeListIds: a.Audience.IncludeListIDs, IncludeListNames: a.Audience.IncludeListNames,
			SuppressCurrentRegistrants: a.Audience.SuppressCurrentRegistrants,
			ExtraSuppressionListIds:    a.Audience.ExtraSuppressionListIDs, ExtraExclusionsConfirmed: a.Audience.ExtraExclusionsConfirmed,
		}
	}
	if a.Footer != nil {
		in.Footer = &briefs.EmailConfigFooterInput{SentByOrg: a.Footer.SentByOrg}
	}
	if a.Schedule != nil {
		in.Schedule = &briefs.EmailConfigScheduleInput{SendAt: a.Schedule.SendAt, Timezone: a.Schedule.Timezone}
	}
	if a.Template != nil {
		in.Template = &briefs.EmailConfigTemplateInput{SourceEmailID: a.Template.SourceEmailID}
	}
	return in
}

func fromEmailConfig(r *briefs.EmailConfiguration) EmailConfigOut {
	if r == nil {
		return EmailConfigOut{}
	}
	out := EmailConfigOut{
		ID: r.ID, BriefID: r.BriefID, Status: r.Status, Version: r.Version,
		Missing: []EmailConfigQuestionOut{}, Warnings: append([]string{}, r.Warnings...), Summary: append([]string{}, r.Summary...),
		ApprovedBy: deref(r.ApprovedBy), StagedJobID: deref(r.StagedJobID),
	}
	for _, q := range r.Missing {
		if q == nil {
			continue
		}
		qo := EmailConfigQuestionOut{Field: q.Field, Question: q.Question, Required: q.Required}
		for _, cand := range q.Candidates {
			if cand != nil {
				qo.Candidates = append(qo.Candidates, EmailConfigCandidateOut{ID: cand.ID, Label: cand.Label, Detail: deref(cand.Detail)})
			}
		}
		out.Missing = append(out.Missing, qo)
	}
	if cfg := r.Config; cfg != nil {
		if cfg.Sender != nil {
			out.FromName, out.ReplyTo = deref(cfg.Sender.FromName), deref(cfg.Sender.ReplyTo)
		}
		if cfg.Copy != nil {
			out.Subject = deref(cfg.Copy.Subject)
		}
		if a := cfg.Audience; a != nil {
			out.SendTo = pairNames(a.IncludeListNames, a.IncludeListIds)
			out.Mandatory = pairNames(a.MandatorySuppressionListNames, a.MandatorySuppressionListIds)
			out.Extra = pairNames(a.ExtraSuppressionListNames, a.ExtraSuppressionListIds)
		}
		if cfg.Template != nil {
			out.TemplateName = firstSet(deref(cfg.Template.Name), deref(cfg.Template.SourceEmailID))
		}
		if cfg.Schedule != nil {
			out.SendAt = deref(cfg.Schedule.SendAt)
		}
	}
	return out
}

// pairNames renders "name (id)" per list, or the ids when the names do not line up.
func pairNames(names, ids []string) []string {
	if len(names) != len(ids) {
		return ids
	}
	out := make([]string, len(ids))
	for i := range ids {
		if names[i] == "" {
			out[i] = ids[i]
			continue
		}
		out[i] = names[i] + " (" + ids[i] + ")"
	}
	return out
}

// sectionsHTML assembles generate-email-copy's sections as body HTML: an HTML section as it is,
// a text section as an escaped paragraph, a button as a link. The dispatcher sanitises and
// lays the body out when it stages it.
func sectionsHTML(sections []*briefs.EmailCopySection) string {
	var b strings.Builder
	for _, s := range sections {
		if s == nil {
			continue
		}
		switch {
		case s.HTML != nil && strings.TrimSpace(*s.HTML) != "":
			b.WriteString(*s.HTML)
		case s.URL != nil && strings.TrimSpace(*s.URL) != "":
			b.WriteString(`<p><a href="` + html.EscapeString(*s.URL) + `">` + html.EscapeString(firstSet(deref(s.Text), *s.URL)) + `</a></p>`)
		case s.Text != nil && strings.TrimSpace(*s.Text) != "":
			b.WriteString("<p>" + html.EscapeString(*s.Text) + "</p>")
		}
	}
	return b.String()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func firstSet(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
