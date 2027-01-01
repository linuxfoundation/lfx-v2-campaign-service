// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// BudgetType is the pacing model for a campaign's budget.
type BudgetType string

// Budget types.
const (
	BudgetDaily    BudgetType = "daily"
	BudgetLifetime BudgetType = "lifetime"
)

// BudgetChange is a request to set an existing campaign's budget on its ad platform:
// the payload of the BudgetWriter capability. It is a REQUEST, never an observation —
// what the operator is asking the platform for, which is the same thing the campaign
// row's BudgetAmount/BudgetType have always recorded.
//
// Both fields are REQUIRED and neither is a pointer, deliberately. A budget write is a
// mutation that moves money, and a partial one ("change the amount, leave the pacing as
// it is") would have to read the current pacing to know what it just asked for — a
// read-modify-write over a value another operator may be changing in the platform's own
// UI at the same moment. Requiring both makes the request state its own full meaning, so
// what the platform is asked for is exactly what the caller wrote and what the row then
// records. A caller that wants only the amount changed sends the pacing it already sees.
type BudgetChange struct {
	// Amount is the new budget in the AD ACCOUNT's own currency, not USD. The service
	// does not convert currencies anywhere, and inventing a conversion here would ask
	// the platform for an amount nobody typed. Must be strictly positive: zero is not a
	// budget, it is a request to stop spending, and pausing is what expresses that.
	Amount float64
	// Type is the pacing model the Amount is expressed in — BudgetDaily or
	// BudgetLifetime. These are THIS SERVICE's vocabulary, and are deliberately not the
	// platforms'. Google spells the same two ideas DAILY and CUSTOM_PERIOD and has no
	// value named "lifetime" at all; each adapter maps its own, where the mapping can be
	// stated once and tested.
	Type BudgetType
	// AdSetID names the ad set whose budget changes (Meta only, #1163); "" is the campaign's only one.
	AdSetID string
}

// BidType is the unit a campaign's bid is expressed in.
type BidType string

// Bid types. Only a max cost-per-click bid exists today; the type is still named so the
// request states its unit and an ad group bidding in another one (a Reddit CPM ad group)
// is refused rather than re-bid in a unit nobody asked for.
const (
	BidTypeCPC BidType = "cpc"
)

// BiddingStrategy is how a campaign was CREATED to bid (migration 000050): the per-campaign
// choice a dispatch config makes with its optional `bidding` object (LFXV2-2665). It is a REQUEST
// the create path sent, never an observation — an operator can switch the strategy in the ad
// platform afterwards, and the platform is what the bid lever reads before it writes.
type BiddingStrategy string

// Bidding strategies. Automatic is the default when the dispatch config omits `bidding`.
const (
	// BiddingAutomatic lets the platform set every bid (Microsoft MaxClicks, Meta
	// LOWEST_COST_WITHOUT_CAP, COST_CAP or LOWEST_COST_WITH_MIN_ROAS, Reddit BIDLESS, X AUTO, LinkedIn WEBSITE_VISIT + MAX_CLICK).
	BiddingAutomatic BiddingStrategy = "automatic"
	// BiddingManual creates the campaign with a manual max cost-per-click bid, in the exact shape
	// the bid lever (update-campaign-bid) accepts, so that lever can change it later.
	BiddingManual BiddingStrategy = "manual"
)

// BidChange is a request to set an existing campaign's MANUAL max CPC bid on its ad
// platform: the payload of the BidWriter capability. A REQUEST, never an observation, in
// the same sense as BudgetChange.
type BidChange struct {
	// Amount is the new maximum cost-per-click in the AD ACCOUNT's own currency, not USD.
	// Strictly positive; the service has already checked it is finite and within the
	// contract's bounds.
	Amount float64
	// Type is the unit Amount is in. Always BidTypeCPC today.
	Type BidType
}

// TargetingChange is a request to REPLACE an existing campaign's audience targeting on its ad
// platform: the payload of the TargetingWriter capability (#666). A REQUEST, never an
// observation. Exactly one platform's shape is set.
//
// Include, Exclude and GeoTargets are LinkedIn's, and are the WHOLE targeting, never a delta: the
// platform's write replaces the criteria wholesale, so a caller that wants one facet changed sends
// the rest as it sees them. Include is the ANDed list of ORed facet
// clauses, Exclude the ORed exclusions, GeoTargets the location URNs, each in LinkedIn's URN form.
//
// Reddit (#903, reddit_targeting) and Meta (#981, meta_targeting) are PER-MEMBER replacements: a nil
// member is left as the platform holds it, and the adapter does the merge.
type TargetingChange struct {
	Include    []map[string][]string
	Exclude    map[string][]string
	GeoTargets []string
	Reddit     *RedditTargetingChange
	Meta       *MetaTargetingChange
}

// MetaTargetingChange is update-campaign-targeting's meta_targeting (#981): the audience members of
// the ad set this service created for a Meta campaign. A nil member is left as Meta holds it; a
// non-nil one replaces it, and an EMPTY list clears it. Ages clear by naming Meta's defaults, 18 and
// 65. The ids are Meta's own.
type MetaTargetingChange struct {
	// AdSetID names the ad set to change (#1163); "" is the campaign's only one.
	AdSetID                 string
	AgeMin                  *int
	AgeMax                  *int
	Genders                 []string
	CustomAudiences         []string
	ExcludedCustomAudiences []string
	AdvantageAudience       *bool
	Locales                 []int
	Interests               []string
	Behaviors               []string
	WorkPositions           []string
	Countries               []string
	Regions                 []string
	Cities                  []string
}

// RedditTargetingChange is update-campaign-targeting's reddit_targeting (#903): the audience
// members of a Reddit campaign's ad groups. A nil member is left as Reddit holds it; a non-nil one
// replaces it, and an EMPTY Interests or ExcludedGeolocations clears that member. Communities and
// interests go to the subreddit ad group (or the campaign's single ad group); geolocations and
// excluded geolocations to every ad group the create recorded.
type RedditTargetingChange struct {
	Communities          []string
	Interests            []string
	Geolocations         []string
	ExcludedGeolocations []string
}

// CampaignTargetingReadback is a campaign's CURRENT audience targeting as its ad platform reports
// it, in the shape of a TargetingChange (#851): what the Optimize editor opens on and sends back to
// update-campaign-targeting. An OBSERVATION, never persisted.
type CampaignTargetingReadback struct {
	PlatformCampaignID string
	// GeoTargets and LocationFacet are the location clause: its URNs, and "locations" or
	// "profileLocations".
	GeoTargets    []string
	LocationFacet string
	// Include and Exclude are the remaining clauses, with the row's recorded employer exclusions
	// removed from Exclude (an update merges them back; see EmployerExclusions).
	Include []map[string][]string
	Exclude map[string][]string
	// InterfaceLocales are the interfaceLocales values named in Include; nil when none is.
	InterfaceLocales []string
	// CampaignLocale is the campaign's locale ("en_US"), "" when not reported.
	CampaignLocale string
	// EmployerExclusions are the staff exclusions the create recorded, which every targeting
	// update merges into exclude.employers. nil when the row records none.
	EmployerExclusions []string
	// Editable reports whether update-campaign-targeting would accept this targeting sent back
	// unchanged; when false, NotEditableReason is a service-authored sentence saying why.
	Editable          bool
	NotEditableReason string
	// Reddit is a Reddit campaign's readback (#912), set instead of every LinkedIn member above;
	// nil on every LinkedIn readback.
	Reddit *RedditTargetingReadback
	// Meta is a Meta campaign's readback (#1248), set instead of every member above.
	Meta *MetaTargetingReadback
}

// MetaTargetingReadback is a Meta campaign's CURRENT audience on each ad set this service created for it
// (#1248), in create order: what the editor opens on before it sends meta_targeting. An OBSERVATION,
// never persisted.
type MetaTargetingReadback struct {
	AdSets []MetaAdSetTargetingReadback
}

// MetaTargetingRef is something a Meta targeting names by id, with Meta's name for it ("" when none).
type MetaTargetingRef struct{ ID, Name string }

// MetaAdSetTargetingReadback is one ad set's audience, in MetaTargetingChange's members.
type MetaAdSetTargetingReadback struct {
	AdSetID string
	// Name is the name the create gave one of several ad sets; "" for a campaign's only one.
	Name string
	// AgeMin and AgeMax are Meta's defaults, 18 and 65, when it reports no bound.
	AgeMin, AgeMax int
	// Genders is empty when everyone is targeted.
	Genders                                  []string
	CustomAudiences, ExcludedCustomAudiences []MetaTargetingRef
	// AdvantageAudience is nil when the ad set does not say.
	AdvantageAudience                   *bool
	Locales                             []int
	Interests, Behaviors, WorkPositions []MetaTargetingRef
	Countries                           []string
	Regions, Cities                     []MetaTargetingRef
	// NotEditable maps each member that cannot be changed to a service-authored reason:
	// update-campaign-targeting would refuse any change to it, or it is held in an unknown shape.
	// ClearOnly does the same for each member the update would still clear (an empty list, ages 18 and
	// 65, Advantage+ off) but not restrict. A member absent from both can be changed.
	NotEditable, ClearOnly map[string]string
}

