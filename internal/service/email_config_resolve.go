// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// Field names a question can name. They are the input's own JSON paths, so a model answers a
// question by setting exactly the field it names.
const (
	fieldTemplate        = "template.source_email_id"
	fieldFromName        = "sender.from_name"
	fieldReplyTo         = "sender.reply_to"
	fieldSubject         = "copy.subject"
	fieldBodyHTML        = "copy.body_html"
	fieldAudienceKind    = "audience.kind"
	fieldNewsletterBrand = "audience.newsletter_brand"
	fieldEdition         = "audience.registrants_edition"
	fieldIncludeListIDs  = "audience.include_list_ids"
	fieldExtraExclusions = "audience.extra_suppression_list_ids"
	fieldSendAt          = "schedule.send_at"
)

// emailConfigLastSentLimit bounds the event-email template search: enough to offer a choice,
// few enough to read as a choice.
const emailConfigLastSentLimit = 5

// newsletterNamePattern keeps a list search to the newsletter's own lists, the rule the UI uses.
var newsletterNamePattern = regexp.MustCompile(`(?i)newsletter`)

// yearPattern finds a 19xx/20xx year in an event date, for the edition name.
var yearPattern = regexp.MustCompile(`\b(19|20)\d{2}\b`)

// ResolveEmailConfiguration implements briefs.Service: merge what the caller states onto what
// was stated before, resolve every field the server can (inheriting from the template, reading
// HubSpot lists, applying the mandatory suppressions), and return the rest as questions. Reads
// HubSpot; never writes it. Always returns the configuration to draft.
func (s *BriefService) ResolveEmailConfiguration(ctx context.Context, p *briefs.ResolveEmailConfigurationPayload) (*briefs.EmailConfiguration, error) {
	// The standing suppression list is named from the project string, so the slug is required:
	// a UUID-scoped configuration would resolve a different standing list than staging uses.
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
	prev, err := repo.GetByBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, mapEmailConfigErr(err)
	}
	client, err := s.emailConfigClient(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}

	// A stage still running holds the row: overwriting it would let a second configuration be
	// approved and staged while the first is still recording its audience. A claim older than
	// emailConfigStaleClaim is an abandoned stage (its release failed too) and may be resolved.
	if prev != nil && prev.StatusOrDefault() == model.EmailConfigStaged && prev.StagedJobID == "" &&
		s.now().Sub(prev.UpdatedAt) < emailConfigStaleClaim {
		return nil, &briefs.ConflictError{Code: "409", Message: "a stage of this configuration is in progress; wait for it to finish, then read the configuration"}
	}
	portal, perr := client.AuthenticatedPortalID(ctx)
	if perr != nil || strings.TrimSpace(portal) == "" {
		// Fail closed: every id below is only meaningful in a known portal.
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "could not confirm which HubSpot portal this project uses; retry shortly"}
	}

	var stated model.EmailConfigStated
	instruction := ""
	if prev != nil {
		stated, instruction = prev.Config.Stated, prev.Instruction
	}
	mergeStated(&stated, p.Input)
	if p.Input != nil && p.Input.Instruction != nil {
		instruction = strings.TrimSpace(*p.Input.Instruction)
	}

	details, derr := decodeEmailCopyEventDetails(brief.EventDetails)
	r := &emailConfigResolver{
		projectID: p.ProjectID,
		brief:     brief,
		details:   details,
		stated:    stated,
		explorer:  explorer,
		client:    client,
		now:       s.now(),
	}
	if derr != nil {
		r.warn("The brief's event details could not be read, so nothing was inherited from them.")
	}
	if err := r.resolve(ctx); err != nil {
		return nil, err
	}
	r.body.PortalID = strings.TrimSpace(portal)
	r.body.BriefBasis = emailConfigBriefBasis(brief)

	actor := attributedActor(ctx, "resolve email configuration")
	c := &model.EmailConfiguration{
		ProjectID:   p.ProjectID,
		BriefID:     p.BriefID,
		Status:      model.EmailConfigDraft,
		Instruction: instruction,
		Config:      r.body,
		Missing:     r.missing,
		Warnings:    r.warnings,
		UpdatedBy:   actor,
	}
	var out *model.EmailConfiguration
	if prev == nil {
		c.CreatedBy = actor
		out, err = repo.Create(ctx, c)
	} else {
		// Every approval, validation and staging mark is cleared: they were about the previous
		// version, and a resolve is a new one. staged_job_id is kept as history only when the
		// row had been staged -- it names a draft that exists in HubSpot.
		c.StagedJobID, c.StagedAt = prev.StagedJobID, prev.StagedAt
		out, err = repo.Update(ctx, c, prev.Version)
	}
	if err != nil {
		return nil, mapEmailConfigErr(err)
	}
	slog.InfoContext(ctx, "resolved email configuration",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "version", out.Version,
		"missing", len(out.Missing), "warnings", len(out.Warnings))
	return emailConfigResult(out), nil
}

