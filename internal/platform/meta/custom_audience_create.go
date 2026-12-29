// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Making a custom audience (#1207): website visitors, people who engaged with a Page, an Instagram
// business account or an Instant Form, and lookalikes. From Meta's Marketing API audience guides (website,
// engagement, lookalike and audience rules, read 2026-12-29); never run live. No personal data is sent:
// Meta fills every audience itself.

// The kinds of audience CreateCustomAudience makes.
const (
	AudienceKindWebsite   = "website"
	AudienceKindPage      = "page"
	AudienceKindInstagram = "instagram"
	AudienceKindLeadForm  = "lead_form"
	AudienceKindLookalike = "lookalike"
)

// Limits. AudienceRatioMax (a percentage) is Meta's, as is each audienceSource's maxDays; the others are this
// service's caps.
const (
	AudienceNameMax        = 200
	AudienceDescriptionMax = 500
	AudienceURLTextMax     = 500
	AudienceURLTextsMax    = 10
	AudienceCountriesMax   = 25
	AudienceRatioMax       = 20

	secondsPerDay = 24 * 60 * 60
)

// audienceSource is one kind of audience Meta fills by a rule. maxDays is Meta's retention limit: 180 days
// for a website (its guide's retention_days, and the longest prefill), 730 for a Page or an Instagram
// account, 90 for a lead form.
type audienceSource struct {
	sourceType string
	maxDays    int
	events     []string
}

// audienceSources holds the rule-based kinds. page_liked is left out: Meta gives it its own rule, without
// a retention and never beside another event.
var audienceSources = map[string]audienceSource{
	AudienceKindWebsite: {sourceType: "pixel", maxDays: 180},
	AudienceKindPage: {sourceType: "page", maxDays: 730, events: []string{
		"page_engaged", "page_visited", "page_post_interaction", "page_cta_clicked", "page_messaged", "page_or_post_save"}},
	AudienceKindInstagram: {sourceType: "ig_business", maxDays: 730, events: []string{
		"ig_business_profile_all", "ig_business_profile_visit", "ig_business_profile_engaged", "ig_user_messaged_business", "ig_business_profile_ad_saved"}},
	AudienceKindLeadForm: {sourceType: "lead", maxDays: 90, events: []string{
		"lead_generation_opened", "lead_generation_dropoff", "lead_generation_submitted"}},
}

// AudienceKinds and AudienceEvents are every accepted kind and event, in a fixed order.
var (
	AudienceKinds  = []string{AudienceKindWebsite, AudienceKindPage, AudienceKindInstagram, AudienceKindLeadForm, AudienceKindLookalike}
	AudienceEvents = slices.Concat(audienceSources[AudienceKindPage].events, audienceSources[AudienceKindInstagram].events, audienceSources[AudienceKindLeadForm].events)
)

// ErrAudienceInvalid marks an audience the rules refuse. The text names the field and the rule, never the
// caller's value.
var ErrAudienceInvalid = errors.New("meta: custom audience not accepted")

// CustomAudienceSpec is one audience to make. Kind decides which of the fields after Description apply; one
// that does not is refused, never dropped.
type CustomAudienceSpec struct {
	Name        string
	Description string
	Kind        string
	// RetentionDays is how long someone stays in a rule-based audience after they last matched.
	RetentionDays int
	// PixelID and URLContains are the website kind's: a page view counts when the page address contains any
	// of the texts, ignoring case.
	PixelID     string
	URLContains []string
	// Event is what the person did, for the page, instagram and lead_form kinds. The Page is always the
	// connection's.
	Event           string
	InstagramUserID string
	LeadFormID      string
	// The lookalike's: the audience to resemble, where to look, and how much of that population to take, as
	// a percentage. With StartingRatioPercent the closest part up to it is left out.
	OriginAudienceID     string
	Countries            []string
	RatioPercent         int
	StartingRatioPercent int
}

// NeedsPage reports whether the audience is about the connection's Page.
func (s CustomAudienceSpec) NeedsPage() bool {
	return s.Kind == AudienceKindPage || s.Kind == AudienceKindLeadForm
}

// CreatedCustomAudience is the audience Meta made.
type CreatedCustomAudience struct {
	ID   string
	Name string
}

func audienceInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrAudienceInvalid}, args...)...)
}

// audienceText trims raw and checks its length and that it has no control characters.
func audienceText(raw, field string, minLen, maxLen int) (string, error) {
	s := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(s); n < minLen || n > maxLen {
		return "", audienceInvalid("%s must be %d to %d characters after trimming", field, minLen, maxLen)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", audienceInvalid("%s must not contain control characters", field)
	}
	return s, nil
}

