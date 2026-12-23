// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package model holds the campaign service domain entities.
package model

import (
	"context"
	"strings"
	"time"
)

// Provider identifies a marketing platform. Each provider maps to its own
// strongly-typed connection table (google_ads_connections, …). Connections are
// singleton per provider per project.
type Provider string

// Supported providers: six PAID ad platforms plus hubspot, the EMAIL channel (see
// ChannelKind). Organic/community channels are added later.
const (
	ProviderGoogleAds    Provider = "google-ads"
	ProviderLinkedInAds  Provider = "linkedin-ads"
	ProviderMetaAds      Provider = "meta-ads"
	ProviderRedditAds    Provider = "reddit-ads"
	ProviderTwitterAds   Provider = "twitter-ads"
	ProviderMicrosoftAds Provider = "microsoft-ads"
	ProviderHubSpot      Provider = "hubspot"
)

// SystemProjectID is the reserved connection scope holding the LF-owned platform
// credentials a project falls back to when it has connected no account of its own.
//
// A reserved scope rather than a new table or LFX_SYS_* environment variables: a
// system account needs exactly what a project account needs (encryption at rest,
// an account id, provider config, a status, an If-Match version, an updated_by
// trail), so bootstrap and account discovery work on it with no new code.
//
// The value is deliberately UNREACHABLE through the API: projectSlugProblem's
// `^[a-z0-9]+(-[a-z0-9]+)*$` cannot match the colon, so no create endpoint can
// plant a row here. Necessary but NOT sufficient — the other paths stay permissive
// on project_id for historical UUID rows and reject this scope explicitly (see
// rejectSystemScope in internal/service).
const SystemProjectID = "system:linuxfoundation"

// providerConfigKeys lists the non-secret, provider-specific config keys each provider
// PERSISTS, in snake_case wire form and in a fixed order. It is exhaustive by construction:
// storage gives each key its own column, so a key that is not here has nowhere to be written.
//
// It lives in the domain rather than beside the SQL because two callers need the SAME answer
// for opposite reasons — the repository builds its column list from it, and any writer that
// accepts operator- or caller-supplied config must REJECT a key outside it. Two copies would
// let the second drift into accepting a key the first silently drops.
//
// The values are compile-time constants, never input, which is what makes interpolating them
// into SQL safe.
var providerConfigKeys = map[Provider][]string{
	ProviderGoogleAds:   {"login_customer_id"},
	ProviderLinkedInAds: {"org_id"},
	ProviderMetaAds:     {"page_id", "app_id"},
	// conversion_pixel_id is stored on the CONNECTION, not per campaign: it identifies the
	// advertiser's pixel, which is a property of the ad account and the same for every
	// campaign created through it. Reddit requires it on EVERY campaign create observed on
	// the LF account (2026-08-13) — including CLICKS/Traffic, not only CONVERSIONS as the
	// docs describe — so a campaign that cannot supply one cannot be created at all.
	ProviderRedditAds: {"conversion_pixel_id"},
	// as_user_id is the connection's declared PUBLISHING IDENTITY: which promotable handle
	// a nullcast tweet is authored under. It is a connection fact rather than a campaign
	// one because it is an authorization answer — the client's promotable-users check says
	// a handle is promotable by this AD ACCOUNT, which on the shared LF system connection
	// is true of every LF handle, so it cannot say whether a given project may publish as
	// it. Optional: where it is absent the dispatcher behaves as before.
	ProviderTwitterAds:   {"funding_instrument_id", "as_user_id"},
	ProviderMicrosoftAds: {"customer_id"},
	ProviderHubSpot:      {"portal_id", "sender_email", "sender_name", "brand_kit"},
}

// ConfigKeys returns the provider's persisted config keys in their fixed order. The slice is a
// copy: callers append to it to build column lists, and appending to the package's own backing
// array would corrupt it for everyone else.
func (p Provider) ConfigKeys() []string {
	keys := providerConfigKeys[p]
	out := make([]string, len(keys))
	copy(out, keys)
	return out
}

// Table returns the Postgres table name backing this provider's connections.
func (p Provider) Table() string {
	switch p {
	case ProviderGoogleAds:
		return "google_ads_connections"
	case ProviderLinkedInAds:
		return "linkedin_ads_connections"
	case ProviderMetaAds:
		return "meta_ads_connections"
	case ProviderRedditAds:
		return "reddit_ads_connections"
	case ProviderTwitterAds:
		return "twitter_ads_connections"
	case ProviderMicrosoftAds:
		return "microsoft_ads_connections"
	case ProviderHubSpot:
		return "hubspot_connections"
	default:
		return ""
	}
}

// Valid reports whether p is a known, CLASSIFIED provider (see the note on Kind() below for
// why classification is the gate rather than Table()).
func (p Provider) Valid() bool { return validFrom(p.Table(), p.Kind()) }