// RedditTargetingReadback is a Reddit campaign's CURRENT audience members as its recorded ad groups
// hold them (#912), in RedditTargetingChange's shape: what the editor opens on and sends back as
// update-campaign-targeting's reddit_targeting. An OBSERVATION, never persisted.
type RedditTargetingReadback struct {
	// Communities and Interests are the subreddit ad group's (or the single ad group's).
	Communities []string
	Interests   []string
	// Geolocations and ExcludedGeolocations are the union over every recorded ad group; the
	// *Differ flags report that the ad groups do not all hold the same list.
	Geolocations               []string
	ExcludedGeolocations       []string
	GeolocationsDiffer         bool
	ExcludedGeolocationsDiffer bool
	// NotEditable maps each member update-campaign-targeting would refuse sent back unchanged
	// (communities, interests, geolocations, excluded_geolocations) to a service-authored reason;
	// a member absent from it is editable.
	NotEditable map[string]string
}

// ScheduleChange is a request to change an existing campaign's END DATE on its ad platform: the
// payload of the ScheduleWriter capability (#873). A REQUEST, never an observation. EndDate is a
// YYYY-MM-DD calendar date; the campaign runs through the end of that day, UTC on LinkedIn and Meta and
// in the ad account's time zone on Google Ads; a Reddit campaign ends at 00:00 UTC of it. The start is never
// changed (LinkedIn's runSchedule.start is immutable) except on Google Ads (#925): StartDate, a
// YYYY-MM-DD date or empty for "unchanged", moves the start of a campaign that has not started.
// The service refuses a StartDate for every other platform before the dispatcher is reached.
type ScheduleChange struct {
	StartDate string
	EndDate   string
}

// Campaign is one platform's campaign, subordinate to a brief. A brief drives
// many campaigns (one per platform), discriminated by Platform and sharing
// BriefID. The row is updated in place (not recreated) when a brief changes
// after campaigns exist.
// VariantDefault is the variant for every provider that does not sub-divide into
// campaign types, and the value every pre-000021 row was backfilled to. Six of the
// seven providers use it permanently: Meta's and Reddit's `objective` configures a
// single campaign rather than multiplying it, and LinkedIn/X/Microsoft/HubSpot have
// no such concept at all.
const VariantDefault = "default"

// VariantInvalid is the slot for a request whose variant could NOT be determined —
// today, a config envelope that fails to decode. It exists so such a request cannot be
// filed under a slot a real campaign occupies.
//
// The idempotency lookup runs BEFORE the dispatcher, so a request routed to an occupied
// slot is answered by reusing that row and never reaches the dispatcher that would have
// reported what was actually wrong with it. Mapping "we don't know" onto 'default' meant
// a malformed create against a brief with an existing Search campaign returned success.
//
// No create path ever writes this value, so the lookup is guaranteed to miss and the
// dispatch proceeds to its real error. The leading underscore keeps it outside the
// namespace any provider's channel/objective string could produce, so a future platform
// channel literally named "invalid" still cannot collide with it.
const VariantInvalid = "_invalid"

// AdoptableVariants lists the slots a platform's adopt endpoint can bind a campaign into.
//
// Only Google sub-divides today: its briefs can hold a Search campaign (VariantDefault), a
// Demand Gen one, a Performance Max one, a Video one and a Display one simultaneously. Every
// other provider has exactly one slot, because its `objective`/`channel` configures a single
// campaign rather than multiplying it.
//
// This list must gain a slot for every channel the Google create path learns, in the same
// commit: a channel missing here is one the adopt pre-check reports as having no free slot,
// so a campaign the service can create is one it refuses to adopt.
//
// It exists so the adopt pre-check can answer "is there any slot left?" WITHOUT guessing
// which one this campaign will occupy — that is only known once the platform reports what
// the campaign is. A pre-check that guessed VariantDefault refused a Demand Gen adoption
// onto a brief that merely had a Search campaign.
//
// A provider absent from this map has no adopt support, and callers must treat an empty
// result as "cannot pre-decide" rather than as "no slots".
func AdoptableVariants(p Provider) []string {
	if p == ProviderGoogleAds {
		return []string{VariantDefault, "demand-gen", "performance-max", "video", "display"}
	}
	return []string{VariantDefault}
}

// NormalizeVariant maps an empty variant to VariantDefault.
//
// Empty means "this caller does not sub-divide", which is true of every provider
// but Google and of every call site written before 000021. Normalizing at the
// boundary keeps that out of the query layer: the column is NOT NULL, and a bare ""
// would silently become a THIRD slot alongside 'default' — so a brief could hold
// two google-ads campaigns that both mean "the only one", which is exactly the
// duplicate the slot key exists to prevent.
func NormalizeVariant(v string) string {
	if v == "" {
		return VariantDefault
	}
	return v
}

// FirstSlotVersion is the SlotVersion of the first campaign on a slot, and the value every
// row written before migration 000036 was backfilled to.
const FirstSlotVersion = 1

// NormalizeSlotVersion maps a zero or negative slot version to FirstSlotVersion, for the
// same reason NormalizeVariant maps "" to the default: a Campaign built without one means
// "the first campaign on this slot", and the column's CHECK rejects anything below 1.
func NormalizeSlotVersion(n int) int {
	if n < FirstSlotVersion {
		return FirstSlotVersion
	}
	return n
}

// SlotNameSuffix returns the opaque name suffix a dispatcher puts on an upstream campaign
// for one slot version. Slot 1 returns base unchanged, so every campaign that existed before
// slot versions keeps its exact upstream name — retries, adopt-on-create and name-based
// reconciliation all match on that name. Later slots append "-<n>", which keeps Google's and
// Microsoft's per-account unique-name rule from rejecting the second campaign (or, on Google,
// from adopting the first one by name and reporting it as the second).
//
// Deliberately not a human-facing "v2" label: the suffix already carries the brief id, and
// this only extends that identifier.
func SlotNameSuffix(base string, slotVersion int) string {
	if n := NormalizeSlotVersion(slotVersion); n > FirstSlotVersion {
		return fmt.Sprintf("%s-%d", base, n)
	}
	return base
}

// ProviderSupportsSlotVersions reports whether a deliberate second campaign on one slot
// (new_version) is safe to dispatch on p.
//
// It is an ALLOWLIST because the hazard is per provider and silent: a provider whose name does
// not vary by slot version would bind slot 2 to slot 1's live campaign wherever it
// finds-or-reuses a campaign by name; HubSpot clones an email under the same name. Microsoft and
// Google fold the slot version into their name suffix (SlotNameSuffix) — on Google into the
// budget and campaign names (and the Search ad group's), so its DUPLICATE_NAME budget reuse and
// its adoptExisting lookup key on the slot's own names. A convention-named Google campaign (#786)
// carries no suffix; the slot is in its identity label instead, and slot 2 composing slot 1's name
// is refused before any write rather than bound to slot 1. Reddit and Meta (cs-3) put a "#<n>" slot
// token in their name's Targeting segment from slot 2 on (SlotNameToken); neither binds a
// campaign by name on the dispatch path (Reddit never looks one up, and Meta's by-name lookup is
// gated off). LinkedIn and X (cs-4) carry the same token, and their by-name reuse lookups
// (LinkedIn's findCampaignByNameInGroup, X's findCampaignByName, which runs on every create) key
// on that composed name, so slot 2 never finds slot 1's campaign (nor, on LinkedIn, pushes its
// creatives onto it). A provider is added here in the same change that makes its upstream name
// unique per slot version.
func ProviderSupportsSlotVersions(p Provider) bool {
	switch p {
	case ProviderMicrosoftAds, ProviderGoogleAds, ProviderRedditAds, ProviderMetaAds,
		ProviderLinkedInAds, ProviderTwitterAds:
		return true
	}
	return false
}

// ProviderNamesByStage reports whether p's dispatcher puts a campaign's funnel stage in its
// upstream name, and so whether a create may label campaigns on p (cs-1). Microsoft (cs-1),
// Google (cs-2), Reddit and Meta (cs-3), LinkedIn and X (cs-4) today.
//
// Labels are refused elsewhere rather than stored silently because a later change will make that
// platform's name carry the stage: a row labelled BEFORE that change, then re-dispatched after it
// (a cleared claim, a retained partial, a name-keyed reconciliation), would compose a name its
// upstream campaign does not have, miss it, and create a duplicate. A provider joins this set in
// the same change that adds the stage to its name.
func ProviderNamesByStage(p Provider) bool {
	switch p {
	case ProviderMicrosoftAds, ProviderGoogleAds, ProviderRedditAds, ProviderMetaAds,
		ProviderLinkedInAds, ProviderTwitterAds:
		return true
	}
	return false
}

// SlotNameToken is the slot-uniqueness token an 8-segment upstream name (Reddit, Meta, LinkedIn,
// X) appends to its Targeting segment: "" on slot 1, so every existing campaign keeps its exact
// name, and "#<n>" from slot 2 on. It lives INSIDE an existing segment, never as a new one,
// because the data pipeline parses a name positionally only when it has exactly 8 segments.
func SlotNameToken(slotVersion int) string {
	if n := NormalizeSlotVersion(slotVersion); n > FirstSlotVersion {
		return fmt.Sprintf("#%d", n)
	}
	return ""
}

