// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

// DiscoverAudienceListsArgs is the input of discover_audience_lists.
type DiscoverAudienceListsArgs struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	EventURL  string `json:"event_url" jsonschema:"The event's page URL (an https:// events.linuxfoundation.org page or the event's own site), from list_upcoming_events or the operator."`
}

// DiscoveredEvent is the identity discovery read from the page.
type DiscoveredEvent struct {
	EventName  string   `json:"event_name"`
	BrandShort *string  `json:"brand_short,omitempty"`
	EventDates []string `json:"event_dates"`
}

// DiscoveredList is one classified candidate list.
type DiscoveredList struct {
	ListID     string  `json:"list_id"`
	Name       string  `json:"name"`
	Signal     string  `json:"signal"`
	Size       *int64  `json:"size,omitempty"`
	Reason     string  `json:"reason"`
	ListType   string  `json:"list_type"`
	Scope      *string `json:"scope,omitempty"`
	HubspotURL string  `json:"hubspot_url"`
}

// DiscoverAudienceListsResult is the output of discover_audience_lists.
type DiscoverAudienceListsResult struct {
	Event          *DiscoveredEvent `json:"event,omitempty"`
	Lists          []DiscoveredList `json:"lists"`
	MissingSignals []string         `json:"missing_signals"`
	Inspected      *int64           `json:"inspected,omitempty"`
	Hidden         *int             `json:"hidden,omitempty"`
}

// RegisterDiscoverAudienceLists registers the discover_audience_lists tool.
func RegisterDiscoverAudienceLists(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolDiscoverAudienceLists,
		Description: "Read an event page and classify the project's HubSpot lists into the audience signals for that event (past registrants, speakers, brand subscribers, and so on), newest-matching first, with a reason per list. " +
			"Slow (it reads the page and inspects the portal's lists; allow up to two minutes). missing_signals names the signals with no qualifying list; hidden counts suppressions, masters, test and staff lists left out. " +
			"Read-only.",
		Annotations: &mcp.ToolAnnotations{Title: "Discover audience lists for an event", ReadOnlyHint: true},
	}, handleDiscoverAudienceLists)
}

func handleDiscoverAudienceLists(ctx context.Context, _ *mcp.CallToolRequest, args DiscoverAudienceListsArgs) (*mcp.CallToolResult, DiscoverAudienceListsResult, error) {
	out := DiscoverAudienceListsResult{Lists: []DiscoveredList{}, MissingSignals: []string{}}
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	eventURL := strings.TrimSpace(args.EventURL)
	if u, err := url.Parse(eventURL); eventURL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return toolError("invalid request: event_url must be an http(s) URL of the event's page"), out, nil
	}
	k := c.start(ctx, toolDiscoverAudienceLists, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.DiscoverAudienceLists(k.ctx, &ab.DiscoverAudienceListsPayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
		EventURL:    eventURL,
	})
	if err != nil {
		return k.fail("failed to discover audience lists", err), out, nil
	}
	if res.Event != nil {
		dates := res.Event.EventDates
		if dates == nil {
			dates = []string{}
		}
		out.Event = &DiscoveredEvent{EventName: res.Event.EventName, BrandShort: res.Event.BrandShort, EventDates: dates}
	}
	for _, l := range res.Lists {
		if l == nil {
			continue
		}
		out.Lists = append(out.Lists, DiscoveredList{
			ListID:     l.ListID,
			Name:       l.Name,
			Signal:     l.Signal,
			Size:       l.Size,
			Reason:     l.Reason,
			ListType:   l.ListType,
			Scope:      l.Scope,
			HubspotURL: l.HubspotURL,
		})
	}
	if res.MissingSignals != nil {
		out.MissingSignals = res.MissingSignals
	}
	out.Inspected = res.Inspected
	out.Hidden = res.Hidden
	k.ok("lists", len(out.Lists), "missing_signals", len(out.MissingSignals))
	return jsonResult(out), out, nil
}
