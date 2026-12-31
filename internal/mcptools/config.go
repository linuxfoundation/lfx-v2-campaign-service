// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	goahttp "goa.design/goa/v3/http"

	abclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_audience_builder/client"
	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
)

const (
	// DefaultTimeout bounds one HTTP request when the configuration names no timeout. It is
	// also the hard upper bound on every per-tool timeout (callTimeout), and equal to the
	// longest of them, so the default never cuts a tool short.
	DefaultTimeout = 150 * time.Second // stage_email_draft's deadline, the longest
	// MaxTimeout is the largest timeout the configuration accepts. The configured timeout is a
	// CEILING: it can shorten the per-tool deadlines, never lengthen them, so a value above the
	// longest one would be accepted and silently do nothing. It is refused instead.
	MaxTimeout = DefaultTimeout
)

// Config is what cmd/campaign-mcp reads from its flags and environment.
type Config struct {
	// APIURL is the campaign service origin (scheme and host only): the LFX gateway, or
	// http://localhost:8080 for a local service running with the mock principal.
	APIURL string
	// LFXToken is the caller's LFX bearer token, sent as-is on every request.
	LFXToken string
	// Timeout is the http.Client timeout; zero means DefaultTimeout.
	Timeout time.Duration
	// Debug lowers the log level to DEBUG.
	Debug bool
}

// Clients holds the generated Goa clients every tool calls, plus the token and host they
// are bound to.
type Clients struct {
	AudienceBuilder *ab.Client
	Briefs          *briefs.Client

	token   string
	host    string
	timeout time.Duration
	logger  *slog.Logger
}

var (
	currentMu      sync.RWMutex
	currentClients *Clients
)

// SetClients installs the clients every handler uses. cmd/campaign-mcp calls it once at
// startup; tests call it with a fake service.
func SetClients(c *Clients) {
	currentMu.Lock()
	defer currentMu.Unlock()
	currentClients = c
}

func current() *Clients {
	currentMu.RLock()
	defer currentMu.RUnlock()
	return currentClients
}

