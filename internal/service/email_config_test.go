// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// ─── fakes ───

// fakeEmailConfigRepo is an in-memory EmailConfigRepository with the real version gate.
type fakeEmailConfigRepo struct {
	mu    sync.Mutex
	rows  map[string]*model.EmailConfiguration // by brief id
	seq   int
	scrub []string
	// failJobRecords fails this many updates that record a stage's job id, as a transient
	// database error would.
	failJobRecords int
}

func newFakeEmailConfigRepo() *fakeEmailConfigRepo {
	return &fakeEmailConfigRepo{rows: map[string]*model.EmailConfiguration{}}
}

func (r *fakeEmailConfigRepo) GetByBrief(_ context.Context, projectID, briefID string) (*model.EmailConfiguration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.rows[briefID]
	if !ok || c.ProjectID != projectID {
		return nil, domain.ErrNotFound
	}
	return cloneEmailConfig(c), nil
}

func (r *fakeEmailConfigRepo) Create(_ context.Context, c *model.EmailConfiguration) (*model.EmailConfiguration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[c.BriefID]; ok {
		return nil, domain.ErrStaleEmailConfiguration
	}
	r.seq++
	cp := cloneEmailConfig(c)
	cp.ID, cp.Version, cp.Status = "cfg-"+c.BriefID, 1, cp.StatusOrDefault()
	r.rows[c.BriefID] = cp
	return cloneEmailConfig(cp), nil
}

func (r *fakeEmailConfigRepo) Update(ctx context.Context, c *model.EmailConfiguration, expected int64) (*model.EmailConfiguration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // as the real repository would: a cancelled context writes nothing
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.StagedJobID != "" && r.failJobRecords > 0 {
		r.failJobRecords--
		return nil, errors.New("connection reset")
	}
	cur, ok := r.rows[c.BriefID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if cur.Version != expected {
		return nil, domain.ErrStaleEmailConfiguration
	}
	cp := cloneEmailConfig(c)
	cp.ID, cp.ProjectID, cp.CreatedBy, cp.Version = cur.ID, cur.ProjectID, cur.CreatedBy, cur.Version+1
	cp.Status = cp.StatusOrDefault()
	r.rows[c.BriefID] = cp
	return cloneEmailConfig(cp), nil
}

func (r *fakeEmailConfigRepo) ScrubForBrief(_ context.Context, _, briefID string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scrub = append(r.scrub, briefID)
	return 1, nil
}

// cloneEmailConfig deep-copies through JSON, so a test cannot mutate a stored row by accident.
func cloneEmailConfig(c *model.EmailConfiguration) *model.EmailConfiguration {
	raw, _ := json.Marshal(c)
	var out model.EmailConfiguration
	_ = json.Unmarshal(raw, &out)
	out.Status = c.Status
	return &out
}

// fakeConfigExplorer answers the audience builder's reads from fixed data.
type fakeConfigExplorer struct {
	lists        map[string]audience.ListRow // by id
	searches     map[string][]audience.ListRow
	suppressions []audience.SuppressionRow
	suppressErr  error
	lastSent     []audience.LastSentEmail
	issues       map[string][]audience.LastSentEmail // by brand
	issuesErr    error
	searchErrs   map[string]error // by query
	lastSentErr  error
	describeErr  error
	brands       []audience.NewsletterBrand
	count        audience.PreviewCount
	qa           *audience.QaOutcome
	// objectTypes is a list's member object type by id; a list not in it is a contact list.
	objectTypes map[string]string
	// brands records the brandShort each OptionalSuppressionLists call was given.
	brandsAsked []string
	// strictErr makes the strict standard-suppression read fail, as a failed HubSpot search does.
	strictErr error
}

func (f *fakeConfigExplorer) StrictStandardSuppressions(context.Context, string) ([]audience.SuppressionRow, error) {
	if f.strictErr != nil {
		return nil, f.strictErr
	}
	var out []audience.SuppressionRow
	for _, row := range f.suppressions {
		if row.Category == audience.SuppressionCategoryStandard {
			out = append(out, row)
		}
	}
	return out, f.suppressErr
}

func (f *fakeConfigExplorer) SearchLists(_ context.Context, _ string, q string) ([]audience.ListRow, error) {
	return f.searches[q], f.searchErrs[q]
}

func (f *fakeConfigExplorer) OptionalSuppressionLists(_ context.Context, _, brandShort, _ string) ([]audience.SuppressionRow, error) {
	f.brandsAsked = append(f.brandsAsked, brandShort)
	var out []audience.SuppressionRow
	for _, row := range f.suppressions {
		if row.Category != audience.SuppressionCategoryStandard {
			out = append(out, row)
		}
	}
	return out, f.suppressErr
}

func (f *fakeConfigExplorer) LastSent(context.Context, string, string, string, int) ([]audience.LastSentEmail, error) {
	return f.lastSent, f.lastSentErr
}

func (f *fakeConfigExplorer) BrandNewsletters(_ context.Context, _, brand string, _ int) ([]audience.LastSentEmail, error) {
	return f.issues[brand], f.issuesErr
}

func (f *fakeConfigExplorer) NewsletterBrands(context.Context, string) ([]audience.NewsletterBrand, error) {
	return f.brands, nil
}

func (f *fakeConfigExplorer) PreviewCount(context.Context, string, []string) (audience.PreviewCount, error) {
	return f.count, nil
}

// DescribeLists behaves as the real one does: at most audience.DescribeMaxLists ids per call, and
// a missing list is answered with a placeholder carrying its id, not left out.
func (f *fakeConfigExplorer) DescribeLists(_ context.Context, _ string, ids []string) ([]audience.ListDescription, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	if len(ids) > audience.DescribeMaxLists {
		return nil, errors.New("too many lists for one describe")
	}
	var out []audience.ListDescription
	for _, id := range ids {
		if l, ok := f.lists[id]; ok {
			out = append(out, audience.ListDescription{ListID: id, Name: l.Name, Status: audience.DescribeStatusDescribed, ObjectTypeID: firstNonEmpty(f.objectTypes[id], "0-1")})
		} else {
			out = append(out, audience.ListDescription{ListID: id, Status: audience.DescribeStatusNotFound})
		}
	}
	return out, nil
}

func (f *fakeConfigExplorer) RunQA(context.Context, string, string, string, string, bool, bool, []string) (*audience.QaOutcome, error) {
	return f.qa, nil
}

// fakeConfigAudiences is the audience builder: its explorer, and an attach that records.
type fakeConfigAudiences struct {
	explorer  *fakeConfigExplorer
	attached  []*explore.AttachExistingAudiencePayload
	attachErr error
	// during runs inside the attach, once: a second request arriving mid-stage.
	during func()
	// noRecord makes the attach succeed without returning the recorded audience row.
	noRecord bool
}

func (f *fakeConfigAudiences) EmailConfigExplorer() EmailConfigExplorer { return f.explorer }

func (f *fakeConfigAudiences) AttachExistingAudience(_ context.Context, p *explore.AttachExistingAudiencePayload) (*explore.AudienceAttachExistingResult, error) {
	f.attached = append(f.attached, p)
	if hook := f.during; hook != nil {
		f.during = nil
		hook()
	}
	if f.noRecord {
		return &explore.AudienceAttachExistingResult{}, f.attachErr
	}
	return &explore.AudienceAttachExistingResult{Audience: &explore.AudienceComposeRecordedAudience{ID: "aud-1", Version: 1}}, f.attachErr
}

// senderHubSpot is the wizard's HubSpot fake whose emails carry a sender.
type senderHubSpot struct {
	*fakeWizardHubSpot
	from      *hubspot.EmailFrom
	unknownID string
}

func (s *senderHubSpot) GetEmail(_ context.Context, id string) (*hubspot.Email, error) {
	if id == s.unknownID {
		return nil, errors.New("404")
	}
	return &hubspot.Email{ID: id, Name: "Template " + id, From: s.from}, nil
}

// ─── harness ───

const (
	cfgProject = "proj-cfg"
	cfgBrief   = "brief-cfg"
)

type configHarness struct {
	svc       *BriefService
	briefs    *fakeBriefRepo
	repo      *fakeEmailConfigRepo
	explorer  *fakeConfigExplorer
	audiences *fakeConfigAudiences
	hubspot   *senderHubSpot
}

func standardRows() []audience.SuppressionRow {
	return []audience.SuppressionRow{
		{Key: "lf_global_opt_outs", Label: "LF Global Opt-Outs", ListID: "900", Name: "LF Global Opt-Outs", Category: audience.SuppressionCategoryStandard},
		{Key: "lf_events_gdpr", Label: "LF Events GDPR Suppression", ListID: "901", Name: "LF Events GDPR Suppression", Category: audience.SuppressionCategoryStandard},
		{Key: "kernel", Label: "Kernel Domain Contacts", Category: audience.SuppressionCategoryStandard}, // not in HubSpot
		{Key: "brand", Label: "Brand opt-outs", ListID: "950", Name: "Acme opt-outs", Category: audience.SuppressionCategoryBrand},
	}
}

func newConfigHarness(t *testing.T, delivery model.DeliveryType) *configHarness {
	t.Helper()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey(cfgProject, cfgBrief)] = &model.CampaignBrief{
		ID: cfgBrief, ProjectID: cfgProject, DeliveryType: delivery, Stage: "Registration Open",
		Status:       model.BriefApproved,
		EventDetails: json.RawMessage(`{"eventName":"Synthetic Summit","startDate":"2027-03-02","newsletterBrand":""}`),
	}
	exp := &fakeConfigExplorer{
		lists: map[string]audience.ListRow{
			"100": {ListID: "100", Name: "Acme Newsletter"},
			"101": {ListID: "101", Name: "Acme Newsletter EU"},
			"200": {ListID: "200", Name: "Synthetic Summit 2027 Registration"},
			"900": {ListID: "900", Name: "LF Global Opt-Outs"},
			"901": {ListID: "901", Name: "LF Events GDPR Suppression"},
			"950": {ListID: "950", Name: "Acme opt-outs"},
		},
		searches:     map[string][]audience.ListRow{},
		suppressions: standardRows(),
		issues:       map[string][]audience.LastSentEmail{},
		count:        audience.PreviewCount{Exact: true, Count: 1234, Estimate: 1234},
		qa:           &audience.QaOutcome{Overall: audience.VerdictPass},
	}
	h := &configHarness{
		svc:       newTestBriefService(repo),
		briefs:    repo,
		repo:      newFakeEmailConfigRepo(),
		explorer:  exp,
		audiences: &fakeConfigAudiences{explorer: exp},
		hubspot:   &senderHubSpot{fakeWizardHubSpot: newFakeWizardHubSpot(), from: &hubspot.EmailFrom{FromName: "LF Events", ReplyTo: "events@example.org"}},
	}
	h.svc.SetWizardBackend(newFakeWizardSessionRepo(), fakeWizardResolver{client: h.hubspot}, &orderedAudienceRepo{})
	h.svc.SetEmailConfigBackend(h.repo, h.audiences)
	h.svc.SetClock(func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) })
	return h
}

