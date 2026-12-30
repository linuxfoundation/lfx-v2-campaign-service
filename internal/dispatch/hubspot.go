// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/redact"
)

// portalLookupTimeout bounds the AuthenticatedPortalID call on BOTH paths that make it:
// Dispatch (best-effort, recording provenance) and ReadMetrics (load-bearing, checking it).
// It is deliberately much shorter than either caller's budget — providerCallTimeout (2m) and
// metricsCallTimeout (20s), both in orchestrator.go — because the HubSpot client's own retry
// policy can wait up to retryMax*maxRetryWait (180s) under sustained throttling, which alone
// exceeds both. The 20s metrics budget is the binding one: unbounded, a throttled provenance
// lookup would consume the whole read and surface as "metrics are down" rather than as
// throttling. On either path the lookup must not be able to consume the budget the real work
// needs — the mutating CloneEmail/SetSendList calls, or GetEmailMetrics.
const portalLookupTimeout = 10 * time.Second

// hubspotCreds is the credential shape stored (encrypted) for a HubSpot connection. HubSpot
// authenticates with a single private-app access token. The field name (no json tag) is the
// persisted JSON key, mirroring the sibling credential structs.
type hubspotCreds struct {
	PrivateAppToken string
}

// hubspotConfig is the per-platform campaign config the caller passes for HubSpot (the email
// channel) in CreateCampaigns' Input.Config (delivered here as the Dispatch `config`).
//
// Unlike the ad platforms (which CREATE a campaign), the email dispatcher STAGES a marketing
// email: it CLONES a caller-specified source/template email and points its send list at the
// brief's already-built audience (LFXV2-2774 populates campaign_audiences; the AI body content
// is a separate step, LFXV2-2775). So the only required input here is which template to clone.
type hubspotConfig struct {
	// SourceEmailID is the HubSpot marketing-email id to clone as the campaign's email. REQUIRED
	// — there is no default template. The clone is created in a draft state (a human reviews and
	// sends it), so staging is safe.
	SourceEmailID string `json:"sourceEmailId"`
	// UTMCampaign optionally overrides the utm_campaign applied to the email's links. OPTIONAL:
	// when unset the campaign is derived from the deterministic email name, so links are always
	// attributable. Set it to make several briefs' emails roll up to one campaign in reporting.
	UTMCampaign string `json:"utmCampaign"`
	// Subject optionally replaces the cloned draft's subject line. OPTIONAL: unset leaves the
	// template's own subject, which is what every campaign did before LFXV2-2775. Supplied by a
	// caller that generated copy (GenerateEmailCopy) and wants it applied rather than pasted in
	// by hand.
	Subject string `json:"subject"`
	// BodyHTML optionally replaces the cloned draft's rich-text body. OPTIONAL, and written by a
	// full content rebuild (see applyEmailContentWithHero) that wipes the entire cloned widget/
	// section tree and rebuilds it fresh, so no widget carried over from the source template —
	// hero image, buttons, sponsor logos, extra body sections — leaks into the new draft.
	BodyHTML string `json:"bodyHtml"`
	// ABTestEnabled requests a native HubSpot A/B test variant of the cloned email. OPTIONAL,
	// default false: most campaigns send a single email, and the prototype this ported from
	// treats A/B testing as an opt-in per campaign, not automatic. When true, STEP 3B (see
	// Dispatch) creates a second variant of the clone and applies SubjectB/BodyHTMLB to it.
	ABTestEnabled bool `json:"abTestEnabled"`
	// SubjectB optionally replaces the A/B variant's subject line. OPTIONAL, same semantics as
	// Subject but applied to the VARIANT, not the clone. Ignored when ABTestEnabled is false.
	SubjectB string `json:"subjectB"`
	// BodyHTMLB optionally replaces the A/B variant's rich-text body. OPTIONAL, same semantics
	// as BodyHTML, applied to the VARIANT. Ignored when ABTestEnabled is false.
	BodyHTMLB string `json:"bodyHtmlB"`
	// HeroImageURL is the campaign's hero/banner image, scraped from the event page by the
	// caller (see event-hero-sponsors.helper.ts). OPTIONAL: when set, the image is uploaded to
	// HubSpot's file manager and rendered as the FIRST section of the draft, ahead of the body.
	// Empty simply skips the hero section of the full rebuild (see applyEmailContentWithHero).
	HeroImageURL string `json:"heroImageUrl"`
	// HeroLinkURL optionally makes the hero image a clickable link (e.g. back to the event
	// page). OPTIONAL; ignored when HeroImageURL and HeroAssetID are both empty.
	HeroLinkURL string `json:"heroLinkUrl"`
	// HeroImageAlt optionally sets the hero image's alt text, read by screen readers. OPTIONAL;
	// ignored when HeroImageURL and HeroAssetID are both empty. Empty falls back to a generic "Event banner" (see
	// addHeroSection) rather than the image going undescribed.
	HeroImageAlt string `json:"heroImageAlt"`
	// HeroAssetID names a creative asset stored for this brief (upload-creative-asset) as the
	// hero or, for a newsletter, the header image: an operator's own file rather than a URL
	// scraped from a page. OPTIONAL; when set it is uploaded to HubSpot's file manager in place
	// of HeroImageURL, which is then ignored. HeroLinkURL and HeroImageAlt apply to it as they
	// do to HeroImageURL. A newsletter writes it INTO the previous issue's header module
	// (applyNewsletterContent), where a hero URL used to be uploaded and then discarded.
	HeroAssetID string `json:"heroAssetId"`
	// BodyImages are a newsletter issue's own images for its content's image slots, in slot
	// order (internal/platform/hubspot/content_images.go): each a URL to re-host or a creative
	// asset stored for this brief, with its alt text and link. OPTIONAL, newsletter only: slot
	// i+1 takes entry i; an entry naming no image, and every slot past the last entry, keeps the
	// previous issue's image. At most maxBodyImages entries. Ignored, and its asset ids neither
	// checked nor loaded, for every other email and for a newsletter with no bodyHtml: only the
	// newsletter content write has slots.
	BodyImages []hubspotBodyImage `json:"bodyImages"`
	// ButtonText optionally renders a native, centered CTA button (e.g. "Register Now")
	// immediately after the body during the same full rebuild HeroImageURL/Sponsors trigger.
	// OPTIONAL; ignored unless ButtonURL is also set. Defaults to "Register Now" when
	// ButtonURL is set but ButtonText is empty. This exists so the CTA renders as a real
	// HubSpot button widget instead of the caller embedding a hand-styled <table>/<a> hack
	// inside BodyHTML, which HubSpot's editor does not recognize as a button.
	ButtonText string `json:"buttonText"`
	// ButtonURL optionally sets the CTA button's destination. OPTIONAL: empty skips the
	// button section entirely.
	ButtonURL string `json:"buttonUrl"`
	// Sponsors optionally renders sponsor-logo tiers below the body. OPTIONAL: empty skips the
	// sponsor sections entirely.
	Sponsors []hubspotSponsor `json:"sponsors"`
	// SentByOrg optionally names the sending organization in the rebuilt footer. OPTIONAL;
	// RebuildEmailContent applies its own default when empty.
	SentByOrg string `json:"sentByOrg"`
	// PreviewText optionally sets the clone's inbox preheader alongside the generated content.
	// OPTIONAL: empty preserves whatever preview_text widget the cloned template already had
	// (usually stale copy from the source template, but still better than none).
	PreviewText string `json:"previewText"`
	// PreviewTextB is PreviewText's counterpart for the A/B variant. OPTIONAL; ignored when
	// ABTestEnabled is false.
	PreviewTextB string `json:"previewTextB"`
	// FromName / ReplyTo set the draft's sender (STEP 2B). Empty keeps the clone source's.
	// Sent only by the email-configuration stage path; deliberately NOT in
	// hubspotConfigProvenance, because reply_to is an address and that snapshot is API-visible.
	FromName string `json:"fromName"`
	ReplyTo  string `json:"replyTo"`
	// ExpectedAudienceID / ExpectedAudienceVersion bind the dispatch to the audience row the
	// email configuration's stage recorded. The job runs later and reads the brief's newest
	// audience, so another attach or build in between would otherwise pair the approved copy with
	// other recipients. When set, a different newest audience is refused before anything is
	// created. Empty for every other caller, which keeps reading the newest audience.
	ExpectedAudienceID      string `json:"expectedAudienceId"`
	ExpectedAudienceVersion int64  `json:"expectedAudienceVersion"`
}

// hubspotBodyImage is one entry of hubspotConfig.bodyImages: the image for one slot, as a URL
// (re-hosted in HubSpot's file manager) or a stored creative asset (uploaded from its bytes).
// AssetID wins when both are set, as HeroAssetID does over HeroImageURL.
type hubspotBodyImage struct {
	ImageURL string `json:"imageUrl"`
	AssetID  string `json:"assetId"`
	Alt      string `json:"alt"`
	Link     string `json:"link"`
}

// hubspotSponsor is the JSON shape a caller sends for one sponsor logo (see
// event-hero-sponsors.helper.spec.ts for the matching Node-side shape). Declared separately
// from hubspot.Sponsor, which carries no JSON tags because it is an internal client type, not
// one meant for direct external unmarshaling.
type hubspotSponsor struct {
	Name    string `json:"name"`
	LogoURL string `json:"logoUrl"`
}

// toHubSpotSponsors converts the caller-supplied sponsor list to the client package's type.
func toHubSpotSponsors(sponsors []hubspotSponsor) []hubspot.Sponsor {
	if len(sponsors) == 0 {
		return nil
	}
	out := make([]hubspot.Sponsor, len(sponsors))
	for i, s := range sponsors {
		out[i] = hubspot.Sponsor{Name: s.Name, LogoURL: s.LogoURL}
	}
	return out
}

// hubspotConfigProvenance is the subset of hubspotConfig persisted to ConfigSnapshot: what the
// campaign was cloned FROM and how its links attribute. Deliberately not the whole config --
// the snapshot column is unencrypted and API-visible, and the generated Subject/BodyHTML are
// caller-supplied content whose links can carry tokens. A separate type rather than json tags on
// the original, so a field added to hubspotConfig is NOT persisted until someone adds it here on
// purpose.
type hubspotConfigProvenance struct {
	SourceEmailID string `json:"sourceEmailId"`
	UTMCampaign   string `json:"utmCampaign,omitempty"`
	// ABTestEnabled records that a variant was REQUESTED, which ABTestVariant cannot: that
	// field is written only when creation SUCCEEDED, and variant creation is best-effort, so
	// without this a campaign whose A/B creation failed is byte-identical in persisted state
	// to one that never asked for a variant — erasing the only signal anyone could use to find
	// and retry them.
	//
	// It does not violate the rule the comment above protects: a boolean saying what the
	// operator asked for is provenance, not caller-supplied content, so it carries no tokens
	// and nothing arbitrary into an unencrypted, API-visible column.
	ABTestEnabled bool `json:"abTestEnabled,omitempty"`
}

// audienceReader is the narrow read slice of the audience repository the email dispatcher needs:
// it looks up the brief's built HubSpot audience to resolve the send-list. Kept minimal (not the
// full domain.AudienceRepository) so the dispatcher can't mutate audiences.
type audienceReader interface {
	ListAudiences(ctx context.Context, projectID, briefID string) ([]*model.CampaignAudience, error)
}

// HubSpotDispatcher stages HubSpot marketing-email campaigns for the orchestrator. It is the
// email channel's PlatformDispatcher (LFXV2-2777, Capability C — staging).
type HubSpotDispatcher struct {
	creds     *credsSource
	audiences audienceReader
	opts      []hubspot.Option
	// creatives resolves hubspotConfig.heroAssetId to the stored image it uploads. Bound by
	// registerDispatchers on the live and cold-start paths; nil in the direct-construction
	// tests and whenever no asset store is configured, when an asset-backed hero is refused.
	creatives creativeAssetReader
	// assets is the process-wide creative-asset memory budget, shared with every other
	// dispatcher that holds asset bytes; nil is a documented no-op.
	assets *AssetReserver
}

// NewHubSpotDispatcher builds the adapter from the connection repo + encryptor + the audience
// reader (to resolve the brief's built send-list).
func NewHubSpotDispatcher(repo connReader, enc domain.Encryptor, audiences audienceReader, opts ...hubspot.Option) *HubSpotDispatcher {
	return &HubSpotDispatcher{creds: newCredsSource(repo, enc), audiences: audiences, opts: opts}
}