// mergeStated overlays the input onto what was stated before. clear is applied first, so an
// input can withdraw a statement and restate it in one call; then a nil field keeps the earlier
// value and a present one replaces it. An empty value is not a statement and changes nothing:
// a field is withdrawn only through clear.
func mergeStated(st *model.EmailConfigStated, in *briefs.EmailConfigurationInput) {
	if in == nil {
		return
	}
	for _, field := range in.Clear {
		clearStated(st, field)
	}
	set := func(dst *string, v *string) {
		if v != nil && strings.TrimSpace(*v) != "" {
			*dst = strings.TrimSpace(*v)
		}
	}
	if in.Sender != nil {
		set(&st.FromName, in.Sender.FromName)
		set(&st.ReplyTo, in.Sender.ReplyTo)
	}
	if in.Copy != nil {
		set(&st.Subject, in.Copy.Subject)
		set(&st.PreviewText, in.Copy.PreviewText)
		if in.Copy.BodyHTML != nil && strings.TrimSpace(*in.Copy.BodyHTML) != "" {
			st.BodyHTML = *in.Copy.BodyHTML // HTML is kept verbatim
		}
	}
	if a := in.Audience; a != nil {
		set(&st.Kind, a.Kind)
		set(&st.NewsletterBrand, a.NewsletterBrand)
		set(&st.RegistrantsEdition, a.RegistrantsEdition)
		if a.IncludeListIds != nil {
			st.IncludeListIDs = trimmedNonEmpty(a.IncludeListIds)
		}
		if a.IncludeListNames != nil {
			st.IncludeListNames = trimmedNonEmpty(a.IncludeListNames)
		}
		if a.SuppressCurrentRegistrants != nil {
			v := *a.SuppressCurrentRegistrants
			st.SuppressCurrentRegistrants = &v
		}
		if a.ExtraSuppressionListIds != nil {
			st.ExtraSuppressionListIDs = trimmedNonEmpty(a.ExtraSuppressionListIds)
		}
		if a.ExtraExclusionsConfirmed != nil {
			st.ExtraExclusionsConfirmed = *a.ExtraExclusionsConfirmed
		}
	}
	if in.Footer != nil {
		set(&st.SentByOrg, in.Footer.SentByOrg)
	}
	if in.Schedule != nil {
		set(&st.SendAt, in.Schedule.SendAt)
		set(&st.Timezone, in.Schedule.Timezone)
	}
	if in.Template != nil {
		set(&st.SourceEmailID, in.Template.SourceEmailID)
	}
}

// clearStated withdraws one statement by its input path (the design's enum of clear values).
func clearStated(st *model.EmailConfigStated, field string) {
	switch field {
	case "sender.from_name":
		st.FromName = ""
	case "sender.reply_to":
		st.ReplyTo = ""
	case "copy.subject":
		st.Subject = ""
	case "copy.preview_text":
		st.PreviewText = ""
	case "copy.body_html":
		st.BodyHTML = ""
	case "audience.kind":
		st.Kind = ""
	case "audience.newsletter_brand":
		st.NewsletterBrand = ""
	case "audience.registrants_edition":
		st.RegistrantsEdition = ""
	case "audience.include_list_ids":
		st.IncludeListIDs = nil
	case "audience.include_list_names":
		st.IncludeListNames = nil
	case "audience.suppress_current_registrants":
		st.SuppressCurrentRegistrants = nil
	case "audience.extra_suppression_list_ids":
		st.ExtraSuppressionListIDs = nil
	case "audience.extra_exclusions_confirmed":
		st.ExtraExclusionsConfirmed = false
	case "footer.sent_by_org":
		st.SentByOrg = ""
	case "schedule.send_at":
		st.SendAt = ""
	case "schedule.timezone":
		st.Timezone = ""
	case "template.source_email_id":
		st.SourceEmailID = ""
	}
}

// emailConfigResolver turns what was stated into a complete configuration plus questions.
type emailConfigResolver struct {
	projectID string
	brief     *model.CampaignBrief
	details   emailCopyEventDetails
	stated    model.EmailConfigStated
	explorer  EmailConfigExplorer
	client    HubSpotWizardClient
	now       time.Time

	body     model.EmailConfigBody
	missing  []model.EmailConfigQuestion
	warnings []string

	// template is the HubSpot email read for the template, when one was resolved and readable.
	template *hubspot.Email
	// brand is the newsletter brand once known, shared by template and audience resolution.
	brand string
}

func (r *emailConfigResolver) isNewsletter() bool {
	return r.brief.DeliveryType == model.DeliveryNewsletter
}

func (r *emailConfigResolver) warn(format string, args ...any) {
	r.warnings = append(r.warnings, fmt.Sprintf(format, args...))
}

func (r *emailConfigResolver) ask(field, question string, required bool, candidates ...model.EmailConfigCandidate) {
	r.missing = append(r.missing, model.EmailConfigQuestion{Field: field, Question: question, Required: required, Candidates: candidates})
}

// resolve runs every section. Only a HubSpot read that fails outright for the whole
// configuration is returned as an error; anything about one field becomes a question or a
// warning, so the operator sees everything that is open at once.
func (r *emailConfigResolver) resolve(ctx context.Context) error {
	r.body.Stated = r.stated
	if r.isNewsletter() {
		r.resolveBrand(ctx)
	}
	r.resolveTemplate(ctx)
	r.resolveSender()
	r.resolveCopy()
	r.resolveAudience(ctx)
	if err := r.resolveSuppressions(ctx); err != nil {
		return err
	}
	r.resolveFooter()
	r.resolveSchedule()
	return nil
}