type dispatchSlotVersionKey struct{}

// WithDispatchSlotVersion returns ctx carrying the slot version one platform dispatch is
// creating. The orchestrator sets it; a dispatcher that composes a unique upstream name
// reads it with DispatchSlotVersion.
//
// A context value rather than a PlatformDispatcher parameter because only the name-unique
// providers read it, and its absence has a safe meaning: FirstSlotVersion, the exact name
// every campaign had before slot versions existed.
func WithDispatchSlotVersion(ctx context.Context, slotVersion int) context.Context {
	return context.WithValue(ctx, dispatchSlotVersionKey{}, NormalizeSlotVersion(slotVersion))
}

// DispatchSlotVersion returns the slot version set by WithDispatchSlotVersion, or
// FirstSlotVersion when none was set.
func DispatchSlotVersion(ctx context.Context) int {
	if n, ok := ctx.Value(dispatchSlotVersionKey{}).(int); ok {
		return n
	}
	return FirstSlotVersion
}

// FunnelStage is the funnel stage a campaign serves (migration 000054). The set mirrors the
// campaigns_funnel_stage_valid CHECK and the create input's design Enum.
type FunnelStage string

const (
	FunnelStageTop   FunnelStage = "top"
	FunnelStageMid   FunnelStage = "mid"
	FunnelStageLower FunnelStage = "lower"
)

// FunnelStages is every valid FunnelStage, in funnel order.
func FunnelStages() []FunnelStage {
	return []FunnelStage{FunnelStageTop, FunnelStageMid, FunnelStageLower}
}

// Valid reports whether s is one of FunnelStages.
func (s FunnelStage) Valid() bool {
	for _, v := range FunnelStages() {
		if s == v {
			return true
		}
	}
	return false
}

// NameToken is the stage's token in an upstream campaign name: the ToFU / MoFU / BoFU
// vocabulary the data pipeline's name parser already reads, so a staged name is attributed to
// the right stage. Empty for an invalid stage.
func (s FunnelStage) NameToken() string {
	switch s {
	case FunnelStageTop:
		return "ToFU"
	case FunnelStageMid:
		return "MoFU"
	case FunnelStageLower:
		return "BoFU"
	}
	return ""
}

// Tactic is how a campaign pursues its stage (migration 000054). A CONTROLLED list, not free
// text: the label can reach upstream names, and the data pipeline's fallback parsers match words
// such as "retarget" anywhere in a name. The set mirrors the campaigns_tactic_valid CHECK and the
// create input's design Enum.
type Tactic string

const (
	TacticProspecting      Tactic = "prospecting"
	TacticRetargeting      Tactic = "retargeting"
	TacticLookalike        Tactic = "lookalike"
	TacticKeyword          Tactic = "keyword"
	TacticCompetitor       Tactic = "competitor"
	TacticContentPromotion Tactic = "content-promotion"
)

// Tactics is every valid Tactic.
func Tactics() []Tactic {
	return []Tactic{TacticProspecting, TacticRetargeting, TacticLookalike, TacticKeyword, TacticCompetitor, TacticContentPromotion}
}

// Valid reports whether t is one of Tactics.
func (t Tactic) Valid() bool {
	for _, v := range Tactics() {
		if t == v {
			return true
		}
	}
	return false
}

// NameToken is the tactic's token in an upstream campaign name, or "" for an unlisted tactic: a
// name segment never carries a value nobody validated. It is the slug, except content-promotion,
// which is "content-promo": the data pipeline classifies a campaign's ad format by substring over
// the whole name, and "content-proMOTION" would file it under the Motion format. Every other slug
// is free of the pipeline's funnel, objective, format, region and program words. The mapping is
// fixed forever once a campaign carries it — a retry must compose the same name.
func (t Tactic) NameToken() string {
	if !t.Valid() {
		return ""
	}
	if t == TacticContentPromotion {
		return "content-promo"
	}
	return string(t)
}

// NameTokens returns the stage token (ToFU, MoFU or BoFU) and tactic token these labels put in an
// upstream name; each is "" when that label is absent (an unlabelled, legacy campaign has both "").
func (l CampaignLabels) NameTokens() (stage, tactic string) {
	if l.FunnelStage != nil {
		stage = l.FunnelStage.NameToken()
	}
	if l.Tactic != nil {
		tactic = l.Tactic.NameToken()
	}
	return stage, tactic
}

// CampaignLabels is what a create request asks a newly CLAIMED campaign to be labelled with.
// The claim writes it on the row it inserts and ignores it otherwise: a slot version that
// already has a row keeps that row's labels. Both nil is an unlabelled (legacy) campaign.
type CampaignLabels struct {
	FunnelStage *FunnelStage
	Tactic      *Tactic
}

type dispatchLabelsKey struct{}

// WithDispatchLabels returns ctx carrying the CLAIMED row's labels for one platform dispatch.
// The orchestrator sets it from the row the claim returned, never from the request, so a name a
// dispatcher composes from it is the name that row's campaign has always had. A context value for
// the reason WithDispatchSlotVersion gives: only the dispatchers that put a stage in the name
// read it, and its absence (no labels) means the legacy name.
func WithDispatchLabels(ctx context.Context, c *Campaign) context.Context {
	var l CampaignLabels
	if c != nil {
		l = CampaignLabels{FunnelStage: c.FunnelStage, Tactic: c.Tactic}
	}
	return context.WithValue(ctx, dispatchLabelsKey{}, l)
}

// DispatchLabels returns the labels set by WithDispatchLabels, or the zero CampaignLabels
// (a legacy, unlabelled campaign) when none were set.
func DispatchLabels(ctx context.Context) CampaignLabels {
	if l, ok := ctx.Value(dispatchLabelsKey{}).(CampaignLabels); ok {
		return l
	}
	return CampaignLabels{}
}

// CampaignReservation binds an upstream campaign id to the dispatch claim it is called for, under
// the same one-live-row-per-upstream-campaign rule adoption uses (#898). A dispatcher that is about
// to write to a campaign it FOUND rather than created calls it before the first write, so a
// campaign another brief has adopted is refused before anything is sent. It returns
// domain.ErrPlatformCampaignAlreadyBound when another live row binds the id, and
// domain.ErrDispatchClaimNotReservable when the claim is gone or already holds another id.
type CampaignReservation func(ctx context.Context, platformCampaignID string) error

type dispatchReservationKey struct{}

// WithDispatchCampaignReservation returns ctx carrying the reservation for one platform
// dispatch's claim. The orchestrator sets it; only the Google Ads Display resume (#839, #898)
// reads it today. A context value for the reason WithDispatchSlotVersion gives.
func WithDispatchCampaignReservation(ctx context.Context, reserve CampaignReservation) context.Context {
	return context.WithValue(ctx, dispatchReservationKey{}, reserve)
}

// DispatchCampaignReservation returns the reservation set by WithDispatchCampaignReservation, or
// nil when none was set. A caller that needs one and finds nil must not write.
func DispatchCampaignReservation(ctx context.Context) CampaignReservation {
	if r, ok := ctx.Value(dispatchReservationKey{}).(CampaignReservation); ok {
		return r
	}
	return nil
}

type dispatchResumeCampaignKey struct{}

// WithDispatchResumeCampaign returns ctx marking one platform dispatch as a RECLAIMED retry
// (#898): it holds the row of an earlier attempt that recorded platformCampaignID, and may only
// finish that campaign. A dispatcher that honours it must refuse, before any write, to create a
// new campaign or to write to any other one. The orchestrator sets it only after reclaiming a
// retained partial.
func WithDispatchResumeCampaign(ctx context.Context, platformCampaignID string) context.Context {
	return context.WithValue(ctx, dispatchResumeCampaignKey{}, platformCampaignID)
}

// DispatchResumeCampaign returns the campaign set by WithDispatchResumeCampaign, or "" for an
// ordinary dispatch.
func DispatchResumeCampaign(ctx context.Context) string {
	id, _ := ctx.Value(dispatchResumeCampaignKey{}).(string)
	return id
}