// resolveHubSpotClient decrypts the project's HubSpot connection and builds a client from
// it. Extracted once there was a second caller (ReadMetrics) rather than inlined again:
// the credential-resolution sequence is where the connection-state and
// incomplete-credential checks live, and two copies of it drift.
//
// NoUpstreamCreate is NOT added here — a READ caller has no create to disown, so marking
// that axis is the mutating caller's job. The AUDIENCE axis is different and is tagged
// here, at the point of detection, exactly as validateGoogleAdsCredentials does: each of
// the three stored-connection defects below carries domain.ErrConnectionNotUsable
// alongside the sentinel naming which defect it is. Returned bare they fall to
// GetCampaignMetrics' default arm and answer 503 — "the platform did not respond" about a
// platform that was never contacted, with a remedy (retry) that no amount of waiting can
// satisfy, since only a human editing the connection can fix it.
//
// The named return plus deferred systemScoped means a return site added later cannot
// forget to re-attribute the error to the LF system row when the credentials came from
// there; it is a no-op for project-owned connections and idempotent.
func (d *HubSpotDispatcher) resolveHubSpotClient(ctx context.Context, projectID string, platform model.Provider) (client *hubspot.Client, err error) {
	client, _, err = d.resolveHubSpotClientWithCreds(ctx, projectID, platform)
	return client, err
}

// ResolveEmailClient builds a HubSpot client for one project, for a caller outside this
// package that needs to read and write emails — today, the email-creation wizard.
//
// It is a thin export of the unexported resolution above rather than a second
// implementation, because that sequence is where the connection-state and
// incomplete-credential checks live and two copies of it drift. It deliberately returns the
// concrete *hubspot.Client: the CONSUMER declares the narrow interface it wants (see
// service.HubSpotWizardClient), so this package does not learn what the wizard needs and
// this edge stays one-directional — internal/service must never import internal/dispatch,
// since this package's own tests import internal/service.
//
// Per-call, not cached: a project's connection can be revoked or rotated between two wizard
// turns, and a client held from an earlier turn would keep writing with a credential the
// project has since withdrawn.
func (d *HubSpotDispatcher) ResolveEmailClient(ctx context.Context, projectID string) (*hubspot.Client, error) {
	client, err := d.resolveHubSpotClient(ctx, projectID, model.ProviderHubSpot)
	if err != nil {
		return nil, err
	}
	// The wizard returns created and cloned emails with their edit links.
	return client.WithLinkPortalFallback(ctx), nil
}

// ResolveEmailClientWithOrigin is ResolveEmailClient plus whether the credentials came from the
// LF system row rather than one this project owns.
//
// The wizard's clone-source search needs it: SearchEmails is portal-WIDE and projectID only
// chooses the connection, so on the shared row a hit can be another project's sent email. A
// caller that only WRITES the requesting project's own content does not need this and should use
// ResolveEmailClient.
func (d *HubSpotDispatcher) ResolveEmailClientWithOrigin(ctx context.Context, projectID string) (*hubspot.Client, bool, error) {
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, projectID, model.ProviderHubSpot)
	if err != nil {
		return nil, false, err
	}
	return client.WithLinkPortalFallback(ctx), res.isFromSystem(), nil
}

// resolveHubSpotClientWithCreds is resolveHubSpotClient plus the resolved credential it built the
// client from. Two different needs take it, and both are about attribution AFTER resolution
// succeeded:
//
//   - Dispatch records WHICH ACCOUNT served the campaign (stampProvenance).
//   - SearchCampaigns, SearchEmails and CreateCampaign classify a LATE 401/403 -- a token the
//     resolution accepted and the platform then refused. systemScoped tags only what resolution
//     itself can see, so without the resolved in hand a revoked LF credential is reported as each
//     project's own misconfiguration.
//
// ReadMetrics is the one caller still on the narrow wrapper: it has no permission arm of its own,
// so there is nothing for the origin to inform.
//
// The resolved is returned even alongside an error, for the same reason as the reddit adapter's
// variant: a defect found after the fallback was taken still came from the system row.
func (d *HubSpotDispatcher) resolveHubSpotClientWithCreds(ctx context.Context, projectID string, platform model.Provider) (client *hubspot.Client, res *resolved, err error) {
	return d.resolveHubSpotClientVia(ctx, projectID, platform, d.creds.resolve)
}