// resolveBrand settles a newsletter's brand: stated, else the brief's, else the portal's only
// brand. Several brands with no way to choose is a question.
func (r *emailConfigResolver) resolveBrand(ctx context.Context) {
	r.brand = firstNonEmpty(r.stated.NewsletterBrand, strings.TrimSpace(r.details.NewsletterBrand))
	if r.brand != "" {
		return
	}
	brands, err := r.explorer.NewsletterBrands(ctx, r.projectID)
	if err != nil {
		slog.WarnContext(ctx, "email configuration could not list newsletter brands", "error", safeErrSummary(err))
		r.ask(fieldNewsletterBrand, "Which newsletter is this issue of?", true)
		return
	}
	if len(brands) == 1 {
		r.brand = brands[0].Brand
		return
	}
	cands := make([]model.EmailConfigCandidate, 0, len(brands))
	for _, b := range brands {
		cands = append(cands, model.EmailConfigCandidate{ID: b.Brand, Label: b.Brand,
			Detail: strings.TrimSpace(fmt.Sprintf("latest issue %s %s", b.LatestEmailName, b.LatestSentAt))})
	}
	r.ask(fieldNewsletterBrand, "Which newsletter is this issue of?", true, cands...)
}

// resolveTemplate picks the HubSpot email the draft is cloned from: stated, else the brief's
// first reference email, else the brand's newest issue (newsletter) or the event's last send.
// Several last sends with nothing to choose between them is a question, never a guess.
func (r *emailConfigResolver) resolveTemplate(ctx context.Context) {
	t := &r.body.Template
	switch {
	case r.stated.SourceEmailID != "":
		t.SourceEmailID, t.Provenance = r.stated.SourceEmailID, model.ProvenanceGiven
	case len(r.details.ReferenceEmailIDs) > 0 && strings.TrimSpace(r.details.ReferenceEmailIDs[0]) != "":
		t.SourceEmailID, t.Provenance = strings.TrimSpace(r.details.ReferenceEmailIDs[0]), model.ProvenanceInherited
	case r.isNewsletter():
		if r.brand == "" {
			return // the brand question covers it
		}
		issues, err := r.explorer.BrandNewsletters(ctx, r.projectID, r.brand, 1)
		if err != nil || len(issues) == 0 {
			if err != nil {
				slog.WarnContext(ctx, "email configuration could not read the brand's newsletters", "error", safeErrSummary(err))
			}
			r.ask(fieldTemplate, fmt.Sprintf("No previous %s issue was found to copy. Which HubSpot email should this issue be cloned from?", r.brand), true)
			return
		}
		t.SourceEmailID, t.Name, t.Provenance = issues[0].EmailID, issues[0].EmailName, model.ProvenanceInherited
	default:
		sent, err := r.explorer.LastSent(ctx, r.projectID, strings.TrimSpace(r.details.EventName), "", emailConfigLastSentLimit)
		if err != nil {
			// A partial read must not choose the template: ask instead.
			slog.WarnContext(ctx, "email configuration could not read the event's last sends", "error", safeErrSummary(err))
			r.ask(fieldTemplate, "This event's earlier emails could not be read from HubSpot just now. Resolve again to retry, or name the HubSpot email the draft should be cloned from.", true)
			return
		}
		switch len(sent) {
		case 0:
			r.ask(fieldTemplate, "No earlier email for this event was found. Which HubSpot email should the draft be cloned from?", true)
			return
		case 1:
			t.SourceEmailID, t.Name, t.Provenance = sent[0].EmailID, sent[0].EmailName, model.ProvenanceInherited
		default:
			cands := make([]model.EmailConfigCandidate, 0, len(sent))
			for _, e := range sent {
				cands = append(cands, model.EmailConfigCandidate{ID: e.EmailID, Label: e.EmailName,
					Detail: strings.TrimSpace(fmt.Sprintf("sent %s; subject %q", e.SentAt, e.Subject))})
			}
			r.ask(fieldTemplate, "Several earlier emails for this event could be the template. Which one should the draft be cloned from?", true, cands...)
			return
		}
	}
	email, err := r.client.GetEmail(ctx, t.SourceEmailID)
	if err != nil || email == nil {
		// Not a question: the id was stated or inherited, and validate blocks on it. The warning
		// tells the operator now rather than at validate.
		r.warn("The template email %s could not be read in HubSpot; check the id, or name another template.", t.SourceEmailID)
		return
	}
	r.template = email
	if t.Name == "" {
		t.Name = email.Name
	}
}

// resolveSender: stated fields win; the rest is the template's sender.
func (r *emailConfigResolver) resolveSender() {
	s := &r.body.Sender
	var from hubspot.EmailFrom
	if r.template != nil && r.template.From != nil {
		from = *r.template.From
	}
	s.FromName = firstNonEmpty(r.stated.FromName, strings.TrimSpace(from.FromName))
	s.ReplyTo = firstNonEmpty(r.stated.ReplyTo, strings.TrimSpace(from.ReplyTo))
	switch {
	case r.stated.FromName != "" || r.stated.ReplyTo != "":
		s.Provenance = model.ProvenanceGiven
	case s.FromName != "" || s.ReplyTo != "":
		s.Provenance = model.ProvenanceInherited
	}
	if s.FromName == "" {
		r.ask(fieldFromName, "Who is the email from? Give the sender name recipients should see.", true)
	}
	if s.ReplyTo == "" {
		r.ask(fieldReplyTo, "What reply-to address should the email use?", true)
	}
}