func audienceID(raw, field string) (string, error) {
	s := strings.TrimSpace(raw)
	if !numericIDRE.MatchString(s) || len(s) > maxMetaIDDigits {
		return "", audienceInvalid("%s must be a numeric Meta id", field)
	}
	return s, nil
}

// NormalizeCustomAudienceSpec checks in against every rule and returns it trimmed. Nothing is defaulted.
func NormalizeCustomAudienceSpec(in CustomAudienceSpec) (CustomAudienceSpec, error) {
	out := CustomAudienceSpec{Kind: in.Kind}
	if !slices.Contains(AudienceKinds, in.Kind) {
		return out, audienceInvalid("kind must be one of %s", strings.Join(AudienceKinds, ", "))
	}
	var err error
	if out.Name, err = audienceText(in.Name, "name", 1, AudienceNameMax); err != nil {
		return out, err
	}
	if out.Description, err = audienceText(in.Description, "description", 0, AudienceDescriptionMax); err != nil {
		return out, err
	}
	for _, f := range []struct {
		field string
		set   bool
		kinds []string
	}{
		{"pixel_id", in.PixelID != "", []string{AudienceKindWebsite}},
		{"url_contains", in.URLContains != nil, []string{AudienceKindWebsite}},
		{"event", in.Event != "", []string{AudienceKindPage, AudienceKindInstagram, AudienceKindLeadForm}},
		{"instagram_user_id", in.InstagramUserID != "", []string{AudienceKindInstagram}},
		{"lead_form_id", in.LeadFormID != "", []string{AudienceKindLeadForm}},
		{"origin_audience_id", in.OriginAudienceID != "", []string{AudienceKindLookalike}},
		{"countries", in.Countries != nil, []string{AudienceKindLookalike}},
		{"ratio_percent", in.RatioPercent != 0, []string{AudienceKindLookalike}},
		{"starting_ratio_percent", in.StartingRatioPercent != 0, []string{AudienceKindLookalike}},
		{"retention_days", in.RetentionDays != 0, []string{AudienceKindWebsite, AudienceKindPage, AudienceKindInstagram, AudienceKindLeadForm}},
	} {
		if f.set && !slices.Contains(f.kinds, in.Kind) {
			return out, audienceInvalid("%s does not apply to a %s audience", f.field, in.Kind)
		}
	}
	if in.Kind == AudienceKindLookalike {
		return normalizeLookalike(in, out)
	}
	src := audienceSources[in.Kind]
	if in.RetentionDays < 1 || in.RetentionDays > src.maxDays {
		return out, audienceInvalid("retention_days must be 1 to %d for a %s audience", src.maxDays, in.Kind)
	}
	out.RetentionDays = in.RetentionDays
	if len(src.events) > 0 {
		if !slices.Contains(src.events, in.Event) {
			return out, audienceInvalid("event must be one of %s for a %s audience", strings.Join(src.events, ", "), in.Kind)
		}
		out.Event = in.Event
	}
	switch in.Kind {
	case AudienceKindWebsite:
		if out.PixelID, err = audienceID(in.PixelID, "pixel_id"); err != nil {
			return out, err
		}
		if n := len(in.URLContains); n < 1 || n > AudienceURLTextsMax {
			return out, audienceInvalid("url_contains must hold 1 to %d texts", AudienceURLTextsMax)
		}
		for i, raw := range in.URLContains {
			s, err := audienceText(raw, fmt.Sprintf("url_contains[%d]", i), 1, AudienceURLTextMax)
			if err != nil {
				return out, err
			}
			out.URLContains = append(out.URLContains, s)
		}
	case AudienceKindInstagram:
		if out.InstagramUserID, err = audienceID(in.InstagramUserID, "instagram_user_id"); err != nil {
			return out, err
		}
	case AudienceKindLeadForm:
		if out.LeadFormID, err = audienceID(in.LeadFormID, "lead_form_id"); err != nil {
			return out, err
		}
	}
	return out, nil
}