// validFrom is the validity PREDICATE, split out so it is testable on its own. No real
// provider has a table without a kind — that is the invariant Valid() enforces — so a test
// written against the constants can never exercise the table-but-unclassified case, and would
// silently pass even if Valid() stopped consulting Kind(). Feeding the predicate directly is
// the only way to pin the coupling. See TestValidFromRequiresBothTableAndKind.
func validFrom(table string, kind ChannelKind) bool { return table != "" && kind != "" }

// ChannelKind classifies what KIND of marketing channel a provider is. The distinction is
// BEHAVIOURAL, not cosmetic: a paid ad channel CREATES a campaign that spends budget and can
// be paused/resumed mid-flight, whereas the email channel STAGES a draft a human sends — it
// has no budget, no delivery this service controls, and nothing to pause. Code that branches
// on "is this an ad platform?" should ask here rather than comparing against ProviderHubSpot,
// so adding a second email provider does not mean hunting down every hardcoded check.
type ChannelKind string

// Channel kinds.
const (
	// ChannelPaidAds is an ad platform: budgeted, dispatchable, and pausable.
	ChannelPaidAds ChannelKind = "paid-ads"
	// ChannelEmail is the email channel: stages a draft, no budget, not pausable.
	ChannelEmail ChannelKind = "email"
)

// Kind reports the channel kind of p. An unknown provider returns "" (mirroring Table()).
//
// This deliberately enumerates each provider rather than defaulting: a NEW provider added to
// the Provider list will return "" here until it is classified, which surfaces the omission
// instead of silently inheriting the wrong behaviour.
func (p Provider) Kind() ChannelKind {
	switch p {
	case ProviderGoogleAds, ProviderLinkedInAds, ProviderMetaAds,
		ProviderRedditAds, ProviderTwitterAds, ProviderMicrosoftAds:
		return ChannelPaidAds
	case ProviderHubSpot:
		return ChannelEmail
	default:
		return ""
	}
}

// Valid is deliberately defined in terms of Kind(), not Table(). Go cannot enumerate a const
// block, so no test can prove a hand-written list is complete — but tying VALIDITY to
// CLASSIFICATION makes the compiler's job unnecessary: a provider that Kind() does not
// classify is not a valid provider at all, so it is rejected by every Valid() check on the
// request path rather than silently taking a default branch deep inside the service.
//
// The practical effect: adding a provider constant and a Table() case without a Kind() case
// yields a provider the API rejects outright — a loud, immediate failure at the boundary
// instead of a subtle misclassification. See TestValidFromRequiresBothTableAndKind.

// IsPaidAds reports whether p is a paid ad channel (budgeted, pausable) rather than email.
func (p Provider) IsPaidAds() bool { return p.Kind() == ChannelPaidAds }

// AllProviders returns every provider this service supports, in a stable order.
//
// This is the ENUMERABLE source of truth that makes exhaustiveness testable: Go has no way to
// iterate a const block, so without it a test can only walk a hand-maintained list — and a new
// provider omitted from both Kind() and that list would pass silently. Tests iterate this and
// assert each entry classifies, so adding a provider here (which you must, to make it usable)
// forces it to be classified too.
//
// Keep in sync with the Provider constants above. TestAllProvidersAreValidAndUnique catches a
// DUPLICATE or a table-less entry here, but it cannot prove completeness: Go cannot enumerate
// a const block, so a provider constant omitted from this list is not detectable by any test.
// Valid() requiring Kind() is the real backstop — an unclassified provider is invalid whether
// or not anyone remembered to list it.
func AllProviders() []Provider {
	return []Provider{
		ProviderGoogleAds,
		ProviderLinkedInAds,
		ProviderMetaAds,
		ProviderRedditAds,
		ProviderTwitterAds,
		ProviderMicrosoftAds,
		ProviderHubSpot,
	}
}

// ConnectionStatus is the lifecycle status of a connection.
type ConnectionStatus string

// Connection statuses.
const (
	StatusActive   ConnectionStatus = "active"
	StatusInactive ConnectionStatus = "inactive"
	StatusError    ConnectionStatus = "error"
	StatusDeleted  ConnectionStatus = "deleted" // soft delete
)

// Actor captures who performed an action, retained inline for attribution
// because connections are not indexed into the Query Service.
type Actor struct {
	Name     string `json:"name,omitempty"`
	Email    string `json:"email,omitempty"`
	Username string `json:"username,omitempty"`
}

