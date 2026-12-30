// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// The natural-language email configuration (Phase B of the campaign MCP): one brief's sender,
// copy, audience, suppressions, footer, schedule and template, resolved deterministically from
// what a connected model extracted from the operator's words, validated, approved by a human
// and staged as a HubSpot DRAFT. The lifecycle is in model.EmailConfigStatus; the routes are in
// design/brief_email_config.go; the architecture note is
// docs/knowledge/architecture/email-configuration.md.

// EmailConfigExplorer is the slice of the audience-builder explorer the email configuration
// reads. AudienceExplorer satisfies it; the narrow interface keeps the test fakes small.
type EmailConfigExplorer interface {
	SearchLists(ctx context.Context, projectID, query string) ([]audience.ListRow, error)
	// OptionalSuppressionLists is the brand's and the event's own lists only; the standard set comes
	// from StrictStandardSuppressions.
	OptionalSuppressionLists(ctx context.Context, projectID, brandShort, eventName string) ([]audience.SuppressionRow, error)
	LastSent(ctx context.Context, projectID, eventName, brandShort string, limit int) ([]audience.LastSentEmail, error)
	BrandNewsletters(ctx context.Context, projectID, brand string, limit int) ([]audience.LastSentEmail, error)
	NewsletterBrands(ctx context.Context, projectID string) ([]audience.NewsletterBrand, error)
	PreviewCount(ctx context.Context, projectID string, listIDs []string) (audience.PreviewCount, error)
	DescribeLists(ctx context.Context, projectID string, listIDs []string) ([]audience.ListDescription, error)
	RunQA(ctx context.Context, projectID, listRef, eventName, stage string, targetsEU, targetsCA bool, sendSuppressionIDs []string) (*audience.QaOutcome, error)
	// StrictStandardSuppressions is the mandatory set's read: a failed search is an error, and an
	// empty ListID means the term was searched and not found. The dispatch explorer has it; the
	// audience builder's lenient SuppressionLists does not make that distinction.
	StrictStandardSuppressions(ctx context.Context, projectID string) ([]audience.SuppressionRow, error)
}

// EmailConfigAttacher records a brief's audience from existing lists -- the audience builder's
// attach-existing, which also creates or grows the standing suppression and registrants lists.
// *AudienceExploreService satisfies it.
type EmailConfigAttacher interface {
	AttachExistingAudience(ctx context.Context, p *explore.AttachExistingAudiencePayload) (*explore.AudienceAttachExistingResult, error)
}

// EmailConfigAudiences is the audience builder as the email configuration uses it: its
// explorer for reads and its attach-existing for staging. *AudienceExploreService satisfies it.
// The explorer is fetched on every call rather than captured, because on the cold-start path it
// is bound to the audience-builder service after the brief service is wired.
type EmailConfigAudiences interface {
	EmailConfigAttacher
	// EmailConfigExplorer returns the bound explorer, or nil while none is.
	EmailConfigExplorer() EmailConfigExplorer
}

// EmailConfigExplorer implements EmailConfigAudiences.
func (s *AudienceExploreService) EmailConfigExplorer() EmailConfigExplorer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// The explorer must also offer the strict standard-suppression read; one that does not cannot
	// back the email configuration, which then answers 503 rather than read the mandatory set
	// leniently.
	e, ok := s.explorer.(EmailConfigExplorer)
	if s.explorer == nil || !ok {
		return nil // a nil interface, not an interface holding a nil explorer
	}
	return e
}

// SetEmailConfigBackend late-binds the email configuration's collaborators, from the one place
// the container binds every brief collaborator (bindBriefLiveBackends). A nil repository or
// audience builder leaves the routes answering 503. The HubSpot client resolver and the
// audience repository are the wizard's (SetWizardBackend).
func (s *BriefService) SetEmailConfigBackend(repo domain.EmailConfigRepository, audiences EmailConfigAudiences) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emailConfigs = repo
	s.emailConfigAudiences = audiences
}

// EmailConfigRepoIsSet reports whether the repository was bound, for the container test that
// pins both startup paths (as WizardSessionRepoIsSet does).
func (s *BriefService) EmailConfigRepoIsSet() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.emailConfigs != nil
}

func (s *BriefService) emailConfigDeps() (domain.EmailConfigRepository, EmailConfigExplorer, EmailConfigAttacher) {
	s.mu.RLock()
	repo, audiences := s.emailConfigs, s.emailConfigAudiences
	s.mu.RUnlock()
	if audiences == nil {
		return repo, nil, nil
	}
	return repo, audiences.EmailConfigExplorer(), audiences
}

