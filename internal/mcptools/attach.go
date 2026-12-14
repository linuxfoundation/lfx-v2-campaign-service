// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
)

// AttachAudienceListsArgs is the input of attach_audience_lists.
type AttachAudienceListsArgs struct {
	ProjectID string `json:"project_id" jsonschema:"Project slug (preferred) or UUID. Prefer the slug: the project's standing suppression list is named from the exact string passed, and a UUID can answer 503 when the connection is keyed on the slug."`
	BriefID   string `json:"brief_id" jsonschema:"The brief to record the audience under, from find_brief."`
	// Exactly one of MasterListID and IncludeListIDs.
	MasterListID             string   `json:"master_list_id,omitempty" jsonschema:"One existing HubSpot list the send goes to. Exactly one of master_list_id or include_list_ids."`
	IncludeListIDs           []string `json:"include_list_ids,omitempty" jsonschema:"Several existing HubSpot lists the send goes to directly, with no composed master; the first is recorded as the audience's master. Exactly one of master_list_id or include_list_ids."`
	SuppressionListIDs       []string `json:"suppression_list_ids,omitempty" jsonschema:"Existing lists the send suppresses. Include every standard row from get_audience_suppressions: the service records the project's standing standard list in their place when all of them are present."`
	CurrentRegistrantsEvent  string   `json:"current_registrants_event,omitempty" jsonschema:"Edition (event name WITH year) whose current registrants the send also suppresses, through '<edition> - Current Registrants', found or created by name."`
	CurrentRegistrantsEvents []string `json:"current_registrants_events,omitempty" jsonschema:"Further editions (co-located events) whose current registrants the send also suppresses, one list found or created per edition."`
	InclusionSummary         string   `json:"inclusion_summary,omitempty" jsonschema:"Operator-visible provenance for the recorded audience; derived from the master list when omitted."`
	Confirm                  bool     `json:"confirm,omitempty" jsonschema:"Default false: a DRY RUN that makes no request and reports what would be recorded and which lists may be created. Pass true only after the operator has seen that preview and said yes."`
}

// AttachRecordPreview is what a confirmed call would send.
type AttachRecordPreview struct {
	BriefID                  string   `json:"brief_id"`
	MasterListID             string   `json:"master_list_id,omitempty"`
	IncludeListIDs           []string `json:"include_list_ids,omitempty"`
	SuppressionListIDs       []string `json:"suppression_list_ids"`
	CurrentRegistrantsEvents []string `json:"current_registrants_events,omitempty"`
}

// RecordedAudience is the audience row the service recorded for the brief.
type RecordedAudience struct {
	ID                   string   `json:"id"`
	Status               string   `json:"status"`
	Version              int64    `json:"version"`
	PlatformMasterListID string   `json:"platform_master_list_id"`
	IncludeListIDs       []string `json:"include_list_ids,omitempty"`
}

// AttachAudienceListsResult is the output of attach_audience_lists: the dry-run fields when
// confirm was false, the recorded audience when it was true.
type AttachAudienceListsResult struct {
	DryRun      bool                 `json:"dry_run"`
	WouldRecord *AttachRecordPreview `json:"would_record,omitempty"`
	MayCreate   []string             `json:"may_create,omitempty"`
	Next        string               `json:"next,omitempty"`

	Master             *ComposedList     `json:"master,omitempty"`
	SuppressionListIDs []string          `json:"suppression_list_ids,omitempty"`
	Suppression        *ComposedList     `json:"suppression,omitempty"`
	IncludeListIDs     []string          `json:"include_list_ids,omitempty"`
	Audience           *RecordedAudience `json:"audience,omitempty"`
}

// RegisterAttachAudienceLists registers the attach_audience_lists tool.
func RegisterAttachAudienceLists(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: toolAttachAudienceLists,
		Description: "WRITE: record existing HubSpot lists as a brief's audience (one master list, or several include lists) with its suppression lists. " +
			"An attach always writes a new campaign_audiences row that REPLACES the brief's current audience (including one composed earlier), and it can create lists in the real HubSpot portal: the project's standing 'LFX Standard Suppressions - <project>' when every standard suppression id is listed, plus one '<edition> - Current Registrants' list per edition named. " +
			"It is safe to retry (a repeat re-records the same lists and reuses the standing lists). " +
			"With confirm=false (the default) NO request is made: the result is a dry run naming what would be recorded and what may be created; show it to the operator and call again with confirm=true only on their explicit yes.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Attach existing lists to a brief",
			ReadOnlyHint: false,
			// Destructive: the new audience row supersedes the brief's current one.
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
		},
	}, handleAttachAudienceLists)
}