// Connection is the common shape shared by every provider's connection table.
// Provider-specific configuration is carried in ProviderConfig (persisted as
// the provider table's typed columns; the repository maps it per provider) and
// write-only credentials are never part of this read model.
//
// The singleton invariant (one connection per provider per project) is enforced
// by a partial unique index on (project_id) WHERE status <> 'deleted', so a
// soft-deleted row no longer blocks re-creating the connection.
type Connection struct {
	ID        string
	ProjectID string
	Provider  Provider
	Label     string
	AccountID string
	// EncryptedCredentials is the AES-256-GCM ciphertext blob. It is never
	// returned to callers; the read model exposes HasCredentials instead.
	EncryptedCredentials []byte
	// ProviderConfig holds the provider-specific, non-credential columns
	// (e.g. org_id for LinkedIn, page_id/app_id for Meta). The repository
	// projects these onto the provider table's real columns.
	ProviderConfig map[string]string
	Status         ConnectionStatus
	// Version is the optimistic-concurrency counter surfaced as the ETag.
	Version   int64
	CreatedBy *Actor
	UpdatedBy *Actor
	CreatedAt time.Time
	UpdatedAt time.Time
	// LinkedInGrants is the operator-installed list of extra (ad account, organization) pairs
	// the LF SYSTEM LinkedIn row may address besides its own AccountID/org_id (#581). It is
	// loaded only for the LinkedIn provider, from the typed linkedin_ads_account_grants table
	// (migration 000058), and written only by the bootstrap-system-account subcommand — never by
	// the public connection API. The list, not every account the token can reach, is the
	// boundary, and each grant carries its own org: a campaign in a granted account is always
	// authored by that grant's page, never by a caller-named one. Empty on every other provider
	// and on every project-owned row.
	LinkedInGrants []LinkedInAccountGrant
}

// LinkedInAccountGrant is one (ad account, organization) pair the LF system LinkedIn row may
// address (#581). AccountID and OrgID are bare numeric LinkedIn ids (the forms the connection's
// account_id and org_id take); Label is operator-set display text, never secret.
type LinkedInAccountGrant struct {
	AccountID string
	OrgID     string
	Label     string
}

// LinkedInGrant returns the grant for accountID on this connection, matched on the trimmed id.
// The row's own AccountID is NOT reported here: it is the default, not a grant, and its org is
// the row's org_id column.
func (c *Connection) LinkedInGrant(accountID string) (LinkedInAccountGrant, bool) {
	if c == nil {
		return LinkedInAccountGrant{}, false
	}
	return FindLinkedInGrant(c.LinkedInGrants, accountID)
}

// LinkedInCreateAccount is the LinkedIn ad account a create for a project resolves to (#581),
// read from the stored connection without calling LinkedIn. Selectable lists the accounts
// linkedInConfig.adAccountId may name, the default (AccountID/OrgID) first.
type LinkedInCreateAccount struct {
	AccountID        string
	OrgID            string
	Label            string
	FromSystem       bool
	Status           ConnectionStatus
	SelectionEnabled bool
	Selectable       []LinkedInAccountGrant
}

type pickerAccountKey struct{}

// WithPickerAccount returns ctx carrying the ad account a picker read (the LinkedIn audiences and
// conversions lookups, #581) was asked to list, for a dispatcher whose generic lookup interface
// has no account argument. Empty means the account a create would use.
func WithPickerAccount(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, pickerAccountKey{}, strings.TrimSpace(accountID))
}

// PickerAccount returns the account set by WithPickerAccount, or "".
func PickerAccount(ctx context.Context) string {
	if a, ok := ctx.Value(pickerAccountKey{}).(string); ok {
		return a
	}
	return ""
}

type adoptionAccountKey struct{}

// WithAdoptionAccount returns ctx carrying the ad account an adoption names (#581: adopt-campaign's
// account_id, a LinkedIn account the LF system row addresses), for the CampaignAdopter interface,
// which has no account argument. Empty means the project's own connection, as before.
func WithAdoptionAccount(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, adoptionAccountKey{}, strings.TrimSpace(accountID))
}

// AdoptionAccount returns the account set by WithAdoptionAccount, or "".
func AdoptionAccount(ctx context.Context) string {
	if a, ok := ctx.Value(adoptionAccountKey{}).(string); ok {
		return a
	}
	return ""
}

// AdoptableCampaign is one campaign an adoption candidate list reports (#581): what the platform
// said about it, plus whether the asking project already records it.
type AdoptableCampaign struct {
	ID     string
	Name   string
	Status string
	// RecordedInProject is set by the orchestrator, never by a dispatcher: the project already has
	// a live campaign row for this id.
	RecordedInProject bool
}

// FindLinkedInGrant returns the grant in grants whose account id equals accountID once both are
// trimmed. An empty accountID matches nothing.
func FindLinkedInGrant(grants []LinkedInAccountGrant, accountID string) (LinkedInAccountGrant, bool) {
	want := strings.TrimSpace(accountID)
	if want == "" {
		return LinkedInAccountGrant{}, false
	}
	for _, g := range grants {
		if strings.TrimSpace(g.AccountID) == want {
			return g, true
		}
	}
	return LinkedInAccountGrant{}, false
}

// HasCredentials reports whether an encrypted credential is stored, without
// exposing the credential itself.
func (c *Connection) HasCredentials() bool { return len(c.EncryptedCredentials) > 0 }

// AccessibleAccount represents a minimal view of an accessible ad account
// returned by an account-discovery query. It contains only the identifying
// information needed by the UI to present account options to the user.
type AccessibleAccount struct {
	// ID is the account identifier in the ad platform's namespace (e.g. Google Ads
	// customer ID, LinkedIn member ID). Platform-specific format and semantics.
	ID string
	// Label is a human-readable name or display label for the account.
	Label string
}

