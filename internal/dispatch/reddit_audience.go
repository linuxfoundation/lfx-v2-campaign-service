// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var (
	_ service.RedditAudienceReader = (*RedditDispatcher)(nil)
	_ service.RedditKeywordReader  = (*RedditDispatcher)(nil)
)

// redditReportsEnabled gates the Reddit broken-down reads (audience and keyword performance) on
// REDDIT_METRICS_ENABLED, the flag the Reddit campaign metrics read already uses, because they run
// on the same reporting operation (POST /ad_accounts/{id}/reports) — matched to Reddit's published
// OpenAPI document but never exercised against a live ad account — and add breakdowns to it, which
// is more of that contract, not less. Only the exact value "true" enables them, read per call;
// disabled, a read answers the same 400 as a platform without it, before any credential is
// resolved or request made.
func redditReportsEnabled(read string) error {
	if os.Getenv(constants.EnvRedditMetricsEnabled) != "true" {
		return fmt.Errorf("reddit %s are disabled (%s is not \"true\") until the reporting contract is exercised against a live ad account: %w",
			read, constants.EnvRedditMetricsEnabled, domain.ErrKeywordInsightsUnsupported)
	}
	return nil
}

// AudienceEnabled implements service.RedditAudienceReader: the gate the orchestrator checks BEFORE
// the scope lookup. ReadRedditAudienceInsights re-checks it for a caller that skips the orchestrator.
func (d *RedditDispatcher) AudienceEnabled() error { return redditReportsEnabled("audience insights") }

// AudienceDimensionsEnabled implements service.RedditAudienceReader: the second gate, on the
// dimensions the read names. Gender, country and community — the default set — pass whatever the
// flags; placement, region, dma and interest (#863) only while
// REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED is exactly "true", and date (#878) only while
// REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED is exactly "true", and ad_group and ad (#890) only while
// REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED is exactly "true", each read per call and independent of
// the others. Refused, a read answers AudienceEnabled's 400 ("not supported"), before any
// credential is resolved or request made. The orchestrator asks it BEFORE the scope lookup, and
// ReadRedditAudienceInsights re-checks it.
func (d *RedditDispatcher) AudienceDimensionsEnabled(dimensions []string) error {
	extraOn := os.Getenv(constants.EnvRedditAudienceExtraDimensionsEnabled) == "true"
	dateOn := os.Getenv(constants.EnvRedditAudienceDateDimensionEnabled) == "true"
	adOn := os.Getenv(constants.EnvRedditAudienceAdDimensionsEnabled) == "true"
	for _, dim := range dimensions {
		if !extraOn && model.IsRedditAudienceExtraDimension(dim) {
			return fmt.Errorf("reddit audience placement, region, dma and interest dimensions are disabled (%s is not \"true\"): %w",
				constants.EnvRedditAudienceExtraDimensionsEnabled, domain.ErrKeywordInsightsUnsupported)
		}
		if !dateOn && dim == model.RedditAudienceDimensionDate {
			return fmt.Errorf("reddit audience date dimension is disabled (%s is not \"true\"): %w",
				constants.EnvRedditAudienceDateDimensionEnabled, domain.ErrKeywordInsightsUnsupported)
		}
		if !adOn && model.IsRedditAudienceAdDimension(dim) {
			return fmt.Errorf("reddit audience ad_group and ad dimensions are disabled (%s is not \"true\"): %w",
				constants.EnvRedditAudienceAdDimensionsEnabled, domain.ErrKeywordInsightsUnsupported)
		}
	}
	return nil
}

// KeywordsEnabled implements service.RedditKeywordReader, AudienceEnabled's twin.
func (d *RedditDispatcher) KeywordsEnabled() error { return redditReportsEnabled("keyword insights") }

// redditReportSentinels are the domain sentinels one broken-down read reports its scope refusals
// under: the audience read's (ErrAudienceScope*) or the keyword read's (ErrKeywordReportScope*),
// each with its own fixed, client-safe 409 text.
type redditReportSentinels struct {
	tooLarge, invalid error
}

var (
	redditAudienceSentinels = redditReportSentinels{tooLarge: domain.ErrAudienceScopeTooLarge, invalid: domain.ErrAudienceScopeInvalid}
	redditKeywordSentinels  = redditReportSentinels{tooLarge: domain.ErrKeywordReportScopeTooLarge, invalid: domain.ErrKeywordReportScopeInvalid}
)