func (h *configHarness) resolve(t *testing.T, in *briefs.EmailConfigurationInput) *briefs.EmailConfiguration {
	t.Helper()
	out, err := h.svc.ResolveEmailConfiguration(ctxWithActor(&model.Actor{Username: "operator"}), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: in,
	})
	require.NoError(t, err)
	return out
}

func missingFields(c *briefs.EmailConfiguration) []string {
	var out []string
	for _, q := range c.Missing {
		out = append(out, q.Field)
	}
	return out
}

func question(c *briefs.EmailConfiguration, field string) *briefs.EmailConfigQuestion {
	for _, q := range c.Missing {
		if q.Field == field {
			return q
		}
	}
	return nil
}

func sp(s string) *string { return &s }
func bp(b bool) *bool     { return &b }

// newsletterInput is the plain-words example: "From the events team, to all Acme subscribers,
// standard footer, tomorrow morning", after the model's extraction.
func newsletterInput() *briefs.EmailConfigurationInput {
	return &briefs.EmailConfigurationInput{
		Instruction: sp("From the events team, to all Acme subscribers, standard footer, tomorrow morning"),
		Sender:      &briefs.EmailConfigSenderInput{FromName: sp("Events Team")},
		Audience:    &briefs.EmailConfigAudienceInput{Kind: sp("subscribers"), NewsletterBrand: sp("Acme")},
		Schedule:    &briefs.EmailConfigScheduleInput{SendAt: sp("2026-12-15T09:00:00-08:00"), Timezone: sp("America/Los_Angeles")},
	}
}

// ─── resolve ───

func TestResolveEmailConfig_NewsletterAsksOnlyForWhatIsMissing(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{
		EmailID: "src-1", EmailName: "Acme Newsletter - November",
		IncludedLists: []audience.ListBrief{{ListID: "100", Name: "Acme Newsletter"}},
	}}

	out := h.resolve(t, newsletterInput())

	// Subject and body (copy is generated by the caller), and the one optional exclusions question.
	assert.ElementsMatch(t, []string{fieldSubject, fieldBodyHTML, fieldExtraExclusions}, missingFields(out))
	cfg := out.Config
	assert.Equal(t, "Events Team", *cfg.Sender.FromName)
	assert.Equal(t, "events@example.org", *cfg.Sender.ReplyTo, "the reply-to is inherited from the template")
	assert.Equal(t, "given", *cfg.Sender.Provenance)
	assert.Equal(t, "src-1", *cfg.Template.SourceEmailID)
	assert.Equal(t, "inherited", *cfg.Template.Provenance)
	assert.Equal(t, []string{"100"}, cfg.Audience.IncludeListIds)
	assert.Equal(t, []string{"900", "901"}, cfg.Audience.MandatorySuppressionListIds)
	assert.False(t, cfg.Audience.SuppressCurrentRegistrants, "a newsletter never excludes registrants")
	assert.Equal(t, model.FooterKeepTemplateChrome, *cfg.Footer.Mode)
	assert.True(t, cfg.Schedule.RecordedOnly)
	assert.Equal(t, "draft", out.Status)
	assert.Contains(t, strings.Join(out.Warnings, "\n"), "Kernel Domain Contacts", "an unresolved standard list is named")
	ex := question(out, fieldExtraExclusions)
	require.NotNil(t, ex)
	assert.False(t, ex.Required)
	require.Len(t, ex.Candidates, 1, "the brand list HubSpot suggested is offered")
	assert.Equal(t, "950", ex.Candidates[0].ID)
	assert.Contains(t, strings.Join(out.Summary, "\n"), "recorded, not applied")
}

func TestResolveEmailConfig_LaterResolveMergesAnswersAndResetsApproval(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", IncludedLists: []audience.ListBrief{{ListID: "100", Name: "Acme Newsletter"}}}}
	first := h.resolve(t, newsletterInput())

	// Pretend it was approved, then answer the questions: approval must not survive.
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	row.Status = model.EmailConfigApproved
	_, err := h.repo.Update(context.Background(), row, row.Version)
	require.NoError(t, err)

	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Copy:     &briefs.EmailConfigCopyInput{Subject: sp("This month at Acme"), BodyHTML: sp("<p>Hello</p>")},
		Audience: &briefs.EmailConfigAudienceInput{ExtraExclusionsConfirmed: bp(true)},
	})
	assert.Empty(t, missingFields(out))
	assert.Equal(t, "draft", out.Status)
	assert.Greater(t, out.Version, first.Version)
	assert.Equal(t, "Events Team", *out.Config.Sender.FromName, "an earlier answer is kept")
	assert.Equal(t, "From the events team, to all Acme subscribers, standard footer, tomorrow morning", *out.Instruction)
}