// HubSpotCampaign is one LF HubSpot marketing campaign.
//
// THE NAMESPACE IS PORTAL-WIDE, NOT PROJECT-SCOPED. HubSpot campaigns are not scoped to a
// project or a sub-account, so a campaign reachable here is reachable by everyone holding that
// portal's token. WHICH portal is the connection's: HubSpot connections are stored per project
// with their own token and portal_id, and a project with none resolves the LF system connection
// — so two projects share this namespace when configured against the same portal, which for LF
// foundations is the ordinary case since they share one portal.
// That is HubSpot's data model, not a gap in this service's scoping, and it is why the create
// path is documented as needing an operator warning.
type HubSpotCampaign struct {
	// ID is HubSpot's own campaign object id.
	ID string
	// Name is the campaign's display name.
	Name string
	// UTM is the campaign's utm token. EMPTY is a REAL state — a campaign can exist with no
	// token configured — and is not the same as the campaign not existing. A caller that treats
	// an empty token as "not found" would prompt a duplicate create in a shared namespace.
	UTM string
	// StartDate is HubSpot's own date string, for disambiguating same-named campaigns. Not
	// parsed here: it is displayed, never used for arithmetic.
	StartDate string
}

// HubSpotCampaignPage is a campaign search result together with whether the search was capped.
//
// Capped exists because ABSENCE FROM Campaigns IS NOT PROOF OF NON-EXISTENCE. The search is
// bounded at HubSpot's per-request maximum with no paging, so whenever completeness is not
// PROVEN — more matched than returned, or the response cannot say — a campaign the caller
// cannot see may still exist — and the caller acts on
// absence by creating one in a namespace shared by everyone on that portal.
type HubSpotCampaignPage struct {
	Campaigns []HubSpotCampaign
	Capped    bool
}

// ImageUpload is an image a caller supplied, to be hosted on a platform.
type ImageUpload struct {
	// ContentType is the MIME type the caller DECLARED. It is a claim to check against the bytes,
	// never a fact: the platform layer sniffs the bytes and refuses a mismatch.
	ContentType string
	// Bytes is the decoded image.
	Bytes []byte
}

// HostedImage is an image a platform now hosts, as the caller's later requests refer to it.
type HostedImage struct {
	// URL is where the platform serves the image from.
	URL string
	// ContentType is the type the bytes turned out to be, which equals the declared one.
	ContentType string
	// ByteSize is the size of the hosted file.
	ByteSize int
	// Width and Height are the image's pixel dimensions.
	Width, Height int
}

// MarketingEmail is a minimal view of one marketing email reachable through a stored
// connection, for a picker that has to choose which email a campaign will CLONE.
//
// Deliberately not an AccessibleAccount. Discovery on the ad platforms answers "which account
// may this credential act as?", and the chosen id is stored on the connection. This answers
// "which email should be cloned?", and the chosen id travels per campaign in the dispatch
// config (hubspotConfig.SourceEmailID) — a different question with a different lifetime, so
// sharing the type would only make two unrelated things look interchangeable.
type MarketingEmail struct {
	// ID is the HubSpot marketing-email id, in the form sourceEmailId expects.
	ID string
	// Name is the internal email name as it appears in the HubSpot email list.
	Name string
	// Subject is the subject line.
	Subject string
	// State is HubSpot's lifecycle state (DRAFT, PUBLISHED, …). Carried so a picker can show
	// that a template is a draft before someone clones it.
	//
	// NOT archived: HubSpot tracks archival as a separate `archived` boolean, and the search
	// does not request archived rows, so they never appear in a result at all. A `state`
	// value cannot express an absence.
	State string
	// UpdatedAt is the last-modified timestamp (ISO-8601). Results arrive ordered
	// most-recently-updated first; this is carried anyway because two templates routinely
	// share a name and the date is what distinguishes them in a list.
	UpdatedAt string
}

// KeywordRow is one keyword's live performance on an ad platform, in the
// platform-agnostic vocabulary. Never persisted — it is a read-through snapshot.
//
// CriterionID and AdGroupID travel together because a criterion id is unique only within
// its ad group: acting on a criterion id alone would mean guessing the ad group, and a
// wrong guess addresses a different, real keyword rather than failing.
type KeywordRow struct {
	CriterionID string
	AdGroupID   string
	CampaignID  string
	// AdGroupName and CampaignName accompany the ids for display. They are NOT identifiers:
	// names are not unique across campaigns, so anything acting on a keyword addresses it by
	// AdGroupID plus CriterionID, which is the pair keyword-actions takes.
	AdGroupName  string
	CampaignName string
	Text         string
	MatchType    string
	Status       string
	// QualityScore is Google's 1-10 rating, nil when Google has not rated the keyword yet —
	// normal for one with few impressions. A POINTER because absence is neither an error nor
	// a zero: 0 is off the 1-10 scale, so flattening nil to 0 would present every unrated
	// keyword as the worst-rated one.
	QualityScore *int64
	Impressions  int64
	Clicks       int64
	CostMicros   int64
	Ctr          float64
	// Conversions keeps its fraction — Google credits fractional conversions under
	// data-driven and position-based attribution. Not a pointer: Google always measures
	// conversions for a served keyword, so an absent upstream field is a measured zero.
	Conversions float64
}

