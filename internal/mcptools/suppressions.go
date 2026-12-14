// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

// GetAudienceSuppressionsArgs is the input of get_audience_suppressions.
type GetAudienceSuppressionsArgs struct {
	ProjectID        string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	BrandShort       string `json:"brand_short,omitempty" jsonschema:"Optional short brand token (for example 'OSS' or 'KubeCon') to add the brand's own suppression lists."`
	EventName        string `json:"event_name,omitempty" jsonschema:"Optional event name to add event-specific suppression lists."`
	RegistrantsEvent string `json:"registrants_event,omitempty" jsonschema:"Optional edition (event name WITH year, for example 'Open Source Summit Japan 2026') to add its current-registrants row; get_event_registrants is the simpler way to read that one row."`
}

// SuppressionList is one suppression row.
type SuppressionList struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	ListID     string `json:"list_id"`
	Name       string `json:"name"`
	Size       *int64 `json:"size,omitempty"`
	Category   string `json:"category"`
	HubspotURL string `json:"hubspot_url"`
	// WillCreate is true when the list does not exist yet and an attach or compose that
	// applies the row creates it by name (current_registrants only).
	WillCreate bool `json:"will_create"`
}

// GetAudienceSuppressionsResult is the output of get_audience_suppressions.
type GetAudienceSuppressionsResult struct {
	Lists []SuppressionList `json:"lists"`
	// StandardList is the project's standing standard suppression list, when it exists.
	StandardList *ComposedList `json:"standard_list,omitempty"`
}

// RegisterGetAudienceSuppressions registers the get_audience_suppressions tool.
func RegisterGetAudienceSuppressions(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolGetAudienceSuppressions,
		Description: "List the suppression (exclusion) lists a send should subtract: the mandatory standard set first (category 'standard': global opt-outs, GDPR, master exclusion, kernel contacts), then brand, event and current-registrants rows when asked for. " +
			"Every standard row is mandatory on every send. standard_list is the project's standing union of the standard lists when it already exists. " +
			"Read-only: names, ids and sizes only.",
		Annotations: &mcp.ToolAnnotations{Title: "Get audience suppressions", ReadOnlyHint: true},
	}, handleGetAudienceSuppressions)
}

func handleGetAudienceSuppressions(ctx context.Context, _ *mcp.CallToolRequest, args GetAudienceSuppressionsArgs) (*mcp.CallToolResult, GetAudienceSuppressionsResult, error) {
	out := GetAudienceSuppressionsResult{Lists: []SuppressionList{}}
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	if edition := strings.TrimSpace(args.RegistrantsEvent); edition != "" && !registrantsEditionOK(edition) {
		return toolError(editionRuleMessage("registrants_event")), out, nil
	}
	k := c.start(ctx, toolGetAudienceSuppressions, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.GetAudienceSuppressionLists(k.ctx, &ab.GetAudienceSuppressionListsPayload{
		BearerToken:      c.bearer(),
		ProjectID:        projectID,
		BrandShort:       optionalString(args.BrandShort),
		EventName:        optionalString(args.EventName),
		RegistrantsEvent: optionalString(args.RegistrantsEvent),
	})
	if err != nil {
		return k.fail("failed to read the suppression lists", err), out, nil
	}
	out.Lists = suppressionRows(res.Lists)
	out.StandardList = composedList(res.StandardList)
	k.ok("lists", len(out.Lists), "standing_list", out.StandardList != nil)
	return jsonResult(out), out, nil
}

func suppressionRows(rows []*ab.AudienceSuppressionList) []SuppressionList {
	out := make([]SuppressionList, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		out = append(out, SuppressionList{
			Key:        r.Key,
			Label:      r.Label,
			ListID:     r.ListID,
			Name:       r.Name,
			Size:       r.Size,
			Category:   r.Category,
			HubspotURL: r.HubspotURL,
			WillCreate: r.WillCreate != nil && *r.WillCreate,
		})
	}
	return out
}

func composedList(l *ab.AudienceComposedList) *ComposedList {
	if l == nil {
		return nil
	}
	return &ComposedList{ListID: l.ListID, Name: l.Name, HubspotURL: l.HubspotURL, Size: l.Size}
}

// optionalString is the pointer the generated payloads take for an optional query value;
// nil for blank.
func optionalString(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// editionRuleMessage is the pre-check error for an edition that fails registrantsEditionOK.
func editionRuleMessage(field string) string {
	return "invalid request: " + field + " must name the event and its year, for example \"Open Source Summit Japan 2026\"; a bare year or a name without a year selects nothing"
}