// resolveCopy: the words are always stated (by the operator, or by generate-email-copy through
// the caller); the server never writes copy itself.
func (r *emailConfigResolver) resolveCopy() {
	c := &r.body.Copy
	c.Subject, c.PreviewText, c.BodyHTML = r.stated.Subject, r.stated.PreviewText, r.stated.BodyHTML
	if c.Subject != "" || c.BodyHTML != "" {
		c.Provenance = model.ProvenanceGiven
	}
	if c.Subject == "" {
		r.ask(fieldSubject, "What should the subject line be? Supply one, or generate the copy with generate-email-copy and pass its subject.", true)
	}
	if !r.bodyHasContent(c.BodyHTML) {
		// Required for every email. A newsletter staged without a body keeps the previous issue's
		// content; an event email without one skips dispatch's content rebuild, so the approved
		// footer and preview text would silently not be applied.
		r.ask(fieldBodyHTML, "The email needs its body. Generate it with generate-email-copy and pass its body_html.", true)
	}
}

// resolveAudience settles who it goes to. A newsletter defaults to its subscribers.
func (r *emailConfigResolver) resolveAudience(ctx context.Context) {
	a := &r.body.Audience
	a.Kind = r.stated.Kind
	if a.Kind == "" && r.isNewsletter() {
		a.Kind = model.AudienceKindSubscribers
	}
	switch a.Kind {
	case model.AudienceKindSubscribers:
		r.resolveSubscribers(ctx)
	case model.AudienceKindRegistrants:
		r.resolveRegistrants(ctx)
	case model.AudienceKindLists:
		r.resolveLists(ctx)
	default:
		r.ask(fieldAudienceKind, "Who should the email go to?", true,
			model.EmailConfigCandidate{ID: model.AudienceKindSubscribers, Label: "A newsletter's subscribers"},
			model.EmailConfigCandidate{ID: model.AudienceKindRegistrants, Label: "An event edition's registrants"},
			model.EmailConfigCandidate{ID: model.AudienceKindLists, Label: "Specific HubSpot lists"})
	}
}

// resolveSubscribers: the brand's newest issue's send lists, else the brand's newsletter lists
// by name.
func (r *emailConfigResolver) resolveSubscribers(ctx context.Context) {
	a := &r.body.Audience
	if r.brand == "" {
		r.brand = firstNonEmpty(r.stated.NewsletterBrand, strings.TrimSpace(r.details.NewsletterBrand))
	}
	if r.brand == "" {
		if !r.isNewsletter() { // a newsletter brief already asked
			r.resolveBrand(ctx)
		}
		if r.brand == "" {
			return
		}
	}
	a.NewsletterBrand = r.brand
	// A list chosen from an earlier question's candidates (or named by id) is the answer: use
	// it instead of searching again, or the same question would come back on every resolve.
	if r.useStatedListIDs(ctx) {
		return
	}
	issues, ierr := r.explorer.BrandNewsletters(ctx, r.projectID, r.brand, 1)
	if ierr != nil {
		// The brand's history could not be read (an incomplete search included). Falling back to
		// the name search would put a different audience in place of the previous issue's, with
		// no question left to stop it, so a failed read is a question too.
		slog.WarnContext(ctx, "email configuration could not read the brand's previous issue", "error", safeErrSummary(ierr))
		r.ask(fieldIncludeListIDs, fmt.Sprintf("The previous %s issue could not be read from HubSpot just now. Resolve again to retry, or name the lists this issue should go to.", r.brand), true)
		return
	}
	if len(issues) > 0 && issues[0].ListsUnavailable {
		// The previous issue exists but its recipients could not be read. Falling back to a name
		// search would turn a failed read into a different audience, so it is a question.
		r.ask(fieldIncludeListIDs, fmt.Sprintf("The previous %s issue's send lists could not be read from HubSpot just now. Resolve again to retry, or name the lists this issue should go to.", r.brand), true)
		return
	}
	if len(issues) > 0 {
		var surviving []audience.ListRow
		var gone []string
		for _, l := range issues[0].IncludedLists {
			if l.ListID != "" && !l.Missing && !l.Unresolved {
				surviving = append(surviving, audience.ListRow{ListID: l.ListID, Name: l.Name, Size: l.Size})
			} else {
				gone = append(gone, firstNonEmpty(l.Name, l.ListID, "an unnamed list"))
			}
		}
		if len(gone) > 0 {
			// "All subscribers" is the previous issue's whole audience. Sending to the lists that
			// survive would quietly drop the rest, so the gap is a question, not a narrower send.
			r.ask(fieldIncludeListIDs, fmt.Sprintf("The previous %s issue was sent to lists that no longer exist in HubSpot (%s). Which lists should this issue go to?",
				r.brand, strings.Join(gone, ", ")), true, listCandidates(surviving)...)
			return
		}
		for _, l := range surviving {
			a.IncludeListIDs = append(a.IncludeListIDs, l.ListID)
			a.IncludeListNames = append(a.IncludeListNames, l.Name)
		}
		if len(a.IncludeListIDs) > 0 {
			return
		}
	}
	rows, err := r.explorer.SearchLists(ctx, r.projectID, r.brand+" newsletter")
	if err != nil {
		// A failed search is a retry question, never "no list was found".
		slog.WarnContext(ctx, "email configuration could not search the brand's lists", "error", safeErrSummary(err))
		r.ask(fieldIncludeListIDs, fmt.Sprintf("The %s subscriber lists could not be searched in HubSpot just now. Resolve again to retry, or name the list to send to.", r.brand), true)
		return
	}
	var hits []audience.ListRow
	for _, row := range rows {
		if newsletterNamePattern.MatchString(row.Name) {
			hits = append(hits, row)
		}
	}
	switch {
	case len(hits) == 0:
		r.ask(fieldIncludeListIDs, fmt.Sprintf("No %s subscriber list was found. Which HubSpot list holds its subscribers?", r.brand), true)
	case len(hits) == 1 && strings.EqualFold(strings.TrimSpace(hits[0].Name), r.brand+" Newsletter"):
		a.IncludeListIDs, a.IncludeListNames = []string{hits[0].ListID}, []string{hits[0].Name}
	case len(hits) == 1:
		// The search is a typeahead: one hit containing "newsletter" can be another brand's
		// (an "LF" search finds "LF Education Newsletter"). Offered, never assumed.
		r.ask(fieldIncludeListIDs, fmt.Sprintf("No list is named exactly %q. Is this the %s subscriber list?", r.brand+" Newsletter", r.brand), true, listCandidates(hits)...)
	default:
		r.ask(fieldIncludeListIDs, fmt.Sprintf("Several %s lists were found. Which should the email go to?", r.brand), true, listCandidates(hits)...)
	}
}