// KeywordPerformance is a keyword read over one window, confined to the CALLING PROJECT'S
// OWN CAMPAIGNS — not the connected account.
//
// Same tenant boundary as AudienceInsights below: the Google Ads customer is shared across
// foundations, so `campaignScopePredicate` narrows the query to the project's own
// `platform_campaign_id`s. An account-wide read here would hand every project the others'
// keyword text and spend.
type KeywordPerformance struct {
	Window MetricsWindow
	Rows   []KeywordRow
	// Truncated reports that the project's campaigns hold MORE keywords than Rows carries —
	// these are the TOP rows by impressions, not the full set. A consumer must not total a
	// truncated slice and present it as the project's whole spend, and must not present an
	// untruncated one as the ACCOUNT's: neither figure covers the campaigns this project
	// does not own.
	Truncated bool
}

// Audience breakdown dimensions. A bucket names which breakdown it belongs to so all
// three can share one flat array.
const (
	AudienceDimensionAge    = "age"
	AudienceDimensionGender = "gender"
	AudienceDimensionDevice = "device"
	// The Google location and time breakdowns (#1043), read only when the request names them.
	AudienceDimensionCountry   = "country"
	AudienceDimensionHour      = "hour"
	AudienceDimensionDayOfWeek = "day_of_week"
)

// AudienceBucket is one demographic slice's counters over a window.
type AudienceBucket struct {
	Dimension   string
	Value       string
	Impressions int64
	Clicks      int64
	CostMicros  int64
	Ctr         float64
	// Conversions is summed across every row folded into this bucket, fraction intact.
	// Summable WITHIN a dimension exactly as impressions are; summing across the three
	// dimensions triple-counts the same traffic.
	Conversions float64
}

// AudienceInsights is a demographic read across every breakdown, over the CALLING PROJECT'S
// OWN CAMPAIGNS — not the connected account.
//
// The distinction is the tenant boundary, not a nicety of wording. Google Ads is ONE customer
// shared across every foundation, so a read scoped only by the connection would return every
// other project's demographics; `campaignScopePredicate` confines the query to the
// `platform_campaign_id`s this service holds for the project. Describing the result as
// account-wide invites a consumer to present these buckets as the account's audience, and
// invites a future author to treat the scope as an optimisation they may drop.
//
// Each dimension independently covers the SAME traffic, so impressions may be totalled
// within a dimension but never across them — summing age, gender and device triple-counts.
type AudienceInsights struct {
	Window  MetricsWindow
	Buckets []AudienceBucket
}

// Meta audience breakdown dimensions (the Meta audience read's own vocabulary; see
// MetaAudienceBucket).
const (
	MetaAudienceDimensionAgeGender = "age_gender"
	MetaAudienceDimensionPlacement = "placement"
	// The single-value dimensions (#1003), read only when requested.
	MetaAudienceDimensionCountry = "country"
	MetaAudienceDimensionRegion  = "region"
	MetaAudienceDimensionDevice  = "device"
	MetaAudienceDimensionHour    = "hour"
)

// MetaAudienceDimensions lists every dimension the Meta audience read accepts.
func MetaAudienceDimensions() []string {
	return []string{
		MetaAudienceDimensionAgeGender, MetaAudienceDimensionPlacement, MetaAudienceDimensionCountry,
		MetaAudienceDimensionRegion, MetaAudienceDimensionDevice, MetaAudienceDimensionHour,
	}
}

// MetaAudienceBucket is one Meta Insights breakdown segment's counters, summed across the
// calling project's own campaigns.
//
// Not AudienceBucket: Meta's age and gender arrive as ONE combined breakdown and placement
// carries two values, so a single Dimension/Value pair cannot hold a segment without inventing a
// joined-string vocabulary. Only the value fields of the bucket's own Dimension are set.
//
// There is no Conversions field, deliberately: Meta exposes conversions only inside the
// per-action-type `actions` array, and choosing which action types count is a configuration
// input this service does not have (see MetaDispatcher.ReadMetrics).
type MetaAudienceBucket struct {
	Dimension         string
	Age               string
	Gender            string
	PublisherPlatform string
	PlatformPosition  string
	// Value is the segment of a country, region, device or hour bucket (#1003).
	Value       string
	Impressions int64
	Clicks      int64
	// CostMicros is in micros of MetaAudienceInsights.Currency; no FX conversion.
	CostMicros int64
	Ctr        float64
}

// MetaAudienceInsights is the Meta audience read over the CALLING PROJECT'S OWN CAMPAIGNS — not
// the connected ad account, which is shared across foundations. Each dimension independently
// covers the same traffic, so counters total within a dimension, never across them.
type MetaAudienceInsights struct {
	Window MetricsWindow
	// Currency is the ad account's ISO 4217 code as Meta reported it; "" when no bucket came
	// back.
	Currency string
	Buckets  []MetaAudienceBucket
}