type Campaign struct {
	ID        string
	ProjectID string
	BriefID   string
	JobID     *string // creation job that produced this row (soft ref; no FK)
	Platform  Provider
	// Variant is the sub-division of Platform this campaign is: which of that
	// platform's campaign types it represents. Google has several (search,
	// demand-gen, performance-max, video, display) and its UI offers them as simultaneous
	// checkboxes, so one brief can hold more than one google-ads campaign; every
	// other provider uses VariantDefault.
	//
	// Part of the campaign's identity, not its config: (BriefID, Platform, Variant)
	// is the slot key, and with SlotVersion it is what the dispatch claim arbitrates on
	// (migration 000037), which is what stops a retry creating a second paid campaign.
	Variant string
	// SlotVersion counts DELIBERATE campaigns on one (BriefID, Platform, Variant) slot:
	// 1 for the first, 2 for the one an operator asked for on top of it, and so on. It is
	// what lets a second create on a slot mean "another campaign" rather than "retry the
	// first" (migration 000036). Assigned once, at claim time, and never changed.
	//
	// NOT Version. Version is the optimistic-concurrency counter every write bumps; the
	// two share a word and nothing else.
	//
	// Internal only: it never reaches an ad platform as a label. Where a platform needs a
	// unique upstream name, the dispatcher folds it into the opaque name suffix it already
	// carries (see SlotNameSuffix), and slot 1 keeps the exact name it always had.
	SlotVersion        int
	PlatformCampaignID string // ID returned by the ad platform
	CampaignName       string
	Status             string
	BudgetAmount       *float64
	BudgetType         *BudgetType
	// MaxCPCBid is the manual max cost-per-click bid most recently SET by this service, in the ad
	// account's own currency (migration 000039): the starting bid a create with manual bidding
	// sent (LFXV2-2665), then whatever the update-campaign-bid endpoint set. Like BudgetAmount it
	// records a REQUEST the platform confirmed, never an observation. nil means "never set by this
	// service" — NOT "no bid": a legacy Microsoft cpcBid lives only in the dispatch config
	// (ConfigSnapshot) on rows created before LFXV2-2665, and a bid changed in the platform's own
	// UI is not recorded anywhere here.
	MaxCPCBid *float64
	// BiddingStrategy is the strategy the create path asked for (migration 000050). nil means the
	// row predates the column or was ADOPTED — not recorded, NOT "automatic".
	BiddingStrategy *BiddingStrategy
	// FunnelStage and Tactic label the campaign among several on one platform for one event
	// (migration 000054): which funnel stage it serves and by what tactic. Set at CLAIM from the
	// create request and never changed afterwards. nil means a LEGACY campaign (created before
	// the columns, created without a label, or adopted), whose upstream name is the one it has
	// always had. A dispatcher composes names from these STORED values (DispatchLabels), never
	// from a request, so a retry carrying a different stage cannot rename a campaign.
	FunnelStage    *FunnelStage
	Tactic         *Tactic
	StartDate      *time.Time
	EndDate        *time.Time
	ConfigSnapshot json.RawMessage
	Result         json.RawMessage
	Version        int64
	// CreatedBy / UpdatedBy name the human behind the write, with the same three
	// causes for nil as CampaignBrief.CreatedBy — read that doc first, it is the
	// canonical statement and is not repeated here.
	//
	// What is DIFFERENT for campaigns, and is the whole reason this took its own
	// change: the write does not happen on the request goroutine. Dispatch runs on
	// the orchestrator's root context after the request has returned, so reading the
	// actor at the point of the INSERT would yield nil for every campaign ever
	// created. Orchestrator.Start captures it from the request context and threads it
	// down. A campaign row therefore attributes to whoever asked for the DISPATCH,
	// which is the person who authorized the spend — not to whoever happened to be
	// authenticated when some later goroutine got around to writing the row.
	//
	// The nil case is ordinary rather than exceptional: Orchestrator.Start captures
	// the actor with attributedActor, which returns nil — after logging it — whenever
	// the request carried no authenticated principal. A NULL on such a row is correct,
	// and it means "not recorded", never "nobody".
	CreatedBy *Actor
	UpdatedBy *Actor
	// RanOnSystemAccount records WHICH AD ACCOUNT paid for this campaign: the project's
	// own connection, or the LF-owned system account it falls back to when the project
	// has none (model.SystemProjectID). internal/dispatch learns this while resolving
	// credentials and stamps it on the campaign it returns; the orchestrator persists it
	// unchanged.
	//
	// A pointer for the same reason CreatedBy is: the column has THREE states and a bool
	// can only carry two.
	//   nil   = provenance NOT RECORDED — nothing captured which account served this row.
	//   false = known to have run on the project's OWN connection.
	//   true  = known to have run on the LF system account.
	//
	// nil is NOT an age signal. Rows written before migration 000027 do have it, but so
	// does every write that cannot know the answer: AdoptCampaign binds a campaign that
	// already exists upstream — created outside this service's dispatch path, possibly by
	// hand in the platform's UI — and deliberately omits the column, so a campaign adopted
	// TODAY reads back nil. Reading nil as "old row" would date a fresh adoption to before
	// the migration.
	//
	// nil is NOT false. Code totalling system-account spend must exclude nil as unknown
	// rather than folding it into "the project paid" — see the migration for why a
	// backfilled false would understate what the foundation actually paid.
	//
	// A HISTORICAL FACT, fixed at creation. It is never recomputed from whether the
	// project has its own connection TODAY: a project connecting its own account later
	// does not change who paid for a campaign already created. The column is WRITE-ONCE
	// in the repository: UpsertCampaign's conflict arm fills it only while the stored
	// value is NULL, so the first write after the dispatch claim stamps it and every
	// later update or status toggle leaves it alone. A stored false is frozen just as a
	// stored true is — it is not upgradable by a later write carrying true.
	RanOnSystemAccount *bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Campaign.Status is a plain string that carries TWO kinds of value: a provisioning state
// stamped by the create/dispatch flow (pending / created / created_degraded) and a run state
// set by the status toggle (active / paused).
//
// Run states — the two a caller can toggle a live campaign between (match the design enum,
// mapped to each platform's own vocabulary by its dispatcher):
const (
	CampaignRunActive = "active"
	CampaignRunPaused = "paused"
)

// IsCampaignRunStatus reports whether status is one of the two RUN states (active/paused) a
// caller sets via the platform status toggle — as opposed to a provisioning state. The DB-only
// update path uses it to refuse a run-state change that would bypass the ad platform.
func IsCampaignRunStatus(status string) bool {
	return status == CampaignRunActive || status == CampaignRunPaused
}

// Provisioning states — stamped during creation. Mirrors the dispatch package's
// campaignStatusCreated/CreatedDegraded and the orchestrator's "pending" placeholder. The
// status toggle keys off these: it is safe to toggle a fully-created campaign, but a
// "pending" (ambiguous orphan) or "created_degraded" (a sub-step still needs reconciliation)
// campaign must NOT be ACTIVATED — doing so would put an incomplete campaign in front of an
// audience. The service allows one exception in the other direction, which is why it is
// spelled out here and not in CampaignStatusToggleable: a 'created_degraded' campaign
// definitely exists upstream and may be spending, so it may be PAUSED, and the service
// preserves the marker rather than overwriting it with the run state.
const (
	CampaignStatusPending         = "pending"
	CampaignStatusCreated         = "created"
	CampaignStatusCreatedDegraded = "created_degraded"
	// CampaignStatusDeleted is the terminal SOFT-DELETE state. The row is retained
	// (it holds platform_campaign_id, the only local pointer to a campaign that may
	// still exist and still be spending upstream) but is invisible to reads and
	// excluded from the (brief_id, platform) partial unique index, which frees the
	// slot for a re-dispatch. Deleting never touches the ad platform — see the
	// service layer.
	CampaignStatusDeleted = "deleted"
	// CampaignStatusGroupCreated and CampaignStatusUnconfirmed are the RETAINED PARTIAL
	// orphan statuses: the upstream create did not complete (only a sub-resource such as
	// the campaign group exists, or the outcome is ambiguous). The orchestrator preserves
	// them on the row so it records WHAT went wrong, and treats them as non-reusable so a
	// retry re-attempts the create. Mirrored from the service package's
	// partialOrphanStatuses / the dispatch package's literals, which are unexported;
	// declared here so packages that cannot import those (postgres) can still reason
	// about them. Drift-guarded by TestPartialOrphanStatusValues in internal/dispatch.
	CampaignStatusGroupCreated = "group_created"
	CampaignStatusUnconfirmed  = "unconfirmed"
)

// CampaignStatusToggleable reports whether a campaign in the given status may have its run
// state set FREELY, in either direction: only a cleanly-created campaign (or one already in a
// run state) is safe. A pending/degraded/other provisioning state is not — see the
// provisioning-state constants.
//
// It is deliberately direction-blind, and false for created_degraded. The service's one
// pause-only exception for that status is expressed at the call site (ToggleCampaignStatus)
// rather than by giving this predicate a direction parameter, because every other caller asks
// the direction-free question and a `toggleable(status, direction)` shape would invite one of
// them to pass the wrong direction and silently gain the exception.
func CampaignStatusToggleable(status string) bool {
	switch status {
	case CampaignStatusCreated, CampaignRunActive, CampaignRunPaused:
		return true
	default:
		return false
	}
}

// CampaignStatusNeedsReconciliation reports whether a campaign's status is a marker that an
// operator or a resume pass still has to resolve, rather than a settled outcome.
//
// The three statuses here all mean "the local row and the ad platform may disagree, and this
// string is the only record of how":
//
//   - pending: a bare dispatch claim. Either an in-flight dispatch owns it, or a dispatch
//     died mid-flight and may have created a campaign upstream that has no local id.
//   - group_created / unconfirmed: a partial orphan — a sub-resource exists, or the create
//     outcome is ambiguous.
//
// Acting on such a row OVERWRITES that marker and so destroys the signal. This is the same
// doctrine CampaignStatusToggleable enforces for the run-state toggle; it is a separate
// predicate because the two answer different questions and legitimately differ on
// created_degraded, which is fully created upstream (safe to retire, safe to PAUSE
// immediately, and safe to resume only after reconciliation).
func CampaignStatusNeedsReconciliation(status string) bool {
	switch status {
	case CampaignStatusPending, CampaignStatusGroupCreated, CampaignStatusUnconfirmed:
		return true
	default:
		return false
	}
}

// CampaignStatusDeletable reports whether a campaign in the given status is a settled,
// complete record that a soft-delete can safely retire: nothing about what happened
// upstream is lost by overwriting the row with 'deleted'.
//
// Deliberately a whitelist, not "!CampaignStatusNeedsReconciliation(status)": the
// campaigns.status column is unconstrained TEXT, so a status this predicate has never
// seen — a typo, a future addition, upstream drift — must fail CLOSED (treated as not
// yet safe to delete) rather than silently pass as deletable. The complement form fails
// OPEN on exactly that input, which is the defect this function exists to avoid.
func CampaignStatusDeletable(status string) bool {
	switch status {
	case CampaignStatusCreated, CampaignStatusCreatedDegraded, CampaignRunActive, CampaignRunPaused:
		return true
	default:
		return false
	}
}

// CampaignAbandonable reports whether a campaign row may be ABANDONED (#774): soft-deleted
// although its status is an unresolved reconciliation marker, because an operator has decided
// to give up on it. The two conditions keep it to rows nothing is still working on:
//
//   - status is one of the reconciliation markers (CampaignStatusNeedsReconciliation). A settled
//     row is deleted with delete-campaign instead, and an unknown status fails closed.
//   - the job that claimed the row has finished. hasJob is whether the row records a job id;
//     jobStatus is that job's status, or nil when the job row no longer exists. The retention
//     sweep deletes only terminal jobs (pruneTerminalJobsQuery), so an absent job has
//     finished. A row with no job id at all is refused: nothing then proves no dispatch owns it.
//
// A queued or running job may still be creating the campaign upstream, and releasing its slot
// would let a second create pay for a duplicate, so it is refused. The stuck-job sweep
// (FailStuckJobs) moves a job whose worker died to 'failed', after which its row qualifies.
func CampaignAbandonable(status string, hasJob bool, jobStatus *JobStatus) bool {
	if !CampaignStatusNeedsReconciliation(status) || !hasJob {
		return false
	}
	return jobStatus == nil || jobStatus.Terminal()
}

// MetricsWindow is a platform-agnostic reporting window for a live metrics read. It is a
// closed vocabulary (not a platform-defined literal) so the API surface never leaks one
// platform's dialect — each MetricsReader adapter maps these values to its own platform's
// query vocabulary (e.g. Google Ads' GAQL DURING literals, Meta's Insights date_preset).
type MetricsWindow string

// Metrics windows in the platform-agnostic API vocabulary. A MetricsReader adapter may
// support only a subset of these and report ErrMetricsWindowUnsupported for unsupported values.
const (
	MetricsWindowToday      MetricsWindow = "today"
	MetricsWindowYesterday  MetricsWindow = "yesterday"
	MetricsWindowLast7Days  MetricsWindow = "last_7_days"
	MetricsWindowLast14Days MetricsWindow = "last_14_days"
	MetricsWindowLast30Days MetricsWindow = "last_30_days"
	MetricsWindowThisMonth  MetricsWindow = "this_month"
	MetricsWindowLastMonth  MetricsWindow = "last_month"
)

// IsValidMetricsWindow reports whether w is one of the closed set of supported windows. The
// Goa HTTP layer already enforces the enum on requests that arrive over HTTP, but the service
// layer validates independently — the same defense-in-depth as
// IsCampaignRunStatus/CampaignStatusToggleable — so a direct/test caller can't pass an
// unmapped value through to a platform adapter.
func IsValidMetricsWindow(w MetricsWindow) bool {
	switch w {
	case MetricsWindowToday, MetricsWindowYesterday, MetricsWindowLast7Days, MetricsWindowLast14Days,
		MetricsWindowLast30Days, MetricsWindowThisMonth, MetricsWindowLastMonth:
		return true
	default:
		return false
	}
}

// CampaignMetrics is a platform-agnostic, live read-through performance
// snapshot for one campaign. It is never persisted — a MetricsReader
// dispatcher call populates it fresh on every read, the same way
// StatusToggler's ToggleStatus call is always live rather than DB-cached.
//
// Window records what was ASKED FOR, and what a platform does with it is the
// platform's business. Most ad platforms scope the counters to it. HubSpot does
// not: the span selects which email is in scope BY SEND DATE and then returns
// that email's totals to date, so `today` and `last_30_days` on an email sent
// this morning return identical numbers. A consumer that renders these as
// "opens during <Window>" is therefore wrong for at least one channel — the
// honest label is the window that was requested, not a period the counters
// cover.
type CampaignMetrics struct {
	CampaignID  string
	Window      MetricsWindow
	Impressions int64
	Clicks      int64
	CostMicros  int64
	// Ctr is Clicks/Impressions, 0 when Impressions is 0 (never divides by zero).
	Ctr float64
	// Conversions is the count of desired actions attributed to this campaign over Window,
	// and is a POINTER because "this platform cannot tell us" and "this platform measured
	// zero" are different facts that a plain int64 cannot hold apart.
	//
	// nil means NO TOTAL IS PUBLISHED for this read; a non-nil 0 is a measured zero. Since
	// #175 ConversionsStatus (ResolvedConversionsStatus) says WHY there is no total, and a
	// consumer publishes the total only through ReportedConversions. The cases that reach nil:
	//
	//   - ConversionsUnavailable: the channel reports no campaign-level conversion count at all
	//     (X, HubSpot — see the entries below; Meta unless its conversions read applies; Reddit
	//     unless its #857 conversions read applies),
	//     or this account on it does not (LinkedIn when no returned element carried externalWebsiteConversions; Microsoft
	//     when the ConversionsQualified column is missing or every cell is blank, typically no
	//     Universal Event Tracking);
	//   - ConversionsIncomplete: a conversion-capable channel reported the metric for part of
	//     the response and omitted it for the rest (LinkedIn when some elements omitted
	//     externalWebsiteConversions; Microsoft when some ConversionsQualified cells are
	//     blank), so one omission withdraws the whole total;
	//   - ConversionsNoConversions: the window had no clicks and no conversion was reported (on
	//     LinkedIn, no elements; on any channel, a zero total against zero clicks, which
	//     ResolvedConversionsStatus reclassifies). The read answered, but a zero against zero
	//     clicks is not a finding, so ReportedConversions publishes no total. An adapter may
	//     still carry the zero here; consumers read it only through ReportedConversions.
	//
	// Reading nil as "this platform cannot measure conversions" is therefore wrong for the
	// last two; read ConversionsStatus instead of special-casing the channel.
	//
	// Three of the seven adapters set it for every campaign (Meta, below, for some), and which
	// three is a statement about the VENDOR APIS, verified field by field against each vendor's published reference rather
	// than inferred from what this repo's clients happen to request today:
	//
	//   - Google Ads populates it from metrics.conversions, which the field reference types
	//     as DOUBLE, not an integer. Google credits FRACTIONAL conversions under data-driven
	//     and position-based attribution, so a campaign can genuinely hold 0.4 of a
	//     conversion. That fraction is carried through as-is: this field is a float64 for
	//     exactly that reason. Rounding it to a whole number here would report a campaign
	//     holding 0.4 conversions as having produced ZERO, which the no_conversions rule
	//     then reads as a finding — a fabricated measurement in the opposite direction to
	//     the nil-versus-zero distinction this pointer exists to protect.
	//     metrics.conversions is ALWAYS in the SELECT list, and proto3 JSON omits
	//     default-valued fields, so an ABSENT conversions member on a Google row is the
	//     encoding of a measured 0.0 — not "unmeasured". The adapter therefore materialises
	//     a non-nil zero there, the same way parseMetricInt already treats an omitted
	//     impressions/clicks value as a measured 0.
	//   - LinkedIn populates it from externalWebsiteConversions (typed `long` in the Ads
	//     Reporting schema), which must be named in the request's `fields` list: LinkedIn
	//     returns only impressions and clicks by default, so an unnamed metric comes back
	//     absent rather than zero. The client always names it, so a well-formed empty
	//     `elements` array is an ANSWERED zero-activity window. Since #175 that window, and a
	//     complete response with no clicks and no conversions, are ConversionsNoConversions
	//     with NO total (they used to materialise a non-nil zero). An element that omitted the
	//     metric withdraws the whole total: ConversionsIncomplete when other elements carried
	//     it, ConversionsUnavailable when none did.
	//   - Microsoft populates it from the ConversionsQualified report column, NOT from
	//     Conversions. Microsoft's own column reference marks `Conversions` deprecated as of
	//     2022, directs callers to ConversionsQualified, and warns the legacy column's values
	//     "may be inaccurate" — so reading the obvious-looking column would have been the
	//     wrong number, not merely an older one. It is typed `double` for the same
	//     fractional-attribution reason Google's is, and its fraction is likewise preserved.
	//     Unlike Google's, the column is only present for accounts using Universal Event
	//     Tracking, so an ABSENT column here really does mean unmeasured and stays nil.
	//
	// Meta sets it for SOME campaigns (#550 gap 6). It reports conversions inside the Insights
	// `actions` array as {action_type, value} objects, with no scalar campaign-level field, so
	// collapsing that array into one number requires choosing WHICH action type counts. That
	// choice is recorded for a campaign this service created with the conversions objective
	// or as a website leads campaign (meta.CampaignResult.ConversionEvent or
	// CustomConversionID), and only for such a campaign, while META_CONVERSIONS_METRICS_ENABLED is "true", is the matching action type's value read. A
	// row with no matching entry leaves it nil, since Meta does not say whether that is a zero
	// (lfx-self-serve#1624). Every other Meta campaign leaves it nil with ConversionsUnavailable.
	//
	// The other three leave it nil, and each for a reason that is a property of the platform
	// rather than an unfinished task here:
	//
	//   - X splits conversions across per-event-type metrics (conversion_purchases,
	//     conversion_sign_ups, and so on), each a JSON object rather than a count, and only
	//     under the WEB_CONVERSION/MOBILE_CONVERSION metric groups. There is no single number to
	//     read, and no recorded event to choose one by.
	//   - Reddit reports conversions only per pixel event (CONVERSION_<EVENT>_CLICKS), so its
	//     read counts one only for a campaign that recorded the event it was created toward, and
	//     only while REDDIT_CONVERSIONS_METRICS_ENABLED is on (#857); every other Reddit read
	//     arrives as nil.
	//   - HubSpot stages marketing emails, whose statistics endpoint returns a counter
	//     vocabulary with no conversion counter in it. An email send has no campaign-level
	//     conversion concept to report.
	//
	// A nil here must never be rendered as 0 by a consumer. That substitution is the whole
	// reason for the pointer: the conversions rule in internal/service/rules refuses to fire
	// on a nil precisely so a platform that cannot measure conversions is never reported as
	// a campaign that failed to earn any.
	Conversions *float64
	// ConversionsStatus says what the read established about conversions, so a consumer never
	// has to infer it from Conversions being nil (#175). Conversions is set ONLY when it is
	// ConversionsReported; every other status carries no total. An adapter that leaves it
	// empty is read by ResolvedConversionsStatus. See ConversionsStatus for the vocabulary.
	ConversionsStatus ConversionsStatus
	// ConversionValue is the summed monetary value of those conversions over Window, in WHOLE
	// units of the ad account's currency — NOT micros, and deliberately asymmetric with
	// CostMicros above. The platforms that report a conversion value report it as a decimal
	// amount, so scaling it to micros here would manufacture precision the upstream number
	// does not carry. Roas below exists so that no consumer has to reconcile the two units.
	//
	// The currency is the AD ACCOUNT'S, and this struct does not carry a currency code — the
	// same gap CostMicros already has. A consumer that renders a figure with a currency symbol
	// is asserting something this type does not tell it.
	//
	// A POINTER for the nil-versus-zero reason Conversions is one, but read its nil MORE
	// CONSERVATIVELY still. Conversions states its nil over the read too, and backs that with
	// a vendor-by-vendor audit: for four channels nil is a verified capability finding, for
	// the other two an incomplete response. Here NEITHER half applies — no audit was done, so
	// a nil carries no finding about any platform at all. Today Google Ads is the single
	// adapter that populates it (from metrics.conversions_value, typed DOUBLE in the field
	// reference and always in that adapter's SELECT list, so an absent member is a measured
	// 0.0 and materialises as a non-nil zero). The other six leave it nil, and that is a scope
	// boundary rather than a finding about LinkedIn, Microsoft, Meta, X, Reddit or HubSpot —
	// none of them was audited for a value field, and adding one later is adapter work that
	// changes no contract here.
	//
	// What that means for a consumer is simply the rule Conversions already carries, and for
	// one more reason: never render a nil as 0. A zero here would claim a campaign earned
	// nothing when the truthful statement is that nothing was measured.
	ConversionValue *float64
	// Roas is return on ad spend: ConversionValue divided by cost over the same Window and in
	// the same currency, which makes it dimensionless and safe to compare across accounts in
	// different currencies — the one figure in this struct that is.
	//
	// Derived by the ADAPTER, not by consumers, and nil wherever the division would not be a
	// measurement. Three cases reach nil, and the enumeration here matches the one the `roas`
	// attribute in design/brief.go publishes: no conversion value, no spend in the window, or
	// a reported cost BELOW zero. A window that earned value without spending has an UNDEFINED
	// return on ad spend rather than an infinite or a zero one, and those two substitutions
	// fail in opposite directions — so the pointer withholds instead. A negative cost is
	// upstream corruption rather than a small number (parseMetricInt wraps strconv.ParseInt,
	// which accepts a leading minus), and dividing by it yields a negative ROAS that renders
	// as a real, terrible result.
	//
	// It is derived once, upstream, because the alternative is each consumer dividing the same
	// two fields and eventually disagreeing about the zero-cost case, which surfaces as two
	// dashboard numbers for one campaign and no way to tell which is right.
	Roas *float64
	// Currency is the ISO 4217 code CostMicros is denominated in, set only where the adapter
	// knows it. LinkedIn sets it (#821): its cost is costInLocalCurrency, the ad account's own
	// currency, read from the ad account; "" when that read failed or named no well-formed code.
	// Every other adapter leaves it "", which says nothing about the currency.
	Currency string
	// LandingPageViews is Meta only (#987), while META_EXTENDED_METRICS_ENABLED is "true": Meta's
	// landing_page_view action. nil when Meta lists none, which also happens without a pixel.
	LandingPageViews *int64
	// ThruPlays is Meta only (#1201), under the same flag: Meta's video_thruplay_watched_actions. nil when
	// Meta lists none, which also happens for ads without a video, or when the list is not one entry.
	ThruPlays *int64
	// Results, ResultIndicator and CostPerResultMicros are Meta only (#1204), under the same flag: the
	// results Ads Manager shows, what Meta says they count, and the cost of one in CostMicros' unit. nil and
	// "" when Meta gives no single count, which includes a campaign with no results.
	Results             *int64
	ResultIndicator     string
	CostPerResultMicros *int64
	// Meta also sets Leads (#987, same flag): on-Facebook leads of a campaign created with an instant
	// form, where 0 is a measured zero in a window with delivery.
	//
	// Leads and LeadFormOpens are otherwise LinkedIn only (#820): lead gen form submissions
	// (oneClickLeads) and form opens (oneClickLeadFormOpens) over Window. nil when not
	// measured — every other channel, a LinkedIn window with no activity, or a response in which
	// any element omitted the metric — never a measured zero.
	Leads         *int64
	LeadFormOpens *int64
	// Reach and Frequency on Meta (#987, while META_EXTENDED_METRICS_ENABLED is "true") are Meta's own
	// estimates for the campaign over Window; nil without delivery or when unreadable.
	//
	// They are otherwise Reddit only (#868), and only while
	// REDDIT_EXTENDED_METRICS_ENABLED is "true": Reddit's unique users who saw the ad and its own
	// average number of times each of them saw it, over Window. Neither adds across report rows,
	// so both are set only when the report was exactly one row for the campaign over the window;
	// nil otherwise, on every other channel, and when Reddit sent null. Frequency is Reddit's
	// figure, never derived from Impressions and Reach.
	Reach     *int64
	Frequency *float64
	// EngagedClicks and the Video* counters are Reddit only (#868), under the same flag: engaged
	// clicks (such as RSVPs), video starts, plays of at least 3 seconds, and plays reaching 25,
	// 50, 75 and 100% of the video, each summed over the report rows. nil when any row omitted
	// the value or sent null, and on every other channel — never a measured 0.
	EngagedClicks          *int64
	VideoStarted           *int64
	VideoWatched3Seconds   *int64
	VideoWatched25Percent  *int64
	VideoWatched50Percent  *int64
	VideoWatched75Percent  *int64
	VideoWatched100Percent *int64
	// Email carries the counters that only an email channel has, and is nil for every ad
	// platform. It exists because the four fields above cannot express an email send
	// without lying: delivery, bounces and unsubscribes have no ad-platform analogue at
	// all, and a consumer that needs them would otherwise have to infer them from numbers
	// that do not contain them.
	//
	// "Only an email channel has" is about the fields inside EmailMetrics, not about the
	// four above: an email send also populates Impressions and Clicks, deliberately, so a
	// cross-channel view can total them without special-casing the channel. Email is the
	// overflow for what does not fit, not a separate parallel result.
	Email *EmailMetrics
}

// EmailMetrics is the email-channel counter set, carried alongside CampaignMetrics'
// platform-agnostic fields rather than replacing them.
//
// The two overlapping fields are mapped deliberately. Opens populate Impressions because
// an open is the same event an ad impression is — the recipient rendered the creative —
// and Clicks is a click in both channels, so a cross-channel click total is genuinely
// correct. CostMicros is where the analogy STOPS: HubSpot charges nothing per send, so an
// email campaign reports 0, and 0 here means "this platform bills no per-send cost", NOT
// "this campaign was free". Dividing a blended cost by a blended conversion count across
// email and paid channels therefore produces a cost-per-acquisition that is wrong in a
// direction that always flatters the campaign.
type EmailMetrics struct {
	// Sent is emails handed to the delivery pipeline; Delivered is those the receiving
	// server accepted. Sent-minus-Delivered is not the same as Bounces (a message can be
	// dropped or suppressed before it is ever attempted), so both are reported rather than
	// leaving a consumer to subtract.
	Sent      int64
	Delivered int64
	// Opens and Clicks duplicate CampaignMetrics.Impressions and .Clicks. The duplication
	// is intentional: a consumer reading this struct should not have to know which
	// ad-shaped field the email channel happens to have been mapped onto.
	Opens        int64
	Clicks       int64
	Bounces      int64
	Unsubscribes int64
}

// JobStatus is the status vocabulary shared by campaign_jobs and the API's
// JobCreateResponse/JobPollResponse.
type JobStatus string

// Job statuses. 'partial' = some platforms succeeded, some failed.
const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobSucceeded JobStatus = "succeeded"
	JobPartial   JobStatus = "partial"
	JobFailed    JobStatus = "failed"
)