func TestResolveEmailConfig_BrandAmbiguityOffersCandidates(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.brands = []audience.NewsletterBrand{{Brand: "Acme"}, {Brand: "Globex"}}
	in := newsletterInput()
	in.Audience.NewsletterBrand = nil

	out := h.resolve(t, in)

	q := question(out, fieldNewsletterBrand)
	require.NotNil(t, q)
	assert.True(t, q.Required)
	var ids []string
	for _, c := range q.Candidates {
		ids = append(ids, c.ID)
	}
	assert.Equal(t, []string{"Acme", "Globex"}, ids)
}

func TestResolveEmailConfig_EventEmailDefaultsAndRegistrants(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1", EmailName: "Synthetic Summit - CFP"}}

	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: []string{"100"}, ExtraSuppressionListIds: []string{"950"}},
		Copy:     &briefs.EmailConfigCopyInput{Subject: sp("Join us")},
	})

	cfg := out.Config
	assert.Equal(t, model.FooterSentByOrg, *cfg.Footer.Mode)
	assert.Equal(t, hubspot.DefaultSentByOrg, *cfg.Footer.SentByOrg, "standard footer is the default")
	assert.True(t, cfg.Audience.SuppressCurrentRegistrants, "an event promotion before the event excludes registrants")
	assert.Equal(t, "Synthetic Summit 2027", *cfg.Audience.RegistrantsEdition, "edition is the event name plus the start date's year")
	assert.Equal(t, []string{"950"}, cfg.Audience.ExtraSuppressionListIds)
	assert.True(t, cfg.Audience.ExtraExclusionsConfirmed, "naming extras answers the question")
	assert.Nil(t, question(out, fieldExtraExclusions))
	assert.Equal(t, "evt-1", *cfg.Template.SourceEmailID)
}

func TestResolveEmailConfig_SeveralLastSendsAreAQuestionNotAGuess(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "a", EmailName: "A"}, {EmailID: "b", EmailName: "B"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{})
	q := question(out, fieldTemplate)
	require.NotNil(t, q)
	assert.Len(t, q.Candidates, 2)
	assert.Nil(t, out.Config.Template.SourceEmailID)
}

func TestResolveEmailConfig_RegistrantsKindNeedsAYearAndNeverSuppressesItsAudience(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("registrants"), RegistrantsEdition: sp("Synthetic Summit")},
	})
	require.NotNil(t, question(out, fieldEdition), "an edition without a year selects nobody, so it is asked")

	h.explorer.searches["Synthetic Summit 2027 Registration"] = []audience.ListRow{{ListID: "200", Name: "Synthetic Summit 2027 Registration"}}
	out = h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{RegistrantsEdition: sp("Synthetic Summit 2027")},
	})
	assert.Nil(t, question(out, fieldEdition))
	assert.Equal(t, []string{"200"}, out.Config.Audience.IncludeListIds)
	assert.False(t, out.Config.Audience.SuppressCurrentRegistrants, "registrants are the audience, never also suppressed")
}

// TestResolveEmailConfig_FailedRegistrantsLookupIsAsked: only a current-registrants lookup that
// succeeded and found no exact match may fall back to the registration list.
func TestResolveEmailConfig_FailedRegistrantsLookupIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	reg := audience.CurrentRegistrantsName("Synthetic Summit 2027")
	h.explorer.searchErrs = map[string]error{reg: errors.New("hubspot unavailable")}
	h.explorer.searches["Synthetic Summit 2027 Registration"] = []audience.ListRow{{ListID: "200", Name: "Synthetic Summit 2027 Registration"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("registrants"), RegistrantsEdition: sp("Synthetic Summit 2027")},
	})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.True(t, q.Required)
	assert.Contains(t, q.Question, "could not be looked up")
	assert.Empty(t, out.Config.Audience.IncludeListIds, "never the registration-list fallback")
}

// TestResolveEmailConfig_FailedLastSentReadIsAsked: a failed read of the event's earlier emails,
// partial results included, never chooses the template.
func TestResolveEmailConfig_FailedLastSentReadIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1", EmailName: "Synthetic Summit - CFP"}}
	h.explorer.lastSentErr = errors.New("hubspot unavailable")
	out := h.resolve(t, &briefs.EmailConfigurationInput{})
	q := question(out, fieldTemplate)
	require.NotNil(t, q)
	assert.True(t, q.Required)
	assert.Empty(t, out.Config.Template.SourceEmailID, "a partial read never picks the template")
}

func TestResolveEmailConfig_ExtraOverlappingASendListIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	_, err := h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief,
		Input: &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{
			Kind: sp("lists"), IncludeListIds: []string{"100"}, ExtraSuppressionListIds: []string{"100"},
		}},
	})
	var bad *briefs.BadRequestError
	require.ErrorAs(t, err, &bad)
}

func TestResolveEmailConfig_NoStandardSuppressionsIsNotStored(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.suppressErr = errors.New("hubspot down")
	_, err := h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{},
	})
	var unavailable *briefs.ConnServiceUnavailableError
	require.ErrorAs(t, err, &unavailable)
	_, gerr := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.ErrorIs(t, gerr, domain.ErrNotFound, "nothing is stored without the mandatory set")
}

func TestResolveEmailConfig_RefusesAPaidBriefAndAUUIDProject(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryPaidMarketing)
	_, err := h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{},
	})
	var bad *briefs.BadRequestError
	require.ErrorAs(t, err, &bad)

	_, err = h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: "0b8c4e0a-0000-4000-8000-000000000000", BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{},
	})
	require.ErrorAs(t, err, &bad, "the standing list is named from the slug, so a UUID scope is refused")
}

// TestEmailConfigInput_HasNoMandatoryField pins non-overridability by construction: the
// input types carry no field a caller could use to name or shrink the mandatory set.
func TestEmailConfigInput_HasNoMandatoryField(t *testing.T) {
	for _, v := range []any{briefs.EmailConfigurationInput{}, briefs.EmailConfigAudienceInput{}} {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		assert.NotContains(t, strings.ToLower(string(raw)), "mandatory")
	}
}

// ─── validate, approve, stage ───

func (h *configHarness) readyConfig(t *testing.T) *briefs.EmailConfiguration {
	t.Helper()
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", IncludedLists: []audience.ListBrief{{ListID: "100", Name: "Acme Newsletter"}}}}
	in := newsletterInput()
	in.Copy = &briefs.EmailConfigCopyInput{Subject: sp("This month at Acme"), BodyHTML: sp("<p>Hello</p>")}
	in.Audience.ExtraExclusionsConfirmed = bp(true)
	out := h.resolve(t, in)
	require.Empty(t, missingFields(out))
	return out
}

func (h *configHarness) validate(t *testing.T) *briefs.EmailConfigValidation {
	t.Helper()
	out, err := h.svc.ValidateEmailConfiguration(context.Background(), &briefs.ValidateEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief})
	require.NoError(t, err)
	return out
}

func TestValidateEmailConfig_PassesWithCountsAndBlocksEachReason(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)

	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	assert.Equal(t, "validated", v.Configuration.Status)
	require.NotNil(t, v.Count)
	assert.Equal(t, 1234, v.Count.Count)
	require.NotNil(t, v.Qa)
	assert.Equal(t, "PASS", v.Qa.Overall)

	// A standard list rebuilt since resolve: the stored mandatory set is stale.
	h.explorer.suppressions = append(standardRows(), audience.SuppressionRow{Key: "q3", ListID: "902", Name: "LF Master Exclusion Q3", Category: audience.SuppressionCategoryStandard})
	h.explorer.lists["902"] = audience.ListRow{ListID: "902", Name: "LF Master Exclusion Q3"}
	v = h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, "\n"), "out of date")

	// A send list deleted in HubSpot.
	h.explorer.suppressions = standardRows()
	delete(h.explorer.lists, "100")
	v = h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, "\n"), "missing or unreadable")

	// An unapproved brief.
	h.explorer.lists["100"] = audience.ListRow{ListID: "100", Name: "Acme Newsletter"}
	h.briefs.briefs[briefKey(cfgProject, cfgBrief)].Status = model.BriefDraft
	v = h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, "\n"), "not approved")
}

