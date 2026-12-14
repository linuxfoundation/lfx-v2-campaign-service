// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

const (
	// maxDescribeLists is the service's bound on lists/describe.
	maxDescribeLists = 25
	// maxPreviewLists is the service's bound on preview-count.
	maxPreviewLists = 50
)

// ListAudienceListsArgs is the input of list_audience_lists.
type ListAudienceListsArgs struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	Q         string `json:"q" jsonschema:"Name search, matched against HubSpot list names (for example 'Newsletter', an event name, or a brand token)."`
}

// AudienceListSummary is one list as a name search reports it.
type AudienceListSummary struct {
	ListID     string `json:"list_id"`
	Name       string `json:"name"`
	Size       *int64 `json:"size,omitempty"`
	HubspotURL string `json:"hubspot_url"`
}

// ListAudienceListsResult is the output of list_audience_lists.
type ListAudienceListsResult struct {
	Lists []AudienceListSummary `json:"lists"`
}

// RegisterListAudienceLists registers the list_audience_lists tool.
func RegisterListAudienceLists(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolListAudienceLists,
		Description: "Search the project's HubSpot contact lists by name and return id, name, membership size and HubSpot link for each match. " +
			"Use it to find send lists, newsletter lists or suppression lists by a word in their name; then describe_audience_lists explains what a list contains. " +
			"Read-only: list names and sizes only, never contacts.",
		Annotations: &mcp.ToolAnnotations{Title: "Search audience lists", ReadOnlyHint: true},
	}, handleListAudienceLists)
}

func handleListAudienceLists(ctx context.Context, _ *mcp.CallToolRequest, args ListAudienceListsArgs) (*mcp.CallToolResult, ListAudienceListsResult, error) {
	out := ListAudienceListsResult{Lists: []AudienceListSummary{}}
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	q := strings.TrimSpace(args.Q)
	if q == "" {
		return toolError("invalid request: q is required (a word from the list name)"), out, nil
	}
	k := c.start(ctx, toolListAudienceLists, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.SearchAudienceLists(k.ctx, &ab.SearchAudienceListsPayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
		Q:           q,
	})
	if err != nil {
		return k.fail("failed to search audience lists", err), out, nil
	}
	for _, l := range res.Lists {
		if l == nil {
			continue
		}
		out.Lists = append(out.Lists, AudienceListSummary{ListID: l.ListID, Name: l.Name, Size: l.Size, HubspotURL: l.HubspotURL})
	}
	k.ok("lists", len(out.Lists))
	return jsonResult(out), out, nil
}