// X audience segmentation dimensions (the X audience read's own vocabulary; see
// TwitterAudienceBucket).
const (
	TwitterAudienceDimensionAge      = "age"
	TwitterAudienceDimensionGender   = "gender"
	TwitterAudienceDimensionPlatform = "platform"
)

// TwitterAudienceBucket is one X stats segment's counters (AGE, GENDER or PLATFORMS
// segmentation), summed across the calling project's own campaigns. Value is X's segment name,
// verbatim. No Conversions field, for the reason TwitterDispatcher.ReadMetrics leaves them nil.
type TwitterAudienceBucket struct {
	Dimension   string
	Value       string
	Impressions int64
	Clicks      int64
	// CostMicros is billed charge in micros of TwitterAudienceInsights.Currency; no FX.
	CostMicros int64
	Ctr        float64
}

// TwitterAudienceInsights is the X audience read over the CALLING PROJECT'S OWN CAMPAIGNS — not
// the connected ad account, which is shared across foundations. Each dimension independently
// covers the same traffic, so counters total within a dimension, never across them.
type TwitterAudienceInsights struct {
	Window MetricsWindow
	// Currency is the ad account's ISO 4217 code as X reports it on the account; "" when X was
	// not contacted or the account carries none.
	Currency string
	// AllCountersNull: at least one dimension returned rows with no measured counter (see
	// twitter.AudienceInsights.AllCountersNull) — its zeros are not a measurement.
	AllCountersNull bool
	Buckets         []TwitterAudienceBucket
}

// Reddit audience breakdown dimensions (the Reddit audience read's own vocabulary; see
// RedditAudienceBucket). Each names one Reddit Ads API v3 report breakdown: GENDER, COUNTRY,
// COMMUNITY, PLACEMENT, REGION, DMA, INTEREST, DATE. Placement, region, dma and interest (#863) are
// the "extra" dimensions, served only while REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED is "true";
// date (#878, one bucket per UTC day Reddit reported delivery for; no zero-filled gaps) only while REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED is "true";
// ad_group and ad (#890, AD_GROUP_ID and AD_ID: one bucket per ad group or ad, its value the id) only
// while REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED is "true".
const (
	RedditAudienceDimensionGender    = "gender"
	RedditAudienceDimensionCountry   = "country"
	RedditAudienceDimensionCommunity = "community"
	RedditAudienceDimensionPlacement = "placement"
	RedditAudienceDimensionRegion    = "region"
	RedditAudienceDimensionDMA       = "dma"
	RedditAudienceDimensionInterest  = "interest"
	RedditAudienceDimensionDate      = "date"
	RedditAudienceDimensionAdGroup   = "ad_group"
	RedditAudienceDimensionAd        = "ad"
)

// RedditAudienceDefaultDimensions is the Reddit audience read's dimension set when the caller names
// none, in response order: the read's original gender, country, community.
func RedditAudienceDefaultDimensions() []string {
	return []string{RedditAudienceDimensionGender, RedditAudienceDimensionCountry, RedditAudienceDimensionCommunity}
}

// IsRedditAudienceExtraDimension reports whether d is one of the four dimensions #863 added
// (placement, region, dma, interest), the ones REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED gates.
func IsRedditAudienceExtraDimension(d string) bool {
	switch d {
	case RedditAudienceDimensionPlacement, RedditAudienceDimensionRegion, RedditAudienceDimensionDMA, RedditAudienceDimensionInterest:
		return true
	}
	return false
}

// IsRedditAudienceAdDimension reports whether d is one of the two id dimensions #890 added
// (ad_group, ad), the ones REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED gates.
func IsRedditAudienceAdDimension(d string) bool {
	return d == RedditAudienceDimensionAdGroup || d == RedditAudienceDimensionAd
}

// IsRedditAudienceGatedDimension reports whether d is served only where a deployment flag enables
// it: an extra dimension (IsRedditAudienceExtraDimension), date (#878) or an id dimension
// (IsRedditAudienceAdDimension, #890). The default three are the only ungated ones.
func IsRedditAudienceGatedDimension(d string) bool {
	return IsRedditAudienceExtraDimension(d) || d == RedditAudienceDimensionDate || IsRedditAudienceAdDimension(d)
}

// RedditAudienceBucket is one Reddit report breakdown value's counters, summed across the calling
// project's own campaigns. Value is Reddit's breakdown value verbatim, or "" when Reddit reported an
// explicit null for the dimension (unattributed traffic, published with no `value`). No Conversions
// field: the Reddit metrics reads request none.
type RedditAudienceBucket struct {
	Dimension   string
	Value       string
	Impressions int64
	Clicks      int64
	// CostMicros is Reddit's SPEND (already microcurrency) in the ad account's own currency,
	// which this read does not report; no FX.
	CostMicros int64
	Ctr        float64
}

// RedditAudienceInsights is the Reddit audience read over the CALLING PROJECT'S OWN CAMPAIGNS —
// not the connected ad account. Each dimension independently covers the same traffic, so
// counters total within a dimension, never across them.
type RedditAudienceInsights struct {
	Window  MetricsWindow
	Buckets []RedditAudienceBucket
}