func TestValidateEmailConfig_OpenRequiredQuestionBlocks(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", IncludedLists: []audience.ListBrief{{ListID: "100"}}}}
	h.resolve(t, newsletterInput())
	v := h.validate(t)
	assert.False(t, v.OK)
	assert.Equal(t, "draft", v.Configuration.Status, "a failed validate leaves the row as it was")
}

func TestApproveEmailConfig_RequiresValidatedCurrentVersionAndAnActor(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	draft := h.readyConfig(t)
	approve := func(ctx context.Context, v int64) (*briefs.EmailConfiguration, error) {
		return h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v})
	}
	var conflict *briefs.ConflictError

	_, err := approve(ctxWithActor(&model.Actor{Username: "approver"}), draft.Version)
	require.ErrorAs(t, err, &conflict, "a draft cannot be approved")

	v := h.validate(t)
	_, err = approve(ctxWithActor(&model.Actor{Username: "approver"}), v.Configuration.Version-1)
	require.ErrorAs(t, err, &conflict, "a stale version cannot be approved")

	_, err = approve(context.Background(), v.Configuration.Version)
	var unauth *briefs.UnauthorizedError
	require.ErrorAs(t, err, &unauth, "nobody to name is no approval")

	out, err := approve(ctxWithActor(&model.Actor{Username: "approver"}), v.Configuration.Version)
	require.NoError(t, err)
	assert.Equal(t, "approved", out.Status)
	assert.Equal(t, "approver", *out.ApprovedBy, "the approver is the token's, never the payload's")
}

func TestStageEmailConfig_AttachesTheFullSuppressionSetAndCreatesOneDraft(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Sender:   &briefs.EmailConfigSenderInput{FromName: sp("Events Team"), ReplyTo: sp("team@example.org")},
		Copy:     &briefs.EmailConfigCopyInput{Subject: sp("Join us"), BodyHTML: sp("<p>Hi</p>")},
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: []string{"100"}, ExtraSuppressionListIds: []string{"950"}},
		Footer:   &briefs.EmailConfigFooterInput{SentByOrg: sp("Synthetic Foundation")},
		Schedule: &briefs.EmailConfigScheduleInput{SendAt: sp("2026-12-15T09:00:00Z")},
	})
	require.Empty(t, missingFields(out))
	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	ctx := ctxWithActor(&model.Actor{Username: "approver"})

	_, err := h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict, "a validated but unapproved configuration is not staged")
	require.Empty(t, h.audiences.attached)

	approved, err := h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)

	staged, err := h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.NoError(t, err)
	assert.NotEmpty(t, staged.JobID)
	assert.Equal(t, "staged", staged.Configuration.Status)
	assert.Contains(t, staged.Note, "DRAFT")

	require.Len(t, h.audiences.attached, 1)
	att := h.audiences.attached[0].Attach
	assert.Equal(t, []string{"100"}, att.IncludeListIds)
	assert.Equal(t, []string{"900", "901", "950"}, att.SuppressionListIds, "mandatory then extra, passed whole")
	assert.Equal(t, []string{"Synthetic Summit 2027"}, att.CurrentRegistrantsEvents)

	// A second stage with the same version is refused: one approval, one draft.
	_, err = h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.ErrorAs(t, err, &conflict)
	assert.Len(t, h.audiences.attached, 1)
}

func TestStageEmailConfig_FailedAttachReleasesTheClaim(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	ctx := ctxWithActor(&model.Actor{Username: "approver"})
	approved, err := h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)
	h.audiences.attachErr = &explore.ConflictError{Code: "409", Message: "a list holding a standing name cannot be reused"}

	_, err = h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "standing name")
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigValidated, row.Status, "back to validated: the version moved, so a human approves again")
	assert.Nil(t, row.ApprovedVersion)
}

func TestEmailConfigCreateConfig_CarriesSenderFooterAndCopy(t *testing.T) {
	c := &model.EmailConfiguration{Config: model.EmailConfigBody{
		Sender:   model.EmailConfigSender{FromName: "Events Team", ReplyTo: "team@example.org"},
		Copy:     model.EmailConfigCopy{Subject: "S", PreviewText: "P", BodyHTML: "<p>B</p>"},
		Footer:   model.EmailConfigFooter{Mode: model.FooterSentByOrg, SentByOrg: "Synthetic Foundation"},
		Template: model.EmailConfigTemplate{SourceEmailID: "src-1"},
	}}
	hc := emailConfigCreateConfig(c)["hubspotConfig"].(map[string]any)
	assert.Equal(t, "Events Team", hc["fromName"])
	assert.Equal(t, "team@example.org", hc["replyTo"])
	assert.Equal(t, "Synthetic Foundation", hc["sentByOrg"])
	assert.Equal(t, "src-1", hc["sourceEmailId"])

	c.Config.Footer = model.EmailConfigFooter{Mode: model.FooterKeepTemplateChrome}
	hc = emailConfigCreateConfig(c)["hubspotConfig"].(map[string]any)
	_, has := hc["sentByOrg"]
	assert.False(t, has, "a newsletter's footer is its kept chrome")
	_, hasAB := hc["abTestEnabled"]
	assert.False(t, hasAB, "A/B stays out of the configuration")
}

func TestDeleteBrief_ScrubsTheEmailConfiguration(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	require.NoError(t, h.svc.DeleteBrief(ctxWithActor(&model.Actor{Username: "operator"}), &briefs.DeleteBriefPayload{ProjectID: cfgProject, BriefID: cfgBrief}))
	assert.True(t, slices.Contains(h.repo.scrub, cfgBrief))
}

// TestStageEmailConfig_ConcurrentStageIsRefused: a second stage arriving while the first is
// between its checks and its HubSpot writes must be refused, or one approval makes two drafts.
// The first stage claims the row before writing anything; this pins that claim.
func TestStageEmailConfig_ConcurrentStageIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	ctx := ctxWithActor(&model.Actor{Username: "approver"})
	approved, err := h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)
	payload := &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version}

	var second error
	h.audiences.during = func() { _, second = h.svc.StageEmailConfiguration(ctx, payload) }
	_, err = h.svc.StageEmailConfiguration(ctx, payload)
	require.NoError(t, err)
	var conflict *briefs.ConflictError
	require.ErrorAs(t, second, &conflict, "the stage that arrived mid-flight must be refused")
	assert.Len(t, h.audiences.attached, 1, "only the first stage reached HubSpot")
}

// TestEmailConfig_ABriefWithADraftIsNotStagedAgain: create-campaigns is idempotent per brief and
// platform, so a second stage would hand back the first draft and apply nothing. Validate blocks
// it and stage refuses it, rather than reporting a success that changed nothing.
func TestEmailConfig_ABriefWithADraftIsNotStagedAgain(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	ctx := ctxWithActor(&model.Actor{Username: "approver"})
	approved, err := h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)

	// A draft staged meanwhile, for example from the UI.
	_, camps, _, _, _ := h.svc.ready()
	fake := camps.(*fakeCampaignRepo)
	fake.mu.Lock()
	if fake.existing == nil {
		fake.existing = map[string]*model.Campaign{}
	}
	fake.existing[legacySlotKey(cfgBrief, model.ProviderHubSpot)] = &model.Campaign{ID: "camp-1", ProjectID: cfgProject, BriefID: cfgBrief,
		Platform: model.ProviderHubSpot, PlatformCampaignID: "999", Status: "created"}
	fake.mu.Unlock()

	_, err = h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "already has a HubSpot draft")
	assert.Empty(t, h.audiences.attached, "nothing reached HubSpot")

	h.resolve(t, &briefs.EmailConfigurationInput{})
	v = h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, "\n"), "already has a HubSpot draft")
}

// TestResolveEmailConfig_ChoosingACandidateClosesTheQuestion: the guidance tells the model to
// answer a list question by sending a candidate's id in audience.include_list_ids. That must
// settle it, or the same question comes back on every resolve and validate never passes.
func TestResolveEmailConfig_ChoosingACandidateClosesTheQuestion(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.searches["Acme newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}, {ListID: "101", Name: "Acme Newsletter EU"}}
	out := h.resolve(t, newsletterInput())
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q, "several newsletter lists are a question")
	require.Len(t, q.Candidates, 2)

	out = h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{IncludeListIds: []string{q.Candidates[1].ID}}})
	assert.Nil(t, question(out, fieldIncludeListIDs), "the chosen candidate answers it")
	assert.Equal(t, []string{"101"}, out.Config.Audience.IncludeListIds)
}

