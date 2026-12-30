// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// emailConfigStagedNote is what stage says about what it did, on every answer.
const emailConfigStagedNote = "A HubSpot DRAFT is being created. Nothing is sent or scheduled: the schedule is recorded only. " +
	"Poll the job for the draft's URL and any warnings, check the draft in HubSpot, and send it there."

// emailConfigValidation is the stored result of the last passing validate.
type emailConfigValidation struct {
	Count *audience.PreviewCount `json:"count,omitempty"`
	QA    *emailConfigQA         `json:"qa,omitempty"`
}

type emailConfigQA struct {
	Overall  string   `json:"overall"`
	Findings []string `json:"findings,omitempty"`
}

// ValidateEmailConfiguration implements briefs.Service. Reads only: it never writes HubSpot,
// and it writes the row only to record a pass (status validated, version bumped).
func (s *BriefService) ValidateEmailConfiguration(ctx context.Context, p *briefs.ValidateEmailConfigurationPayload) (*briefs.EmailConfigValidation, error) {
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	briefRepo, repo, explorer, err := s.emailConfigReady()
	if err != nil {
		return nil, err
	}
	brief, err := loadEmailConfigBrief(ctx, briefRepo, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, err
	}
	c, err := repo.GetByBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	client, err := s.emailConfigClient(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	_, _, audiences := s.wizardDeps()
	_, _, _, orch, _ := s.ready()

	b := c.Config
	a := b.Audience
	suppress := emailConfigSuppressions(a)
	var blocking []string
	block := func(format string, args ...any) { blocking = append(blocking, fmt.Sprintf(format, args...)) }

	switch {
	case c.StatusOrDefault() == model.EmailConfigStaged && c.StagedJobID != "":
		block("This configuration was already staged as a HubSpot draft; change the draft in HubSpot.")
	case c.StatusOrDefault() == model.EmailConfigStaged:
		// A stage that claimed the row but never recorded a job: its release failed too.
		block("A stage of this configuration did not finish. Check HubSpot for a draft; if there is none, resolve the configuration again.")
	}
	_, campaigns, _, _, _ := s.ready()
	if msg := emailConfigExistingDraft(ctx, campaigns, p.ProjectID, p.BriefID); msg != "" && c.StatusOrDefault() != model.EmailConfigStaged {
		block("%s", msg)
	}
	for _, q := range c.Missing {
		if q.Required {
			block("Unanswered: %s", q.Question)
		}
	}
	if brief.Status != model.BriefApproved {
		block("The brief is %s, not approved; approve the brief first.", brief.Status)
	}
	if msg := emailConfigBasisChanged(c, brief); msg != "" {
		block("%s", msg)
	}
	if b.Template.SourceEmailID == "" {
		block("No template email is set.")
	} else if e, gerr := client.GetEmail(ctx, b.Template.SourceEmailID); gerr != nil || e == nil {
		block("The template email %s could not be read in HubSpot.", b.Template.SourceEmailID)
	}
	if b.Sender.FromName == "" || b.Sender.ReplyTo == "" {
		block("The sender's name and reply-to address are both required.")
	}
	if b.Copy.Subject == "" {
		block("The subject line is empty.")
	}
	if len(a.IncludeListIDs) == 0 {
		block("No send list is set.")
	}
	if overlap := intersect(a.IncludeListIDs, suppress); len(overlap) > 0 {
		block("These lists are both sent to and excluded: %s.", strings.Join(overlap, ", "))
	}
	if len(a.MandatorySuppressionListIDs) == 0 {
		block("No mandatory suppression list was found; the standard suppressions must apply to every send.")
	}

	// Every list must still exist and be readable, read in describe's batch size. The live names
	// are kept for the checks below: a stored name can be just the id, when resolve's read of the
	// list failed.
	liveName := map[string]string{}
	if ids := audience.UniqueIDs(append(append([]string{}, a.IncludeListIDs...), suppress...)); len(ids) > 0 {
		descs, derr := describeListsBatched(ctx, explorer, p.ProjectID, ids)
		if derr != nil {
			block("The lists could not be read from HubSpot just now; retry validate.")
		} else {
			found := map[string]bool{}
			var notContacts []string
			for _, d := range descs {
				found[d.ListID] = listReadable(d)
				if listReadable(d) {
					liveName[d.ListID] = d.Name
					if d.NotContactList() {
						notContacts = append(notContacts, d.ListID)
					}
				}
			}
			var gone []string
			for _, id := range ids {
				if !found[id] {
					gone = append(gone, id)
				}
			}
			if len(gone) > 0 {
				block("These lists are missing or unreadable in HubSpot: %s. Resolve the configuration again.", strings.Join(gone, ", "))
			}
			// Attach-existing refuses these too, but only after stage has claimed the approval.
			if len(notContacts) > 0 {
				block("These lists are not contact lists, so an email can neither send to nor exclude them: %s. Choose other lists and resolve the configuration again.", strings.Join(notContacts, ", "))
			}
		}
	}

	// The mandatory set must be today's standard set: a standard list created or rebuilt since
	// resolve (they are rebuilt per quarter) would otherwise be missing from the send.
	eventName := ""
	if brief.DeliveryType != model.DeliveryNewsletter {
		if d, derr := decodeEmailCopyEventDetails(brief.EventDetails); derr == nil {
			eventName = strings.TrimSpace(d.EventName)
		}
	}
	if msg := emailConfigMandatoryGap(ctx, explorer, p.ProjectID, a.MandatorySuppressionListIDs); msg != "" {
		block("%s", msg)
	}
	if msg := emailConfigPortalMismatch(ctx, client, c.Config.PortalID); msg != "" {
		block("%s", msg)
	}

	if len(a.IncludeListIDs) > 0 {
		if serr := emailConfigStandingCheck(ctx, client, p.ProjectID, a.IncludeListIDs, suppress); serr != nil {
			block("%s", emailConfigErrText(serr))
		}
		// A current-registrants list sent to by name must select exactly this edition's
		// registrations, in today's filter shape: anyone can create a list under that name, and
		// an older equality filter misses registrants of a co-located edition. The exclusion path
		// verifies this at attach (verifyRegistrantsList); a send list never reaches it.
		if a.RegistrantsEdition != "" {
			name := audience.CurrentRegistrantsName(a.RegistrantsEdition)
			for _, id := range a.IncludeListIDs {
				// The live name, never the stored one (which can be just the id). A list that could
				// not be read is already blocked above.
				if !strings.EqualFold(strings.TrimSpace(liveName[id]), name) {
					continue
				}
				l, gerr := client.GetList(ctx, id)
				switch {
				case gerr != nil:
					block("The %q list could not be read from HubSpot just now; validate again.", name)
				case !audience.RegistrantsListMatches(l.FilterBranch, a.RegistrantsEdition):
					block("The list %q does not select exactly the registrants of %s. Choose another send list.", name, a.RegistrantsEdition)
				case !audience.RegistrantsFilterIsCurrentShape(l.FilterBranch, a.RegistrantsEdition):
					block("The list %q uses an older filter that can miss registrants of a co-located edition. Send to the edition's registration list instead, or choose another list.", name)
				}
			}
		}
		// Stage adds the edition's current-registrants exclusion on attach, which refuses a send
		// list it would also exclude; catch it here, before an approval is spent on it.
		if a.SuppressCurrentRegistrants && a.RegistrantsEdition != "" {
			name := audience.CurrentRegistrantsName(a.RegistrantsEdition)
			rows, rerr := explorer.SearchLists(ctx, p.ProjectID, name)
			if rerr != nil {
				block("The %q list could not be checked in HubSpot just now; validate again.", name)
			} else {
				for _, row := range exactNameMatches(rows, name) {
					if slices.Contains(a.IncludeListIDs, row.ListID) {
						block("The send lists include %q, which this email also excludes as the edition's current registrants. Choose other send lists, or set audience.suppress_current_registrants to false.", name)
					}
				}
			}
		}
	}
	// A built audience from an earlier attach must be in this portal; staging would refuse it.
	if audiences != nil {
		if _, _, portal, aerr := resolveWizardAudience(ctx, audiences, p.ProjectID, p.BriefID); aerr == nil {
			if perr := assertWizardPortal(ctx, client, portal); perr != nil {
				block("%s", emailConfigErrText(perr))
			}
		}
	}
	// The pre-create checks staging runs, on the config staging will send. Only meaningful once
	// the brief is approved (CreateCampaigns refuses before them otherwise).
	if orch != nil && brief.Status == model.BriefApproved && len(blocking) == 0 {
		cfg := marshalAny(emailConfigCreateConfig(c))
		if perr := orch.PreflightCreate(model.WithCreatePreflightBrief(ctx, brief), p.ProjectID, []model.Provider{model.ProviderHubSpot}, cfg); perr != nil {
			block("%s", emailConfigErrText(mapBriefErr(perr)))
		}
		if perr := orch.PreflightCreateBrief(ctx, p.ProjectID, []model.Provider{model.ProviderHubSpot}, brief, cfg); perr != nil {
			block("%s", emailConfigErrText(mapBriefErr(perr)))
		}
	}

	// Advisory: how many people, and the audience QA. Neither blocks.
	var v emailConfigValidation
	if len(a.IncludeListIDs) > 0 {
		if pc, cerr := explorer.PreviewCount(ctx, p.ProjectID, a.IncludeListIDs); cerr == nil {
			v.Count = &pc
		}
		if len(a.IncludeListIDs) == 1 {
			if qa, qerr := explorer.RunQA(ctx, p.ProjectID, a.IncludeListIDs[0], eventName, brief.Stage, false, false, suppress); qerr == nil && qa != nil && !qa.NeedsDisambiguation {
				v.QA = &emailConfigQA{Overall: string(qa.Overall)}
				for _, f := range qa.Findings {
					v.QA.Findings = append(v.QA.Findings, f.Message)
				}
			}
		}
	}

	out := &briefs.EmailConfigValidation{OK: len(blocking) == 0, Blocking: append([]string{}, blocking...)}
	if v.Count != nil {
		out.Count = &briefs.EmailConfigCount{Exact: v.Count.Exact, Count: v.Count.Count, Estimate: v.Count.Estimate, Reason: optStr(v.Count.Reason)}
	}
	if v.QA != nil {
		out.Qa = &briefs.EmailConfigQa{Overall: v.QA.Overall, Findings: v.QA.Findings}
	}
	if !out.OK {
		out.Configuration = emailConfigResult(c)
		return out, nil
	}
	raw, _ := json.Marshal(v)
	c.Validation = raw
	c.Status = model.EmailConfigValidated
	c.ApprovedAt, c.ApprovedBy, c.ApprovedVersion = nil, nil, nil
	c.UpdatedBy = attributedActor(ctx, "validate email configuration")
	saved, uerr := repo.Update(ctx, c, c.Version)
	if uerr != nil {
		return nil, mapEmailConfigErr(uerr)
	}
	out.Configuration = emailConfigResult(saved)
	return out, nil
}

// emailConfigJobRecordAttempts and emailConfigJobRecordBackoff bound the retry of recording a
// stage's job id once the job exists.
const (
	emailConfigJobRecordAttempts = 3
	emailConfigJobRecordBackoff  = 200 * time.Millisecond
)

// StageEmailConfiguration implements briefs.Service: the ONLY path from a configuration to
// HubSpot writes, and only from an approved one at the echoed version. It claims the row
// (status staged) before writing anything, so two concurrent stages cannot create two drafts.
func (s *BriefService) StageEmailConfiguration(ctx context.Context, p *briefs.StageEmailConfigurationPayload) (*briefs.EmailConfigStaged, error) {
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	briefRepo, repo, _, err := s.emailConfigReady()
	if err != nil {
		return nil, err
	}
	_, _, attacher := s.emailConfigDeps()
	if attacher == nil {
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the email configuration cannot record an audience in this deployment"}
	}
	brief, err := loadEmailConfigBrief(ctx, briefRepo, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, err
	}
	c, err := repo.GetByBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	if c.Version != p.ConfigVersion {
		return nil, mapEmailConfigErr(domain.ErrStaleEmailConfiguration)
	}
	// Re-checked before the claim and every HubSpot write: editing the brief after validate
	// returns it to draft without touching this configuration, and create-campaigns would only
	// refuse it after attach had already created or grown lists and replaced the brief's audience.
	if brief.Status != model.BriefApproved {
		return nil, &briefs.ConflictError{Code: "409", Message: fmt.Sprintf(
			"the brief is %s, not approved; approve the brief again, then validate and approve this configuration", brief.Status)}
	}
	if msg := emailConfigBasisChanged(c, brief); msg != "" {
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	// The approval must be of the version just before this one (approve bumps it once). Anything
	// else means the row moved after approval -- a released stage, say -- and was never approved
	// again.
	if c.StatusOrDefault() != model.EmailConfigApproved || c.ApprovedVersion == nil || *c.ApprovedVersion != c.Version-1 {
		return nil, &briefs.ConflictError{Code: "409", Message: fmt.Sprintf(
			"only an approved configuration can be staged; this one is %s", c.StatusOrDefault())}
	}

	_, campaigns, _, _, _ := s.ready()
	if msg := emailConfigExistingDraft(ctx, campaigns, p.ProjectID, p.BriefID); msg != "" {
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	// Re-checked here, strictly, before any write: the standard lists or the project's portal
	// can change between validate and stage, and attach-existing would take an incomplete
	// standard set as a deliberate partial selection.
	client, cerr := s.emailConfigClient(ctx, p.ProjectID)
	if cerr != nil {
		return nil, cerr
	}
	if msg := emailConfigPortalMismatch(ctx, client, c.Config.PortalID); msg != "" {
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	_, explorer, _ := s.emailConfigDeps()
	if msg := emailConfigMandatoryGap(ctx, explorer, p.ProjectID, c.Config.Audience.MandatorySuppressionListIDs); msg != "" {
		return nil, &briefs.ConflictError{Code: "409", Message: msg + " Validate and approve it again after resolving."}
	}
	// The standing list can grow to cover a send list after validate; dispatch would then refuse
	// the job asynchronously, after attach had replaced the audience and the row was staged.
	if serr := emailConfigStandingCheck(ctx, client, p.ProjectID, c.Config.Audience.IncludeListIDs, emailConfigSuppressions(c.Config.Audience)); serr != nil {
		return nil, &briefs.ConflictError{Code: "409", Message: emailConfigErrText(serr) + " Resolve, validate and approve it again."}
	}

	// Claim. A second stage holding the same version now gets 409 rather than a second draft.
	actor := attributedActor(ctx, "stage email configuration")
	// A new stage starts with no job: a previous stage's job id must not survive the claim, or
	// resolve's "stage in progress" guard (staged with no job id) would not see this one.
	c.Status, c.UpdatedBy = model.EmailConfigStaged, actor
	c.StagedJobID, c.StagedAt = "", nil
	claimed, err := repo.Update(ctx, c, c.Version)
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	// The release and the job-id bookkeeping run on a context the caller cannot cancel: a caller
	// that disconnects mid-stage cancels the attach or the job start, and a write on that same
	// context would then fail too, stranding the row as staged with no draft behind it.
	bookkeeping := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	}
	release := func(cause error) error {
		// Back to validated, not approved: the claim and this release each moved the version,
		// so the earlier approval no longer names the row, and a human approves again.
		claimed.Status = model.EmailConfigValidated
		claimed.ApprovedAt, claimed.ApprovedBy, claimed.ApprovedVersion = nil, nil, nil
		bctx, cancel := bookkeeping()
		defer cancel()
		if _, rerr := repo.Update(bctx, claimed, claimed.Version); rerr != nil {
			slog.ErrorContext(ctx, "could not release a failed email-configuration stage; resolve the configuration again to retry",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "error", safeErrSummary(rerr))
		}
		return cause
	}

	a := claimed.Config.Audience
	attach := &explore.AudienceAttachExistingInput{
		BriefID:            p.BriefID,
		IncludeListIds:     a.IncludeListIDs,
		SuppressionListIds: emailConfigSuppressions(a),
	}
	if a.SuppressCurrentRegistrants && a.RegistrantsEdition != "" {
		attach.CurrentRegistrantsEvents = []string{a.RegistrantsEdition}
	}
	if summary := strings.Join(namesOrIDs(a.IncludeListNames, a.IncludeListIDs), ", "); summary != "" {
		attach.InclusionSummary = &summary
	}
	recorded, aerr := attacher.AttachExistingAudience(ctx, &explore.AttachExistingAudiencePayload{
		BearerToken: p.BearerToken, ProjectID: p.ProjectID, Attach: attach,
	})
	if aerr != nil {
		return nil, release(&briefs.ConflictError{Code: "409", Message: "the audience could not be recorded: " + emailConfigErrText(aerr)})
	}
	if recorded == nil || recorded.Audience == nil || recorded.Audience.ID == "" {
		// Without the recorded row the job cannot be bound to it, and would send to whatever the
		// brief's newest audience is when it runs.
		return nil, release(&briefs.ConflictError{Code: "409", Message: "the audience was attached but its record was not returned; approve it again to retry"})
	}
	createConfig := emailConfigCreateConfig(claimed)
	hc := createConfig["hubspotConfig"].(map[string]any)
	hc["expectedAudienceId"], hc["expectedAudienceVersion"] = recorded.Audience.ID, recorded.Audience.Version

	// Fresh only: an ordinary create landing since the existing-draft check above would otherwise
	// have its draft handed back as this job's success, with none of this configuration in it (#783).
	job, cerr := s.createCampaigns(ctx, &briefs.CreateCampaignsPayload{
		BearerToken: p.BearerToken,
		ProjectID:   p.ProjectID,
		BriefID:     p.BriefID,
		Input: &briefs.CampaignCreateInput{
			Platforms: []string{string(model.ProviderHubSpot)},
			Config:    createConfig,
		},
	}, true)
	if cerr != nil {
		return nil, release(cerr)
	}

	now := s.now().UTC()
	claimed.StagedJobID, claimed.StagedAt = job.JobID, &now
	bctx, cancel := bookkeeping()
	defer cancel()
	// The job id is the row's only reference to the live job, so a transient failure to record
	// it is retried rather than dropped. A stale-version failure is not retried: something else
	// moved the row, and only a human should decide what it now means.
	var saved *model.EmailConfiguration
	var uerr error
	for attempt := range emailConfigJobRecordAttempts {
		if attempt > 0 {
			select {
			case <-bctx.Done():
			case <-time.After(time.Duration(attempt) * emailConfigJobRecordBackoff):
			}
		}
		saved, uerr = repo.Update(bctx, claimed, claimed.Version)
		if uerr == nil || errors.Is(uerr, domain.ErrStaleEmailConfiguration) || bctx.Err() != nil {
			break
		}
	}
	if uerr != nil {
		// The job exists and will create the draft. Never tell the caller to retry (that would
		// stage a second draft): answer with the job and say the id was not recorded. A later
		// resolve cannot lead to a second draft either: validate and stage refuse a brief that
		// already has a HubSpot campaign, and create-campaigns is idempotent per brief.
		slog.ErrorContext(ctx, "email configuration staged but its job id could not be recorded",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "job_id", job.JobID, "error", safeErrSummary(uerr))
		out := emailConfigResult(claimed)
		return &briefs.EmailConfigStaged{JobID: job.JobID, Configuration: out,
			Note: emailConfigStagedNote + " The job id could not be recorded on the configuration, so keep this job id: it is the only reference to the draft's job."}, nil
	}
	slog.InfoContext(ctx, "staged email configuration as a hubspot draft",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "job_id", job.JobID, "config_version", p.ConfigVersion)
	return &briefs.EmailConfigStaged{JobID: job.JobID, Configuration: emailConfigResult(saved), Note: emailConfigStagedNote}, nil
}

// emailConfigExistingDraft explains why a brief that already has a live HubSpot campaign cannot
// be staged from a configuration: create-campaigns without new_version is idempotent per brief
// and platform, so it would hand back that draft and apply none of this configuration -- a
// success that changed nothing. Empty when the brief has no HubSpot campaign. A read failure is
// reported as blocking too: guessing "none" would allow exactly that silent reuse.
func emailConfigExistingDraft(ctx context.Context, campaigns domain.CampaignRepository, projectID, briefID string) string {
	if campaigns == nil {
		return ""
	}
	camp, err := campaigns.GetCampaignByPlatform(ctx, projectID, briefID, model.ProviderHubSpot, "")
	switch {
	case errors.Is(err, domain.ErrNotFound) || (err == nil && camp == nil):
		return ""
	case err != nil:
		return "Whether this brief already has a HubSpot draft could not be read; retry."
	}
	return fmt.Sprintf("This brief already has a HubSpot draft (email %s). Staging again would reuse that draft and apply none "+
		"of this configuration; change the draft in HubSpot, or configure a new brief.", firstNonEmpty(camp.PlatformCampaignID, camp.ID))
}

// emailConfigMandatoryGap names the standard suppression lists HubSpot now has that the stored
// mandatory set lacks, or why it could not tell. Empty when the stored set covers today's.
func emailConfigMandatoryGap(ctx context.Context, explorer EmailConfigExplorer, projectID string, mandatory []string) string {
	if explorer == nil {
		return "The standard suppression lists cannot be checked in this deployment."
	}
	// The strict read: a failed search is an error here, never a list that silently drops out of
	// the comparison.
	rows, err := explorer.StrictStandardSuppressions(ctx, projectID)
	if err != nil {
		return "The standard suppression lists could not all be read from HubSpot; retry."
	}
	var stale []string
	for _, row := range rows {
		if row.Category == audience.SuppressionCategoryStandard && row.ListID != "" && !slices.Contains(mandatory, row.ListID) {
			stale = append(stale, firstNonEmpty(row.Name, row.ListID))
		}
	}
	if len(stale) > 0 {
		return fmt.Sprintf("The mandatory suppressions are out of date (now also %s); resolve the configuration again.", strings.Join(stale, ", "))
	}
	return ""
}

// emailConfigPortalMismatch refuses ids resolved in one portal being used in another. Fails
// closed: an unreadable portal is not a match. Empty when the portals agree.
func emailConfigPortalMismatch(ctx context.Context, client HubSpotWizardClient, resolvedIn string) string {
	if strings.TrimSpace(resolvedIn) == "" {
		return "This configuration does not record which HubSpot portal it was resolved in; resolve it again."
	}
	current, err := client.AuthenticatedPortalID(ctx)
	if err != nil || strings.TrimSpace(current) == "" {
		return "Could not confirm which HubSpot portal this project uses; retry."
	}
	if strings.TrimSpace(current) != strings.TrimSpace(resolvedIn) {
		return fmt.Sprintf("This configuration was resolved in HubSpot portal %s, but the project now uses portal %s; its template and list ids name other resources there. Resolve it again.", resolvedIn, current)
	}
	return ""
}

// emailConfigCreateConfig is the campaign-creation config staging sends -- the same shape the
// UI's stage request carries, plus the sender. Validate preflights exactly this.
func emailConfigCreateConfig(c *model.EmailConfiguration) map[string]any {
	b := c.Config
	hc := map[string]any{
		"sourceEmailId": b.Template.SourceEmailID,
		"subject":       b.Copy.Subject,
		"previewText":   b.Copy.PreviewText,
		"bodyHtml":      b.Copy.BodyHTML,
		"fromName":      b.Sender.FromName,
		"replyTo":       b.Sender.ReplyTo,
	}
	if b.Footer.Mode == model.FooterSentByOrg && b.Footer.SentByOrg != "" {
		hc["sentByOrg"] = b.Footer.SentByOrg
	}
	return map[string]any{"hubspotConfig": hc}
}

// emailConfigSuppressions is every list the send excludes: mandatory first, then extras.
func emailConfigSuppressions(a model.EmailConfigAudience) []string {
	return audience.UniqueIDs(append(append([]string{}, a.MandatorySuppressionListIDs...), a.ExtraSuppressionListIDs...))
}

func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) && !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// emailConfigErrText is the operator-facing text of a typed Goa error, or a generic line for anything
// else: a raw error string can carry an upstream body. Every generated error type here is
// {Code, Message}, so the message is read by field rather than per type.
func emailConfigErrText(err error) string {
	var named interface{ GoaErrorName() string }
	if errors.As(err, &named) {
		v := reflect.ValueOf(named)
		if v.Kind() == reflect.Pointer && !v.IsNil() {
			if f := v.Elem().FieldByName("Message"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
				return f.String()
			}
		}
	}
	return "an upstream check could not be completed"
}

// emailConfigStandingListID is the id of the project's standing suppression list, or "" when it
// does not exist yet (attach creates it). A failed lookup is an error, never "none".
func emailConfigStandingListID(ctx context.Context, client HubSpotWizardClient, projectID string) (string, error) {
	name := audience.StandardSuppressionName(projectID)
	lists, err := client.SearchLists(ctx, name)
	if err != nil {
		slog.WarnContext(ctx, "email configuration could not look up the standing suppression list", "error", safeErrSummary(err))
		return "", &briefs.ConnServiceUnavailableError{Code: "503",
			Message: "the project's standing suppression list could not be looked up; validate again"}
	}
	for _, l := range lists {
		if strings.EqualFold(strings.TrimSpace(l.Name), name) {
			return l.ListID, nil
		}
	}
	return "", nil
}

// emailConfigStandingCheck runs the standing-list-covers-a-send-list check on the exclusions
// attach-existing will actually apply: the configuration's own plus the project's standing list,
// which replaces the standard lists on attach. Validate and stage both run it.
func emailConfigStandingCheck(ctx context.Context, client HubSpotWizardClient, projectID string, sendIDs, suppress []string) error {
	standing, err := emailConfigStandingListID(ctx, client, projectID)
	if err != nil {
		return err
	}
	return wizardStandingCoversSendList(ctx, client, projectID, sendIDs, appendNonEmpty(suppress, standing))
}

// appendNonEmpty returns ids plus id when id is set, without changing ids.
func appendNonEmpty(ids []string, id string) []string {
	out := append([]string(nil), ids...)
	if id != "" {
		out = append(out, id)
	}
	return out
}