// NewClients validates cfg and builds the HTTP-backed Goa clients.
func NewClients(cfg Config, logger *slog.Logger) (*Clients, error) {
	if logger == nil {
		logger = slog.Default()
	}
	scheme, host, err := parseOrigin(cfg.APIURL)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(cfg.LFXToken)
	if token == "" {
		return nil, errors.New("an LFX token is required: set CAMPAIGN_MCP_LFX_TOKEN")
	}
	timeout := cfg.Timeout
	switch {
	case timeout == 0:
		timeout = DefaultTimeout
	case timeout < 0:
		return nil, errors.New("timeout must be positive")
	case timeout > MaxTimeout:
		return nil, fmt.Errorf("timeout must be at most %s", MaxTimeout)
	}

	doer := &statusDoer{inner: &http.Client{Timeout: timeout}}
	abHTTP := abclient.NewClient(scheme, host, doer, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
	brHTTP := briefsclient.NewClient(scheme, host, doer, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)

	return &Clients{
		AudienceBuilder: ab.NewClient(
			abHTTP.GetAudienceBuilderCapabilities(),
			abHTTP.ListAudienceUpcomingEvents(),
			abHTTP.DiscoverAudienceLists(),
			abHTTP.SearchAudienceLists(),
			abHTTP.GetAudienceSuppressionLists(),
			abHTTP.GetAudienceLastSent(),
			abHTTP.GetAudienceNewsletterBrands(),
			abHTTP.GetAudienceBrandNewsletters(),
			abHTTP.GetExistingAudienceMasterLists(),
			abHTTP.PreviewAudienceCount(),
			abHTTP.DescribeAudienceLists(),
			abHTTP.ComposeAudienceMaster(),
			abHTTP.AttachExistingAudience(),
			abHTTP.RunAudienceQa(),
			abHTTP.InterpretCustomAudience(),
			abHTTP.PreviewCustomAudience(),
			abHTTP.CreateCustomAudience(),
			abHTTP.ListAudienceMasterLists(),
			abHTTP.PlanAudienceBrandMaster(),
			abHTTP.CreateAudienceBrandMaster(),
		),
		Briefs: briefs.NewClient(
			brHTTP.CreateBrief(),
			brHTTP.FindBrief(),
			brHTTP.GetBrief(),
			brHTTP.UpdateBrief(),
			brHTTP.ApproveBrief(),
			brHTTP.DeleteBrief(),
			brHTTP.FetchEventURL(),
			brHTTP.UploadCreativeAsset(),
			brHTTP.ListCreativeAssets(),
			brHTTP.GetCreativeAsset(),
			brHTTP.GetAssetPlan(),
			brHTTP.DeleteCreativeAsset(),
			brHTTP.CreateCampaigns(),
			brHTTP.CreateSendWorkflow(),
			brHTTP.AdoptCampaign(),
			brHTTP.GetCampaign(),
			brHTTP.GetCampaignMetrics(),
			brHTTP.GetCampaignSettings(),
			brHTTP.GetBriefMetrics(),
			brHTTP.GenerateEmailCopy(),
			brHTTP.UpdateCampaign(),
			brHTTP.ToggleCampaignStatus(),
			brHTTP.UpdateCampaignBudget(),
			brHTTP.UpdateCampaignBid(),
			brHTTP.UpdateCampaignTargeting(),
			brHTTP.GetCampaignTargeting(),
			brHTTP.UpdateCampaignSchedule(),
			brHTTP.ApplyKeywordActions(),
			brHTTP.AddNegativeKeywords(),
			brHTTP.GetKeywordTargeting(),
			brHTTP.GetCampaignAdStrength(),
			brHTTP.RemoveKeywordTargeting(),
			brHTTP.AddKeywordTargeting(),
			brHTTP.ListMetaAdSets(),
			brHTTP.ListMetaAds(),
			brHTTP.GetMetaAdPreview(),
			brHTTP.PreviewMetaAdDraft(),
			brHTTP.ToggleMetaAdSetStatus(),
			brHTTP.ToggleMetaAdStatus(),
			brHTTP.AddMetaAd(),
			brHTTP.ListMetaRules(),
			brHTTP.CreateMetaRule(),
			brHTTP.SetMetaRuleStatus(),
			brHTTP.DeleteMetaRule(),
			brHTTP.ListMetaLeads(),
			brHTTP.ListRedditCampaignEntities(),
			brHTTP.ToggleRedditAdGroupStatus(),
			brHTTP.ToggleRedditAdStatus(),
			brHTTP.ToggleLinkedinCreativeStatus(),
			brHTTP.AddLinkedinCreative(),
			brHTTP.ArchiveLinkedinCampaign(),
			brHTTP.ChangeRedditAdCreative(),
			brHTTP.DeleteCampaign(),
			brHTTP.AbandonCampaign(),
			brHTTP.GetJob(),
			brHTTP.StartEmailWizardPlan(),
			brHTTP.PlanEmailWizard(),
			brHTTP.GenerateWizardContent(),
			brHTTP.UpdateWizardSections(),
			brHTTP.CloneWizardEmail(),
			brHTTP.SetWizardSendList(),
			brHTTP.ChatWizardTurn(),
			brHTTP.GetWizardSession(),
			brHTTP.GetEmailConfiguration(),
			brHTTP.ResolveEmailConfiguration(),
			brHTTP.ValidateEmailConfiguration(),
			brHTTP.ApproveEmailConfiguration(),
			brHTTP.StageEmailConfiguration(),
			brHTTP.GetCampaignCreativePerformance(),
			brHTTP.GetCampaignSearchTerms(),
			brHTTP.GetCampaignConversionPerformance(),
			brHTTP.GetCampaignDailyPerformance(),
			brHTTP.GetGoogleBidStrategy(),
			brHTTP.UpdateGoogleBidStrategy(),
			brHTTP.ListGoogleAds(),
			brHTTP.ToggleGoogleAdStatus(),
			brHTTP.ToggleGoogleAdGroupStatus(),
			brHTTP.AddGoogleAdGroup(),
			brHTTP.GetGoogleLocations(),
			brHTTP.UpdateGoogleLocations(),
			brHTTP.GetGoogleCampaignAssets(),
			brHTTP.UpdateGoogleCampaignAssets(),
			brHTTP.GetGoogleSearchThemes(),
			brHTTP.UpdateGoogleSearchThemes(),
			brHTTP.GetGoogleAdSchedules(),
			brHTTP.UpdateGoogleAdSchedules(),
			brHTTP.GetGoogleAdText(),
			brHTTP.UpdateGoogleAdText(),
			brHTTP.GetCampaignConversionsByAction(),
			brHTTP.GetCampaignResultsByChannel(),
			brHTTP.GetCampaignAssetResults(),
			brHTTP.GetCampaignPlacements(),
			brHTTP.GetCampaignRecommendations(),
			brHTTP.ChangeGoogleRecommendation(),
			brHTTP.GetGoogleCampaignNegatives(),
			brHTTP.RemoveGoogleNegativeKeywords(),
			brHTTP.ChangeGoogleSharedNegativeLists(),
		),
		token:   token,
		host:    host,
		timeout: timeout,
		logger:  logger,
	}, nil
}

// Host is the service host the clients are bound to, for messages.
func (c *Clients) Host() string { return c.host }

// bearer is the token pointer every generated payload carries; the encoder adds "Bearer ".
func (c *Clients) bearer() *string {
	t := c.token
	return &t
}

// parseOrigin accepts "scheme://host[:port]" and nothing more: no path, query, fragment or
// user info, because the generated clients build every path themselves.
func parseOrigin(raw string) (scheme, host string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("the campaign service origin is required: set CAMPAIGN_MCP_API_URL (for example https://api.lfx.dev or http://localhost:8080)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// A fixed message, never the parser's: url.Parse errors quote the input, and an origin
		// carrying user info would print its password into the MCP client's logs.
		return "", "", errors.New("invalid campaign service origin: set CAMPAIGN_MCP_API_URL to scheme://host[:port]")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", errors.New("the campaign service origin must start with http:// or https://")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", "", errors.New("the campaign service origin must be scheme and host only, with no path, query or credentials")
	}
	return u.Scheme, u.Host, nil
}

// statusKey carries the pointer statusDoer writes the last HTTP status to. The generated
// decoders return an untyped error on a status they do not expect (a gateway 403 or 502 with
// a text body), so the status is the only way to map such an answer.
type statusKey struct{}

func withStatus(ctx context.Context) (context.Context, *int) {
	status := new(int)
	return context.WithValue(ctx, statusKey{}, status), status
}

// statusDoer is the goahttp.Doer behind every client: the plain http.Client plus the status
// recording above.
type statusDoer struct {
	inner *http.Client
}

func (d *statusDoer) Do(req *http.Request) (*http.Response, error) {
	p, _ := req.Context().Value(statusKey{}).(*int)
	if p != nil {
		// Reset first: one tool call can make several requests on one status pointer
		// (get_event_registrants reads, then counts), and a request that gets no response must
		// not leave the previous request's 200 behind to be read as this one's answer.
		*p = 0
	}
	resp, err := d.inner.Do(req)
	if resp != nil && p != nil {
		*p = resp.StatusCode
	}
	return resp, err
}