// AllJobStatuses is the WHOLE job status vocabulary, in the order the constants above
// declare it. It exists so tests that must reason over every status can iterate this
// instead of restating the list.
//
// A test that hand-copies the vocabulary silently stops covering a status added later —
// it keeps agreeing with its own copy while the new status goes unclassified. The one
// that matters is the retention prune: its allow-list decides which rows get DELETED, and
// those rows are the audit trail of real ad spend. Deriving from here means adding a
// status to this list is what forces the classification to be made deliberately.
//
// Must stay in step with the campaign_jobs status CHECK constraint (migration 000002).
var AllJobStatuses = []JobStatus{
	JobQueued, JobRunning, JobSucceeded, JobPartial, JobFailed,
}

// Terminal reports whether the job has reached a final state.
func (s JobStatus) Terminal() bool {
	switch s {
	case JobSucceeded, JobPartial, JobFailed:
		return true
	default:
		return false
	}
}

// CampaignJob is the async multi-platform dispatch record. One job per brief
// submission dispatches to multiple Campaign rows (one per platform).
type CampaignJob struct {
	ID        string
	BriefID   string
	Status    JobStatus
	Result    json.RawMessage
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
	ExpiresAt *time.Time
}

// PlatformCampaignRef is what a platform lookup reports about a campaign that ALREADY
// exists upstream. It is the evidence adoption binds on, so it is deliberately the
// smallest set of fields that answers "is this really the campaign you named": the id we
// can prove the platform returned, and the name an operator recognises it by.
//
// It carries NO live status, deliberately. Campaign.Status is this service's own lifecycle
// vocabulary that CampaignStatusDeletable and CampaignStatusNeedsReconciliation switch on;
// a platform's ENABLED/PAUSED is a different axis, and writing one into the other yields a
// row both predicates default-deny — undeletable and never reconciled. Nor is the upstream
// run state readable anywhere else here: the metrics read carries impressions, clicks, cost
// and CTR and no run-state field at all. It is only ever SET, by the status toggle, which
// persists this service's own active/paused on the row once the platform confirms — so the
// row records the last toggle this service made, and a change in the platform's own console
// is visible only there. Whether a campaign is
// adoptable at all is the ADAPTER's decision, in the platform's own vocabulary: a lookup
// returns nil for a removed or otherwise unbindable campaign rather than handing the
// service a status string it would have to learn every dialect to interpret.
//
// A nil *PlatformCampaignRef with a nil error means the campaign is genuinely ABSENT —
// the platform answered, and there is no such campaign. That is a load-bearing
// distinction, not a Go convention: the adopt handler returns 404 for absence and 503
// for "we could not verify", and conflating them would let an unverifiable answer read
// as a definitive "no such campaign".
type PlatformCampaignRef struct {
	// ID is the platform's own campaign id, echoed back from the platform's response
	// rather than from the request, so a filter the platform failed to honour cannot
	// pass as a match.
	ID string
	// Name is the campaign name as the platform holds it.
	Name string
	// Result is the platform-shaped provenance blob to persist on the adopted row, built
	// by the ADAPTER because only it knows the shape its own guards read back. Google Ads
	// puts the resolved customer id here, which is what keeps googleAdsCreationCustomerID's
	// account-mismatch check effective for adopted rows: without it the row's Result is
	// empty, the guard reads "unknown", and a later repointing of the project's connection
	// would let the same numeric id address a DIFFERENT customer's campaign.
	Result json.RawMessage
	// Variant is the slot this upstream campaign belongs in, as established from what the
	// PLATFORM reports the campaign actually is — not assumed from the adopt request, which
	// names no campaign type at all.
	//
	// Adoption previously filed every Google campaign under VariantDefault regardless of
	// type. Adopting a Demand Gen campaign therefore left the 'demand-gen' slot empty, and
	// the next Demand Gen dispatch for that brief saw a free slot and created a SECOND paid
	// campaign. An adapter that cannot establish the variant must fail rather than return
	// a guess: an empty value here is a bug in the adapter, and the service layer rejects
	// it rather than defaulting.
	Variant string
}