// resolveHubSpotClientVia is the body of the above with the credential entry point left to the
// caller (see credsResolver), the same shape the reddit adapter already uses.
//
// It exists because ProbeConnection must NOT accept the LF system fallback: a connection test
// answers "is THIS project's connection good?", and answering it from a borrowed row reports a
// connection the project does not have as healthy. Threading the resolver rather than copying
// the status/decode/completeness rules keeps the two paths from drifting — a credential
// rejected at dispatch cannot be accepted by the test, which is the property that makes the
// test worth trusting at all.
func (d *HubSpotDispatcher) resolveHubSpotClientVia(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver) (client *hubspot.Client, res *resolved, err error) {
	res, err = resolveCreds(ctx, projectID, platform)
	if err != nil {
		return nil, nil, err // already a preCreateError
	}
	defer func() { err = res.systemScoped(err) }()

	if res.status != model.StatusActive {
		return nil, res, fmt.Errorf("%w: %w: hubspot connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}

	var creds hubspotCreds
	if err := json.Unmarshal(res.plaintext, &creds); err != nil {
		// The unmarshal error is DROPPED, not wrapped — same reasoning as the google ads
		// validator. It is the one error on this path derived from the DECRYPTED
		// credential blob, and encoding/json quotes its input: a *json.SyntaxError names
		// the offending character and a *json.UnmarshalTypeError names the field it was
		// reading. Wrapping it would put credential-derived bytes into the service's log
		// line for exactly the connection whose credentials are malformed. Nothing
		// actionable is lost — the remedy is "re-save the credential", not "fix byte 41" —
		// and the sentinel keeps the condition greppable with no payload attached.
		return nil, res, fmt.Errorf("%w: %w: hubspot credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	// Trimmed ONCE, and the trimmed value is what reaches the client. hubspot.NewClient
	// trims again, so padding could not reach the wire either way; the point of trimming
	// HERE is that the emptiness check below must be made against the same value the
	// client will use. A whitespace-only token is an INCOMPLETE credential — a
	// configuration error the caller can fix — and saying so at this layer beats letting
	// it surface later as a generic missing-token failure from inside the client.
	token := strings.TrimSpace(creds.PrivateAppToken)
	if token == "" {
		return nil, res, fmt.Errorf("%w: %w: hubspot credentials are incomplete (need privateAppToken)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}

	// No WithLinkPortalFallback here: this resolver also serves ReadMetrics, PreflightCreate,
	// ProbeConnection and the monitor, none of which builds a link, and a token-info lookup
	// would only spend their budgets. The link-building entry points opt in themselves.
	return hubspot.NewClient(
		hubspot.Credentials{PrivateAppToken: token},
		hubspot.AccountConfig{PortalID: res.providerConfig["portal_id"]},
		d.opts...,
	), res, nil
}

// ProbeConnection verifies the project's own HubSpot connection against HubSpot, for the
// connection test (LFXV2-2665). Before this existed the test answered OK the moment a
// credential blob was present in the row — it never decrypted it, never authenticated, and
// never reached the portal.
//
// The probe call is AuthenticatedPortalID: it posts the private-app token to HubSpot's
// token-info endpoint, so a revoked, rotated or mistyped token fails here and nowhere else.
// That is the whole of the test. HubSpot is the one platform with no account to check
// alongside the credential, because the token IS the account: the portal a campaign lands in
// is the token's own, derived by the client.
//
// providerConfig["portal_id"] is therefore NOT an account selection and a mismatch against
// the authenticated hub id is NOT a verdict — see the reasoning at the comparison itself
// below. Nothing routes on that field; its only readers build app.hubspot.com deep links.
// The probe's subject is left account-free for the same reason, so a rejected credential
// never renders "for account <portal_id>" about a value that names nothing.
//
// Resolution goes through d.creds.resolveOwned, NEVER d.creds.resolve: the forced-system
// fallback would let a project with no HubSpot connection of its own silently verify the LF
// system row and be told it is healthy.
func (d *HubSpotDispatcher) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	client, res, err := d.resolveHubSpotClientVia(ctx, projectID, platform, d.creds.resolveOwned)
	if err != nil {
		return err
	}

	// configured is read for the deep-link warning below and for NOTHING else. It is
	// deliberately kept out of the probe subject: accountID is what where() renders as "for
	// account X" on a confirmed verdict, and portal_id names no account this probe checked.
	configured := strings.TrimSpace(res.providerConfig["portal_id"])
	subject := probeSubject{platform: platform}

	portalID, perr := client.AuthenticatedPortalID(ctx)
	if perr != nil {
		return subject.probeClass(perr, hubspot.ProbeCredentialRejected, hubspot.ProbeInconclusive, hubspot.ProbeNotSent)
	}

	// portal_id is NOT the account this connection dispatches to, which is why a mismatch is
	// not a verdict here. Unlike every ad platform's account_id, it routes NOTHING: the only
	// readers are email.go and lists.go, which interpolate it into app.hubspot.com deep links
	// for assets that were already created. The portal a campaign lands in is the token's own,
	// derived by the client, exactly as ReadMetrics' provenance guard already records. So a
	// blank or stale portal_id describes a connection that works — failing it would report a
	// healthy connection as broken, and the message ("does not reach") would be false.
	//
	// It stays worth SAYING, because a stale value renders deep links into a portal the
	// operator is not looking at. That is a link-building defect, logged for whoever has to
	// explain a dead link, and deliberately not part of the operator-facing verdict.
	//
	// Only the AUTHENTICATED portal is logged. The configured one is the operator's own
	// stored input and is the half a reader can already look up — it is on the connection row
	// this line names by project_id — so logging it copies operator-supplied data into the log
	// stream for no diagnostic the row does not already answer. The derived value is the half
	// that exists nowhere else, and without it the line announces a broken deep link while
	// withholding the portal the links actually resolve into. PR #228 review, security nit.
	if configured != "" && strings.TrimSpace(portalID) != configured {
		slog.WarnContext(ctx, "the hubspot connection's configured portal_id does not match the portal its token authenticates into; the connection is usable and campaigns land in the token's portal, but app links built for created assets will point at the configured portal",
			"project_id", projectID,
			"authenticated_portal_id", strings.TrimSpace(portalID),
		)
	}
	return nil
}

// ReadMetrics implements service.MetricsReader for the HubSpot email channel (LFXV2-3058):
// it reads the staged email's live statistics over one window. A pure read — nothing is
// mutated upstream and nothing is persisted.
//
// The window is validated BEFORE credentials are resolved, and the order is load-bearing:
// an unsupported window is a permanent 400 whatever the connection looks like, so it must
// not be maskable by a fault that depends on connection state. Resolving first would let
// the connection answer instead — 409 for the not-usable defects resolveHubSpotClient tags
// below, 500 when it fell back to an unusable system row, and 404 when the project has no
// connection at all — none of which tells the caller the thing they actually have to fix,
// which is the window they sent.
//
// The absent-connection case is worth naming rather than rounding off, because it is the one
// most likely to mask the window fault. As of LFXV2-3065 GetCampaignMetrics DOES have a
// domain.ErrNotFound arm and answers 404 — "connect HubSpot" — rather than the 503 it used to
// report. That is a better answer than the old one, but it is still the wrong answer for a
// caller whose actual mistake was the window: it would send them to configure a connection when
// the request would be rejected on the window regardless. Validating the window first means the
// 400 wins.
//
// Same ORDER as the linkedin and X adapters, and since LFXV2-3196 the reason no longer differs
// from linkedin's: that adapter now routes ToggleStatus and ReadMetrics through
// resolveLinkedInCredentials, which tags with domain.ErrConnectionNotUsable exactly as this one
// does, so both classify as 409 (or 500 for an unusable LF system fallback). The older wording
// here described linkedin returning UNTAGGED errors that fell to a 503 default; that is no
// longer true of either adapter, and it is the ordering — not the classification — that this
// comment exists to justify.
func (d *HubSpotDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	if campaign.PlatformCampaignID == "" {
		return nil, fmt.Errorf("campaign has no platform campaign ID")
	}
	if werr := hubspot.ValidateMetricsWindow(window); werr != nil {
		return nil, fmt.Errorf("get email metrics from hubspot: %w", errors.Join(domain.ErrMetricsWindowUnsupported, werr))
	}

	client, err := d.resolveHubSpotClient(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}

	// PlatformCampaignID is a bare numeric HubSpot email id, unique only within the portal
	// that minted it, and the connection just resolved is the project's CURRENT one — a
	// credential swap can re-point it between create and read. Reading across a re-point is
	// worse than an error either way: on a same-id collision this reports ANOTHER portal's
	// opens and clicks as this campaign's, and with no collision it comes back as
	// ErrNoSentEmailInWindow — "not sent yet", the most ordinary state this channel has —
	// for an email that was sent and is fine. Neither is distinguishable downstream from
	// the truth.
	//
	// Both sides come from the TOKEN, not from providerConfig["portal_id"]. That is the
	// whole correction over the first attempt at this guard: portal_id is an optional
	// operator-supplied string the client uses only for app URLs, and a credential swap
	// leaves it untouched, so a config-on-config comparison fires exactly when an operator
	// DECLARES the change and stays silent on the undeclared token swap that is the actual
	// risk.
	//
	// An unrecorded creating portal is not permission to proceed. The id it would be
	// compared against is meaningless outside its portal, so a row that cannot name one
	// cannot be read safely at all — this refuses rather than guessing, which is the
	// difference between a guard and a formality.
	// The cost is that a row written before this recorded the portal — the email channel
	// dispatched before this change — is not readable until it is re-dispatched. That is
	// the honest outcome: nothing about such a row establishes which portal its id means,
	// and reporting numbers that might belong to somebody else is not a better answer than
	// saying so.
	//
	// Checked BEFORE the portal lookup, and deliberately so: absent provenance is a purely
	// LOCAL fact, and no value the lookup could return would change the answer. Asking
	// first inverted the outcome for exactly the rows this guard exists for — a legacy row
	// read while token-info was throttled or down returned the transient 503 below instead
	// of this deterministic 409, hiding the one remedy that fixes it (re-dispatch, which
	// writes the provenance) behind an unrelated upstream failure that no amount of
	// retrying the read will clear. It also spent up to portalLookupTimeout of the 20s
	// metrics budget on a call whose result was already irrelevant.
	//
	// For the same reason the message names no current portal: there isn't one yet, and
	// the defect is the missing record, not what it fails to match.
	created := hubSpotCreationPortalID(campaign)
	if created == "" {
		return nil, fmt.Errorf("get email metrics from hubspot: campaign %s does not record which portal email %s was created in, so its id cannot be resolved against any portal: %w",
			campaign.ID, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}

	// The lookup is bounded with its OWN short deadline, separate from the ambient context:
	// the client's retry policy alone can wait up to retryMax*maxRetryWait (180s) on sustained
	// throttling, which alone exceeds the whole metrics-call budget (20s) and would burn it
	// before GetEmailMetrics even runs.
	portalCtx, cancelPortal := context.WithTimeout(ctx, portalLookupTimeout)
	current, perr := client.AuthenticatedPortalID(portalCtx)
	cancelPortal()
	if perr != nil {
		return nil, fmt.Errorf("get email metrics from hubspot: cannot establish which portal this token authenticates against: %w", perr)
	}
	if created != current {
		return nil, fmt.Errorf("get email metrics from hubspot: email %s was created in portal %s but this project's token authenticates against portal %s: %w",
			campaign.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
	}

	metrics, err := client.GetEmailMetrics(ctx, campaign.PlatformCampaignID, window)
	if err != nil {
		if errors.Is(err, hubspot.ErrUnsupportedWindow) {
			return nil, fmt.Errorf("get email metrics from hubspot: %w", errors.Join(domain.ErrMetricsWindowUnsupported, err))
		}
		// An empty match is a successful read of nothing, not a platform failure. Left
		// unmarked it would take the 503 default and report an outage for the most
		// ordinary state this channel has: a staged draft nobody has sent yet.
		if errors.Is(err, hubspot.ErrNoSentEmailInWindow) {
			return nil, fmt.Errorf("get email metrics from hubspot: %w", errors.Join(domain.ErrNoMetricsInWindow, err))
		}
		return nil, fmt.Errorf("get email metrics from hubspot: %w", err)
	}
	// The platform client keys its result by the HubSpot email id it queried; the API
	// contract is that campaign_id is the SERVICE's campaign UUID, so it is restated here
	// rather than in the client, which has no way to know it.
	metrics.CampaignID = campaign.ID
	return metrics, nil
}

// UpstreamGone implements service.UpstreamPresenceChecker: whether the email a completed HubSpot
// campaign row points at has been deleted in HubSpot. The orchestrator asks before it reuses the
// row, because a HubSpot slot takes no new version and a draft deleted in HubSpot otherwise left
// its brief unable to stage another.
//
// Only a definite 404, read in the portal the email was CREATED in, is "gone". The id is a bare
// number that means nothing outside its portal, so the same provenance guard as ReadMetrics
// applies: a row that does not record its creating portal, or a token that now authenticates into
// a different one, cannot be judged -- a 404 there says "not in this portal", not "deleted" -- and
// is returned as an error, which keeps the row reused. So is every other failure: cloning a second
// draft beside one that still exists is the duplicate the reuse is there to prevent.
func (d *HubSpotDispatcher) UpstreamGone(ctx context.Context, projectID string, c *model.Campaign) (bool, error) {
	if c == nil || strings.TrimSpace(c.PlatformCampaignID) == "" {
		return false, nil
	}
	created := hubSpotCreationPortalID(c)
	if created == "" {
		return false, fmt.Errorf("hubspot email %s: the campaign does not record which portal it was created in, so its absence cannot be judged: %w",
			c.PlatformCampaignID, domain.ErrCampaignProvenanceUnknown)
	}
	client, err := d.ResolveEmailClient(ctx, projectID)
	if err != nil {
		return false, err
	}
	portalCtx, cancelPortal := context.WithTimeout(ctx, portalLookupTimeout)
	current, perr := client.AuthenticatedPortalID(portalCtx)
	cancelPortal()
	if perr != nil {
		return false, fmt.Errorf("hubspot email %s: cannot establish which portal this token authenticates against: %w", c.PlatformCampaignID, perr)
	}
	if created != current {
		return false, fmt.Errorf("hubspot email %s was created in portal %s but this project's token authenticates against portal %s: %w",
			c.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
	}
	if _, gerr := client.GetEmail(ctx, c.PlatformCampaignID); gerr != nil {
		if hubspot.IsNotFound(gerr) {
			return true, nil
		}
		return false, fmt.Errorf("hubspot email %s: %w", c.PlatformCampaignID, gerr)
	}
	return false, nil
}

// Dispatch implements service.PlatformDispatcher for the HubSpot email channel. It clones the
// caller's template email and sets its send list to the brief's built audience. The returned
// campaign's PlatformCampaignID is the cloned email's HubSpot id.
func (d *HubSpotDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// Resolve creds FIRST (pre-create): a missing/undecryptable connection is a not-created
	// error → the orchestrator releases the claim. resolve() already returns a preCreateError,
	// so that one is passed through unwrapped; everything resolveHubSpotClient adds on top is
	// pre-create too and gets wrapped here.
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, brief.ProjectID, platform)
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()
	if err != nil {
		// Same shape as the reddit adapter: an already-marked error passes through rather
		// than being double-wrapped, and everything else is marked here.
		var nuc interface{ NoUpstreamCreate() bool }
		if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
			return nil, err
		}
		return nil, notCreated(err)
	}

	var cfg hubspotConfig
	if err := unmarshalPlatformConfig(config, "hubspotConfig", &cfg); err != nil {
		return nil, notCreated(err)
	}
	if strings.TrimSpace(cfg.SourceEmailID) == "" {
		return nil, notCreated(domain.PreflightRefusalf("hubspot campaign requires a sourceEmailId (the template email to clone)"))
	}
	// A stored hero asset is resolved PRE-CREATE: a wrong id, a non-image or an unconfigured
	// store is the operator's to fix, and refusing it before the clone creates nothing.
	heroAsset, releaseHeroAsset, herr := d.resolveHeroAsset(ctx, brief, &cfg)
	if herr != nil {
		return nil, notCreated(herr)
	}
	defer releaseHeroAsset()
	isNewsletter := brief.DeliveryType == model.DeliveryNewsletter
	// The slots' own stored images, under the same pre-create rules. Only a newsletter with copy
	// writes slots (applyNewsletterContent); every other email ignores bodyImages, so its ids are
	// neither checked nor loaded against the shared memory budget for nothing.
	writesSlots := isNewsletter && hubspot.HasNewsletterContent(cfg.BodyHTML)
	bodyAssets, releaseBodyAssets := []*model.CreativeAsset(nil), func() {}
	if writesSlots {
		var berr error
		bodyAssets, releaseBodyAssets, berr = d.resolveBodyImageAssets(ctx, brief, &cfg, heroAsset)
		if berr != nil {
			return nil, notCreated(berr)
		}
	}
	defer releaseBodyAssets()
	// NOTE: unlike the ad adapters, this does NOT call decodeBriefFields — that helper REQUIRES a
	// non-empty eventName (every ad platform's create contract needs it), but email staging only
	// uses the event name to LABEL the cloned draft, and composeEmailName falls back to the event
	// slug / brief id. A brief with no eventName in its details must still be able to stage an
	// email, so the name is read leniently instead.
	eventName := lenientEventName(brief)

	// Resolve the brief's BUILT audience: the send lists are the audience's HubSpot master list,
	// or every include list when the audience was attached from several existing lists.
	// All of this is pre-create (no HubSpot mutation yet), so any failure releases the claim.
	sendListIDs, suppressionIDs, audiencePortal, aerr := d.resolveBuiltAudience(ctx, brief.ProjectID, brief.ID, cfg.ExpectedAudienceID, cfg.ExpectedAudienceVersion)
	if aerr != nil {
		return nil, notCreated(aerr)
	}
	// The audience's list ids belong to ONE portal, and this dispatch resolved its credentials
	// independently — preferring a project connection added since the build. So the send list
	// and the email being cloned can come from different portals, and SetSendList would be
	// handed ids the authenticated portal cannot see: a partial send, or a hard failure whose
	// cause is invisible from either row.
	//
	// Reachable because the reserved-scope fallback now serves the email channel: a project with
	// no connection builds against the LF portal, then connects its own and dispatches. Both
	// steps are legitimate; the combination is not.
	//
	// Refused BEFORE any HubSpot mutation, so this releases the dispatch claim and creates
	// nothing. Rebuild is the remedy rather than reconnect: the lists in the old portal cannot
	// be moved, and the brief's audience must be rebuilt where the send will run.
	// Pre-flight the send/suppression conflict BEFORE cloning: SetSendList rejects when any send
	// list also appears in the suppression set (it would exclude that whole list from the send),
	// but discovering that only after CloneEmail would orphan a draft. This is pure validation (no
	// HubSpot call), so a conflict fails cleanly with nothing created.
	for _, s := range suppressionIDs {
		if slices.Contains(sendListIDs, s) {
			return nil, notCreated(domain.PreflightRefusalf("hubspot: the audience send list %s is also in its suppression set — the send would exclude that entire list", domain.CallerValue(s)))
		}
	}

	portalID, perr := assertAudiencePortal(ctx, client, res, audiencePortal)
	if perr != nil {
		return nil, notCreated(perr)
	}
	// The standing standard list grows after an audience is recorded, so it can come to cover a
	// list this audience SENDS to; excluding it would then exclude that whole inclusion. Read
	// back now, before anything is created (one search and at most one read).
	if cerr := standingCoversSendList(ctx, client, brief.ProjectID, sendListIDs, suppressionIDs); cerr != nil {
		return nil, notCreated(cerr)
	}
	// The campaign carries the cloned email's edit link. A row with no portal_id would build it
	// blank; the guard has just verified the token's portal, so links reuse that value rather than
	// a second token-info lookup (TestHubSpot_DispatchReadsThePortalOnce).
	client = client.WithLinkPortal(portalID)

	// The portal is already known: assertAudiencePortal above confirmed the audience's lists live
	// in the portal this token authenticates against, and returns the value it verified. The
	// campaign's provenance stamp is exactly that value, so there is no second lookup here.
	//
	// This used to be an independent best-effort call to the same endpoint, warning and carrying
	// on when it failed. That was correct while nothing upstream had verified the portal, but the
	// guard makes it both redundant and worse than redundant: two retrying round trips per
	// dispatch to learn one fact, and a window where the guard proved the portal while the stamp
	// failed to read it, creating a campaign with no provenance that ReadMetrics then refuses.
	// A verified portal cannot fail to be recorded, because recording it is no longer a request.

	// STEP 1 (mutating): clone the template email. From here a failure MAY have created the
	// clone upstream, so classify by whether the outcome is confirmable.
	cloneName := composeEmailName(eventName, brief.EventSlug, brief.ID)
	email, cerr := client.CloneEmail(ctx, cfg.SourceEmailID, cloneName)
	if cerr != nil {
		// A clone is the FIRST mutating call: an UNCONFIRMED outcome (transport/5xx) may have
		// created the email, so retain the claim with a name-only partial for reconcile; a
		// definite failure created nothing (claim released).
		if hubspot.IsUnconfirmed(cerr) {
			return emailPartial(ctx, cloneName), fmt.Errorf("hubspot email clone UNCONFIRMED (an email named %q may exist — verify before retrying): %w", cloneName, cerr)
		}
		return nil, notCreated(fmt.Errorf("hubspot email clone failed: %w", cerr))
	}

	// STEP 2 (mutating): point the cloned email's send list at the built audience. The clone
	// already exists, so ANY failure here is a PARTIAL application — return the campaign (with
	// the clone id) so the orchestrator retains the claim and the email is reconcilable, and
	// surface the error so the caller verifies rather than reporting a clean success.
	//
	// A NEWSLETTER issue also states its previous issue's two recipient settings in this write
	// (newsletterSendSettings says why); every other email leaves them to HubSpot, as before.
	var sendSettings hubspot.SendSettings
	var sendSettingsWarning string
	if isNewsletter {
		sendSettings, sendSettingsWarning = newsletterSendSettings(ctx, client, cfg.SourceEmailID)
	}
	_, reportedSettings, serr := client.SetSendListWithSettings(ctx, email.ID, sendListIDs, suppressionIDs, sendSettings)
	if serr != nil {
		// Assigns the NAMED return, not a local: the deferred stampProvenance reads `camp`,
		// and a local here would leave the named return nil for any later edit that turns this
		// into a bare `return` or inserts a statement before it.
		camp = campaignFromHubSpot(ctx, email, cfg, portalID, nil, nil, false)
		return camp, fmt.Errorf("hubspot email %s cloned but setting its send list failed (verify before retrying): %w", email.ID, serr)
	}
	if sendSettingsWarning == "" && !sendSettingsKept(sendSettings, reportedSettings) {
		slog.WarnContext(ctx, "hubspot answered the send-list write with recipient settings other than the previous issue's",
			"email_id", email.ID, "source_email_id", cfg.SourceEmailID)
		sendSettingsWarning = newsletterSendSettingsNotKeptWarning
	}

	// STEP 2B (mutating, BEST-EFFORT): the sender, when the configuration states one. After the
	// send list, so a refused sender write leaves a correctly addressed draft and a warning.
	senderWarning := applyDraftSender(ctx, client, email.ID, cfg)

	// STEP 3 (mutating, BEST-EFFORT): apply generated copy to the draft via a FULL content
	// rebuild (see applyEmailContentWithHero), BEFORE the UTM tagging below, not after: tagging
	// rewrites the body's links, so writing the body afterwards would discard every tag it had
	// just added and send the email untracked.
	//
	// Always a full rebuild, never a narrow first-placed-block patch: patching only the first
	// rich-text block would leave every OTHER widget the clone source carried over untouched —
	// its own hero image, its own CTA buttons, its own sponsor logos, its own preview text — so a
	// generated email that this dispatcher itself cloned from an unrelated template would end up
	// showing that template's stale content next to the new copy. A full rebuild replaces the
	// whole tree, so there is nothing left over to leak, whether or not this campaign happens to
	// supply a hero image or sponsors of its own (RebuildEmailContent degrades gracefully when
	// they're empty: no hero/button/sponsor sections, just body + footer). The hero is uploaded
	// to HubSpot ONCE here and its hosted URL reused for the A/B variant below, so a campaign
	// with ABTestEnabled doesn't upload the same image twice.
	sponsors := toHubSpotSponsors(cfg.Sponsors)
	hostedHeroURL, heroWarning := hostHeroImage(ctx, client, cfg.HeroImageURL, heroAsset, isNewsletter)
	// A hero that could not be re-hosted leaves the draft without a hero section. That stays
	// non-fatal, but it must not stay SILENT: the operator sees a clean "draft created" and only
	// finds the missing banner after opening the draft. The warning travels in the Result blob
	// to the job-poll response (see platformWarningsFromResult in internal/service).
	var warnings []string
	if heroWarning != "" {
		warnings = append(warnings, heroWarning)
	}
	// A newsletter's own images for its slots, hosted once here and reused by the variant. A
	// slot whose image could not be hosted keeps the previous issue's, with a warning.
	var hostedBodyImages []hubspot.HeaderImage
	if writesSlots {
		var bodyWarnings []string
		hostedByAsset := map[string]string{}
		if heroAsset != nil && hostedHeroURL != "" {
			hostedByAsset[heroAsset.ID] = hostedHeroURL
		}
		hostedBodyImages, bodyWarnings = hostBodyImages(ctx, client, cfg.BodyImages, bodyAssets, hostedByAsset)
		warnings = append(warnings, bodyWarnings...)
	}
	// Slot lines alone, with no image for any of them, have nothing to write. Found out before
	// the A/B variant is created and before any warning describes a write that will not happen
	// (#754). A failed read goes on: the writers refuse the same body themselves.
	noCopyWarning := newsletterNoCopyWarning
	if writesSlots {
		if places, perr := client.NewsletterBodyPlaces(ctx, email.ID, cfg.BodyHTML, hostedBodyImages); perr != nil {
			slog.WarnContext(ctx, "could not check whether the newsletter's image slots have an image", "email_id", email.ID, "error", perr)
		} else if !places {
			writesSlots, noCopyWarning = false, newsletterNoSlotImageWarning
		}
	}
	// A survey brief is rebuilt in the LF Research survey chrome, not the event one. Decided here, once,
	// and carried to the A/B variant below so the two halves of a test cannot differ in layout.
	layout := emailLayoutFor(brief)
	// Advisory: figures and dates the generated copy states that the source text does not contain.
	// Variant B is a second body written from the same source, so it is checked in the same pass
	// (one de-duplicated, capped list) rather than left as the one unchecked half of a test.
	checkedCopy := cfg.BodyHTML
	if cfg.ABTestEnabled {
		checkedCopy += "\n" + cfg.BodyHTMLB
	}
	warnings = append(warnings, surveyCopyWarnings(brief, checkedCopy)...)
	if sendSettingsWarning != "" {
		warnings = append(warnings, sendSettingsWarning)
	}
	if senderWarning != "" {
		warnings = append(warnings, senderWarning)
	}
	heroLinkURL, heroImageAlt := cfg.HeroLinkURL, cfg.HeroImageAlt
	// A NEWSLETTER issue is written into its clone BETWEEN the previous issue's own header and
	// footer (applyNewsletterContent), not by the full rebuild every other email gets. The rebuild
	// replaces the whole widget tree and writes the standard Linux Foundation Events footer, which
	// put LF's social links and "sent by" line under another brand's newsletter and dropped the
	// brand's own footer module.
	//
	// keptChrome says that path ran. tagOnly then limits UTM tagging to the modules this dispatch
	// wrote: the brand's footer links (its subscription-help form, its social follow links) are
	// the previous issue's own and are not this send's to rewrite.
	var contentStaged, keptChrome bool
	var tagOnly func(widgetKey string) bool
	// A newsletter's A/B variant is created HERE, before the issue's content is written, so it is
	// a copy of the previous issue and its image slots number exactly as the issue's do: written
	// after, it would be a copy of the staged issue, whose slots were already dropped or
	// reordered, and [Image N] would resolve to other images (createNewsletterABVariant).
	//
	// newsletterVariantTried records that this creation was attempted, whatever came of it: a
	// failed or unconfirmed one is not attempted again below (the event path would create a
	// SECOND variant, from the issue, when HubSpot may already hold the first).
	var abVariant, newsletterVariant *hubspot.Email
	newsletterVariantTried := writesSlots && cfg.ABTestEnabled
	if newsletterVariantTried {
		var variantWarning string
		newsletterVariant, variantWarning = createABVariantOf(ctx, client, email.ID, cloneName)
		if variantWarning != "" {
			warnings = append(warnings, variantWarning)
		}
	}
	if writesSlots {
		staged, newsletterWarnings, ok, ownKeys := applyNewsletterContent(ctx, client, email.ID, cfg, hostedHeroURL, hostedBodyImages)
		warnings = append(warnings, newsletterWarnings...)
		if ok {
			contentStaged, keptChrome = staged, true
			own := map[string]bool{}
			for _, k := range ownKeys {
				own[k] = true
			}
			if newsletterVariant != nil {
				variantKeys, finished, variantWarnings := createNewsletterABVariant(ctx, client, newsletterVariant, email.ID, cfg, hostedHeroURL, hostedBodyImages)
				for _, k := range variantKeys {
					own[k] = true
				}
				warnings = appendNewWarnings(warnings, variantWarnings...)
				if !finished {
					warnings = append(warnings, newsletterVariantUnfinishedWarning)
				}
				abVariant = newsletterVariant
			}
			tagOnly = func(key string) bool { return own[key] }
		}
	}
	switch {
	case keptChrome:
	case isNewsletter && !writesSlots:
		// A newsletter staged without copy has nothing to replace the cloned issue with. The full
		// rebuild below replaces the clone's whole widget tree, so running it (a hero borrowed from
		// the clone's logo, or a button, is enough to trigger it) would drop the previous issue's
		// body and swap the brand's footer for the standard one, for nothing. The clone is left
		// as it is, the subject is still set, and the operator is told the draft is last issue's.
		patchEmailSubject(ctx, client, email.ID, cfg.Subject)
		warnings = append(warnings, noCopyWarning)
		if len(cfg.BodyImages) > 0 && noCopyWarning == newsletterNoCopyWarning {
			// Images go where the copy's slot lines put them; with no copy there is no slot line.
			warnings = append(warnings, newsletterImagesWithoutCopyWarning)
		}
	default:
		// The fallback for a newsletter whose clone has no footer to keep: the content rebuild
		// replaces the clone's whole widget tree, so the previous issue's logo header would be
		// dropped. Keep it as the hero: it is already hosted in HubSpot. Best-effort; a failed
		// read stages the draft without a header.
		if isNewsletter && hostedHeroURL == "" {
			if header, found, herr := client.LeadingHeaderImage(ctx, email.ID); herr != nil {
				slog.WarnContext(ctx, "could not read the newsletter template's header image; the draft is staged without one",
					"email_id", email.ID, "error", herr)
			} else if found {
				hostedHeroURL, heroLinkURL, heroImageAlt = header.Src, header.Link, header.Alt
			}
		}
		var slots *rebuildSlots
		if isNewsletter {
			// The rebuild has no previous issue's image modules to keep: slot lines become this
			// issue's own images as image modules (so the next issue still reads them as slots),
			// or are left out, never staged as "[Image N]" text.
			slots = &rebuildSlots{images: hostedBodyImages}
			if n := hubspot.UnfilledImageSlots(cfg.BodyHTML, hostedBodyImages); n > 0 {
				warnings = append(warnings, newsletterSlotsNotKeptWarning(n, false))
			}
		}
		contentStaged = applyEmailContentWithHero(ctx, client, email.ID, cfg.Subject, cfg.BodyHTML, hostedHeroURL, heroLinkURL, heroImageAlt, cfg.ButtonText, cfg.ButtonURL, sponsors, cfg.SentByOrg, cfg.PreviewText, layout, slots)
		// The write is best-effort, so a failed subject PATCH or body rebuild still returns a working draft -- but one
		// that holds the TEMPLATE's subject or body under this campaign's name. contentStaged alone recorded that, and no
		// caller that shows the draft to an operator reads it, so the draft read as staged. Said in a warning, which
		// every caller already surfaces. Only when the caller supplied both: a subject-only or copy-less stage keeps the
		// template's content by design. The newsletter path that keeps the previous issue's chrome says the same thing
		// itself (applyNewsletterContent), where it knows the body landed and only the subject did not.
		if !contentStaged && strings.TrimSpace(cfg.Subject) != "" && strings.TrimSpace(cfg.BodyHTML) != "" {
			warnings = append(warnings, generatedCopyNotWrittenWarning)
		}
	}

	// STEP 3B (mutating, BEST-EFFORT, OPT-IN): create a native A/B test variant of the clone and
	// apply the variant's own copy to it. Ordered AFTER the clone's own content (STEP 3) and
	// BEFORE UTM tagging (STEP 4), mirroring the source flow this was ported from
	// (backend/core/agent.py): the variant is created from the already-content-applied clone, and
	// both emails' links still need tagging afterwards.
	//
	// BEST-EFFORT for the same reason as STEP 3/4: by this point the campaign is a working single
	// email (cloned, audienced, content applied), so a failure to also stand up a variant is a
	// missed optimization, not a failed campaign. It never turns a successful dispatch into an
	// error, and it never blocks on ABTestEnabled being false (the common case costs nothing).
	switch {
	case keptChrome:
		// A newsletter's variant, when asked for, was created before the issue's content and
		// written between its kept header and footer above (createNewsletterABVariant).
	case cfg.ABTestEnabled && newsletterVariant != nil:
		// A newsletter whose previous issue has no footer to keep: the variant was created before
		// the content too, so it is a copy of the previous issue, not of the rebuilt issue. It gets
		// the same full rebuild, with B's subject (the issue's when B sets none), and B's body and
		// preview text where set. Its slot lines are written as the issue's are. B's own body can
		// name slots the issue's does not, so its slots left out are told separately; with the
		// issue's body, the issue's warning already covers them.
		if hubspot.HasNewsletterContent(cfg.BodyHTMLB) {
			if n := hubspot.UnfilledImageSlots(cfg.BodyHTMLB, hostedBodyImages); n > 0 {
				warnings = append(warnings, newsletterSlotsNotKeptWarning(n, true))
			}
		}
		if !applyEmailContentWithHero(ctx, client, newsletterVariant.ID, firstNonBlank(cfg.SubjectB, cfg.Subject), newsletterVariantBody(cfg), hostedHeroURL, heroLinkURL, heroImageAlt, cfg.ButtonText, cfg.ButtonURL, sponsors, cfg.SentByOrg, firstNonBlank(cfg.PreviewTextB, cfg.PreviewText), layout, &rebuildSlots{images: hostedBodyImages}) {
			warnings = append(warnings, newsletterVariantUnfinishedWarning)
		}
		abVariant = newsletterVariant
	case newsletterVariantTried:
		// The newsletter's variant could not be created, or its creation was not confirmed (and
		// was warned about above). Not attempted again: an unconfirmed one may exist already.
	case cfg.ABTestEnabled && isNewsletter:
		// No copy to test (writesSlots is false). The event-email path below would write B with the
		// standard footer over the brand's, and its slot lines as text.
		warnings = append(warnings, newsletterVariantWithoutCopyWarning)
	case cfg.ABTestEnabled:
		var variantWarning string
		abVariant, variantWarning = createABTestVariantWithHero(ctx, client, email.ID, cloneName, cfg.SubjectB, cfg.BodyHTMLB, hostedHeroURL, heroLinkURL, heroImageAlt, cfg.ButtonText, cfg.ButtonURL, sponsors, cfg.SentByOrg, cfg.PreviewTextB, layout)
		if variantWarning != "" {
			warnings = append(warnings, variantWarning)
		}
	}

	// STEP 4 (mutating, BEST-EFFORT): tag the draft's links with UTM parameters so email
	// traffic is attributable in the warehouse. Deliberately LAST and non-fatal: the email is
	// already cloned and pointed at the right audience, so it is a working campaign. An
	// untagged email is a reporting gap; failing here would turn that gap into a failed send
	// and leave a configured draft behind anyway.
	//
	// NOT for a newsletter issue, unless the caller named a campaign. The parameters this adds are
	// the LF Events email convention (utm_source=email, utm_medium=LF-Events), which the warehouse's
	// channel reporting keys on: applied to a brand's newsletter it would file every click under LF
	// Events. The brands' own issues carry their own medium where they tag at all (openssf,
	// pytorch, LFNewsletter), and no rule here can pick it. So a newsletter's links are staged
	// exactly as the operator wrote them in the notes, tracking parameters included, and an
	// explicit utmCampaign is still honoured as the deliberate request it is.
	tagLinks := !isNewsletter || strings.TrimSpace(cfg.UTMCampaign) != ""
	if tagLinks {
		tagEmailLinks(ctx, client, email.ID, cloneName, cfg.UTMCampaign, tagOnly)
	}
	if tagLinks && abVariant != nil {
		// The variant is a DIFFERENT email id with its own link set — tagging the clone above does
		// not touch it. Untagged variant traffic would be invisible in the warehouse even though
		// the clone's half of the test reports correctly, which is a worse trap than an untagged
		// single email: an operator who checks attribution and sees rows assumes both variants are
		// covered. The same newsletter rule applies to it: a variant that kept the brand's footer
		// has that footer's links left alone too.
		tagEmailLinks(ctx, client, abVariant.ID, cloneName, cfg.UTMCampaign, tagOnly)
	}

	return campaignFromHubSpot(ctx, email, cfg, portalID, abVariant, warnings, contentStaged), nil
}

// uploadHeroImage re-hosts a scraped hero/banner image in HubSpot's file manager, returning the
// hosted CDN URL, or "" on any failure (BEST-EFFORT, same contract as the rest of this file: an
// unre-hostable hero image degrades to no hero section rather than failing the dispatch — see
// applyEmailContentWithHero, which treats an empty URL as "no hero").
//
// The second result is an operator-facing warning, non-empty exactly when a hero was requested and
// could not be hosted. It is built from heroFailureReason's fixed vocabulary and never from the
// error text: that text can carry upstream response content, and this string is persisted and
// returned by the API.
func uploadHeroImage(ctx context.Context, client *hubspot.Client, imageURL string) (hosted, warning string) {
	if imageURL = strings.TrimSpace(imageURL); imageURL == "" {
		return "", ""
	}
	hosted, err := client.UploadImage(ctx, imageURL)
	if err != nil {
		slog.WarnContext(ctx, "could not upload the hero image to hubspot; the rebuilt email will have no hero section",
			// Redacted: a hero URL is frequently a signed one (S3 pre-signed, a CDN token),
			// so the query string can carry a credential. The host and path are what make the
			// line actionable; the query never is.
			"source_url", redact.URLUserinfo(imageURL), "error", err)
		return "", "The hero image could not be added to the email: " + heroFailureReason(err) +
			" Check the draft's banner in the HubSpot editor: it may have none, or still carry the template's, so add or replace it there. Staging again reuses this draft, so it does not retry the upload."
	}
	return hosted, ""
}

// heroFailureReason maps a hero re-host failure to a short, fixed sentence an operator can act on.
// It matches on the stable text of this package's own errors and falls back to a generic line, so
// an error carrying unexpected upstream text is never echoed into a persisted, API-visible string.
//
// The SSRF guard's refusal is classified by identity, FIRST: the download path wraps every
// client.Do failure (guard refusals included) as "download image from ...: %w", and the guard's
// own text names none of the substrings below, so a string match would always report a refused
// private or metadata address as a failed download — inviting a retry that fails identically.
func heroFailureReason(err error) string {
	if errors.Is(err, eventurl.ErrEventURLForbidden) {
		return "the image address was refused by the service's network safety check."
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not one this service re-hosts"),
		strings.Contains(msg, "did not return a decodable image"),
		strings.Contains(msg, "this service re-hosts only"):
		return "the event page serves it in a format email cannot use (HubSpot emails need JPEG, PNG or GIF)."
	case strings.Contains(msg, "did not return an image"):
		return "the event page did not return an image for that address."
	case strings.Contains(msg, "download image"), strings.Contains(msg, "read downloaded image"):
		return "the image could not be downloaded from the event page."
	case strings.Contains(msg, "exceeds"):
		return "the image is too large to re-host."
	case strings.Contains(msg, "refused"), strings.Contains(msg, "not allowed"), strings.Contains(msg, "blocked"):
		return "the image address was refused by the service's network safety check."
	case strings.Contains(msg, "401"), strings.Contains(msg, "403"), strings.Contains(msg, "missing private-app token"):
		return "HubSpot refused the upload, which usually means the connection lacks the files permission."
	default:
		return "HubSpot did not accept the upload."
	}
}

// applyEmailContentWithHero writes generated copy onto a cloned draft: the subject via
// PatchEmailSettings, and the body via a FULL content rebuild — hero image first, then the
// body, then a native CTA button (if buttonURL is set), then sponsor tiers, then the standard
// footer — REPLACING every widget the cloned template carried over (see
// hubspot.RebuildEmailContent). This wholesale replacement is what stops clone-source content
// (a stale hero image, CTA buttons, sponsor logos, preview text) from leaking into the new
// draft, regardless of whether this particular campaign supplies a hero image or sponsors of
// its own.
//
// hostedHeroURL is expected to already be a HubSpot-hosted URL (see uploadHeroImage) — this
// function does not upload it, so the same hosted copy can be reused for an A/B variant without
// uploading the source image twice.
//
// BEST-EFFORT, like tagEmailLinks: every failure is logged and swallowed.
//
// The result reports whether the draft now carries this campaign's own copy: a generated subject
// AND a rebuilt body both written. False whenever either was not supplied or did not land, which
// leaves the template's copy in the draft. Best-effort here, but recorded (contentStaged on the
// campaign result) so a caller that sends the draft without review -- a send workflow -- can
// refuse one that still holds another campaign's copy.
//
// slots, when non-nil, makes the body a newsletter body: its [Image N] slot lines become the
// slots' own images as image modules of their own, or are left out (hubspot.RebuildEmailContent,
// ImageSlots). nil writes the body as one rich-text module, as for every other email.
func applyEmailContentWithHero(ctx context.Context, client *hubspot.Client, emailID, subject, bodyHTML, hostedHeroURL, heroLinkURL, heroImageAlt, buttonText, buttonURL string, sponsors []hubspot.Sponsor, sentByOrg, previewText string, layout hubspot.EmailLayout, slots *rebuildSlots) (contentStaged bool) {
	subjectStaged := patchEmailSubject(ctx, client, emailID, subject)

	bodyHTML = strings.TrimSpace(bodyHTML)
	hostedHeroURL = strings.TrimSpace(hostedHeroURL)
	buttonURL = strings.TrimSpace(buttonURL)
	// previewText and sentByOrg are deliberately NOT in this guard, and that is a real gap rather
	// than an oversight -- I widened it to include them and had to put it back.
	//
	// They are only settable through the content tree (see hubspot.EmailSettings: the Marketing
	// Emails v3 object exposes no preheader field), and RebuildEmailContent REPLACES the whole
	// widget tree by design -- that wholesale wipe is what stops the clone source's stale content
	// leaking into the new draft. So a rebuild carrying no body cannot preserve the clone's body:
	// writing an empty staging_body blanks it, and omitting the section drops it from the tree.
	// Both are data loss, and the second only looks quieter.
	//
	// The consequence, stated so nobody re-widens this: a config that changes ONLY the preheader
	// or the footer org is silently not applied. That is strictly better than destroying the
	// body, and fixing it properly needs a content path that can edit widgets in place rather
	// than replace them. Tracked with the rest of LFXV2-2775.
	if bodyHTML == "" && hostedHeroURL == "" && buttonURL == "" && len(sponsors) == 0 {
		// Nothing to rebuild: every campaign that predates LFXV2-2775 (and any caller that only
		// wants the subject updated) reaches here with no generated content at all, and a full
		// rebuild with an empty body would wipe the clone's template content for nothing.
		return false
	}

	if _, err := client.RebuildEmailContent(ctx, emailID, hubspot.RebuildEmailContentInput{
		HeroImageURL: hostedHeroURL,
		HeroLinkURL:  heroLinkURL,
		HeroImageAlt: heroImageAlt,
		BodyHTML:     bodyHTML,
		ButtonText:   buttonText,
		ButtonURL:    buttonURL,
		Sponsors:     sponsors,
		SentByOrg:    sentByOrg,
		PreviewText:  previewText,
		Layout:       layout,
		ImageSlots:   slots != nil,
		BodyImages:   slots.imagesOrNil(),
	}); err != nil {
		// Two failures, opposite meanings. A failed PATCH leaves the clone intact: the draft
		// still carries the template's content, which is wrong but coherent and retryable, and
		// swallowing it is consistent with this function's best-effort contract.
		//
		// ErrContentNotPersisted is not that. HubSpot returned 2xx and then reverted the write,
		// so the draft matches neither the template nor the generated copy and no retry of the
		// same payload is known to fix it. Logging that at WARN alongside ordinary failures is
		// what lets a broken draft read as a routine degrade, so it is raised to ERROR and
		// named — an operator scanning for drafts that need manual repair can select on it.
		if errors.Is(err, hubspot.ErrContentNotPersisted) {
			slog.ErrorContext(ctx, "the email draft's content was accepted but not persisted; the draft is left in an inconsistent state and needs manual repair",
				"email_id", emailID, "error", err)
			return false
		}
		slog.WarnContext(ctx, "could not rebuild the email draft's content; it keeps the template's content",
			"email_id", emailID, "error", err)
		return false
	}
	slog.InfoContext(ctx, "rebuilt the email draft's content (hero, body, sponsors, footer), replacing the cloned template's content",
		"email_id", emailID, "has_hero", strings.TrimSpace(hostedHeroURL) != "", "sponsor_count", len(sponsors))
	return subjectStaged && bodyHTML != ""
}

// generatedCopyNotWrittenWarning is the warning a dispatch carries when the caller supplied a subject and body but they
// did not both land on the clone, so the draft still holds its template's copy.
const generatedCopyNotWrittenWarning = "The draft still holds its template's subject or body: the generated copy could not be written to it. Check the draft in HubSpot before sending it."

// abVariantNameSuffix names the variant HubSpot creates from parentName, mirroring the naming the
// prototype used ("<name> - Variant B (Existing Flow)") minus the flow label, which described
// that prototype's two-content-source design and has no equivalent here: this dispatcher has one
// content source (the caller-supplied config) for each of the clone and the variant.
const abVariantNameSuffix = " - Variant B"

// createABTestVariantWithHero creates a native HubSpot A/B test variant of parentID and applies
// subjectB/bodyHTMLB to it via a full content rebuild (see applyEmailContentWithHero), reusing
// hostedHeroURL (already uploaded once by the caller for the clone) rather than re-uploading the
// same source image for the variant. Returns the new variant's email, or nil on any failure.
//
// BEST-EFFORT, like applyEmailContentWithHero and tagEmailLinks and for the same reason: the call
// site only reaches this after the primary email is already a complete, working campaign, so a
// failure to also stand up a variant is a missed optimization rather than a failed dispatch.
// Every failure is logged and swallowed; the caller gets nil and proceeds as if ABTestEnabled
// were false.
//
// Ported from the prototype's real production flow (backend/core/agent.py): clone → apply the
// clone's own content → create the A/B variation from the CONTENT-APPLIED clone → apply the
// variant's own content to the returned variant. The prototype falls back to writing its second
// content set onto the clone itself when variant creation fails ("content_target_id = variant_b_id
// or variant_a_id"); this port does NOT replicate that fallback, because a caller-supplied
// SubjectB/BodyHTMLB is meant for the SEPARATE variant, and silently overwriting the clone's own
// (already-applied) content with it would destroy Variant A's copy for a reason invisible to
// anyone looking at the draft afterwards. Losing the second variant here is a smaller, more
// honest failure than corrupting the first one.
//
// The warning is non-empty when the creation's outcome is unknown (abVariantUnconfirmedWarning):
// HubSpot may hold a variant this result cannot name, which must not go out unreviewed.
func createABTestVariantWithHero(ctx context.Context, client *hubspot.Client, parentID, parentName, subjectB, bodyHTMLB, hostedHeroURL, heroLinkURL, heroImageAlt, buttonText, buttonURL string, sponsors []hubspot.Sponsor, sentByOrg, previewTextB string, layout hubspot.EmailLayout) (*hubspot.Email, string) {
	variant, warning := createABVariantOf(ctx, client, parentID, parentName)
	if variant == nil {
		return nil, warning
	}
	_ = applyEmailContentWithHero(ctx, client, variant.ID, subjectB, bodyHTMLB, hostedHeroURL, heroLinkURL, heroImageAlt, buttonText, buttonURL, sponsors, sentByOrg, previewTextB, layout, nil)
	slog.InfoContext(ctx, "created a HubSpot A/B test variant of the campaign email",
		"email_id", parentID, "variant_id", variant.ID, "variant_state", variant.State)
	return variant, ""
}

// rebuildSlots carries a newsletter's slot images into the full rebuild (applyEmailContentWithHero).
type rebuildSlots struct{ images []hubspot.HeaderImage }

func (r *rebuildSlots) imagesOrNil() []hubspot.HeaderImage {
	if r == nil {
		return nil
	}
	return r.images
}

// tagEmailLinks rewrites the cloned draft's links to carry UTM parameters. Best-effort by
// contract: every failure is logged and swallowed, because the campaign is already valid
// without it (see the call site).
//
// campaignUTM is the value configured on the brief's platform config, when set; otherwise the
// campaign is derived from the deterministic email name.
//
// only, when set, names the rich-text blocks to tag by widget key; every other block is left
// exactly as it is. nil tags every block, which is right whenever the whole draft is this
// dispatch's own content. A newsletter that kept its previous issue's footer passes only the
// keys its own writes put in the draft (applyNewsletterContent), so that footer's links are not
// rewritten.
func tagEmailLinks(ctx context.Context, client *hubspot.Client, emailID, emailName, campaignUTM string, only func(widgetKey string) bool) {
	res := utm.Resolve(campaignUTM, emailName)

	blocks, err := client.GetEmailHTMLWidgets(ctx, emailID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the email draft to tag its links; the email will send untagged",
			"email_id", emailID, "error", err)
		return
	}
	if only != nil {
		own := blocks[:0:0]
		for _, block := range blocks {
			if only(block.Key) {
				own = append(own, block)
			}
		}
		blocks = own
	}

	// Blocks arrive in the layout's READING ORDER, and the link count is carried across them, so
	// utm_content numbers the links the way a reader meets them: the first link in the email is
	// body-link-1. Both halves matter. Without a defined order the same email would number its
	// links differently on each run (the draft's widget map is a JSON object, so Go randomizes
	// it); without carrying the count, every block would restart at body-link-1 and a
	// multi-block email would emit duplicate utm_content values no report can tell apart.
	tagged := make(map[string]string, len(blocks))
	tagCount := 0
	for _, block := range blocks {
		out, n, terr := utm.TagHTMLLinksFrom(block.HTML, res.Params, "", tagCount)
		if terr != nil {
			// TagHTMLLinks returns the ORIGINAL body alongside its error, so skipping this
			// widget leaves it exactly as it was rather than writing back something mangled.
			slog.WarnContext(ctx, "could not tag a widget's links; leaving it untagged",
				"email_id", emailID, "widget", block.Key, "error", terr)
			continue
		}
		tagCount += n
		if out != block.HTML {
			tagged[block.Key] = out
		}
	}
	if len(tagged) == 0 {
		// Nothing to write: no links, or every link was already tagged. Not a failure.
		return
	}
	if _, perr := client.SetEmailHTMLWidgets(ctx, emailID, tagged); perr != nil {
		// "MAY send untagged", not "will": a PATCH error does not prove the write did not land.
		// patchEmail returns an UNCONFIRMED error for a 2xx with a null or undecodable body,
		// where the update may well have applied. Telling an operator the draft is definitely
		// untagged would send them to re-tag a draft that is already correct. The draft is a
		// human-reviewed artefact, so the honest instruction is "check it".
		slog.WarnContext(ctx, "could not confirm tagged links were written back to the email draft; it may send untagged — verify the draft",
			"email_id", emailID, "widgets", len(tagged), "error", perr)
		return
	}
	slog.InfoContext(ctx, "tagged email links with utm parameters",
		"email_id", emailID, "widgets", len(tagged), "utm_campaign", res.Params.Campaign, "utm_source_of_campaign", res.Source)
}

// resolveBuiltAudience finds the brief's most-recent BUILT HubSpot audience and returns its
// send list ids (model.CampaignAudience.SendListIDs: every include_list_ids entry when the
// audience records them, otherwise the master list alone) + suppression list ids. It fails (a pre-create error) when no audience exists
// or the newest one is not yet built — activating an email against a missing/incomplete audience
// would send to the wrong (or no) recipients, so this refuses rather than send blindly.
func (d *HubSpotDispatcher) resolveBuiltAudience(ctx context.Context, projectID, briefID, expectedID string, expectedVersion int64) (sendListIDs, suppressionIDs []string, builtInPortalID string, err error) {
	auds, lerr := d.audiences.ListAudiences(ctx, projectID, briefID)
	if lerr != nil {
		return nil, nil, "", fmt.Errorf("hubspot: could not load the brief's audience: %w", lerr)
	}
	// ListAudiences returns newest-first; take the newest HubSpot audience that is BUILT.
	for _, a := range auds {
		if a.Platform != model.ProviderHubSpot {
			continue
		}
		if a.Status != model.AudienceBuilt {
			// The newest hubspot audience isn't built yet (still building / failed) — refuse; a
			// retry after it builds will succeed. A stale older audience must NOT be substituted.
			return nil, nil, "", fmt.Errorf("hubspot: the brief's audience is %s, not built — build the audience before staging the email", a.Status)
		}
		if strings.TrimSpace(a.PlatformMasterListID) == "" {
			return nil, nil, "", fmt.Errorf("hubspot: the built audience has no master list id")
		}
		if expectedID != "" && (a.ID != expectedID || a.Version != expectedVersion) {
			// The approved configuration recorded a different audience: the brief's recipients
			// changed between approval and dispatch. Refused, never substituted.
			return nil, nil, "", fmt.Errorf("hubspot: the brief's audience changed after the email configuration was approved; resolve, validate and approve it again")
		}
		send, serr := a.SendListIDs()
		if serr != nil {
			return nil, nil, "", fmt.Errorf("hubspot: %w", serr)
		}
		ids, derr := decodeSuppressionIDs(a.SuppressionListIDs)
		if derr != nil {
			return nil, nil, "", derr
		}
		return send, ids, strings.TrimSpace(a.BuiltInPortalID), nil
	}
	return nil, nil, "", fmt.Errorf("hubspot: no audience found for this brief — build one before staging the email")
}

// decodeSuppressionIDs parses the audience's SuppressionListIDs JSON (a string array) into a
// trimmed, non-empty slice. A null/absent field yields no suppressions (not an error).
func decodeSuppressionIDs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, fmt.Errorf("hubspot: could not decode the audience suppression list ids: %w", err)
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if s := strings.TrimSpace(id); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// lenientEventName reads the brief's event name from its detail blobs WITHOUT requiring it (used
// only to label the cloned email; composeEmailName falls back when it is empty). It returns ""
// rather than erroring on a brief that has no eventName — email staging must still proceed.
func lenientEventName(brief *model.CampaignBrief) string {
	for _, blob := range []json.RawMessage{brief.EventDetails, brief.Copy} {
		if len(blob) == 0 {
			continue
		}
		var partial struct {
			EventName string `json:"eventName"`
			// The spelling the UI actually writes — see decodeBriefFields. Without it a
			// cloned email is labelled from the fallback (event slug / brief id) even though
			// the brief carries a perfectly good name, on EVERY brief the UI produced.
			Name string `json:"name"`
		}
		if err := json.Unmarshal(blob, &partial); err != nil {
			continue
		}
		if s := strings.TrimSpace(partial.EventName); s != "" {
			return s
		}
		if s := strings.TrimSpace(partial.Name); s != "" {
			return s
		}
	}
	return ""
}

// composeEmailName builds the cloned email's name from the event + brief id so it is
// deterministic (a retry composes the same name, aiding reconcile) and human-recognizable.
func composeEmailName(eventName, eventSlug, briefID string) string {
	base := strings.TrimSpace(eventName)
	if base == "" {
		base = strings.TrimSpace(eventSlug)
	}
	if base == "" {
		base = "LFX Campaign"
	}
	return fmt.Sprintf("%s — %s", base, briefID)
}

// emailPartial builds a name-only reconcilable campaign for an UNCONFIRMED clone (no id known).
// It MUST populate Result (not just CampaignName): the orchestrator persists a retained,
// id-less orphan only when PlatformCampaignID != "" OR len(Result) > 0, so an empty Result would
// drop the row and lose the deterministic name needed to reconcile the maybe-created draft. The
// status is `unconfirmed` (not `created`) so the object is never falsely labelled created when
// nothing was confirmed. Mirrors the linkedin group-ambiguous partial.
func emailPartial(ctx context.Context, name string) *model.Campaign {
	c := &model.Campaign{CampaignName: name, Status: campaignStatusUnconfirmed}
	// Carry the name in Result so the orchestrator's len(Result) > 0 persist condition keeps
	// the row and a reconciler can look the draft up by name.
	if raw, err := json.Marshal(struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}{Name: name, Status: campaignStatusUnconfirmed}); err != nil {
		slog.WarnContext(ctx, "failed to marshal hubspot unconfirmed-clone result blob (Result left empty)",
			"campaign_name", name, "error", err)
	} else {
		c.Result = raw
	}
	return c
}

// campaignFromHubSpot maps the cloned email to the persistence model. The email's HubSpot id is
// the campaign's PlatformCampaignID.
//
// portalID is the hub the TOKEN authenticated against when the clone was made, recorded in
// Result beside the email. PlatformCampaignID is a bare numeric that means nothing outside its
// portal, so without this the row cannot say what its own id refers to — see
// hubSpotCreationPortalID. It rides on a wrapper rather than inside the marshalled
// hubspot.Email because it is a property of the connection that made the call, not a field
// HubSpot returns. It may be empty: the lookup is best-effort at the call site.
func campaignFromHubSpot(ctx context.Context, e *hubspot.Email, cfg hubspotConfig, portalID string, abVariant *hubspot.Email, warnings []string, contentStaged bool) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: e.ID,
		CampaignName:       e.Name,
		Status:             campaignStatusCreated,
	}
	// The email channel has no numeric budget/schedule config; ConfigSnapshot still captures the
	// validated config for provenance/reconcile -- but only the PROVENANCE fields, which is what
	// this snapshot was ever for.
	//
	// Subject and BodyHTML are deliberately excluded. `ConfigSnapshot` is an unencrypted column
	// and is returned through the API, while generated body HTML is caller-supplied and its
	// `href`s can carry query tokens. The draft in HubSpot is the system of record for the copy;
	// duplicating it here would put arbitrary caller content in a column no one reading a
	// reconcile row expects to hold any.
	applyCampaignConfig(ctx, c, 0, false, "", "", hubspotConfigProvenance{
		SourceEmailID: cfg.SourceEmailID,
		UTMCampaign:   cfg.UTMCampaign,
		ABTestEnabled: cfg.ABTestEnabled,
	})
	// ABTestVariant is nil whenever ABTestEnabled was false OR variant creation failed
	// (createABTestVariant's best-effort contract) — omitempty on a nil pointer drops the key
	// entirely rather than persisting a `null` that would need its own "was this even attempted"
	// distinction from a caller that never asked for a variant.
	// HubspotURL restates e.AppURL under a real JSON key: hubspot.Email tags AppURL
	// `json:"-"` because it is built client-side rather than returned by HubSpot, so
	// embedding *hubspot.Email above does not emit it. This is the only place the
	// orchestrator can read it back from (see dispatchPlatform's hubspotURLFromResult).
	if raw, err := json.Marshal(struct {
		*hubspot.Email
		PortalID      string         `json:"portalId,omitempty"`
		HubspotURL    string         `json:"hubspotUrl,omitempty"`
		ABTestVariant *hubspot.Email `json:"abTestVariant,omitempty"`
		// Warnings are best-effort steps that did not apply (today: the hero image), so the
		// operator learns of them from the job result instead of from the finished draft.
		Warnings []string `json:"warnings,omitempty"`
		// ContentStaged is true only when this campaign's own subject and body were both
		// written to the draft (applyEmailContentWithHero). Absent means the draft may still
		// hold the template's copy.
		ContentStaged bool `json:"contentStaged,omitempty"`
	}{Email: e, PortalID: portalID, HubspotURL: e.AppURL, ABTestVariant: abVariant, Warnings: warnings, ContentStaged: contentStaged}); err != nil {
		slog.WarnContext(ctx, "failed to marshal hubspot email result blob (Result left empty)",
			"campaign_id", c.PlatformCampaignID, "error", err)
	} else {
		c.Result = raw
	}
	return c
}

// hubSpotCreationPortalID recovers the portal the campaign's email was created in from the
// persisted Result blob, mirroring googleAdsCreationCustomerID.
//
// An empty return means UNKNOWN, and unlike the Google Ads original the caller must NOT read
// that as permission to proceed: a HubSpot email id is meaningless outside its portal, so a
// row that cannot name one has nothing to check against.
func hubSpotCreationPortalID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		PortalID string `json:"portalId"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	return strings.TrimSpace(blob.PortalID)
}

// SearchEmails implements service.EmailSearcher for the HubSpot email channel. It resolves the
// same connection every other HubSpot path does — so the three stored-connection defects arrive
// tagged with domain.ErrConnectionNotUsable rather than as bare errors — and searches the
// portal's marketing emails by name or subject.
//
// That tag answers **400** here, not the 409 the campaign endpoints return for the same
// sentinel. The status is chosen by the CALLER, and this one is a connections endpoint:
// classifyDiscoveryError maps ErrConnectionNotUsable to BadRequestError, exactly as account
// discovery does. Both are the right answer for their surface — a campaign toggle's 409 says
// "this campaign cannot be acted on as things stand", while a connection read's 400 says "the
// connection you are asking about is misconfigured" — but only one of them is this function's,
// and naming the wrong one in a comment is how a caller ends up handling a status that never
// arrives.
//
// This is a TEMPLATE picker, not an account picker. A HubSpot connection is already scoped to
// the portal its private-app token authenticates against, so there is no account to choose; what
// the caller must choose is the email to clone, because hubspotConfig.SourceEmailID is required
// and has no default (see the Dispatch contract above).
//
// Draft emails are RETURNED rather than filtered, for the same reason the Meta account picker
// returns disabled accounts with the reason in the label: hiding the row the user is looking for
// answers "your portal has no such email" about an email sitting right there. The caller gets
// State and decides.
//
// ARCHIVED emails are a different case and are simply absent: HubSpot models archival as a
// separate `archived` flag rather than a lifecycle state, and the client does not request
// archived rows. Nothing here can surface them, and `State` could not express their absence
// even if it tried.
func (d *HubSpotDispatcher) SearchEmails(ctx context.Context, projectID string, platform model.Provider, query string) ([]model.MarketingEmail, error) {
	return d.searchEmailsWith(ctx, projectID, platform, func(client *hubspot.Client) ([]hubspot.Email, error) {
		return client.SearchEmails(ctx, query)
	})
}

// SearchEmailsAnyPhrase implements service.EmailPhraseSearcher: the emails whose name or
// subject contains ANY of phrases as whole words, in one walk (see
// hubspot.Client.SearchEmailsAnyPhrase). It is the template picker's brand-and-event scope, and
// it shares SearchEmails' connection resolution, permission tagging and result mapping
// exactly, so the two answer identically for the same failure.
func (d *HubSpotDispatcher) SearchEmailsAnyPhrase(ctx context.Context, projectID string, platform model.Provider, phrases []string) ([]model.MarketingEmail, error) {
	return d.searchEmailsWith(ctx, projectID, platform, func(client *hubspot.Client) ([]hubspot.Email, error) {
		return client.SearchEmailsAnyPhrase(ctx, phrases)
	})
}

// searchEmailsWith is the body SearchEmails and SearchEmailsAnyPhrase share: resolve the
// connection, run the caller's walk, tag a permission rejection, and map the rows.
func (d *HubSpotDispatcher) searchEmailsWith(ctx context.Context, projectID string, platform model.Provider, walk func(*hubspot.Client) ([]hubspot.Email, error)) ([]model.MarketingEmail, error) {
	// WithCreds for the same reason as SearchCampaigns: the permission arm below fires after a
	// clean resolution, so the origin cannot be re-derived once the status is visible.
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	emails, err := walk(client)
	if err != nil {
		// A 401/403 is tagged HERE, where the status is still visible -- the same treatment
		// SearchCampaigns gives it, and for the same reason. Wrapped bare, it reached
		// classifyDiscoveryError's default arm as a retryable 503, but an invalid token or a
		// missing marketing-email read scope does not recover by retrying. This path had no
		// tagging at all: the email picker is newer than the campaign picker and the arm was
		// never added, so the two answered differently for identical failures.
		if hubspot.IsPermissionRejection(err) {
			return nil, res.systemScoped(
				fmt.Errorf("%w: search hubspot marketing emails: %w", domain.ErrConnectionNotUsable, err))
		}
		return nil, fmt.Errorf("search hubspot marketing emails: %w", err)
	}

	// make(..., 0, n), never a nil slice: service.EmailSearcher requires a non-nil result on
	// success so "this portal has no matching email" stays distinguishable from "the searcher
	// fell through a branch". Orchestrator.SearchEmails rejects (nil, nil) as a contract
	// violation precisely so an empty picker cannot be reported as fact by accident.
	out := make([]model.MarketingEmail, 0, len(emails))
	for _, e := range emails {
		out = append(out, model.MarketingEmail{
			ID:        e.ID,
			Name:      e.Name,
			Subject:   e.Subject,
			State:     e.State,
			UpdatedAt: e.UpdatedAt,
		})
	}
	return out, nil
}

// PreflightCreate implements service.CreatePreflighter for the HubSpot email channel: it refuses,
// before the create job exists, an A/B test that HubSpot will not build.
//
// HubSpot does not allow an A/B test on an email set to send "based on recipients' time zones"
// (type LOCALTIME_EMAIL): ab-test/create-variation answers 400. The send mode is a property of the
// email and CloneEmail copies it, so the choice is made by whichever TEMPLATE the caller picked as
// hubspotConfig.sourceEmailId -- which is why it can be checked before anything is cloned.
//
// Without this the failure was invisible: createABTestVariantWithHero is best-effort by design
// (a campaign proceeds as a single email when the variant cannot be made), so a user who ticked
// "A/B test" got one email and no explanation. And it cannot be reported from Dispatch, which
// runs after the 202 and surfaces every error as one opaque job error.
//
// Only an A/B request pays for the lookup; every other create returns
// domain.ErrPreflightNotApplicable before any HubSpot call, which tells the orchestrator that
// nothing was asked of HubSpot so it records no upstream call for it. Every other outcome besides
// the one known-bad type returns nil (HubSpot was asked and gave nothing to refuse, including a
// response with no type) or a non-sentinel error, which the orchestrator logs and ignores
// (fail-open): a source email whose type cannot be read is not a reason to refuse the create.
//
// The type comes from HubSpot's derived `type` field. It is logged on every A/B request, because
// whether a type-less response is possible has not been observed against a live portal and the
// log is how that gets confirmed.
func (d *HubSpotDispatcher) PreflightCreate(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) error {
	var cfg hubspotConfig
	if err := unmarshalPlatformConfig(config, "hubspotConfig", &cfg); err != nil {
		// Dispatch parses the same config and reports a malformed one as the job's failure; saying
		// it again here would turn one defect into two. Not applicable rather than nil: no check
		// was made, so it must not be counted as one that passed.
		return domain.ErrPreflightNotApplicable
	}
	sourceID := strings.TrimSpace(cfg.SourceEmailID)
	if !cfg.ABTestEnabled || sourceID == "" {
		return domain.ErrPreflightNotApplicable
	}
	client, err := d.resolveHubSpotClient(ctx, projectID, platform)
	if err != nil {
		return fmt.Errorf("resolve hubspot client for the A/B pre-check: %w", err)
	}
	emailType, err := client.GetEmailType(ctx, sourceID)
	if err != nil {
		return fmt.Errorf("read the source email type for the A/B pre-check: %w", err)
	}
	if emailType == hubspot.EmailTypeLocalTime {
		slog.InfoContext(ctx, "refusing an A/B test: the source email sends based on recipients' time zones",
			"project_id", projectID, "source_email_id", sourceID, "source_email_type", emailType)
		return domain.ErrABTestUnsupportedSendType
	}
	if emailType == "" {
		slog.WarnContext(ctx, "hubspot did not report a type for the source email; the A/B pre-check could not run",
			"project_id", projectID, "source_email_id", sourceID)
		return nil
	}
	slog.InfoContext(ctx, "A/B pre-check passed",
		"project_id", projectID, "source_email_id", sourceID, "source_email_type", emailType)
	return nil
}

// SearchCampaigns implements service.CampaignSearcher for HubSpot.
//
// The result is PORTAL-WIDE despite the projectID argument: that argument selects which
// connection's credential to use, not which campaigns are visible. HubSpot's campaign namespace
// is the whole portal, so two projects sharing a portal see the same campaigns.
func (d *HubSpotDispatcher) SearchCampaigns(ctx context.Context, projectID string, platform model.Provider, query string) (model.HubSpotCampaignPage, error) {
	// WithCreds, not the narrow wrapper: the late 401/403 below must be attributable to the row
	// the token actually came from. resolve() tags defects it finds ITSELF, but a permission
	// failure only surfaces on the first real call -- after resolution has returned cleanly --
	// so without the resolved here it is reported as the project's, and one expired LF token
	// becomes a configuration fault filed against every foundation using the fallback.
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, projectID, platform)
	if err != nil {
		return model.HubSpotCampaignPage{}, err
	}

	page, err := client.SearchCampaigns(ctx, query)
	if err != nil {
		// A 401/403 is tagged at THIS boundary, where the status is still visible. Wrapped bare,
		// it reached classifyDiscoveryError's default arm as a retryable 503 -- but an invalid
		// token or a missing campaign-read scope does not recover by retrying, and the remedy is
		// to reconnect HubSpot. ErrConnectionNotUsable is what maps it to a 400 the operator can
		// act on, the same tag the credential-resolution defects above carry.
		if hubspot.IsPermissionRejection(err) {
			// systemScoped is a no-op on a project-owned credential, so this is the same
			// ErrConnectionNotUsable as before for the ordinary case and additionally carries
			// ErrSystemConnectionOrigin when the LF row served it.
			return model.HubSpotCampaignPage{}, res.systemScoped(
				fmt.Errorf("%w: search hubspot campaigns: %w", domain.ErrConnectionNotUsable, err))
		}
		return model.HubSpotCampaignPage{}, fmt.Errorf("search hubspot campaigns: %w", err)
	}

	// make(..., 0, n), never nil: service.CampaignSearcher requires a non-nil result on success
	// so "the portal has no campaign by that name" stays distinguishable from a searcher that
	// fell through a branch. The caller offers a CREATE on the empty answer, so an accidental
	// nil would prompt a duplicate in a namespace shared by everyone on that HubSpot portal.
	out := make([]model.HubSpotCampaign, 0, len(page.Campaigns))
	for _, c := range page.Campaigns {
		out = append(out, model.HubSpotCampaign{
			ID:        c.ID,
			Name:      c.Name,
			UTM:       c.UTM,
			StartDate: c.StartDate,
		})
	}
	// Capped is carried straight through from the client: it is the difference between "no such
	// campaign" and "not in the returned matches", and only the client can know it.
	return model.HubSpotCampaignPage{Campaigns: out, Capped: page.Capped}, nil
}

// CreateCampaign implements service.CampaignSearcher for HubSpot.
//
// A WRITE into a PORTAL-WIDE namespace: the created campaign is visible to every campaign
// manager working in the portal this project's connection authenticates against — which is not
// necessarily the LF's own, since connections are stored per project with their own token and
// portal_id. It performs no existence check — see the client method and the design description
// for why that belongs with the operator.
func (d *HubSpotDispatcher) CreateCampaign(ctx context.Context, projectID string, platform model.Provider, name string) (*model.HubSpotCampaign, error) {
	// WithCreds for the same reason as SearchCampaigns: the permission arm below fires after a
	// clean resolution, so the origin has to be carried in rather than re-derived.
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}

	created, err := client.CreateCampaign(ctx, name)
	if err != nil {
		return nil, tagHubSpotWriteError(res, "create hubspot campaign", err)
	}
	// The client refuses an id-less response rather than returning one, so a nil here would be a
	// contract violation rather than an ordinary absence. Guarded anyway: returning (nil, nil)
	// would hand the service layer a campaign reference to dereference.
	if created == nil {
		return nil, fmt.Errorf("create hubspot campaign: the client returned no campaign and no error")
	}
	return &model.HubSpotCampaign{
		ID:        created.ID,
		Name:      created.Name,
		UTM:       created.UTM,
		StartDate: created.StartDate,
	}, nil
}

// tagHubSpotWriteError translates the error of a MUTATING HubSpot client call into the domain
// sentinels the service layer classifies on. what names the operation in the wrapped message
// ("create hubspot campaign"); nothing else varies, which is the point: every mutating call that
// reports through the connection service shares one taxonomy, so it cannot drift between them.
//
// What the UNCONFIRMED arm then means is the SERVICE's decision, not this function's: a campaign
// create is not retryable (a duplicate lands in a portal-wide namespace), an image upload is
// (it is idempotent by content).
//
// Translated to DOMAIN sentinels here, in the layer that talks to the platform. The
// service must be able to tell a definite rejection (nothing was created, report it as
// such) from an unconfirmed outcome (verify before retrying) and a permission failure
// (retrying any name is futile) — and it must do so without importing a platform client
// to inspect its unexported error types, which would invert service → dispatch →
// platform. Anything not positively identified as a rejection stays untagged and is
// treated as unconfirmed upstream, which is the safe direction for a write that is not
// idempotent.
func tagHubSpotWriteError(res *resolved, what string, err error) error {
	switch {
	case hubspot.IsPermissionRejection(err):
		// ErrSystemConnectionOrigin is joined DIRECTLY rather than via res.systemScoped:
		// systemScoped is gated on ErrConnectionNotUsable and deliberately upgrades only
		// connection-usability defects, whereas this is the platform-rejection taxonomy the
		// create path classifies on. Passing this error through it is a silent no-op --
		// verified, not assumed -- so the origin would be lost and the service's remedy
		// message would tell a fallback project to fix a connection it does not own.
		// The origin sentinel is additive: every existing errors.Is on the two platform
		// tags keeps its answer.
		joined := errors.Join(domain.ErrPlatformPermission, domain.ErrPlatformRejected, err)
		if res.isFromSystem() {
			joined = errors.Join(domain.ErrSystemConnectionOrigin, joined)
		}
		return fmt.Errorf("%s: %w", what, joined)
	case hubspot.IsDefiniteRejection(err):
		return fmt.Errorf("%s: %w", what, errors.Join(domain.ErrPlatformRejected, err))
	case hubspot.IsNeverSent(err):
		// PROVES nothing was created — a dial failure, or a context already cancelled when
		// the call began. Left untagged it fell through to the catch-all and the service
		// reported it as unconfirmed, telling the operator a campaign may exist when the
		// request never left this process.
		// ErrPlatformNeverSent ALONE. Joining ErrPlatformRejected too made
		// errors.Is(err, ErrPlatformRejected) true for a request that provably never
		// reached HubSpot — two mutually exclusive events reported as one, which showed up
		// immediately as `definite_rejection=true` in the create's own telemetry for a DNS
		// failure. The service handles this sentinel first, and anything reading the
		// rejection tag alone stays correct.
		return fmt.Errorf("%s: %w", what, errors.Join(domain.ErrPlatformNeverSent, err))
	}
	return fmt.Errorf("%s: %w", what, err)
}

// UploadImage implements service.ImageUploader for HubSpot: it re-hosts an image the caller
// uploaded in the portal's file manager and returns the hosted URL.
//
// A write, but an IDEMPOTENT one: the file name is derived from the bytes and the upload
// overwrites, so repeating it yields the same file and URL. That is why the service reports an
// unconfirmed outcome here as retryable, unlike CreateCampaign's, which is not.
func (d *HubSpotDispatcher) UploadImage(ctx context.Context, projectID string, platform model.Provider, upload model.ImageUpload) (*model.HostedImage, error) {
	// WithCreds for the same reason as CreateCampaign: a missing files scope arrives as a 403 on
	// the first real call, after a clean resolution, and must be attributable to the row the token
	// actually came from.
	client, res, err := d.resolveHubSpotClientWithCreds(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}

	hosted, err := client.UploadUserImageBytes(ctx, upload.Bytes, upload.ContentType)
	if err != nil {
		// A refused IMAGE is a defect in the request and nothing reached HubSpot, so it is tagged
		// as that rather than run through the platform-outcome taxonomy below, which would call
		// it an unconfirmed upload and tell the operator to retry something that cannot succeed.
		if errors.Is(err, hubspot.ErrInvalidImage) {
			return nil, fmt.Errorf("upload hubspot image: %w", errors.Join(domain.ErrInvalidImage, err))
		}
		return nil, tagHubSpotWriteError(res, "upload hubspot image", err)
	}
	if hosted == nil {
		return nil, fmt.Errorf("upload hubspot image: the client returned no image and no error")
	}
	return &model.HostedImage{
		URL:         hosted.URL,
		ContentType: hosted.ContentType,
		ByteSize:    hosted.ByteSize,
		Width:       hosted.Width,
		Height:      hosted.Height,
	}, nil
}

// assertAudiencePortal refuses a dispatch whose send list was built in a different HubSpot portal
// than the one this dispatch will actually mutate through.
//
// It takes the CLIENT Dispatch already resolved rather than resolving its own. Resolving a second
// one would compare a portal that is not necessarily the portal CloneEmail and SetSendList run
// against: a connection changing between the two resolutions would let the guard validate portal
// A while the mutations use portal B, recreating the exact cross-portal send this exists to stop.
// One client, one identity, one comparison.
//
// Two refusals, deliberately distinct, mirroring the campaign-side split between
// ErrCampaignAccountMismatch and ErrCampaignProvenanceUnknown:
//
//   - An audience recording NO portal cannot be proven to belong here. Every audience built
//     before built_in_portal_id existed is in this state, and the column is deliberately not
//     backfilled — inventing a value would assert provenance nobody verified. The remedy is a
//     rebuild, not a reconnect: there is no portal to reconnect to.
//   - A recorded portal that DIFFERS is the live mismatch, and its message names both so an
//     operator can see which way the connection moved.
//
// FAILS CLOSED when the current portal cannot be read. An earlier version permitted the dispatch
// on a token-info failure, reasoning that a metadata outage should not block a ready send. That
// was wrong in the one case that matters: a token for the WRONG portal plus a transient lookup
// failure would clone the email there and hand it list ids from the audience's portal — the
// unsafe partial send this guard exists to prevent, reached by the guard's own fallback. An
// unreadable identity is not a match; it is an unknown, and this refuses before any mutation so
// the caller can retry once token-info answers.
// It RETURNS the portal it verified. That value is exactly what the campaign's provenance stamp
// needs, and returning it removes a second call to the same endpoint twenty lines below: every
// dispatch was paying for two retrying network round trips to learn the same fact. Worse than the
// cost, the two could disagree in one direction that matters -- the guard succeeding and the stamp
// failing left a campaign created with NO provenance even though the portal had just been proven,
// and ReadMetrics refuses an unprovenanced campaign, so the send was unmeasurable for a fact the
// process already held.
//
// An empty return accompanies a non-nil error only; on success it is always the confirmed portal.
// res carries the credential's origin so a late 401/403 -- a token the resolution accepted and the
// platform then rejected -- is attributed to the row it came from rather than to the caller. Same
// class as the create/read paths: systemScoped covers construction only, and by the time the status
// is visible the resolved is the only thing that still knows whose token it was.
func assertAudiencePortal(ctx context.Context, client *hubspot.Client, res *resolved, audiencePortal string) (string, error) {
	if strings.TrimSpace(audiencePortal) == "" {
		return "", fmt.Errorf("hubspot: the brief's audience does not record which portal its lists were built in, "+
			"so they cannot be resolved against the portal this send authenticates against — rebuild the audience: %w",
			errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	portalCtx, cancel := context.WithTimeout(ctx, portalLookupTimeout)
	defer cancel()
	current, perr := client.AuthenticatedPortalID(portalCtx)
	if perr != nil {
		// A permission rejection is not the transient condition the retry message describes, and
		// on the shared LF token it is an operator's to fix, not this project's. systemScoped is
		// gated on ErrConnectionNotUsable, so the tag goes on first for it to have something to
		// upgrade; on a project-owned credential it is a no-op and the message stays the caller's.
		if hubspot.IsPermissionRejection(perr) {
			return "", res.systemScoped(fmt.Errorf("%w: hubspot: the credential was refused while confirming "+
				"which portal this send authenticates against, so the audience's send list cannot be proven "+
				"to exist there: %w", domain.ErrConnectionNotUsable, perr))
		}
		return "", fmt.Errorf("hubspot: could not confirm which portal this send authenticates against, so the "+
			"audience's send list cannot be proven to exist there — retry once portal identity is readable: %w", perr)
	}
	if strings.TrimSpace(current) != strings.TrimSpace(audiencePortal) {
		return "", fmt.Errorf("hubspot: the brief's audience was built in portal %s but this send authenticates "+
			"against portal %s, so its send list does not exist there — rebuild the audience against the "+
			"current connection: %w", audiencePortal, current, domain.ErrCampaignAccountMismatch)
	}
	return strings.TrimSpace(current), nil
}

// standingCoversSendList refuses a send that excludes a standing standard suppression list --
// through its recorded suppressions, or through a composed master's own NOT_IN_LIST filter --
// while that list now covers one of the send lists or one of a master's inclusion sources
// (audience.StandingSendCheck). Read-only: one name search, then GetLists (the one-list send's
// master, the standing list, and -- only when the search missed -- the exclusions, bounded). A
// failed read refuses too -- the send cannot be shown to be safe -- and nothing is created, so a
// retry is clean.
func standingCoversSendList(ctx context.Context, client *hubspot.Client, projectID string, sendIDs, suppressionIDs []string) error {
	standing, err := exactList(ctx, client, audience.StandardSuppressionName(projectID))
	if err != nil {
		return fmt.Errorf("hubspot: could not check the standing suppression list before the send: %w", err)
	}
	hit := ""
	if standing != nil {
		hit = standing.ListID
	}
	res, cerr := audience.StandingSendCheck(hit, sendIDs, suppressionIDs, func(id string) (audience.ListInfo, error) {
		l, gerr := client.GetList(ctx, id)
		if gerr != nil {
			return audience.ListInfo{}, gerr
		}
		return audience.ListInfo{Name: l.Name, Filter: l.FilterBranch, ProcessingType: l.ProcessingType}, nil
	})
	if res.Fallback {
		slog.WarnContext(ctx, "standing suppression check read only the name-search hit: too many exclusions to read",
			"project_id", projectID, "limit", audience.MaxStandingCandidateReads)
	}
	if res.SourcesSkipped {
		slog.WarnContext(ctx, "standing suppression check read the sources of only the first send lists; the rest were checked by id",
			"project_id", projectID, "limit", audience.MaxSendListFilterReads)
	}
	switch {
	case cerr != nil:
		return fmt.Errorf("hubspot: could not read a list before the send: %w", cerr)
	case res.CoveredID != "" && res.CoveredID == res.SendID:
		return domain.PreflightRefusalf("hubspot: the audience sends to list %s, which the standing standard suppression list %s it excludes now covers — the send would exclude that entire list; remove it from the standing list in HubSpot or rebuild the audience",
			domain.CallerValue(res.SendID), domain.CallerValue(res.StandingID))
	case res.CoveredID != "":
		return domain.PreflightRefusalf("hubspot: the audience's send list %s includes list %s, which the standing standard suppression list %s it excludes now covers — the send would exclude that whole inclusion; remove it from the standing list in HubSpot or rebuild the audience",
			domain.CallerValue(res.SendID), domain.CallerValue(res.CoveredID), domain.CallerValue(res.StandingID))
	}
	return nil
}
