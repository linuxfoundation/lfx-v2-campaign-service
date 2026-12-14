// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

// ListUpcomingEventsArgs is the input of list_upcoming_events.
type ListUpcomingEventsArgs struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
}

// UpcomingEvent is one event as the events site lists it.
type UpcomingEvent struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	URL       string  `json:"url"`
	StartDate *string `json:"start_date,omitempty"`
	EndDate   *string `json:"end_date,omitempty"`
	City      *string `json:"city,omitempty"`
	Country   *string `json:"country,omitempty"`
	Virtual   bool    `json:"virtual"`
}

// ListUpcomingEventsResult is the output of list_upcoming_events.
type ListUpcomingEventsResult struct {
	Events []UpcomingEvent `json:"events"`
	// Stale is true when the events site could not be re-read and an earlier copy is returned.
	Stale bool `json:"stale"`
}

// RegisterListUpcomingEvents registers the list_upcoming_events tool.
func RegisterListUpcomingEvents(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolListUpcomingEvents,
		Description: "List the project's upcoming events from the LF events site, soonest first: id, name (without a year), page URL, dates, city/country or virtual. " +
			"Use it to turn 'our next event' or a partial name into an exact event, and its name plus the year of start_date into an edition for get_event_registrants. " +
			"Read-only; stale is true when an earlier copy of the site is returned.",
		Annotations: &mcp.ToolAnnotations{Title: "List upcoming events", ReadOnlyHint: true},
	}, handleListUpcomingEvents)
}

func handleListUpcomingEvents(ctx context.Context, _ *mcp.CallToolRequest, args ListUpcomingEventsArgs) (*mcp.CallToolResult, ListUpcomingEventsResult, error) {
	out := ListUpcomingEventsResult{Events: []UpcomingEvent{}}
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolListUpcomingEvents, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.ListAudienceUpcomingEvents(k.ctx, &ab.ListAudienceUpcomingEventsPayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
	})
	if err != nil {
		return k.fail("failed to list upcoming events", err), out, nil
	}
	for _, e := range res.Events {
		if e == nil {
			continue
		}
		out.Events = append(out.Events, UpcomingEvent{
			ID:        e.ID,
			Name:      e.Name,
			URL:       e.URL,
			StartDate: e.StartDate,
			EndDate:   e.EndDate,
			City:      e.City,
			Country:   e.Country,
			Virtual:   e.Virtual,
		})
	}
	out.Stale = res.Stale
	k.ok("events", len(out.Events), "stale", out.Stale)
	return jsonResult(out), out, nil
}