// resolveRegistrants: the edition's registration list. Its registrants are then the audience,
// so they are never also suppressed.
func (r *emailConfigResolver) resolveRegistrants(ctx context.Context) {
	a := &r.body.Audience
	edition := firstNonEmpty(r.stated.RegistrantsEdition, r.defaultEdition())
	if !audience.RegistrantsEditionOK(edition) {
		r.ask(fieldEdition, "Which event edition's registrants? Name the event with its year, e.g. \"Open Source Summit Japan 2026\".", true)
		return
	}
	a.RegistrantsEdition = edition
	if r.useStatedListIDs(ctx) { // the answer to an earlier list question
		return
	}
	exact := audience.CurrentRegistrantsName(edition)
	rows, err := r.explorer.SearchLists(ctx, r.projectID, exact)
	if err != nil {
		// Only a lookup that succeeded and found no exact match may fall back to the
		// registration list: a failed one would put that list in place of the current
		// registrants with no question left to stop it.
		slog.WarnContext(ctx, "email configuration could not search the current registrants list", "error", safeErrSummary(err))
		r.ask(fieldIncludeListIDs, fmt.Sprintf("The %q list could not be looked up in HubSpot just now. Resolve again to retry, or name the list to send to.", exact), true)
		return
	}
	switch matches := exactNameMatches(rows, exact); {
	case len(matches) == 1:
		a.IncludeListIDs, a.IncludeListNames = []string{matches[0].ListID}, []string{matches[0].Name}
		return
	case len(matches) > 1:
		r.ask(fieldIncludeListIDs, fmt.Sprintf("Several lists are named exactly %q. Which one?", exact), true, listCandidates(matches)...)
		return
	}
	rows, err = r.explorer.SearchLists(ctx, r.projectID, edition+" Registration")
	if err != nil {
		slog.WarnContext(ctx, "email configuration could not search registration lists", "error", safeErrSummary(err))
		r.ask(fieldIncludeListIDs, fmt.Sprintf("The registration lists for %s could not be searched in HubSpot just now. Resolve again to retry, or name the list to send to.", edition), true)
		return
	}
	switch {
	case len(rows) == 0:
		r.ask(fieldIncludeListIDs, fmt.Sprintf("No registration list for %s was found. Which HubSpot list holds its registrants?", edition), true)
	case len(rows) == 1 && strings.EqualFold(strings.TrimSpace(rows[0].Name), edition+" Registration"):
		a.IncludeListIDs, a.IncludeListNames = []string{rows[0].ListID}, []string{rows[0].Name}
	case len(rows) == 1:
		// A search hit is not a match: who receives the email is never decided by a substring.
		r.ask(fieldIncludeListIDs, fmt.Sprintf("No list is named exactly %q. Is this the registration list to send to?", edition+" Registration"), true, listCandidates(rows)...)
	default:
		r.ask(fieldIncludeListIDs, fmt.Sprintf("Several registration lists match %s. Which should the email go to?", edition), true, listCandidates(rows)...)
	}
}