// TestResolveEmailConfig_ANearMatchIsAskedNeverUsed: a single search hit that is not the named
// list is offered as a candidate, never silently made a send list; choosing it settles it.
func TestResolveEmailConfig_ANearMatchIsAskedNeverUsed(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.searches["Acme News"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListNames: []string{"Acme News"}}})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	require.Len(t, q.Candidates, 1)
	assert.Empty(t, out.Config.Audience.IncludeListIds)

	out = h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{IncludeListIds: []string{"100"}}})
	assert.Nil(t, question(out, fieldIncludeListIDs))
	assert.Equal(t, []string{"100"}, out.Config.Audience.IncludeListIds)
}

// TestResolveEmailConfig_ClearWithdrawsAStatement: clear is the only way to withdraw an answer.
func TestResolveEmailConfig_ClearWithdrawsAStatement(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{
		Kind: sp("lists"), IncludeListIds: []string{"100"}, ExtraSuppressionListIds: []string{"950"},
	}})
	require.Equal(t, []string{"950"}, out.Config.Audience.ExtraSuppressionListIds)
	out = h.resolve(t, &briefs.EmailConfigurationInput{Clear: []string{"audience.extra_suppression_list_ids", "audience.extra_exclusions_confirmed"}})
	assert.Empty(t, out.Config.Audience.ExtraSuppressionListIds)
	assert.NotNil(t, question(out, fieldExtraExclusions), "withdrawn extras reopen the question")
	assert.Equal(t, []string{"100"}, out.Config.Audience.IncludeListIds, "other statements are kept")
}

// TestStageEmailConfig_CallerCancelStillReleasesTheClaim: the release runs on a context the
// caller cannot cancel, so a disconnect never strands the row as staged with no draft.
func TestStageEmailConfig_CallerCancelStillReleasesTheClaim(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	actx := ctxWithActor(&model.Actor{Username: "approver"})
	approved, err := h.svc.ApproveEmailConfiguration(actx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(actx)
	h.audiences.during = cancel // the caller goes away mid-stage
	h.audiences.attachErr = context.Canceled
	_, err = h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.Error(t, err)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigValidated, row.Status, "released despite the cancel")
}

func (h *configHarness) approved(t *testing.T) *briefs.EmailConfiguration {
	t.Helper()
	h.readyConfig(t)
	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	out, err := h.svc.ApproveEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)
	return out
}

func (h *configHarness) stage(t *testing.T, version int64) error {
	t.Helper()
	_, err := h.svc.StageEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: version})
	return err
}

// TestStageEmailConfig_ARetryAfterAFailedStageNeedsANewApproval: a released stage moved the
// version twice; the old approval no longer names the row, so stage refuses until a human approves.
func TestStageEmailConfig_ARetryAfterAFailedStageNeedsANewApproval(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.audiences.attachErr = &explore.ConflictError{Code: "409", Message: "busy"}
	require.Error(t, h.stage(t, approved.Version))
	h.audiences.attachErr = nil

	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, row.Version), &conflict, "the current version is not an approved one")

	// A forged "approved" row whose approval is of an older version is refused too.
	row.Status = model.EmailConfigApproved
	old := row.Version - 3
	row.ApprovedVersion = &old
	_, err := h.repo.Update(context.Background(), row, row.Version)
	require.NoError(t, err)
	row, _ = h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	require.ErrorAs(t, h.stage(t, row.Version), &conflict)
	assert.Len(t, h.audiences.attached, 1, "only the first, failed attempt reached the attacher")
}

// TestEmailConfig_ADifferentPortalIsRefused: ids resolved in one portal are not used in another.
func TestEmailConfig_ADifferentPortalIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.hubspot.portal = "portal-2"
	var conflict *briefs.ConflictError
	err := h.stage(t, approved.Version)
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "portal-1")
	assert.Empty(t, h.audiences.attached, "nothing reached HubSpot")
	v := h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, "\n"), "now uses portal portal-2")
}

// TestStageEmailConfig_AStandardListAddedSinceValidateIsRefused: attach-existing would take the
// stale set as a deliberate partial selection, so stage re-checks before writing.
// TestStageEmailConfig_ATransientJobRecordFailureIsRetried: the job id is the only reference to
// the live job, so one failed write is retried and the id still lands on the row.
func TestStageEmailConfig_ATransientJobRecordFailureIsRetried(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.repo.failJobRecords = 1
	out, err := h.svc.StageEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.NoError(t, err)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, out.JobID, row.StagedJobID, "recorded on the retry")
	assert.NotContains(t, out.Note, "could not be recorded")
}

// TestStageEmailConfig_AnUnrecordedJobIdIsSaidInTheResponse: when every attempt fails, stage
// still answers with the job (never a retry that would stage again) and says the id is unrecorded.
func TestStageEmailConfig_AnUnrecordedJobIdIsSaidInTheResponse(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.repo.failJobRecords = emailConfigJobRecordAttempts
	out, err := h.svc.StageEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.NoError(t, err)
	require.NotEmpty(t, out.JobID)
	assert.Contains(t, out.Note, "could not be recorded")
	assert.Zero(t, h.repo.failJobRecords, "every attempt was made")
}

// TestApproveEmailConfig_ABriefNoLongerApprovedIsRefused: approve requires the brief approved,
// as validate and stage do.
func TestApproveEmailConfig_ABriefNoLongerApprovedIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	require.True(t, v.OK)
	h.briefs.briefs[briefKey(cfgProject, cfgBrief)].Status = model.BriefDraft
	_, err := h.svc.ApproveEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "not approved")
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigValidated, row.Status)
}

// TestEmailConfig_GetAndApproveRefuseAUUIDProject: every email-config handler takes the slug.
func TestEmailConfig_GetAndApproveRefuseAUUIDProject(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	const uuid = "8d5a1f3e-6b2c-4e7a-9f10-2a3b4c5d6e7f"
	var bad *briefs.BadRequestError
	_, err := h.svc.GetEmailConfiguration(context.Background(), &briefs.GetEmailConfigurationPayload{ProjectID: uuid, BriefID: cfgBrief})
	require.ErrorAs(t, err, &bad)
	_, err = h.svc.ApproveEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.ApproveEmailConfigurationPayload{ProjectID: uuid, BriefID: cfgBrief, ConfigVersion: 1})
	require.ErrorAs(t, err, &bad)
}

// TestValidateEmailConfig_AStandingListCoveringASendListBlocks: attach replaces the standard
// lists with the project's standing list, so validate checks that list too, not only the raw ids.
func TestValidateEmailConfig_AStandingListCoveringASendListBlocks(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	standing, err := audience.MasterListFilter([]string{"100", "900"})
	require.NoError(t, err)
	h.hubspot.lists = map[string]*hubspot.List{
		"77":  {ListID: "77", Name: audience.StandardSuppressionName(cfgProject), FilterBranch: standing},
		"100": {ListID: "100", Name: "Acme Newsletter", ProcessingType: "MANUAL"},
	}
	v := h.validate(t)
	assert.False(t, v.OK, "a send list the standing list excludes must block validate")
	assert.NotEmpty(t, v.Blocking)

	h.hubspot.lists["77"].FilterBranch, _ = audience.MasterListFilter([]string{"900"})
	v = h.validate(t)
	assert.True(t, v.OK, "blocking: %v", v.Blocking)
}