// RedditKeywordRow is one (campaign, keyword) pair of the Reddit keyword performance read.
// CampaignID is Reddit's campaign id; Text is Reddit's KEYWORD value verbatim, or "" when Reddit
// reported an explicit null (published with no `text`). Read-only: Reddit reports no keyword id.
type RedditKeywordRow struct {
	CampaignID  string
	Text        string
	Impressions int64
	Clicks      int64
	// CostMicros is Reddit's SPEND (already microcurrency) in the ad account's own currency; no FX.
	CostMicros int64
	Ctr        float64
}

// RedditKeywordPerformance is the Reddit keyword read over the CALLING PROJECT'S OWN CAMPAIGNS:
// the top rows by impressions, Truncated when more existed.
type RedditKeywordPerformance struct {
	Window    MetricsWindow
	Rows      []RedditKeywordRow
	Truncated bool
}

// RedditCustomAudience is one custom audience on a Reddit ad account (#549), for the
// customAudienceIds / excludedCustomAudienceIds picker. Type and Status are Reddit's values
// verbatim; SizeLower / SizeUpper are nil when Reddit sent none.
type RedditCustomAudience struct {
	ID        string
	Name      string
	Type      string
	Status    string
	SizeLower *int64
	SizeUpper *int64
}

// RedditCustomAudiences is the custom-audience read on the ad account a Reddit create for the
// project uses. Truncated reports that the page walk stopped at its cap with more pages left.
type RedditCustomAudiences struct {
	AccountID string
	Audiences []RedditCustomAudience
	Truncated bool
}

// RedditRetargetingAudienceRequest is one retargeting audience to create on the Reddit ad account
// a create for the project uses (#947). ConversionEvents belongs to PIXEL_RETARGETING;
// TrackingTypes and CampaignIDs to ENGAGEMENT_RETARGETING. There is no pixel field: a pixel
// audience always uses the connection's conversion pixel.
type RedditRetargetingAudienceRequest struct {
	Name               string
	Type               string
	LookbackWindowDays int
	ConversionEvents   []string
	TrackingTypes      []string
	CampaignIDs        []string
}

// RedditRetargetingAudience is the audience Reddit reported creating (#947). ID is in the form
// redditConfig.customAudienceIds accepts; Status is Reddit's value verbatim and may be empty.
type RedditRetargetingAudience struct {
	AccountID string
	ID        string
	Name      string
	Type      string
	Status    string
}

// MicrosoftRemarketingList is one remarketing list on a Microsoft Advertising account (#563 gap 4
// follow-up), for the microsoftConfig.audienceIds / excludedAudienceIds picker. Scope is
// Microsoft's value verbatim (Account or Customer); MembershipDuration (days) and SearchSize are
// nil when Microsoft sent none.
type MicrosoftRemarketingList struct {
	ID                 string
	Name               string
	Description        string
	Scope              string
	MembershipDuration *int
	SearchSize         *int64
}

// MicrosoftRemarketingLists is the remarketing-list read on the account a Microsoft create for
// the project uses. GetAudiencesByIds does not page, so the list is complete.
type MicrosoftRemarketingLists struct {
	AccountID string
	Lists     []MicrosoftRemarketingList
}

// MicrosoftConversionGoal is one conversion goal on a Microsoft Advertising account (#563 gap 7),
// for the microsoftConfig.conversionGoalIds picker. Status, Type and Scope are Microsoft's values
// verbatim.
type MicrosoftConversionGoal struct {
	ID     string
	Name   string
	Status string
	Type   string
	Scope  string
}

// MicrosoftConversionGoals is the conversion-goal read on the account a Microsoft create for the
// project uses. GetConversionGoalsByIds does not page, so the list is complete.
type MicrosoftConversionGoals struct {
	AccountID string
	Goals     []MicrosoftConversionGoal
}

// RedditPixel is one conversion pixel on a Reddit ad account (#549 gap 10), for the
// conversionPixelId picker. BusinessID is empty when Reddit sent none.
type RedditPixel struct {
	ID         string
	Name       string
	BusinessID string
}

// RedditPixels is the pixel read on the ad account a Reddit create for the project uses.
// Truncated reports that the page walk stopped at its cap with more pages left.
type RedditPixels struct {
	AccountID string
	Pixels    []RedditPixel
	Truncated bool
}

// KeywordAction is one requested keyword mutation on a live campaign.
type KeywordAction struct {
	AdGroupID   string
	CriterionID string
	// Action is KeywordActionPause or KeywordActionRemove.
	Action string
}

// Keyword actions. There is deliberately no "enable": this surface only ever reduces what
// serves. Widening delivery goes through the create/dispatch path, where budget and flight
// are validated together.
const (
	KeywordActionPause = "PAUSE"
	// KeywordActionRemove is IRREVERSIBLE upstream — a removed criterion cannot be
	// re-enabled, only re-created with a new id.
	KeywordActionRemove = "REMOVE"
)