// resolveLists: ids are read back for their names; a name must match exactly one list.
func (r *emailConfigResolver) resolveLists(ctx context.Context) {
	a := &r.body.Audience
	r.useStatedListIDs(ctx)
	for _, name := range r.stated.IncludeListNames {
		rows, err := r.explorer.SearchLists(ctx, r.projectID, name)
		if err != nil {
			// A failed search is a retry question, never "no list named ... was found".
			slog.WarnContext(ctx, "email configuration could not search lists by name", "error", safeErrSummary(err))
			r.ask(fieldIncludeListIDs, fmt.Sprintf("The list %q could not be looked up in HubSpot just now. Resolve again to retry, or send the ids of every list to send to and clear audience.include_list_names.", name), true)
			continue
		}
		// Every exact match, not the first: HubSpot allows two lists with one name, and taking
		// the first would choose the recipients arbitrarily.
		exact := exactNameMatches(rows, name)
		// A stated id answers this name only when it is one of the lists this name asked about:
		// its exact matches when there are any, otherwise the search hits it was offered. Any hit
		// will not do -- "Acme Newsletter EU" chosen elsewhere must not silently drop a requested
		// "Acme Newsletter".
		offered := rows
		if len(exact) > 0 {
			offered = exact
		}
		answered := false
		for _, row := range offered {
			if slices.Contains(r.stated.IncludeListIDs, row.ListID) {
				answered = true
			}
		}
		switch {
		case answered:
			// The chosen id is already among the send lists (above).
		case len(exact) == 1:
			a.IncludeListIDs = append(a.IncludeListIDs, exact[0].ListID)
			a.IncludeListNames = append(a.IncludeListNames, exact[0].Name)
		case len(exact) > 1:
			r.ask(fieldIncludeListIDs, fmt.Sprintf("Several lists are named exactly %q. Which one?", name), true, listCandidates(exact)...)
		case len(rows) == 0:
			r.ask(fieldIncludeListIDs, fmt.Sprintf("No list named %q was found. Which list did you mean? Send its id, and clear audience.include_list_names.", name), true)
		case len(rows) == 1:
			// A search hit is not a match: who receives the email is never decided by a substring.
			r.ask(fieldIncludeListIDs, fmt.Sprintf("No list is named exactly %q. Is this the list you meant?", name), true, listCandidates(rows)...)
		default:
			r.ask(fieldIncludeListIDs, fmt.Sprintf("Several lists match %q. Which one?", name), true, listCandidates(rows)...)
		}
	}
	if len(r.stated.IncludeListIDs) == 0 && len(r.stated.IncludeListNames) == 0 {
		r.ask(fieldIncludeListIDs, "Which HubSpot lists should the email go to?", true)
	}
	a.IncludeListIDs, a.IncludeListNames = dedupePaired(a.IncludeListIDs, a.IncludeListNames)
}

// resolveSuppressions sets the mandatory suppressions (every standard list HubSpot has, always,
// server-set), the current-registrants exclusion, and the extra exclusions with their one
// optional question.
func (r *emailConfigResolver) resolveSuppressions(ctx context.Context) error {
	a := &r.body.Audience
	eventName := ""
	if !r.isNewsletter() {
		eventName = strings.TrimSpace(r.details.EventName)
	}
	// The brand is passed so its own opt-out list is offered among the extra exclusions.
	// The mandatory set comes from the strict read (a failed search is an error, never a missing
	// list); the optional read supplies only the brand and event lists offered as extras.
	standard, serr := r.explorer.StrictStandardSuppressions(ctx, r.projectID)
	if serr != nil {
		slog.WarnContext(ctx, "email configuration could not read the standard suppression lists", "error", safeErrSummary(serr))
		return &briefs.ConnServiceUnavailableError{Code: "503",
			Message: "the standard suppression lists could not all be read from HubSpot, so the configuration cannot be resolved; retry"}
	}
	extras, err := r.explorer.OptionalSuppressionLists(ctx, r.projectID, r.brand, eventName)
	if err != nil {
		// Fatal: the lookup already absorbs an ordinary failed search, so an error here means the
		// HubSpot connection itself was refused.
		slog.WarnContext(ctx, "email configuration could not read the brand and event suppression lists", "error", safeErrSummary(err))
		return &briefs.ConnServiceUnavailableError{Code: "503",
			Message: "the brand and event suppression lists could not be read from HubSpot, so the configuration cannot be resolved; retry"}
	}
	var optional []audience.SuppressionRow
	for _, row := range standard {
		if row.ListID == "" {
			r.warn("The standard suppression list %q was not found in HubSpot, so it cannot be applied.", row.Label)
			continue
		}
		a.MandatorySuppressionListIDs = append(a.MandatorySuppressionListIDs, row.ListID)
		a.MandatorySuppressionListNames = append(a.MandatorySuppressionListNames, row.Name)
	}
	for _, row := range extras {
		if row.ListID != "" {
			optional = append(optional, row)
		}
	}
	a.MandatorySuppressionListIDs, a.MandatorySuppressionListNames = dedupePaired(a.MandatorySuppressionListIDs, a.MandatorySuppressionListNames)

	// Current registrants: on by default for an event email before the event, off for a
	// registrants send (they are the audience) and a newsletter.
	a.SuppressCurrentRegistrants = false
	if a.Kind != model.AudienceKindRegistrants && !r.isNewsletter() {
		edition := firstNonEmpty(r.stated.RegistrantsEdition, r.defaultEdition())
		want := r.brief.Stage != audience.StagePostEvent
		if r.stated.SuppressCurrentRegistrants != nil {
			want = *r.stated.SuppressCurrentRegistrants
		}
		if want {
			if audience.RegistrantsEditionOK(edition) {
				a.SuppressCurrentRegistrants, a.RegistrantsEdition = true, edition
			} else if r.stated.SuppressCurrentRegistrants != nil {
				r.ask(fieldEdition, "Which event edition's registrants should be excluded? Name it with its year.", true)
			} else {
				r.warn("Current registrants are not excluded: the event's edition (its name with a year) is not known.")
			}
		}
	} else if r.stated.SuppressCurrentRegistrants != nil && *r.stated.SuppressCurrentRegistrants {
		r.warn("Current registrants cannot be excluded from this send, so that request was not applied.")
	}

	// Extra exclusions: stated ids are read back for their names; otherwise the brand and event
	// lists HubSpot suggested become one optional question, asked until answered.
	a.ExtraExclusionsConfirmed = r.stated.ExtraExclusionsConfirmed
	if len(r.stated.ExtraSuppressionListIDs) > 0 {
		names, unknown, notContacts := r.describe(ctx, r.stated.ExtraSuppressionListIDs)
		for i, id := range r.stated.ExtraSuppressionListIDs {
			if !slices.Contains(unknown, id) && !slices.Contains(notContacts, id) {
				a.ExtraSuppressionListIDs = append(a.ExtraSuppressionListIDs, id)
				a.ExtraSuppressionListNames = append(a.ExtraSuppressionListNames, names[i])
			}
		}
		if q := unusableListsQuestion("exclusion list", unknown, notContacts); q != "" {
			r.ask(fieldExtraExclusions, q, true)
		}
		a.ExtraExclusionsConfirmed = true
	} else if !a.ExtraExclusionsConfirmed {
		cands := make([]model.EmailConfigCandidate, 0, len(optional))
		for _, row := range optional {
			cands = append(cands, model.EmailConfigCandidate{ID: row.ListID, Label: firstNonEmpty(row.Name, row.Label), Detail: sizeDetail(row.Size)})
		}
		r.ask(fieldExtraExclusions, "The standard suppressions are always applied. Should anyone else be excluded? Answer none to confirm there are no extra exclusions.", false, cands...)
	}
	for _, id := range a.IncludeListIDs {
		if slices.Contains(a.ExtraSuppressionListIDs, id) {
			return &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf(
				"list %s is both sent to and excluded; remove it from one of them", id)}
		}
	}
	return nil
}