func normalizeLookalike(in, out CustomAudienceSpec) (CustomAudienceSpec, error) {
	var err error
	if out.OriginAudienceID, err = audienceID(in.OriginAudienceID, "origin_audience_id"); err != nil {
		return out, err
	}
	if n := len(in.Countries); n < 1 || n > AudienceCountriesMax {
		return out, audienceInvalid("countries must hold 1 to %d country codes", AudienceCountriesMax)
	}
	for i, raw := range in.Countries {
		cc := strings.ToUpper(strings.TrimSpace(raw))
		if _, ok := iso3166Alpha2[cc]; !ok {
			return out, audienceInvalid("countries[%d] must be an ISO 3166-1 alpha-2 country code, such as GB (not UK)", i)
		}
		if metaIneligibleCountries[cc] {
			return out, audienceInvalid("countries[%d] is a country Meta ads cannot target", i)
		}
		if slices.Contains(out.Countries, cc) {
			return out, audienceInvalid("countries[%d] is listed twice", i)
		}
		out.Countries = append(out.Countries, cc)
	}
	if in.RatioPercent < 1 || in.RatioPercent > AudienceRatioMax {
		return out, audienceInvalid("ratio_percent must be 1 to %d", AudienceRatioMax)
	}
	if in.StartingRatioPercent < 0 || in.StartingRatioPercent >= in.RatioPercent {
		return out, audienceInvalid("starting_ratio_percent must be at least 1 and below ratio_percent")
	}
	out.RatioPercent, out.StartingRatioPercent = in.RatioPercent, in.StartingRatioPercent
	return out, nil
}

// customAudienceCreateBody is the POST body for a normalized spec. rule and lookalike_spec are JSON text,
// as Meta types them. subtype is sent for a lookalike only: Meta no longer takes it for the others.
func customAudienceCreateBody(s CustomAudienceSpec, pageID string) (map[string]any, error) {
	body := map[string]any{"name": s.Name}
	putNonEmpty(body, "description", s.Description)
	if s.Kind == AudienceKindLookalike {
		spec := map[string]any{
			"ratio":         float64(s.RatioPercent) / 100,
			"location_spec": map[string]any{"geo_locations": map[string]any{"countries": s.Countries}},
		}
		if s.StartingRatioPercent > 0 {
			spec["starting_ratio"] = float64(s.StartingRatioPercent) / 100
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			return nil, err
		}
		body["subtype"], body["origin_audience_id"], body["lookalike_spec"] = lookalikeSubtype, s.OriginAudienceID, string(raw)
		return body, nil
	}
	id := map[string]string{AudienceKindWebsite: s.PixelID, AudienceKindPage: pageID, AudienceKindInstagram: s.InstagramUserID, AudienceKindLeadForm: s.LeadFormID}[s.Kind]
	filter := map[string]any{"operator": "and", "filters": []any{map[string]any{"field": "event", "operator": "eq", "value": s.Event}}}
	if s.Kind == AudienceKindWebsite {
		var urls []any
		for _, u := range s.URLContains {
			urls = append(urls, map[string]any{"field": "url", "operator": "i_contains", "value": u})
		}
		filter = map[string]any{"operator": "or", "filters": urls}
	}
	raw, err := json.Marshal(map[string]any{"inclusions": map[string]any{"operator": "or", "rules": []any{map[string]any{
		"event_sources":     []any{map[string]any{"id": id, "type": audienceSources[s.Kind].sourceType}},
		"retention_seconds": s.RetentionDays * secondsPerDay,
		"filter":            filter,
	}}}})
	if err != nil {
		return nil, err
	}
	// prefill is Meta's default, sent so the audience does not depend on it: past activity counts too.
	body["rule"], body["prefill"] = string(raw), true
	return body, nil
}

// CustomAudienceNotCreatedError reports a create that stopped before the audience was sent. Definite is a
// refusal by Meta of the read before it, which a retry repeats. It has no Unwrap, so a failed READ is never
// taken for an audience that may exist.
type CustomAudienceNotCreatedError struct {
	Definite bool
	msg      string
}

func (e *CustomAudienceNotCreatedError) Error() string { return e.msg }

// customAudienceUnconfirmedError marks a sent create whose outcome is unknown (IsOutcomeUnconfirmed).
type customAudienceUnconfirmedError struct{ err error }

func (e *customAudienceUnconfirmedError) Error() string     { return e.err.Error() }
func (e *customAudienceUnconfirmedError) Unwrap() error     { return e.err }
func (e *customAudienceUnconfirmedError) Unconfirmed() bool { return true }

// customAudienceThrottleCode is the rate limit Meta documents for custom audience calls, which
// graphRateLimitCodes does not hold.
const customAudienceThrottleCode = 80003

// classifyCustomAudienceCall is classifyLeadFormCall, reading customAudienceThrottleCode as a throttle too.
func classifyCustomAudienceCall(err error) AdSetWriteOutcome {
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == customAudienceThrottleCode {
		return AdSetWriteUnconfirmed
	}
	return classifyLeadFormCall(err)
}