// emailConfigReady returns the brief and configuration repositories and the explorer, or the
// typed 503. Availability-neutral wording, like wizardReady: in cold-start mode the capability
// is configured and simply not bound yet.
func (s *BriefService) emailConfigReady() (domain.BriefRepository, domain.EmailConfigRepository, EmailConfigExplorer, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, nil, nil, err
	}
	repo, explorer, _ := s.emailConfigDeps()
	if repo == nil || explorer == nil {
		return nil, nil, nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the email configuration is unavailable"}
	}
	return briefRepo, repo, explorer, nil
}

// loadEmailConfigBrief reads the brief (active, this project's) and refuses a brief that is not
// an email or a newsletter: no other delivery type stages a HubSpot marketing email.
func loadEmailConfigBrief(ctx context.Context, briefRepo domain.BriefRepository, projectID, briefID string) (*model.CampaignBrief, error) {
	brief, err := briefRepo.GetBrief(ctx, projectID, briefID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	if brief.DeliveryType != model.DeliveryEmail && brief.DeliveryType != model.DeliveryNewsletter {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf(
			"an email configuration needs an email or newsletter brief; this brief is %s", brief.DeliveryType)}
	}
	return brief, nil
}

// mapEmailConfigErr adds the configuration's stale sentinel to mapBriefErr's classification.
func mapEmailConfigErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrStaleEmailConfiguration) {
		return &briefs.ConflictError{
			Code:    "409",
			Message: "this email configuration changed since it was read; read it again and retry with its current version",
		}
	}
	return mapBriefErr(err)
}

// emailConfigBriefBasis fingerprints the brief fields resolve chooses the template and lists
// from: the delivery type, the stage, and the event name, dates, newsletter brand and first
// reference email (resolve reads only the first). An edit to anything else in decodable details
// (speakers, location, the registration URL) leaves the configuration standing; undecodable
// details are hashed whole, so there any edit voids it, which fails closed. The brief's version is not used: approving the brief
// bumps it, and the normal flow resolves before the brief is approved.
func emailConfigBriefBasis(b *model.CampaignBrief) string {
	if b == nil {
		return ""
	}
	h := sha256.New()
	d, derr := decodeEmailCopyEventDetails(b.EventDetails)
	if derr != nil {
		// Undecodable details: any change to them still counts.
		h.Write([]byte(string(b.DeliveryType) + "\x00" + b.Stage + "\x00"))
		h.Write(b.EventDetails)
		return hex.EncodeToString(h.Sum(nil))
	}
	firstReference := ""
	if len(d.ReferenceEmailIDs) > 0 {
		firstReference = strings.TrimSpace(d.ReferenceEmailIDs[0])
	}
	read, _ := json.Marshal(struct {
		DeliveryType, Stage, EventName, StartDate, Dates, NewsletterBrand, FirstReferenceEmailID string
	}{string(b.DeliveryType), b.Stage, strings.TrimSpace(d.EventName), strings.TrimSpace(d.StartDate),
		strings.TrimSpace(d.Dates), strings.TrimSpace(d.NewsletterBrand), firstReference})
	h.Write(read)
	return hex.EncodeToString(h.Sum(nil))
}

// emailConfigBasisChanged is the message for a configuration whose brief details changed since
// resolve, or "" when they did not. A row with no fingerprint (resolved by an image that predates
// it) fails closed: it was never bound to the brief.
func emailConfigBasisChanged(c *model.EmailConfiguration, b *model.CampaignBrief) string {
	if c == nil {
		return ""
	}
	if c.Config.BriefBasis == "" {
		return "this configuration predates binding to the brief's details; resolve it again"
	}
	if c.Config.BriefBasis != emailConfigBriefBasis(b) {
		return "the brief's details changed since this configuration was resolved; resolve it again so the template and lists follow the brief"
	}
	return ""
}

// emailConfigClient is the project's HubSpot client for the email configuration, refused on the
// LF-wide fallback connection. HubSpot's email namespace is portal-wide and the project only
// chose the CONNECTION, so on the shared row a stated or inherited template can be another
// project's sent email, whose sender and reply-to would be read back and cloned into this
// project's draft. The wizard refuses the same reads for the same reason (HubSpotClientResolver).
func (s *BriefService) emailConfigClient(ctx context.Context, projectID string) (HubSpotWizardClient, error) {
	client, fromSystem, err := s.wizardHubSpotClient(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if fromSystem {
		slog.InfoContext(ctx, "email configuration refused: only the shared LF HubSpot connection is available", "project_id", projectID)
		return nil, &briefs.ConflictError{Code: "409",
			Message: "this project has no HubSpot connection of its own; an email configuration reads and clones emails, which the shared LF connection cannot do without reaching other projects' emails"}
	}
	return client, nil
}

// GetEmailConfiguration implements briefs.Service.
func (s *BriefService) GetEmailConfiguration(ctx context.Context, p *briefs.GetEmailConfigurationPayload) (*briefs.EmailConfiguration, error) {
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	briefRepo, repo, _, err := s.emailConfigReady()
	if err != nil {
		return nil, err
	}
	// The brief is read first so a configuration of a deleted (archived) brief is not served:
	// its row survives the soft delete, scrubbed.
	if _, err := loadEmailConfigBrief(ctx, briefRepo, p.ProjectID, p.BriefID); err != nil {
		return nil, err
	}
	c, err := repo.GetByBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, &briefs.NotFoundError{Code: "404", Message: "this brief has no email configuration yet; resolve one first"}
		}
		return nil, mapEmailConfigErr(err)
	}
	return emailConfigResult(c), nil
}