// resolveFooter: a newsletter keeps its previous issue's chrome; an event email carries the
// standard footer, sent by the stated organisation or the default.
func (r *emailConfigResolver) resolveFooter() {
	f := &r.body.Footer
	if r.isNewsletter() {
		f.Mode, f.Provenance = model.FooterKeepTemplateChrome, model.ProvenanceDefault
		if r.stated.SentByOrg != "" {
			r.warn("A newsletter keeps its previous issue's footer, so the \"sent by\" organisation %q is not applied.", r.stated.SentByOrg)
		}
		return
	}
	f.Mode = model.FooterSentByOrg
	if r.stated.SentByOrg != "" {
		f.SentByOrg, f.Provenance = r.stated.SentByOrg, model.ProvenanceGiven
		return
	}
	f.SentByOrg, f.Provenance = hubspot.DefaultSentByOrg, model.ProvenanceDefault
}

// resolveSchedule records the intended send time. Never applied: there is no HubSpot
// scheduling call, and a human sends the draft.
func (r *emailConfigResolver) resolveSchedule() {
	sch := &r.body.Schedule
	sch.RecordedOnly = true
	sch.Timezone = r.stated.Timezone
	if r.stated.SendAt == "" {
		r.ask(fieldSendAt, "When should the email be sent? It is recorded with the draft; you send it in HubSpot at that time.", false)
		return
	}
	at, err := time.Parse(time.RFC3339, r.stated.SendAt)
	if err != nil {
		r.ask(fieldSendAt, "The send time could not be read. Give it as a date and time with its offset, e.g. 2026-12-15T09:00:00-08:00.", false)
		return
	}
	sch.SendAt = at.Format(time.RFC3339)
	if at.Before(r.now) {
		r.warn("The send time %s is in the past.", sch.SendAt)
	}
}

// defaultEdition is the event name with the year of its start date, or "" when either is
// unknown. A name that already carries a year is used as it is.
func (r *emailConfigResolver) defaultEdition() string {
	name := strings.TrimSpace(r.details.EventName)
	if name == "" {
		return ""
	}
	if audience.RegistrantsEditionOK(name) {
		return name
	}
	year := yearPattern.FindString(firstNonEmpty(r.details.StartDate, r.details.Dates))
	if year == "" {
		return ""
	}
	return name + " " + year
}

// useStatedListIDs makes stated list ids the send lists (read back for their names) and reports
// whether there were any. An id HubSpot does not know is asked about rather than dropped.
func (r *emailConfigResolver) useStatedListIDs(ctx context.Context) bool {
	if len(r.stated.IncludeListIDs) == 0 {
		return false
	}
	a := &r.body.Audience
	names, unknown, notContacts := r.describe(ctx, r.stated.IncludeListIDs)
	for i, id := range r.stated.IncludeListIDs {
		if !slices.Contains(unknown, id) && !slices.Contains(notContacts, id) {
			a.IncludeListIDs = append(a.IncludeListIDs, id)
			a.IncludeListNames = append(a.IncludeListNames, names[i])
		}
	}
	if q := unusableListsQuestion("list", unknown, notContacts); q != "" {
		r.ask(fieldIncludeListIDs, q, true)
	}
	a.IncludeListIDs, a.IncludeListNames = dedupePaired(a.IncludeListIDs, a.IncludeListNames)
	return true
}