// KeywordActionOutcome is one keyword mutation's outcome, positionally aligned with the
// request.
//
// Outcome and ErrorCode are EMPTY for a platform whose batch is atomic (Google Ads): every
// outcome it returns was applied, and the service renders them exactly as before. A
// non-atomic platform (Microsoft Advertising) sets Outcome to one of the KeywordOutcome*
// values on every entry, because there each action can land or fail independently.
// ResourceName is Google's; it is empty on platforms that have no resource names.
type KeywordActionOutcome struct {
	AdGroupID    string
	CriterionID  string
	Action       string
	ResourceName string
	Outcome      string
	ErrorCode    string
}

// Per-item outcomes a NON-atomic keyword lever reports. An empty Outcome means "applied by an
// atomic batch" and is rendered as no outcome at all.
const (
	KeywordOutcomeApplied        = "APPLIED"
	KeywordOutcomeAlreadyPresent = "ALREADY_PRESENT"
	KeywordOutcomeFailed         = "FAILED"
	KeywordOutcomeUnconfirmed    = "UNCONFIRMED"
)

// KeywordActionApplied reports whether a keyword ACTION outcome was applied: the empty outcome
// an atomic batch (Google Ads) reports for every applied action, or APPLIED from a non-atomic
// platform. This is what keyword actions' applied_count counts.
func KeywordActionApplied(outcome string) bool {
	return outcome == "" || outcome == KeywordOutcomeApplied
}

// NegativeKeywordPresent reports whether a NEGATIVE keyword outcome leaves the keyword on the
// campaign: APPLIED (added now) or ALREADY_PRESENT. Every negative-keyword adapter names each
// outcome, so the empty outcome is NOT counted. This is what add-negative-keywords'
// applied_count counts.
func NegativeKeywordPresent(outcome string) bool {
	return outcome == KeywordOutcomeApplied || outcome == KeywordOutcomeAlreadyPresent
}

// KeywordTargeting is the current POSITIVE keyword targeting of a campaign's one ad group
// (Reddit) or line item (X), read live (LFXV2-2665).
type KeywordTargeting struct {
	// EntityID is the ad group (Reddit) or line item (X) the targeting belongs to.
	EntityID string
	// Keywords is never nil on success: an empty slice is "targets no keyword".
	Keywords []KeywordTargetingEntry
	// Revision is Reddit's fingerprint of the ad group's whole targeting; "" on X.
	Revision string
}

// KeywordTargetingEntry is one targeted keyword. CriterionID and MatchType are X's; both are
// empty on Reddit, where a keyword has no id.
type KeywordTargetingEntry struct {
	Keyword     string
	CriterionID string
	MatchType   string
}

// KeywordTargetingRemoval names one keyword to take out of the targeting: Keyword on Reddit,
// CriterionID on X.
type KeywordTargetingRemoval struct {
	Keyword     string
	CriterionID string
}

// KeywordTargetingOutcome is one removal's or add's outcome, positionally aligned with the
// request. MatchType is set on a Google Ads add only (G28), where the same text may be added
// under two match types.
type KeywordTargetingOutcome struct {
	Keyword     string
	CriterionID string
	MatchType   string
	Outcome     string
	ErrorCode   string
}

// KeywordAddition is one positive keyword to add to a live Google Ads Search ad group (G28):
// text, the platform-neutral match type ("Exact", "Phrase" or "Broad") and an optional keyword
// CPC bid in whole units of the account currency (0 = none, the ad group's bid applies).
type KeywordAddition struct {
	Text      string
	MatchType string
	CPCBid    float64
}

// Error codes a keyword-targeting removal may carry. Fixed vocabulary: the platform's own text
// is never returned.
const (
	KeywordTargetingErrNotSent  = "NOT_SENT"
	KeywordTargetingErrNotFound = "NOT_FOUND"
	KeywordTargetingErrRejected = "REJECTED"
	// KeywordTargetingErrPaused: a Google Ads keyword add (G28) found the keyword already in the
	// ad group with that match type but PAUSED; nothing was sent and it does not serve.
	KeywordTargetingErrPaused = "PAUSED"
	// KeywordTargetingErrWouldEmpty: not sent, because a fresh read showed the item is now the
	// last keyword targeted (another removal landed meanwhile).
	KeywordTargetingErrWouldEmpty = "WOULD_EMPTY"
)

// NegativeKeyword is one requested negative keyword. MatchType is the platform-neutral "Exact",
// "Phrase" or "Broad"; each adapter accepts its platform's subset (Microsoft Exact/Phrase, X all
// three, Reddit Broad only) and refuses the rest before contacting the platform.
type NegativeKeyword struct {
	Text      string
	MatchType string
}

// NegativeKeywordOutcome is one negative keyword's outcome, positionally aligned with the
// request. NegativeKeywordID is set only when the platform created it in this request.
type NegativeKeywordOutcome struct {
	Text              string
	MatchType         string
	Outcome           string
	NegativeKeywordID string
	ErrorCode         string
}