func handleAttachAudienceLists(ctx context.Context, _ *mcp.CallToolRequest, args AttachAudienceListsArgs) (*mcp.CallToolResult, AttachAudienceListsResult, error) {
	var out AttachAudienceListsResult
	c, errRes := clientsOrError()
	if errRes != nil {
		return errRes, out, nil
	}
	projectID, errRes := requireProjectID(args.ProjectID)
	if errRes != nil {
		return errRes, out, nil
	}
	briefID := strings.TrimSpace(args.BriefID)
	if briefID == "" {
		return toolError("invalid request: brief_id is required; find it with find_brief"), out, nil
	}
	// A blank entry is refused, never dropped. The suppression lookup returns a blank id for a
	// standard list it could not resolve, and the service refuses a blank exclusion; dropping
	// it here would turn that refusal into a write with an incomplete suppression set.
	// Each field's message says what a blank means there. A blank suppression id is never to be
	// dropped: it is a standard list the lookup could not resolve, and attaching without it would
	// record an audience missing a mandatory exclusion.
	for _, field := range []struct {
		name string
		ids  []string
		fix  string
	}{
		{"include_list_ids", args.IncludeListIDs, "remove the blank entry"},
		{"suppression_list_ids", args.SuppressionListIDs,
			"a blank suppression id is a standard suppression list that could not be resolved; do not attach without it. Call get_audience_suppressions again and attach once every standard list has an id"},
		{"current_registrants_events", args.CurrentRegistrantsEvents, "remove the blank entry"},
	} {
		for _, id := range field.ids {
			if strings.TrimSpace(id) == "" {
				return toolError("invalid request: " + field.name + " has a blank entry: " + field.fix), out, nil
			}
		}
	}
	master := strings.TrimSpace(args.MasterListID)
	include := cleanIDs(args.IncludeListIDs)
	switch {
	case master == "" && len(include) == 0:
		return toolError("invalid request: name the send list: exactly one of master_list_id or include_list_ids"), out, nil
	case master != "" && len(include) > 0:
		return toolError("invalid request: master_list_id and include_list_ids are exclusive; pass one of them"), out, nil
	}
	suppressions := cleanIDs(args.SuppressionListIDs)
	editions := cleanIDs(append([]string{args.CurrentRegistrantsEvent}, args.CurrentRegistrantsEvents...))
	for _, e := range editions {
		if !registrantsEditionOK(e) {
			return toolError(editionRuleMessage("current_registrants_event")), out, nil
		}
	}

	if !args.Confirm {
		out = AttachAudienceListsResult{
			DryRun: true,
			WouldRecord: &AttachRecordPreview{
				BriefID:                  briefID,
				MasterListID:             master,
				IncludeListIDs:           include,
				SuppressionListIDs:       suppressions,
				CurrentRegistrantsEvents: editions,
			},
			MayCreate: []string{standingSuppressionName(projectID) + " (only when every standard suppression list id is among suppression_list_ids)"},
			Next:      "Show this to the operator. On their explicit yes, call again with confirm=true; nothing has been sent to the service.",
		}
		for _, e := range editions {
			out.MayCreate = append(out.MayCreate, currentRegistrantsName(e))
		}
		c.logger.Info("campaign-mcp tool call", "tool", toolAttachAudienceLists, "project_id", projectID, "dry_run", true)
		return jsonResult(out), out, nil
	}

	k := c.start(ctx, toolAttachAudienceLists, projectID)
	defer k.done()
	attach := &ab.AudienceAttachExistingInput{
		BriefID:            briefID,
		SuppressionListIds: suppressions,
		InclusionSummary:   optionalString(args.InclusionSummary),
	}
	if master != "" {
		attach.MasterListID = &master
	} else {
		attach.IncludeListIds = include
	}
	if len(editions) > 0 {
		attach.CurrentRegistrantsEvent = &editions[0]
		attach.CurrentRegistrantsEvents = editions[1:]
	}
	res, err := c.AudienceBuilder.AttachExistingAudience(k.ctx, &ab.AttachExistingAudiencePayload{
		BearerToken: c.bearer(),
		ProjectID:   projectID,
		Attach:      attach,
	})
	if err != nil {
		// Unconfirmed only when the request was actually written: a call cancelled first, a
		// refused dial or a TLS handshake timeout never sent it, so nothing happened.
		if isTransportFailure(err) && *k.sent {
			// No answer is not a failure: the service may have recorded the audience and created
			// the lists after the deadline. Say so; the attach is safe to repeat.
			k.fail("failed to attach the lists", err)
			return toolError("the attach was not confirmed: the request was sent but no answer came back (a timeout, a dropped connection or a cancellation), so the service may still have recorded the audience and created the lists. " +
				"It is safe to retry: a repeat re-records the same lists and reuses the standing lists."), out, nil
		}
		return k.fail("failed to attach the lists", err), out, nil
	}
	out = AttachAudienceListsResult{
		Master:             composedList(res.Master),
		SuppressionListIDs: res.SuppressionListIds,
		Suppression:        composedList(res.Suppression),
		IncludeListIDs:     res.IncludeListIds,
	}
	if res.Audience != nil {
		out.Audience = &RecordedAudience{
			ID:                   res.Audience.ID,
			Status:               res.Audience.Status,
			Version:              res.Audience.Version,
			PlatformMasterListID: res.Audience.PlatformMasterListID,
			IncludeListIDs:       res.Audience.IncludeListIds,
		}
	}
	k.ok("suppressions", len(out.SuppressionListIDs), "standing_list", out.Suppression != nil, "recorded", out.Audience != nil)
	return jsonResult(out), out, nil
}

// cleanIDs trims and drops blank entries, keeping order.
func cleanIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}