// customAudienceReadTimeout bounds the read before the create, so the POST keeps most of the caller's time.
const customAudienceReadTimeout = 10 * time.Second

// checkAudienceSource proves that the audience or form the spec names is this connection's: a lookalike's
// origin is a custom audience of accountID, and a lead form is on the connection's Page. A form that is no
// longer active is accepted, since the people who used it still count. The other kinds need no read: the
// Page is the connection's own, and Meta refuses a pixel or an Instagram account it does not allow.
func (c *Client) checkAudienceSource(ctx context.Context, accountID string, s CustomAudienceSpec) error {
	var what, path string
	switch s.Kind {
	case AudienceKindLookalike:
		what, path = "origin_audience_id", "/"+s.OriginAudienceID+"?fields="+customAudienceFields
	case AudienceKindLeadForm:
		what, path = "lead_form_id", "/"+s.LeadFormID+"?fields=id,page"
	default:
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, customAudienceReadTimeout)
	defer cancel()
	raw, err := c.getChecked(readCtx, path)
	if err != nil {
		notCreated := &CustomAudienceNotCreatedError{msg: what + " could not be read, so no audience was created"}
		var ae *APIError
		if errors.As(err, &ae) {
			notCreated.msg += " (" + ae.RefusalCodes() + ")"
			notCreated.Definite = classifyCustomAudienceCall(err) == AdSetWriteRejected
		}
		return notCreated
	}
	unreadable := &CustomAudienceNotCreatedError{msg: "Meta's answer about " + what + " could not be read, so no audience was created"}
	if s.Kind == AudienceKindLeadForm {
		var form leadFormNode
		if json.Unmarshal(raw, &form) != nil || form.ID != s.LeadFormID || form.Page == nil || form.Page.ID == "" {
			return unreadable
		}
		if form.Page.ID != c.account.PageID {
			return domain.PreflightRefusalf("lead_form_id is a form of a different Page than this connection's, so no audience was created")
		}
		return nil
	}
	var origin customAudienceOwner
	if json.Unmarshal(raw, &origin) != nil {
		return unreadable
	}
	if origin.ID != s.OriginAudienceID || !statusTokenRE.MatchString(origin.Subtype) || !sameMetaAccount(origin.AccountID, accountID) {
		return domain.PreflightRefusalf("origin_audience_id is not a custom audience of the connected ad account, so no audience was created")
	}
	return nil
}

// CreateCustomAudience makes one audience in accountID (act_<digits>) with POST /act_<id>/customaudiences.
// The POST is sent once. An unclear outcome satisfies IsOutcomeUnconfirmed, and a definite refusal is an
// *APIError without Meta's text. A refusal or failure before the POST is a PreflightRefusal or a
// *CustomAudienceNotCreatedError.
func (c *Client) CreateCustomAudience(ctx context.Context, accountID string, spec CustomAudienceSpec) (*CreatedCustomAudience, error) {
	s, err := NormalizeCustomAudienceSpec(spec)
	if err != nil {
		return nil, err
	}
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("create meta custom audience: %w", err)
	}
	if s.NeedsPage() && ValidatePageID(c.account.PageID) != nil {
		return nil, errors.New("create meta custom audience: the connection's page_id is not a numeric Page id")
	}
	body, err := customAudienceCreateBody(s, c.account.PageID)
	if err != nil {
		return nil, fmt.Errorf("create meta custom audience: %w", err)
	}
	if err := c.checkAudienceSource(ctx, accountID, s); err != nil {
		return nil, err
	}
	path := "/" + accountID + "/customaudiences"
	var answer rawBody
	if err := c.doCreate(ctx, path, body, &answer); err != nil {
		switch classifyCustomAudienceCall(err) {
		case AdSetWriteUnconfirmed:
			return nil, &customAudienceUnconfirmedError{err: withholdUpstreamText(err)}
		case AdSetWriteNotSent:
			return nil, &CustomAudienceNotCreatedError{msg: "the audience could not be sent to Meta, so no audience was created"}
		}
		return nil, withholdUpstreamText(err)
	}
	var created struct {
		ID graphID `json:"id"`
	}
	if identityjson.Check(answer.b) != nil || json.Unmarshal(answer.b, &created) != nil || !leadFormIDRE.MatchString(string(created.ID)) {
		return nil, &customAudienceUnconfirmedError{err: &transportError{Method: http.MethodPost, Path: path,
			Err: errors.New("the answer to the audience create held no usable audience id")}}
	}
	return &CreatedCustomAudience{ID: string(created.ID), Name: s.Name}, nil
}