// ApproveEmailConfiguration implements briefs.Service. The approver is the caller's token: the
// payload has no field that could name anyone else.
func (s *BriefService) ApproveEmailConfiguration(ctx context.Context, p *briefs.ApproveEmailConfigurationPayload) (*briefs.EmailConfiguration, error) {
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	briefRepo, repo, _, err := s.emailConfigReady()
	if err != nil {
		return nil, err
	}
	brief, err := loadEmailConfigBrief(ctx, briefRepo, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, err
	}
	// As validate and stage require: a brief edited after validate is back in draft, and a
	// configuration approved against it would read as approved while its brief is not.
	if brief.Status != model.BriefApproved {
		return nil, &briefs.ConflictError{Code: "409", Message: fmt.Sprintf(
			"the brief is %s, not approved; approve the brief again, then validate this configuration", brief.Status)}
	}
	c, err := repo.GetByBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	if c.Version != p.ConfigVersion {
		return nil, mapEmailConfigErr(domain.ErrStaleEmailConfiguration)
	}
	if c.StatusOrDefault() != model.EmailConfigValidated {
		return nil, &briefs.ConflictError{Code: "409", Message: fmt.Sprintf(
			"only a validated configuration can be approved; this one is %s. Validate it first", c.StatusOrDefault())}
	}
	if msg := emailConfigBasisChanged(c, brief); msg != "" {
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	approver := attributedActor(ctx, "approve email configuration")
	if approver == nil {
		// An approval nobody can be named for is not an approval.
		return nil, &briefs.UnauthorizedError{Code: "401", Message: "approving an email configuration needs an authenticated caller", WwwAuthenticate: bearerChallenge}
	}
	now := s.now().UTC()
	v := c.Version
	c.Status = model.EmailConfigApproved
	c.ApprovedAt, c.ApprovedBy, c.ApprovedVersion = &now, approver, &v
	c.UpdatedBy = approver
	out, err := repo.Update(ctx, c, c.Version)
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	return emailConfigResult(out), nil
}

// emailConfigResult renders a stored configuration for the API, with its summary lines.
func emailConfigResult(c *model.EmailConfiguration) *briefs.EmailConfiguration {
	b := c.Config
	out := &briefs.EmailConfiguration{
		ID:          c.ID,
		BriefID:     c.BriefID,
		Status:      string(c.StatusOrDefault()),
		Version:     c.Version,
		Instruction: optStr(c.Instruction),
		Config: &briefs.EmailConfigResolved{
			Sender: &briefs.EmailConfigSenderResolved{
				FromName: optStr(b.Sender.FromName), ReplyTo: optStr(b.Sender.ReplyTo), Provenance: optStr(string(b.Sender.Provenance)),
			},
			Copy: &briefs.EmailConfigCopyResolved{
				Subject: optStr(b.Copy.Subject), PreviewText: optStr(b.Copy.PreviewText), BodyHTML: optStr(b.Copy.BodyHTML),
				Provenance: optStr(string(b.Copy.Provenance)),
			},
			Audience: &briefs.EmailConfigAudienceResolved{
				Kind:                          optStr(b.Audience.Kind),
				NewsletterBrand:               optStr(b.Audience.NewsletterBrand),
				RegistrantsEdition:            optStr(b.Audience.RegistrantsEdition),
				IncludeListIds:                b.Audience.IncludeListIDs,
				IncludeListNames:              b.Audience.IncludeListNames,
				MandatorySuppressionListIds:   b.Audience.MandatorySuppressionListIDs,
				MandatorySuppressionListNames: b.Audience.MandatorySuppressionListNames,
				SuppressCurrentRegistrants:    b.Audience.SuppressCurrentRegistrants,
				ExtraSuppressionListIds:       b.Audience.ExtraSuppressionListIDs,
				ExtraSuppressionListNames:     b.Audience.ExtraSuppressionListNames,
				ExtraExclusionsConfirmed:      b.Audience.ExtraExclusionsConfirmed,
			},
			Footer: &briefs.EmailConfigFooterResolved{
				Mode: optStr(b.Footer.Mode), SentByOrg: optStr(b.Footer.SentByOrg), Provenance: optStr(string(b.Footer.Provenance)),
			},
			Schedule: &briefs.EmailConfigScheduleResolved{
				SendAt: optStr(b.Schedule.SendAt), Timezone: optStr(b.Schedule.Timezone), RecordedOnly: true,
			},
			Template: &briefs.EmailConfigTemplateResolved{
				SourceEmailID: optStr(b.Template.SourceEmailID), Name: optStr(b.Template.Name), Provenance: optStr(string(b.Template.Provenance)),
			},
		},
		Missing:     make([]*briefs.EmailConfigQuestion, 0, len(c.Missing)),
		Warnings:    append([]string{}, c.Warnings...),
		Summary:     emailConfigSummary(c),
		StagedJobID: optStr(c.StagedJobID),
	}
	for _, q := range c.Missing {
		bq := &briefs.EmailConfigQuestion{Field: q.Field, Question: q.Question, Required: q.Required}
		for _, cand := range q.Candidates {
			bq.Candidates = append(bq.Candidates, &briefs.EmailConfigCandidate{ID: cand.ID, Label: cand.Label, Detail: optStr(cand.Detail)})
		}
		out.Missing = append(out.Missing, bq)
	}
	if c.ApprovedAt != nil {
		out.ApprovedAt = optStr(c.ApprovedAt.UTC().Format(time.RFC3339))
	}
	if c.ApprovedBy != nil {
		out.ApprovedBy = optStr(firstNonEmpty(c.ApprovedBy.Username, c.ApprovedBy.Name))
	}
	return out
}

// emailConfigSummary is one line per decision, for the operator to read before approving. It
// says where each value came from, and says plainly that the schedule is not applied.
func emailConfigSummary(c *model.EmailConfiguration) []string {
	b := c.Config
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	add("Sender: %s <%s> (%s)", orDash(b.Sender.FromName), orDash(b.Sender.ReplyTo), orDash(string(b.Sender.Provenance)))
	add("Subject: %s (%s)", orDash(b.Copy.Subject), orDash(string(b.Copy.Provenance)))
	if b.Copy.PreviewText != "" {
		add("Preview text: %s", b.Copy.PreviewText)
	}
	add("Template: %s (%s)", orDash(firstNonEmpty(b.Template.Name, b.Template.SourceEmailID)), orDash(string(b.Template.Provenance)))
	add("Send to: %s", orDash(strings.Join(namesOrIDs(b.Audience.IncludeListNames, b.Audience.IncludeListIDs), ", ")))
	add("Mandatory suppressions (always applied): %s",
		orDash(strings.Join(namesOrIDs(b.Audience.MandatorySuppressionListNames, b.Audience.MandatorySuppressionListIDs), ", ")))
	if len(b.Audience.ExtraSuppressionListIDs) > 0 {
		add("Extra exclusions: %s", strings.Join(namesOrIDs(b.Audience.ExtraSuppressionListNames, b.Audience.ExtraSuppressionListIDs), ", "))
	} else if b.Audience.ExtraExclusionsConfirmed {
		add("Extra exclusions: none")
	}
	if b.Audience.SuppressCurrentRegistrants {
		add("Current registrants of %s are excluded", orDash(b.Audience.RegistrantsEdition))
	}
	switch b.Footer.Mode {
	case model.FooterKeepTemplateChrome:
		add("Footer: the previous issue's header and footer are kept")
	case model.FooterSentByOrg:
		add("Footer: standard, sent by %s (%s)", orDash(b.Footer.SentByOrg), orDash(string(b.Footer.Provenance)))
	}
	if b.Schedule.SendAt != "" {
		add("Schedule: %s%s, recorded, not applied; send the draft manually in HubSpot at that time",
			b.Schedule.SendAt, parenthesised(b.Schedule.Timezone))
	} else {
		add("Schedule: none recorded; send the draft manually in HubSpot")
	}
	add("Status: %s at version %d. Staging creates a HubSpot DRAFT only; nothing is sent or scheduled.",
		c.StatusOrDefault(), c.Version)
	return lines
}

func namesOrIDs(names, ids []string) []string {
	if len(names) == len(ids) && len(names) > 0 {
		out := make([]string, len(ids))
		for i := range ids {
			out[i] = firstNonEmpty(names[i], ids[i])
		}
		return out
	}
	return ids
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func parenthesised(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