// describe reads list ids back for their names. unknown are the ids HubSpot did not return, and
// notContacts the ones that are company, deal or other non-contact lists. names is index-aligned
// with ids ("" for an id in either).
func (r *emailConfigResolver) describe(ctx context.Context, ids []string) (names, unknown, notContacts []string) {
	names = make([]string, len(ids))
	descs, err := describeListsBatched(ctx, r.explorer, r.projectID, ids)
	if err != nil {
		slog.WarnContext(ctx, "email configuration could not read lists", "error", safeErrSummary(err))
		r.warn("The named lists could not be read from HubSpot just now; validate checks them again.")
		copy(names, ids)
		return names, nil, nil
	}
	byID := map[string]string{}
	other := map[string]bool{}
	for _, d := range descs {
		switch {
		case !listReadable(d):
		case d.NotContactList():
			other[d.ListID] = true
		default:
			byID[d.ListID] = d.Name
		}
	}
	for i, id := range ids {
		if other[id] {
			notContacts = append(notContacts, id)
			continue
		}
		name, ok := byID[id]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		names[i] = firstNonEmpty(name, id)
	}
	return names, unknown, notContacts
}

// unusableListsQuestion asks which lists were meant when stated ids are missing from HubSpot or are
// not contact lists. noun is what the ids were given as. Empty when every id can be used.
func unusableListsQuestion(noun string, unknown, notContacts []string) string {
	var parts []string
	if len(unknown) > 0 {
		parts = append(parts, fmt.Sprintf("These %s ids were not found in HubSpot: %s.", noun, strings.Join(unknown, ", ")))
	}
	if len(notContacts) > 0 {
		parts = append(parts, fmt.Sprintf("These %s ids are not contact lists, so an email cannot use them: %s.", noun, strings.Join(notContacts, ", ")))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(append(parts, "Which lists did you mean?"), " ")
}

// exactNameMatches returns every row whose name equals name, ignoring case and surrounding space.
func exactNameMatches(rows []audience.ListRow, name string) []audience.ListRow {
	var out []audience.ListRow
	for _, row := range rows {
		if strings.EqualFold(strings.TrimSpace(row.Name), strings.TrimSpace(name)) {
			out = append(out, row)
		}
	}
	return out
}

// tagPattern strips markup for the event-email body check.
var tagPattern = regexp.MustCompile(`<[^>]*>`)

// bodyHasContent is the same test dispatch applies, so a body that resolve accepts is a body
// dispatch writes. A newsletter uses hubspot.HasNewsletterContent: markup-only HTML fails it, and
// dispatch would then stage the previous issue's content. An event email needs visible text.
func (r *emailConfigResolver) bodyHasContent(body string) bool {
	if strings.TrimSpace(body) == "" {
		return false
	}
	if r.isNewsletter() {
		return hubspot.HasNewsletterContent(body)
	}
	text := html.UnescapeString(tagPattern.ReplaceAllString(body, " "))
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\u00a0' {
			return ' '
		}
		return r
	}, text)) != ""
}

// emailConfigStaleClaim is how long a stage's claim (staged, no job id yet) holds the row against
// resolve. A stage records its job well inside it; a claim older than this was abandoned.
const emailConfigStaleClaim = 10 * time.Minute

// describeListsBatched reads lists in batches of audience.DescribeMaxLists, the most one describe
// accepts, so a configuration with more lists than that can still be read.
func describeListsBatched(ctx context.Context, explorer EmailConfigExplorer, projectID string, ids []string) ([]audience.ListDescription, error) {
	var out []audience.ListDescription
	for start := 0; start < len(ids); start += audience.DescribeMaxLists {
		end := min(start+audience.DescribeMaxLists, len(ids))
		descs, err := explorer.DescribeLists(ctx, projectID, ids[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, descs...)
	}
	return out, nil
}

// listReadable reports whether a description names a real, readable list. Describe answers a
// missing or unreadable list with a placeholder carrying the requested id, so the id alone proves
// nothing.
func listReadable(d audience.ListDescription) bool {
	return d.Status != audience.DescribeStatusNotFound && d.Status != audience.DescribeStatusUnreadable
}

func listCandidates(rows []audience.ListRow) []model.EmailConfigCandidate {
	out := make([]model.EmailConfigCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, model.EmailConfigCandidate{ID: row.ListID, Label: row.Name, Detail: sizeDetail(row.Size)})
	}
	return out
}

func sizeDetail(size *int64) string {
	if size == nil {
		return ""
	}
	return strconv.FormatInt(*size, 10) + " contacts"
}

// dedupePaired drops repeated ids, keeping each id's first name.
func dedupePaired(ids, names []string) ([]string, []string) {
	seen := map[string]bool{}
	var outIDs, outNames []string
	for i, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		outIDs = append(outIDs, id)
		name := ""
		if i < len(names) {
			name = names[i]
		}
		outNames = append(outNames, name)
	}
	return outIDs, outNames
}