// TestEmailConfig_TheSharedLFConnectionIsRefused: on the LF-wide fallback connection a template
// can be another project's email, so resolve, validate and stage all refuse before any HubSpot read.
func TestEmailConfig_TheSharedLFConnectionIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.svc.SetWizardBackend(newFakeWizardSessionRepo(), fakeWizardResolver{client: h.hubspot, fromSystem: true}, &orderedAudienceRepo{})
	var conflict *briefs.ConflictError
	_, err := h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{}})
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "no HubSpot connection of its own")
	_, err = h.svc.ValidateEmailConfiguration(context.Background(), &briefs.ValidateEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief})
	require.ErrorAs(t, err, &conflict)
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	assert.Empty(t, h.audiences.attached, "nothing is written")
}

// TestEmailConfig_ABriefDetailsChangeVoidsTheConfiguration: re-approving the brief alone keeps
// the configuration; a change to its event details blocks validate, approve and stage.
func TestEmailConfig_ABriefDetailsChangeVoidsTheConfiguration(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	b := h.briefs.briefs[briefKey(cfgProject, cfgBrief)]
	b.Version++ // re-approved, details unchanged
	require.NoError(t, h.stage(t, approved.Version), "a re-approval alone does not void it")

	h2 := newConfigHarness(t, model.DeliveryNewsletter)
	approved2 := h2.approved(t)
	b2 := h2.briefs.briefs[briefKey(cfgProject, cfgBrief)]
	b2.EventDetails = json.RawMessage(`{"eventName":"Other Summit","startDate":"2027-09-01","newsletterBrand":""}`)
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h2.stage(t, approved2.Version), &conflict)
	assert.Contains(t, conflict.Message, "details changed")
	assert.Empty(t, h2.audiences.attached)

	v := h2.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, " "), "details changed")
}

// TestValidateEmailConfig_ASendListAlsoExcludedAsRegistrantsBlocks: an event email to named
// lists that include the edition's current-registrants list, while excluding those registrants,
// is caught at validate rather than refused by attach at stage.
func TestValidateEmailConfig_ASendListAlsoExcludedAsRegistrantsBlocks(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	reg := audience.CurrentRegistrantsName("Synthetic Summit 2027")
	h.explorer.lists["300"] = audience.ListRow{ListID: "300", Name: reg}
	h.explorer.searches[reg] = []audience.ListRow{{ListID: "300", Name: reg}}
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1", EmailName: "Synthetic Summit - CFP"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: []string{"300"}, ExtraExclusionsConfirmed: bp(true)},
		Copy:     &briefs.EmailConfigCopyInput{Subject: sp("Join us"), BodyHTML: sp("<p>Hi</p>")},
		Sender:   &briefs.EmailConfigSenderInput{FromName: sp("Events"), ReplyTo: sp("events@example.org")},
	})
	require.True(t, out.Config.Audience.SuppressCurrentRegistrants, "defaults on before the event")
	v := h.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, " "), "also excludes as the edition's current registrants")
	assert.Contains(t, strings.Join(v.Blocking, " "), "set audience.suppress_current_registrants to false", "clearing it only restores the default")
}

// TestValidateEmailConfig_ARegistrantsSendListMustSelectTheEdition: a current-registrants list
// inherited by name is checked like the exclusion path checks it: exactly this edition, in
// today's filter shape.
func TestValidateEmailConfig_ARegistrantsSendListMustSelectTheEdition(t *testing.T) {
	const edition = "Synthetic Summit 2027"
	reg := audience.CurrentRegistrantsName(edition)
	setup := func(t *testing.T, filter json.RawMessage) *briefs.EmailConfigValidation {
		t.Helper()
		h := newConfigHarness(t, model.DeliveryEmail)
		h.explorer.lists["300"] = audience.ListRow{ListID: "300", Name: reg}
		h.explorer.searches[reg] = []audience.ListRow{{ListID: "300", Name: reg}}
		h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1", EmailName: "Synthetic Summit - CFP"}}
		h.hubspot.lists = map[string]*hubspot.List{"300": {ListID: "300", Name: reg, FilterBranch: filter}}
		h.resolve(t, &briefs.EmailConfigurationInput{
			Audience: &briefs.EmailConfigAudienceInput{Kind: sp("registrants"), RegistrantsEdition: sp(edition), ExtraExclusionsConfirmed: bp(true)},
			Copy:     &briefs.EmailConfigCopyInput{Subject: sp("See you there"), BodyHTML: sp("<p>Hi</p>")},
			Sender:   &briefs.EmailConfigSenderInput{FromName: sp("Events"), ReplyTo: sp("events@example.org")},
		})
		return h.validate(t)
	}
	other, err := audience.CurrentRegistrantsFilter("Other Summit 2027")
	require.NoError(t, err)
	v := setup(t, other)
	assert.Contains(t, strings.Join(v.Blocking, " "), "does not select exactly the registrants")

	// Resolve's read of the list failed, so its stored name is just the id: validate still
	// checks it, by the live name.
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lists["300"] = audience.ListRow{ListID: "300", Name: reg}
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1", EmailName: "Synthetic Summit - CFP"}}
	h.hubspot.lists = map[string]*hubspot.List{"300": {ListID: "300", Name: reg, FilterBranch: other}}
	h.explorer.describeErr = errors.New("503")
	h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: []string{"300"}, RegistrantsEdition: sp(edition), ExtraExclusionsConfirmed: bp(true)},
		Copy:     &briefs.EmailConfigCopyInput{Subject: sp("See you there"), BodyHTML: sp("<p>Hi</p>")},
		Sender:   &briefs.EmailConfigSenderInput{FromName: sp("Events"), ReplyTo: sp("events@example.org")},
	})
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	require.Equal(t, []string{"300"}, row.Config.Audience.IncludeListNames, "the stored name is just the id")
	h.explorer.describeErr = nil
	v = h.validate(t)
	assert.Contains(t, strings.Join(v.Blocking, " "), "does not select exactly the registrants")

	good, err := audience.CurrentRegistrantsFilter(edition)
	require.NoError(t, err)
	v = setup(t, good)
	assert.NotContains(t, strings.Join(v.Blocking, " "), "registrants of "+edition)
	assert.NotContains(t, strings.Join(v.Blocking, " "), "older filter")
}

// TestApproveEmailConfig_ABriefDetailsChangeIsRefused: approve refuses a configuration whose
// brief details changed since resolve, and leaves the row validated.
func TestApproveEmailConfig_ABriefDetailsChangeIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	h.briefs.briefs[briefKey(cfgProject, cfgBrief)].EventDetails = json.RawMessage(`{"eventName":"Other Summit","startDate":"2027-09-01","newsletterBrand":""}`)
	_, err := h.svc.ApproveEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
		&briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, conflict.Message, "details changed")
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigValidated, row.Status)
}

