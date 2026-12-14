// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
)

// deliveryTypes mirrors the design's delivery_type enum (design/brief.go).
var deliveryTypes = []string{"email", "newsletter", "survey", "paid-marketing"}

// FindBriefArgs is the input of find_brief.
type FindBriefArgs struct {
	ProjectID    string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	EventSlug    string `json:"event_slug" jsonschema:"The event slug the brief was created for, as derived from the event page URL (the last path segment of an events.linuxfoundation.org page)."`
	DeliveryType string `json:"delivery_type" jsonschema:"Delivery surface: email, newsletter, survey or paid-marketing."`
	Stage        string `json:"stage,omitempty" jsonschema:"Stage within the send series, case-sensitive. Event email stages: CFP Launch, Schedule Announcement, Registration Push, Discount Offer, Final Countdown, Post-Event. Newsletter: Newsletter. Survey: Survey Promo, Survey Reminder, Survey Closing, Report Promo. Empty for paid-marketing."`
}

// FindBriefResult is the output of find_brief.
type FindBriefResult struct {
	BriefID      string `json:"brief_id"`
	EventSlug    string `json:"event_slug"`
	DeliveryType string `json:"delivery_type"`
	Stage        string `json:"stage"`
	// Status is the brief's lifecycle status; an audience can be attached to any brief, but
	// staging a send needs an approved one.
	Status    string `json:"status"`
	EventName string `json:"event_name,omitempty"`
	Version   int64  `json:"version"`
}

// RegisterFindBrief registers the find_brief tool.
func RegisterFindBrief(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolFindBrief,
		Description: "Find the brief for one send by its identity (project, event slug, delivery type, stage) and return its id, status, event name and version. " +
			"The brief id is what attach_audience_lists records the audience under. A 'no brief' answer means the operator has not generated that send's brief in LFX One yet. " +
			"Read-only.",
		Annotations: &mcp.ToolAnnotations{Title: "Find a brief", ReadOnlyHint: true},
	}, handleFindBrief)
}

func handleFindBrief(ctx context.Context, _ *mcp.CallToolRequest, args FindBriefArgs) (*mcp.CallToolResult, FindBriefResult, error) {
	var out FindBriefResult
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	eventSlug := strings.TrimSpace(args.EventSlug)
	if eventSlug == "" {
		return toolError("invalid request: event_slug is required"), out, nil
	}
	deliveryType := strings.TrimSpace(args.DeliveryType)
	if !isDeliveryType(deliveryType) {
		return toolError("invalid request: delivery_type must be one of " + strings.Join(deliveryTypes, ", ")), out, nil
	}
	k := c.start(ctx, toolFindBrief, projectID)
	defer k.done()

	res, err := c.Briefs.FindBrief(k.ctx, &briefs.FindBriefPayload{
		BearerToken:  c.bearer(),
		ProjectID:    projectID,
		EventSlug:    eventSlug,
		DeliveryType: deliveryType,
		Stage:        strings.TrimSpace(args.Stage),
	})
	if err != nil {
		if status, _, _ := upstreamStatus(*k.status, err); status == http.StatusNotFound {
			k.clients.logger.Error("campaign-mcp tool call failed", "tool", toolFindBrief, "project_id", projectID, "status", status, "goa_error", "NotFound", "elapsed_ms", k.elapsedMS())
			return toolError("no brief for that send yet: generate the brief in LFX One (Campaigns > Plan) first, then call find_brief again"), out, nil
		}
		return k.fail("failed to find the brief", err), out, nil
	}
	out = FindBriefResult{
		BriefID:      res.ID,
		EventSlug:    res.EventSlug,
		DeliveryType: res.DeliveryType,
		Stage:        res.Stage,
		Status:       res.Status,
		EventName:    eventNameOf(res.EventDetails),
		Version:      res.Version,
	}
	// brief_status, not status: k.ok already logs the HTTP status under "status".
	k.ok("brief_status", out.Status)
	return jsonResult(out), out, nil
}

func isDeliveryType(s string) bool {
	for _, d := range deliveryTypes {
		if s == d {
			return true
		}
	}
	return false
}

// eventNameOf reads the eventName the BFF stores in the brief's opaque event_details.
func eventNameOf(details any) string {
	m, ok := details.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"eventName", "event_name", "name"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