// SettingsComparison is the verdict for one setting in a settings readback: does what
// the campaign row RECORDED agree with what the platform currently HOLDS?
//
// Three values, and the third is the one that makes the type worth having.
type SettingsComparison string

// Settings comparison verdicts.
const (
	// SettingsMatch — both sides were read and they agree.
	SettingsMatch SettingsComparison = "match"
	// SettingsDiverged — both sides were read and they DISAGREE. This is the finding an
	// operator acts on. The service does not reconcile it: the row records what a dispatch
	// asked for, the platform holds its own state, and the two can legitimately differ.
	SettingsDiverged SettingsComparison = "diverged"
	// SettingsUnknown — the comparison could not be made, because one side or the other was
	// not readable. It is NOT a match, and keeping it distinct is the entire point: a field
	// the platform did not return, folded into "match", would report agreement that nobody
	// observed — the fabricated "they match" this capability exists to make impossible.
	SettingsUnknown SettingsComparison = "unknown"
)

// CampaignSettingsField is one setting, with both sides shown and a verdict.
//
// Both sides are POINTERS so that "not read" survives all the way to the response. A
// field neither side reported is present in the report with a nil pair and an `unknown`
// verdict, rather than being silently dropped: the operator learns that this setting was
// not comparable, which is different from learning nothing about it.
type CampaignSettingsField struct {
	// Field names the setting in this service's own vocabulary (e.g. "budget_amount"),
	// not the platform's field name — the report is read by an operator, and a caller
	// comparing across platforms cannot be asked to learn each platform's spelling.
	Field string
	// Recorded is what the campaign ROW holds: what this dispatch asked for. Rendered as
	// a string so one shape carries budgets, statuses and dates without the response type
	// growing a union; nil when the row records nothing for this field.
	Recorded *string
	// Upstream is what the PLATFORM currently holds, read live. nil when the platform did
	// not return the field — never a zero value standing in for one.
	Upstream *string
	// Comparison is the verdict. It is derived from Recorded and Upstream together and is
	// never `match` unless BOTH were read.
	Comparison SettingsComparison
}