// TestApproveEmailConfig_EachBasisFieldVoidsTheConfiguration: one row per field resolve chooses
// the template and lists from. Changing only that field after validate makes approve refuse; a
// field resolve does not read, or a reference email after the first, does not.
func TestApproveEmailConfig_EachBasisFieldVoidsTheConfiguration(t *testing.T) {
	const base = `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1"]}`
	for _, tc := range []struct {
		name    string
		stage   string
		details string
		voids   bool
	}{
		{name: "stage", stage: "Post-Event", details: base, voids: true},
		{name: "event name", details: `{"eventName":"Other Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1"]}`, voids: true},
		{name: "start date", details: `{"eventName":"Synthetic Summit","startDate":"2028-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1"]}`, voids: true},
		{name: "dates", details: `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"9-10 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1"]}`, voids: true},
		{name: "newsletter brand", details: `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Globex","referenceEmailIds":["ref-1"]}`, voids: true},
		{name: "first reference email", details: `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-2"]}`, voids: true},
		{name: "a second reference email", details: `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1","ref-9"]}`},
		{name: "location and speakers", details: `{"eventName":"Synthetic Summit","startDate":"2027-03-02","dates":"2-3 March 2027","newsletterBrand":"Acme","referenceEmailIds":["ref-1"],"location":"Elsewhere","speakers":["A Speaker"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newConfigHarness(t, model.DeliveryNewsletter)
			b := h.briefs.briefs[briefKey(cfgProject, cfgBrief)]
			b.EventDetails = json.RawMessage(base)
			h.readyConfig(t)
			v := h.validate(t)
			require.True(t, v.OK, "blocking: %v", v.Blocking)
			if tc.stage != "" {
				b.Stage = tc.stage
			}
			b.EventDetails = json.RawMessage(tc.details)
			_, err := h.svc.ApproveEmailConfiguration(ctxWithActor(&model.Actor{Username: "approver"}),
				&briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
			if !tc.voids {
				require.NoError(t, err)
				return
			}
			var conflict *briefs.ConflictError
			require.ErrorAs(t, err, &conflict)
			assert.Contains(t, conflict.Message, "details changed")
		})
	}
}

// TestEmailConfig_TheBasisCoversOnlyWhatResolveReads: editing a detail resolve does not read
// keeps the configuration; a row with no fingerprint fails closed.
func TestEmailConfig_TheBasisCoversOnlyWhatResolveReads(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	b := h.briefs.briefs[briefKey(cfgProject, cfgBrief)]
	b.EventDetails = json.RawMessage(`{"eventName":"Synthetic Summit","startDate":"2027-03-02","newsletterBrand":"","location":"Elsewhere","speakers":["A Speaker"]}`)
	require.NoError(t, h.stage(t, approved.Version), "a location or speaker edit does not void it")

	h2 := newConfigHarness(t, model.DeliveryNewsletter)
	h2.readyConfig(t)
	h2.repo.rows[cfgBrief].Config.BriefBasis = ""
	v := h2.validate(t)
	assert.False(t, v.OK)
	assert.Contains(t, strings.Join(v.Blocking, " "), "predates binding")
}

// TestResolveEmailConfig_AFailedRegistrationSearchIsARetryQuestion: the registration-list
// fallback search failing is a retry question, never "no registration list was found".
func TestResolveEmailConfig_AFailedRegistrationSearchIsARetryQuestion(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.searchErrs = map[string]error{"Synthetic Summit 2027 Registration": errors.New("503")}
	out := h.resolve(t, &briefs.EmailConfigurationInput{
		Audience: &briefs.EmailConfigAudienceInput{Kind: sp("registrants"), RegistrantsEdition: sp("Synthetic Summit 2027")},
	})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "could not be searched")
	assert.NotContains(t, q.Question, "was found")
}

// TestResolveEmailConfig_AnEmptyValueChangesNothing: only clear withdraws a statement.
func TestResolveEmailConfig_AnEmptyValueChangesNothing(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	out := h.resolve(t, &briefs.EmailConfigurationInput{Copy: &briefs.EmailConfigCopyInput{Subject: sp("  "), BodyHTML: sp("")}})
	require.NotNil(t, out.Config.Copy.Subject)
	require.NotNil(t, out.Config.Copy.BodyHTML)
	assert.Equal(t, "This month at Acme", *out.Config.Copy.Subject)
	assert.Equal(t, "<p>Hello</p>", *out.Config.Copy.BodyHTML)
}

// TestStageEmailConfig_AStandingListGrownSinceValidateIsRefused: stage re-runs validate's
// standing check before the claim, so dispatch never refuses after attach replaced the audience.
func TestStageEmailConfig_AStandingListGrownSinceValidateIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	standing, err := audience.MasterListFilter([]string{"100", "900"})
	require.NoError(t, err)
	h.hubspot.lists = map[string]*hubspot.List{
		"77":  {ListID: "77", Name: audience.StandardSuppressionName(cfgProject), FilterBranch: standing},
		"100": {ListID: "100", Name: "Acme Newsletter", ProcessingType: "MANUAL"},
	}
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	assert.Empty(t, h.audiences.attached)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigApproved, row.Status, "never claimed")
}

// TestResolveEmailConfig_AFailedNameSearchIsARetryQuestion: a failed search is never reported
// as "no list named ... was found".
func TestResolveEmailConfig_AFailedNameSearchIsARetryQuestion(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.searchErrs = map[string]error{"Acme Newsletter": errors.New("429")}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListNames: []string{"Acme Newsletter"}}})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "could not be looked up")
	assert.Contains(t, q.Question, "clear audience.include_list_names", "a supplied id alone would leave the failed search, and this question, open")
	assert.NotContains(t, q.Question, "was found")

	h2 := newConfigHarness(t, model.DeliveryNewsletter)
	h2.explorer.searchErrs = map[string]error{"Acme newsletter": errors.New("503")}
	out = h2.resolve(t, newsletterInput())
	q = question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "could not be searched")
}

// TestStageEmailConfig_ABriefEditedAfterApprovalIsRefused: an edit after validate returns the
// brief to draft; stage refuses before the claim and before attach writes any HubSpot list.
func TestStageEmailConfig_ABriefEditedAfterApprovalIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.briefs.briefs[briefKey(cfgProject, cfgBrief)].Status = model.BriefDraft
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	assert.Contains(t, conflict.Message, "not approved")
	assert.Empty(t, h.audiences.attached, "no HubSpot list is written")
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigApproved, row.Status, "the row is never claimed")
}

func TestStageEmailConfig_AStandardListAddedSinceValidateIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.explorer.suppressions = append(standardRows(), audience.SuppressionRow{Key: "q3", ListID: "902", Name: "LF Master Exclusion Q3", Category: audience.SuppressionCategoryStandard})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	assert.Contains(t, conflict.Message, "out of date")
	assert.Empty(t, h.audiences.attached)
}

// TestResolveEmailConfig_AStageInProgressIsNotOverwritten: a fresh claim holds the row; an
// abandoned one (older than emailConfigStaleClaim) does not.
func TestResolveEmailConfig_AStageInProgressIsNotOverwritten(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	row.Status = model.EmailConfigStaged
	_, err := h.repo.Update(context.Background(), row, row.Version)
	require.NoError(t, err)
	h.repo.rows[cfgBrief].UpdatedAt = time.Date(2026, 12, 14, 11, 59, 0, 0, time.UTC) // a minute ago

	_, err = h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{}})
	var conflict *briefs.ConflictError
	require.ErrorAs(t, err, &conflict)

	h.repo.rows[cfgBrief].UpdatedAt = time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC) // abandoned
	out := h.resolve(t, &briefs.EmailConfigurationInput{})
	assert.Equal(t, "draft", out.Status)
}

// TestResolveEmailConfig_ManyListsAreReadInBatches: describe accepts 25 ids per call; a
// configuration with more must still resolve and validate.
func TestResolveEmailConfig_ManyListsAreReadInBatches(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1"}}
	var ids []string
	for i := 0; i < 30; i++ {
		id := "5" + strconv.Itoa(100+i)
		h.explorer.lists[id] = audience.ListRow{ListID: id, Name: "List " + id}
		ids = append(ids, id)
	}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: ids}})
	assert.Len(t, out.Config.Audience.IncludeListIds, 30)
	assert.Nil(t, question(out, fieldIncludeListIDs))
	assert.Equal(t, "List 5100", out.Config.Audience.IncludeListNames[0], "names were read, not defaulted to ids")
	assert.NotContains(t, strings.Join(out.Warnings, "\n"), "could not be read")
}

// TestResolveEmailConfig_AMissingListIDIsAsked: describe's not_found placeholder carries the id,
// so presence of the id in the answer proves nothing.
func TestResolveEmailConfig_AMissingListIDIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListIds: []string{"100", "404404"}}})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "404404")
	assert.Equal(t, []string{"100"}, out.Config.Audience.IncludeListIds)
}

// TestResolveEmailConfig_ASingleNewsletterHitOfAnotherNameIsAsked and the brand is passed to the
// suppression lookup so its own opt-outs are offered.
func TestResolveEmailConfig_ASingleNewsletterHitOfAnotherNameIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.searches["Acme newsletter"] = []audience.ListRow{{ListID: "101", Name: "Acme Education Newsletter"}}
	out := h.resolve(t, newsletterInput())
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	require.Len(t, q.Candidates, 1)
	assert.Empty(t, out.Config.Audience.IncludeListIds)
	assert.Contains(t, h.explorer.brandsAsked, "Acme")

	h.explorer.searches["Acme newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}}
	out = h.resolve(t, &briefs.EmailConfigurationInput{})
	assert.Equal(t, []string{"100"}, out.Config.Audience.IncludeListIds, "the exact brand list is used")
}

// TestResolveEmailConfig_AnEventEmailNeedsItsBody: without one, dispatch skips the content
// rebuild and the approved footer and preview text would not be applied.
func TestResolveEmailConfig_AnEventEmailNeedsItsBody(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Copy: &briefs.EmailConfigCopyInput{Subject: sp("Join us")}})
	require.NotNil(t, question(out, fieldBodyHTML))
	assert.True(t, question(out, fieldBodyHTML).Required)
}

// TestResolveEmailConfig_DuplicateExactNamesAreAsked: HubSpot allows two lists with one name;
// taking the first would choose the recipients arbitrarily.
func TestResolveEmailConfig_DuplicateExactNamesAreAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.searches["Acme Newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}, {ListID: "103", Name: "acme newsletter"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("lists"), IncludeListNames: []string{"Acme Newsletter"}}})
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Len(t, q.Candidates, 2)
	assert.Empty(t, out.Config.Audience.IncludeListIds)

	h2 := newConfigHarness(t, model.DeliveryEmail)
	reg := audience.CurrentRegistrantsName("Synthetic Summit 2027")
	h2.explorer.searches[reg] = []audience.ListRow{{ListID: "201", Name: reg}, {ListID: "202", Name: reg}}
	out = h2.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{Kind: sp("registrants"), RegistrantsEdition: sp("Synthetic Summit 2027")}})
	q = question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Len(t, q.Candidates, 2)
}

// TestResolveEmailConfig_AMarkupOnlyNewsletterBodyIsStillAsked: dispatch refuses a body with no
// content (HasNewsletterContent) and stages the previous issue; resolve applies the same test.
func TestResolveEmailConfig_AMarkupOnlyNewsletterBodyIsStillAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", IncludedLists: []audience.ListBrief{{ListID: "100"}}}}
	in := newsletterInput()
	in.Copy = &briefs.EmailConfigCopyInput{Subject: sp("S"), BodyHTML: sp("<p> </p><div></div>")}
	out := h.resolve(t, in)
	assert.NotNil(t, question(out, fieldBodyHTML))

	h2 := newConfigHarness(t, model.DeliveryEmail)
	h2.explorer.lastSent = []audience.LastSentEmail{{EmailID: "evt-1"}}
	out = h2.resolve(t, &briefs.EmailConfigurationInput{Copy: &briefs.EmailConfigCopyInput{Subject: sp("S"), BodyHTML: sp("<p>&nbsp;</p>")}})
	assert.NotNil(t, question(out, fieldBodyHTML), "an event body needs visible text")
}

// TestStageEmailConfig_TheClaimStartsWithNoJob: a previous stage's job id must not survive a new
// claim, or resolve's "stage in progress" guard would not see the new stage.
func TestStageEmailConfig_TheClaimStartsWithNoJob(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	row.StagedJobID = "old-job"
	_, err := h.repo.Update(context.Background(), row, row.Version)
	require.NoError(t, err)
	// That update moved the version; restore the approval relationship stage requires.
	row, _ = h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	prev := row.Version
	row.ApprovedVersion = &prev
	_, err = h.repo.Update(context.Background(), row, row.Version)
	require.NoError(t, err)
	row, _ = h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	_ = approved

	var seen *model.EmailConfiguration
	h.audiences.during = func() { seen, _ = h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief) }
	require.NoError(t, h.stage(t, row.Version))
	require.NotNil(t, seen)
	assert.Equal(t, model.EmailConfigStaged, seen.Status)
	assert.Empty(t, seen.StagedJobID, "the claim carries no job id until this stage records its own")
}

// TestStageEmailConfig_AnAttachWithoutItsRecordIsRefused: the job is bound to the recorded
// audience; without the record it would send to whatever the newest audience is.
func TestStageEmailConfig_AnAttachWithoutItsRecordIsRefused(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.audiences.noRecord = true
	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	row, _ := h.repo.GetByBrief(context.Background(), cfgProject, cfgBrief)
	assert.Equal(t, model.EmailConfigValidated, row.Status, "released")
}

// TestResolveEmailConfig_AnUnrelatedChosenIDDoesNotDropANamedList: an id chosen for another list
// answers this name only when it is one of this name's own matches.
func TestResolveEmailConfig_AnUnrelatedChosenIDDoesNotDropANamedList(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryEmail)
	h.explorer.searches["Acme Newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}, {ListID: "101", Name: "Acme Newsletter EU"}}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{
		Kind: sp("lists"), IncludeListIds: []string{"101"}, IncludeListNames: []string{"Acme Newsletter"}}})
	assert.ElementsMatch(t, []string{"100", "101"}, out.Config.Audience.IncludeListIds, "the named list is kept beside the chosen one")
	assert.Nil(t, question(out, fieldIncludeListIDs))
}

// TestResolveEmailConfig_AGoneSendListOfTheLastIssueIsAsked: "all subscribers" is the previous
// issue's whole audience; inheriting only the lists that survive would drop the rest silently.
func TestResolveEmailConfig_AGoneSendListOfTheLastIssueIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", IncludedLists: []audience.ListBrief{
		{ListID: "100", Name: "Acme Newsletter"}, {ListID: "199", Name: "Acme Newsletter APAC", Missing: true}}}}
	out := h.resolve(t, newsletterInput())
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "Acme Newsletter APAC")
	require.Len(t, q.Candidates, 1)
	assert.Equal(t, "100", q.Candidates[0].ID)
	assert.Empty(t, out.Config.Audience.IncludeListIds, "never a narrower send without asking")
}

// TestEmailConfig_AFailedStandardSearchIsNeverAMissingList: the lenient read turns a failed search
// into a row with no id, which would drop a mandatory list from the set or the staleness check.
// The strict read makes it an error: resolve refuses and stage refuses before any write.
func TestEmailConfig_AFailedStandardSearchIsNeverAMissingList(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	approved := h.approved(t)
	h.explorer.strictErr = errors.New("429 on one standard term")

	var conflict *briefs.ConflictError
	require.ErrorAs(t, h.stage(t, approved.Version), &conflict)
	assert.Contains(t, conflict.Message, "could not all be read")
	assert.Empty(t, h.audiences.attached)

	_, err := h.svc.ResolveEmailConfiguration(context.Background(), &briefs.ResolveEmailConfigurationPayload{
		ProjectID: cfgProject, BriefID: cfgBrief, Input: &briefs.EmailConfigurationInput{}})
	var unavailable *briefs.ConnServiceUnavailableError
	require.ErrorAs(t, err, &unavailable)
}

// TestResolveEmailConfig_FailedHistoryReadIsAsked: a failed read of the brand's previous issue
// must not fall through to the name search and substitute "<brand> Newsletter" for its audience.
func TestResolveEmailConfig_FailedHistoryReadIsAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issuesErr = hubspot.ErrSearchIncomplete
	h.explorer.searches["Acme newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}}
	out := h.resolve(t, newsletterInput())
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.True(t, q.Required)
	assert.Contains(t, q.Question, "could not be read")
	assert.Empty(t, out.Config.Audience.IncludeListIds, "never the name-search fallback")
}

// TestResolveEmailConfig_UnreadablePreviousIssueListsAreAsked: a failed read of the previous
// issue's recipients must not become a name search that picks a different audience.
func TestResolveEmailConfig_UnreadablePreviousIssueListsAreAsked(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.issues["Acme"] = []audience.LastSentEmail{{EmailID: "src-1", ListsUnavailable: true}}
	h.explorer.searches["Acme newsletter"] = []audience.ListRow{{ListID: "100", Name: "Acme Newsletter"}}
	out := h.resolve(t, newsletterInput())
	q := question(out, fieldIncludeListIDs)
	require.NotNil(t, q)
	assert.Contains(t, q.Question, "could not be read")
	assert.Empty(t, out.Config.Audience.IncludeListIds, "never the name-search fallback")
}