// DescribeAudienceListsArgs is the input of describe_audience_lists.
type DescribeAudienceListsArgs struct {
	ProjectID string   `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	ListIDs   []string `json:"list_ids" jsonschema:"HubSpot list ids to describe, 1 to 25, returned in this order."`
}

// AudienceRuleGroup is one group of a described list's rules.
type AudienceRuleGroup struct {
	Conditions []string `json:"conditions"`
}

// AudienceListDescription is one described list.
type AudienceListDescription struct {
	ListID         string              `json:"list_id"`
	Name           string              `json:"name"`
	Size           *int64              `json:"size,omitempty"`
	ProcessingType *string             `json:"processing_type,omitempty"`
	HubspotURL     string              `json:"hubspot_url"`
	Status         string              `json:"status"`
	Summary        string              `json:"summary"`
	Match          string              `json:"match"`
	Groups         []AudienceRuleGroup `json:"groups"`
	Complete       bool                `json:"complete"`
}

// DescribeAudienceListsResult is the output of describe_audience_lists.
type DescribeAudienceListsResult struct {
	Lists []AudienceListDescription `json:"lists"`
}

// RegisterDescribeAudienceLists registers the describe_audience_lists tool.
func RegisterDescribeAudienceLists(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolDescribeAudienceLists,
		Description: "Explain what up to 25 HubSpot lists contain: a plain-English summary, the rule groups (any/all), processing type, size and link, in request order. " +
			"status says whether a list was described, could not be read, or is a manual list with no rules; complete is false when some rule is described only generically. " +
			"Read-only; deterministic, no LLM.",
		Annotations: &mcp.ToolAnnotations{Title: "Describe audience lists", ReadOnlyHint: true},
	}, handleDescribeAudienceLists)
}

func handleDescribeAudienceLists(ctx context.Context, _ *mcp.CallToolRequest, args DescribeAudienceListsArgs) (*mcp.CallToolResult, DescribeAudienceListsResult, error) {
	out := DescribeAudienceListsResult{Lists: []AudienceListDescription{}}
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	ids, errRes := requireListIDs(args.ListIDs, maxDescribeLists)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolDescribeAudienceLists, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.DescribeAudienceLists(k.ctx, &ab.DescribeAudienceListsPayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
		ListIds:     ids,
	})
	if err != nil {
		return k.fail("failed to describe audience lists", err), out, nil
	}
	for _, l := range res.Lists {
		if l == nil {
			continue
		}
		d := AudienceListDescription{
			ListID:         l.ListID,
			Name:           l.Name,
			Size:           l.Size,
			ProcessingType: l.ProcessingType,
			HubspotURL:     l.HubspotURL,
			Status:         l.Status,
			Summary:        l.Summary,
			Match:          l.Match,
			Groups:         []AudienceRuleGroup{},
			Complete:       l.Complete,
		}
		for _, g := range l.Groups {
			if g == nil {
				continue
			}
			conds := g.Conditions
			if conds == nil {
				conds = []string{}
			}
			d.Groups = append(d.Groups, AudienceRuleGroup{Conditions: conds})
		}
		out.Lists = append(out.Lists, d)
	}
	k.ok("lists", len(out.Lists))
	return jsonResult(out), out, nil
}

// PreviewAudienceCountArgs is the input of preview_audience_count.
type PreviewAudienceCountArgs struct {
	ProjectID string   `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	ListIDs   []string `json:"list_ids" jsonschema:"HubSpot list ids whose union to count, 1 to 50."`
}

// PreviewAudienceCountResult is the output of preview_audience_count.
type PreviewAudienceCountResult struct {
	// Exact is true when the union was counted in full; otherwise count mirrors estimate.
	Exact    bool   `json:"exact"`
	Count    int64  `json:"count"`
	Estimate int64  `json:"estimate"`
	Reason   string `json:"reason"`
}

// RegisterPreviewAudienceCount registers the preview_audience_count tool.
func RegisterPreviewAudienceCount(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolPreviewAudienceCount,
		Description: "Count the contacts in the union of up to 50 HubSpot lists, as a send to those lists would address. " +
			"Read exact before trusting count: when exact is false, count mirrors estimate (the sum of list sizes, an upper bound) or is 0 when no reliable total exists, and reason says why. " +
			"Read-only; a number, never contacts.",
		Annotations: &mcp.ToolAnnotations{Title: "Preview audience count", ReadOnlyHint: true},
	}, handlePreviewAudienceCount)
}

func handlePreviewAudienceCount(ctx context.Context, _ *mcp.CallToolRequest, args PreviewAudienceCountArgs) (*mcp.CallToolResult, PreviewAudienceCountResult, error) {
	var out PreviewAudienceCountResult
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	ids, errRes := requireListIDs(args.ListIDs, maxPreviewLists)
	if errRes != nil {
		return errRes, out, nil
	}
	k := c.start(ctx, toolPreviewAudienceCount, projectID)
	defer k.done()

	res, err := c.AudienceBuilder.PreviewAudienceCount(k.ctx, &ab.PreviewAudienceCountPayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
		ListIds:     ids,
	})
	if err != nil {
		return k.fail("failed to preview the audience count", err), out, nil
	}
	out = PreviewAudienceCountResult{Exact: res.Exact, Count: res.Count, Estimate: res.Estimate, Reason: res.Reason}
	k.ok("lists", len(ids), "exact", out.Exact, "count", out.Count)
	return jsonResult(out), out, nil
}

// requireListIDs trims ids, drops blanks, and enforces 1..max so the service's 400 is never
// paid for a bound the caller can check.
func requireListIDs(ids []string, maxN int) ([]string, *mcp.CallToolResult) {
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil, toolError("invalid request: list_ids must name at least one HubSpot list id")
	}
	if len(clean) > maxN {
		return nil, toolError(fmt.Sprintf("invalid request: list_ids holds %d ids; the limit is %d per call", len(clean), maxN))
	}
	return clean, nil
}