// CampaignSettingsReadback is a live, read-only comparison of a campaign row's recorded
// request against the campaign's current configuration upstream.
//
// It is never persisted, and it MUST NOT be written back onto the campaign row. The row
// means "what this dispatch asked for" — that is what every sibling adapter's rows mean —
// and overwriting it with an observation would change the column's meaning from request to
// observation, break shape-consistency across adapters, and let one transient bad read
// destroy the only record of what was requested. Divergence is information an operator
// acts on, not state this service reconciles. When an edit capability lands it will MAKE
// the change and record it as a new request, which is a different thing entirely and needs
// this distinction intact.
//
// There is deliberately no campaign-level "in sync" boolean and no stored status. A status
// that goes stale is worse than none, this service runs no polling, and a single flag would
// have to collapse `unknown` into one of the other two verdicts to exist at all.
type CampaignSettingsReadback struct {
	// CampaignID is this service's own campaign row id.
	CampaignID string
	// PlatformCampaignID is the id the platform ECHOED, not the one requested.
	PlatformCampaignID string
	// Platform is the channel that runs this campaign.
	Platform Provider
	// ReadAt is when the platform was read. A readback is a point-in-time observation and
	// says nothing about the campaign after this instant.
	ReadAt time.Time
	// Fields is every setting compared, in a stable order, INCLUDING the ones that could
	// not be compared. A field missing from this slice would be indistinguishable from a
	// field this service does not know about.
	Fields []CampaignSettingsField
	// DivergedCount is how many fields carry the `diverged` verdict, so a consumer can say
	// "3 settings differ" without re-deriving it — and, more importantly, without treating
	// `unknown` as agreement to get there.
	DivergedCount int
	// UnknownCount is how many fields were NOT COMPARED, for either of two reasons: the
	// field has no RECORDED counterpart (the upstream-only observations, plus `status`,
	// which the row does record but which is deliberately never compared because this
	// service's lifecycle status and the platform's delivery status are different axes),
	// or a side genuinely could not be read. Reported alongside DivergedCount rather than folded into it, because "2 differ"
	// reads very differently next to "and 5 were not compared" than it does alone.
	//
	// It is NOT a read-failure count, and must not be presented as one: on a completely
	// healthy Google Ads readback where every field was returned, most of the ten are
	// permanently unknown by construction — six on a row whose config snapshot records a
	// channel, and seven on a legacy row that has none, since `advertising_channel_type`
	// only has a recorded side to compare when the snapshot supplies one. The floor is that
	// RANGE rather than a constant, which if anything sharpens the point: a consumer
	// watching this number for read failures would see a non-zero baseline it cannot
	// distinguish from a real one, and cannot even pin that baseline to a single value.
	// Per-field `Comparison` is what identifies WHICH fields those are.
	UnknownCount int
}