// redditReportClient is the shared prelude of the Reddit broken-down reads, mirroring
// TwitterDispatcher.ReadTwitterAudienceInsights step for step with ONE deliberate difference — the
// credential:
//
//  0. The read's gate (enabled: AudienceEnabled / KeywordsEnabled, both REDDIT_METRICS_ENABLED;
//     the audience read adds AudienceDimensionsEnabled) comes first, INSIDE the prelude, so a read built on it cannot ship ungated. A caller that
//     skips the orchestrator's earlier check is still refused before anything else is looked at.
//  1. The window is checked BEFORE credentials are resolved, so the refusal is the same 400 whatever the connection's state. The window set is the
//     campaign metrics read's (reddit.ValidateMetricsWindow).
//  2. Credentials follow the account monitor's rule (resolveMonitorClient, credsSource.
//     monitorResolver), keyed on the one account the scope's entries record they were created
//     under (redditScopeRecordedAccounts): the project's own connection when it is configured for
//     that account, otherwise the LF system row when THAT is, so a project whose campaigns ran on the
//     LF system account can read them, as its monitor already can. The system credential reads
//     only the account the system row is configured for; any other is domain.ErrNotFound (404)
//     before a client is built. What makes lending it safe is the same as for the monitor: the
//     scope is this service's own rows for the project (Orchestrator.projectCampaignScope, an
//     empty one answered without calling here), step 4 refuses any entry recorded under another
//     account or none, and every report is filtered to those campaign ids. A scope that records
//     two or more accounts is refused with step 4's 409 BEFORE any credential is looked up, so the
//     answer is the same whatever the entries' order or the connection's state. A scope with no
//     recorded account at all resolves the project's own connection only (resolveOwned). A project with no usable connection
//     is domain.ErrNotFound (404). A connection with no account id selected is
//     ErrConnectionNotUsable + ErrAccountNotSelected (400), refused by
//     resolveRedditClientWithCreds.
//  3. The connection's bound account must be addressable (reddit.ValidateAccountID) before Reddit
//     is contacted; the client reads ONLY that account.
//  4. Every scope entry's recorded creation account (redditCreationAccountID) must be the one
//     the connection resolves to — and must be RECORDED. Reddit campaign ids are unique only
//     within an account, so a stored id read under another account is another campaign's data or
//     none; a row with no recorded account (written before the accountId field existed) cannot
//     prove it is not exactly that after the connection was re-pointed. ANY mismatch or unknown
//     refuses the whole read (409) BEFORE Reddit is contacted, rather than dropping the entry.
//
// The CACHED client is returned, as for the metrics read, so a read reuses the connection's OAuth
// access token rather than minting one per call. Each read then runs its call through its own
// redditReportGuard (d.audience / d.keywords): an identical concurrent read is joined and a
// successful one reused for a minute; and every report attempt spends from the ad account's
// process-wide reporting budget (reddit/report_budget.go) — a read that cannot get its slots
// before its deadline fails whole.
//
// It returns the client, the scope's campaign ids and the TRIMMED bound account id — the one the
// scope was checked against, and the one each read keys its guard on.
func (d *RedditDispatcher) redditReportClient(ctx context.Context, op, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope, enabled func() error, s redditReportSentinels) (*reddit.Client, []string, string, error) {
	if err := enabled(); err != nil {
		return nil, nil, "", err
	}
	if werr := reddit.ValidateMetricsWindow(window); werr != nil {
		return nil, nil, "", fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetricsWindowUnsupported, werr))
	}
	resolver := d.creds.resolveOwned
	switch recorded := redditScopeRecordedAccounts(scope); len(recorded) {
	case 0:
	case 1:
		resolver = d.creds.monitorResolver(recorded[0])
	default:
		// Two or more recorded accounts: whichever one a connection resolves to, an entry on
		// another is foreign, so step 4 refuses the scope anyway. It is refused here, before any
		// credential is looked up, so the answer does not depend on which entry comes first or
		// on the connection's state. Against "" every recorded entry counts as foreign, which
		// gives the same sentinels step 4 would: ErrCampaignAccountMismatch, or the mixed set
		// when an entry is also unrecorded.
		_, serr := redditScopeForAccount(scope, "", op, s.invalid)
		return nil, nil, "", serr
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, resolver)
	if err != nil {
		return nil, nil, "", err
	}
	accountID := strings.TrimSpace(res.accountID)
	if verr := reddit.ValidateAccountID(accountID); verr != nil {
		return nil, nil, "", fmt.Errorf("%w: %w", domain.ErrConnectionNotUsable, verr)
	}
	campaignIDs, err := redditScopeForAccount(scope, accountID, op, s.invalid)
	if err != nil {
		return nil, nil, "", err
	}
	return client, campaignIDs, accountID, nil
}

