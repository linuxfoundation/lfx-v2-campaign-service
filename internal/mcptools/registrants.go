// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

const categoryCurrentRegistrants = "current_registrants"

// GetEventRegistrantsArgs is the input of get_event_registrants.
type GetEventRegistrantsArgs struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	Edition   string `json:"edition" jsonschema:"The edition: event name WITH its year, exactly as the registration event records it, for example 'Open Source Summit Japan 2026'. Build it from list_upcoming_events (name + year of start_date)."`
	Count     *bool  `json:"count,omitempty" jsonschema:"Default true: when the list exists but HubSpot reported no size, count its members with preview_audience_count. Pass false to make exactly one request."`
}

// GetEventRegistrantsResult is the output of get_event_registrants.
type GetEventRegistrantsResult struct {
	Edition  string `json:"edition"`
	ListName string `json:"list_name"`
	// Exists is true when the edition's standing registrants list is in the portal.
	Exists     bool   `json:"exists"`
	ListID     string `json:"list_id,omitempty"`
	Size       *int64 `json:"size,omitempty"`
	HubspotURL string `json:"hubspot_url,omitempty"`
	// WillCreate is true when the list does not exist yet; an attach or compose that names
	// this edition creates it. Nothing is created by this tool.
	WillCreate bool `json:"will_create"`
	// Count is the membership count when one was read: the reported size, or a preview
	// count when the size was missing. CountExact says whether it is exact.
	Count      *int64 `json:"count,omitempty"`
	CountExact *bool  `json:"count_exact,omitempty"`
	Note       string `json:"note"`
}

// RegisterGetEventRegistrants registers the get_event_registrants tool.
func RegisterGetEventRegistrants(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolGetEventRegistrants,
		Description: "Report an edition's current-registrants list: whether '<edition> - Current Registrants' exists in HubSpot, its id, size and link, and when it does not, that an attach or compose naming the edition would create it. " +
			"Use it before suppressing an event's own registrants or sending to them. Names and counts only, never people. " +
			"Read-only: this tool creates nothing.",
		Annotations: &mcp.ToolAnnotations{Title: "Get event registrants list", ReadOnlyHint: true},
	}, handleGetEventRegistrants)
}

func handleGetEventRegistrants(ctx context.Context, _ *mcp.CallToolRequest, args GetEventRegistrantsArgs) (*mcp.CallToolResult, GetEventRegistrantsResult, error) {
	var out GetEventRegistrantsResult
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	edition := strings.TrimSpace(args.Edition)
	if !registrantsEditionOK(edition) {
		return toolError(editionRuleMessage("edition")), out, nil
	}
	wantCount := args.Count == nil || *args.Count
	k := c.start(ctx, toolGetEventRegistrants, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.GetAudienceSuppressionLists(k.ctx, &ab.GetAudienceSuppressionListsPayload{
		BearerToken:      c.bearer(),
		ProjectID:        projectID,
		RegistrantsEvent: &edition,
	})
	if err != nil {
		return k.fail("failed to read the registrants list", err), out, nil
	}
	var row *ab.AudienceSuppressionList
	for _, r := range res.Lists {
		if r != nil && r.Category == categoryCurrentRegistrants {
			row = r
			break
		}
	}
	if row == nil {
		return toolError("the service returned no current-registrants row for that edition; check the edition spelling against the registration event"), out, nil
	}

	// An empty id is absence only when the service says the list will be created. With
	// will_create unset the search itself failed, and whether the list exists is unknown:
	// reporting "does not exist" then would tell the operator an existing list is missing.
	if row.ListID == "" && (row.WillCreate == nil || !*row.WillCreate) {
		k.clients.logger.Error("campaign-mcp tool call failed", "tool", toolGetEventRegistrants, "project_id", projectID, "status", *k.status, "goa_error", "", "elapsed_ms", k.elapsedMS())
		return toolError("could not tell whether the registrants list for that edition exists: HubSpot's search did not answer; retry shortly"), GetEventRegistrantsResult{}, nil
	}
	out = GetEventRegistrantsResult{
		Edition:    edition,
		ListName:   row.Name,
		Exists:     row.ListID != "",
		ListID:     row.ListID,
		Size:       row.Size,
		HubspotURL: row.HubspotURL,
		WillCreate: row.WillCreate != nil && *row.WillCreate,
	}
	if out.ListName == "" {
		out.ListName = currentRegistrantsName(edition)
	}
	switch {
	case !out.Exists:
		out.Note = "The list does not exist yet. An attach or compose that names this edition creates it from the edition's completed registrations; nothing is created by this call."
	case out.Size != nil:
		out.Count = out.Size
		out.CountExact = boolPtr(true)
		out.Note = "The list exists; count is the membership size HubSpot reported."
	case wantCount:
		pc, err := c.AudienceBuilder.PreviewAudienceCount(k.ctx, &ab.PreviewAudienceCountPayload{
			BearerToken: c.bearer(),
			ProjectID:   projectID,
			ListIds:     []string{row.ListID},
		})
		if err != nil {
			// The list was found; only the count failed. Keep what the first read established
			// and say the count is missing, rather than replacing the whole answer with an error.
			k.clients.logger.Warn("campaign-mcp registrants count failed", "tool", toolGetEventRegistrants, "project_id", projectID, "status", *k.status)
			out.Note = "The list exists, but its count could not be read (" + friendlyAPIError("preview_audience_count", c.host, *k.status, err) + "); call preview_audience_count to retry."
			break
		}
		count := pc.Count
		out.Count = &count
		out.CountExact = boolPtr(pc.Exact)
		out.Note = "The list exists; HubSpot reported no size, so count comes from preview_audience_count (" + pc.Reason + ")."
	default:
		out.Note = "The list exists; HubSpot reported no size and count was false, so no count was read."
	}
	k.ok("exists", out.Exists, "counted", out.Count != nil)
	return jsonResult(out), out, nil
}