// CompareSettingsField builds one comparison, and is the ONLY place the verdict rule
// lives so no caller can invent a different one.
//
// The rule: a verdict of `match` or `diverged` requires BOTH sides. If either is absent
// the answer is `unknown` — never `match`, which would be a claim of agreement derived
// from an absence, and never `diverged`, which would report a difference between a value
// and nothing.
func CompareSettingsField(field string, recorded, upstream *string) CampaignSettingsField {
	f := CampaignSettingsField{Field: field, Recorded: recorded, Upstream: upstream}
	switch {
	case recorded == nil || upstream == nil:
		f.Comparison = SettingsUnknown
	case *recorded == *upstream:
		f.Comparison = SettingsMatch
	default:
		f.Comparison = SettingsDiverged
	}
	return f
}

// UncomparableSettingsField reports a setting whose two sides were BOTH read but cannot be
// compared like with like, so its verdict is `unknown` with both values still shown.
//
// It is the narrow companion to CompareSettingsField, not an alternative rule: it can only ever
// produce `unknown`, never a `match` or a `diverged`, so it cannot fabricate agreement or a
// difference. It exists for the case where a platform's create path deliberately wrote
// something OTHER than the recorded value — a flight start nudged forward to "now + buffer"
// because the requested day had already begun — so that a difference is explained by the
// create path itself and reporting it as `diverged` would send an operator to investigate a
// campaign that is set exactly as this service made it. Hiding the upstream value instead
// would withhold an observation that was genuinely made.
func UncomparableSettingsField(field string, recorded, upstream *string) CampaignSettingsField {
	return CampaignSettingsField{Field: field, Recorded: recorded, Upstream: upstream, Comparison: SettingsUnknown}
}

// SummariseSettings fills DivergedCount and UnknownCount from Fields, so the counts cannot
// disagree with the list they summarise.
func (r *CampaignSettingsReadback) SummariseSettings() {
	r.DivergedCount = 0
	r.UnknownCount = 0
	for _, f := range r.Fields {
		switch f.Comparison {
		case SettingsDiverged:
			r.DivergedCount++
		case SettingsUnknown:
			r.UnknownCount++
		case SettingsMatch:
			// Counted by neither total; both counts describe departures from agreement.
		}
	}
}

// ProjectCampaignScope is ONE campaign a project owns upstream, as the authorization scope
// for an otherwise account-wide platform read.
//
// It pairs the id with its provenance deliberately. A platform_campaign_id is a bare numeric
// unique only WITHIN the customer it was created under, so an id on its own cannot be scoped
// safely: Google Ads is one customer shared across every foundation, and UpdateGoogleAds can
// re-point a project's connection between create and read. Handing the adapter a bare id list
// would let a stale id address a DIFFERENT customer's campaign of the same number — the very
// invariant ReadMetrics and the keyword mutation already fail closed on. Carrying Result means
// the adapter can apply that same check rather than trusting the id.
type ProjectCampaignScope struct {
	// PlatformCampaignID is the upstream campaign id, as recorded when it was dispatched.
	PlatformCampaignID string
	// Result is the platform-shaped provenance blob the row recorded at create time. For
	// Google Ads it carries the creating customer id, read back by
	// googleAdsCreationCustomerID. EMPTY means "unknown" — a row written before provenance
	// tracking existed — and per the service-wide convention a READ may proceed on it.
	Result json.RawMessage
}

// RecordedCampaignOwner is one row recording an upstream campaign id for a project, with its
// provenance blob, for labelling an account-wide monitor row (#672).
type RecordedCampaignOwner struct {
	ProjectCampaignScope
	ProjectID string
}

// LocalCampaignRef addresses one of THIS SERVICE'S campaign rows by the pair its mutation
// routes require.
//
// It exists because the two id spaces do not meet anywhere else: a keyword row published by
// the Google Ads reads carries the PLATFORM's numeric campaign id, while every mutation route
// is keyed by this service's own campaign UUID under its brief. Resolving between them is a
// database lookup, not a transformation, so a caller holding a keyword row cannot do it.
//
// Deliberately NOT PlatformCampaignRef, which points the other way: that one describes a
// campaign as the PLATFORM holds it (id, name, provenance) and is what an adapter returns
// during adoption. This one is a pointer into local storage. Naming both the same would make
// the adoption guards and the mutation routes look interchangeable.
type LocalCampaignRef struct {
	// CampaignID is this service's own campaign UUID.
	CampaignID string
	// BriefID is the brief the campaign belongs to. Required because the mutation routes are
	// brief-scoped, and a caller holding only a platform id has no way to know it.
	BriefID string
}

// ConversionsStatus is what one metrics read established about a campaign's conversions (#175).
//
// It exists because a nil Conversions used to carry two meanings — "this channel cannot report a
// campaign-level count" and "this read came back incomplete" — and a consumer could not tell a
// conversion-capable LinkedIn campaign with one incomplete element from an X campaign, which never
// reports one. The status names each case, and the total is published only when it is ConversionsReported.
type ConversionsStatus string

const (
	// ConversionsReported: a complete measurement; Conversions holds it (a 0 is a measured 0).
	ConversionsReported ConversionsStatus = "reported"
	// ConversionsUnavailable: the channel, or this account on it, does not report a
	// campaign-level conversion count (X, email; Meta without a recorded conversion event,
	// with META_CONVERSIONS_METRICS_ENABLED off, or when Meta listed no such action against clicks; Reddit likewise, with
	// REDDIT_CONVERSIONS_METRICS_ENABLED (#857); LinkedIn when no returned element
	// carried the metric; Microsoft without the ConversionsQualified column or with every cell
	// blank). No total.
	ConversionsUnavailable ConversionsStatus = "unavailable"
	// ConversionsIncomplete: a conversion-capable channel reported the metric for some of the
	// returned data and omitted it for the rest, so any sum would be a partial count. No total.
	ConversionsIncomplete ConversionsStatus = "incomplete"
	// ConversionsNoConversions: the window had no clicks and no conversion was reported, on any
	// channel. A count of zero against zero clicks is not a conversion finding, so it publishes
	// no total and the no_conversions rule does not fire on it (zero_delivery covers a campaign
	// that delivered nothing). It does not claim conversion was impossible: LinkedIn counts
	// view-through conversions, and a zero-click window that reports one is `reported`.
	ConversionsNoConversions ConversionsStatus = "no_conversions"
)

// ResolvedConversionsStatus is the status this read reports, and the single place the
// channel-wide rules are applied:
//
//   - an adapter that set no status is classified by whether it published a total (a total is
//     reported, none is unavailable);
//   - reported with NO total is unavailable, so `reported` never reaches a consumer without the
//     number it promises;
//   - reported with a zero total and zero clicks is no_conversions (#175): a zero-click window
//     is not a conversion finding on any channel, whether the adapter is Google's no-rows
//     branch, a Microsoft report of zero-click rows, or LinkedIn.
//
// Every other explicit status is returned as set.
func (m *CampaignMetrics) ResolvedConversionsStatus() ConversionsStatus {
	if m == nil {
		return ConversionsUnavailable
	}
	status := m.ConversionsStatus
	if status == "" {
		status = ConversionsReported
	}
	if status != ConversionsReported {
		return status
	}
	switch {
	case m.Conversions == nil:
		return ConversionsUnavailable
	case m.Clicks == 0 && *m.Conversions == 0:
		return ConversionsNoConversions
	}
	return ConversionsReported
}

// ReportedConversions is the conversion total a consumer may publish: Conversions when the
// resolved status is ConversionsReported, nil otherwise, so no status other than reported can
// ever carry a number even if an adapter set both.
func (m *CampaignMetrics) ReportedConversions() *float64 {
	if m == nil || m.ResolvedConversionsStatus() != ConversionsReported {
		return nil
	}
	return m.Conversions
}

// ReportedConversionValue and ReportedRoas publish ConversionValue and Roas under the same rule
// as ReportedConversions: only when the resolved status is ConversionsReported. Both describe
// the conversions the total counts, so a value or a return beside a status that publishes no
// total (a zero-click window reclassified to no_conversions, an incomplete read) would describe
// conversions the response says it has no number for.
func (m *CampaignMetrics) ReportedConversionValue() *float64 {
	if m.ReportedConversions() == nil {
		return nil
	}
	return m.ConversionValue
}

// ReportedRoas: see ReportedConversionValue.
func (m *CampaignMetrics) ReportedRoas() *float64 {
	if m.ReportedConversions() == nil {
		return nil
	}
	return m.Roas
}