// redditScopeRecordedAccounts is the distinct Reddit ad accounts the scope's entries record they
// were created under (redditCreationAccountID), in first-seen order; entries that record none are
// skipped. It keys the report reads' credential: none resolves the project's own connection only
// (resolveOwned), exactly one keys the monitor rule (credsSource.monitorResolver), and two or more
// are refused with redditScopeForAccount's 409 before any credential is looked up, whatever their
// order. Nothing is sent upstream for a refused scope.
func redditScopeRecordedAccounts(scope []model.ProjectCampaignScope) []string {
	var accounts []string
	for _, s := range scope {
		created := redditCreationAccountID(&model.Campaign{Result: s.Result})
		if created != "" && !slices.Contains(accounts, created) {
			accounts = append(accounts, created)
		}
	}
	return accounts
}

// classifyRedditReportError re-tags a broken-down read's client refusals with the read's domain
// sentinels; every upstream failure is returned unclassified (→ 503).
func classifyRedditReportError(op string, err error, s redditReportSentinels) error {
	switch {
	case errors.Is(err, reddit.ErrReportScopeTooLarge):
		return fmt.Errorf("%w: %w", s.tooLarge, err)
	case errors.Is(err, reddit.ErrReportScopeInvalid):
		return fmt.Errorf("%w: %w", s.invalid, err)
	case errors.Is(err, reddit.ErrUnsupportedWindow):
		return fmt.Errorf("%s: %w: %w", op, domain.ErrMetricsWindowUnsupported, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// ReadRedditAudienceInsights implements service.RedditAudienceReader: the requested report
// breakdowns (dimensions, in request order; none means gender, country, community — GENDER,
// COUNTRY and COMMUNITY) over window, confined to the campaigns in scope (redditReportClient).
// Both gates — AudienceEnabled and AudienceDimensionsEnabled — are re-checked first, inside the
// prelude. The guard keys on the ordered dimension list too, so a read for one dimension set is
// never served another's cached or in-flight result.
func (d *RedditDispatcher) ReadRedditAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope, dimensions []string) (*model.RedditAudienceInsights, error) {
	const op = "read reddit audience insights"
	if len(dimensions) == 0 {
		dimensions = model.RedditAudienceDefaultDimensions()
	}
	enabled := func() error {
		if err := d.AudienceEnabled(); err != nil {
			return err
		}
		return d.AudienceDimensionsEnabled(dimensions)
	}
	client, campaignIDs, accountID, err := d.redditReportClient(ctx, op, projectID, platform, window, scope, enabled, redditAudienceSentinels)
	if err != nil {
		return nil, err
	}
	ai, err := d.audience.read(ctx, accountID, window, campaignIDs, strings.Join(dimensions, ","), func(callCtx context.Context) (*reddit.AudienceInsights, error) {
		return client.GetAudienceInsights(callCtx, window, campaignIDs, dimensions...)
	})
	if err != nil {
		return nil, classifyRedditReportError(op, err, redditAudienceSentinels)
	}
	buckets := make([]model.RedditAudienceBucket, 0, len(ai.Buckets))
	for _, b := range ai.Buckets {
		buckets = append(buckets, model.RedditAudienceBucket{
			Dimension:   b.Dimension,
			Value:       b.Value,
			Impressions: b.Impressions,
			Clicks:      b.Clicks,
			CostMicros:  b.CostMicros,
			Ctr:         b.Ctr,
		})
	}
	// The REQUEST window, not the client's echo: the API contract is the platform-agnostic
	// vocabulary.
	return &model.RedditAudienceInsights{Window: window, Buckets: buckets}, nil
}

// ReadRedditKeywordPerformance implements service.RedditKeywordReader: Reddit's KEYWORD report
// breakdown over window, one row per (campaign, keyword), confined to the campaigns in scope
// (redditReportClient) and capped at reddit.MaxKeywordRows by impressions.
func (d *RedditDispatcher) ReadRedditKeywordPerformance(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope) (*model.RedditKeywordPerformance, error) {
	const op = "read reddit keyword performance"
	client, campaignIDs, accountID, err := d.redditReportClient(ctx, op, projectID, platform, window, scope, d.KeywordsEnabled, redditKeywordSentinels)
	if err != nil {
		return nil, err
	}
	kp, err := d.keywords.read(ctx, accountID, window, campaignIDs, "", func(callCtx context.Context) (*reddit.KeywordPerformance, error) {
		return client.GetKeywordPerformance(callCtx, window, campaignIDs)
	})
	if err != nil {
		return nil, classifyRedditReportError(op, err, redditKeywordSentinels)
	}
	rows := make([]model.RedditKeywordRow, 0, len(kp.Rows))
	for _, r := range kp.Rows {
		rows = append(rows, model.RedditKeywordRow{
			CampaignID:  r.CampaignID,
			Text:        r.Text,
			Impressions: r.Impressions,
			Clicks:      r.Clicks,
			CostMicros:  r.CostMicros,
			Ctr:         r.Ctr,
		})
	}
	return &model.RedditKeywordPerformance{Window: window, Rows: rows, Truncated: kp.Truncated}, nil
}

// redditScopeForAccount is twitterScopeForAccount for Reddit, but STRICTER about provenance: the
// campaign ids in scope, provided every entry's recorded creation account (redditCreationAccountID)
// is present AND is the account the connection resolves to. The X and Meta reads let an unrecorded
// account through; these reads do not, because nothing else bounds them — Reddit ids are only
// unique within an account, and a legacy row read on a re-pointed connection would publish another
// campaign's numbers as this project's. An unrecorded account is ErrCampaignAccountMismatch joined
// with ErrCampaignProvenanceUnknown (409, remedy: re-dispatch); a different one is
// ErrCampaignAccountMismatch (409); a scope with BOTH is all three of ErrCampaignProvenanceMixed,
// ErrCampaignProvenanceUnknown and ErrCampaignAccountMismatch joined (409, naming both remedies),
// never just one of the two faults. A stored id that is not a usable Reddit campaign id is refused
// as invalid (the read's own 409 sentinel). All refused before any request, never dropped.
func redditScopeForAccount(scope []model.ProjectCampaignScope, accountID, op string, invalid error) ([]string, error) {
	current := strings.TrimSpace(accountID)
	ids := make([]string, 0, len(scope))
	unknown, foreign := 0, 0
	for _, s := range scope {
		if verr := reddit.ValidateCampaignID(s.PlatformCampaignID); verr != nil {
			return nil, fmt.Errorf("%s: a campaign in scope has a malformed reddit campaign id (%d bytes): %w",
				op, len(s.PlatformCampaignID), invalid)
		}
		switch created := redditCreationAccountID(&model.Campaign{Result: s.Result}); {
		case created == "":
			unknown++
		case created != current:
			foreign++
		default:
			ids = append(ids, s.PlatformCampaignID)
		}
	}
	if foreign > 0 && unknown > 0 {
		// Both faults at once: reporting either alone would hide the other's remedy, so the
		// error carries both sentinels and ErrCampaignProvenanceMixed, which the service checks
		// first to name both remedies.
		return nil, fmt.Errorf("%s: of this project's %d campaigns, %d were created under a different reddit ad account than the one its connection now resolves to and %d do not record which reddit ad account they were created under: %w",
			op, len(scope), foreign, unknown, errors.Join(domain.ErrCampaignProvenanceMixed, domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	if foreign > 0 {
		return nil, fmt.Errorf("%s: %d of this project's %d campaigns were created under a different reddit ad account than the one its connection now resolves to; returning only the rest would report a partial result as complete: %w",
			op, foreign, len(scope), domain.ErrCampaignAccountMismatch)
	}
	if unknown > 0 {
		return nil, fmt.Errorf("%s: %d of this project's %d campaigns do not record which reddit ad account they were created under, so their ids cannot be proven to name the same campaigns on the connected account: %w",
			op, unknown, len(scope), errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	if len(ids) == 0 {
		// Unreachable from the orchestrator, which answers an empty scope without calling the
		// adapter — refused here anyway so the guarantee does not rest on one caller.
		return nil, fmt.Errorf("%s: no campaigns in scope: %w", op, invalid)
	}
	return ids, nil
}
