// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttachWithoutConfirmIsADryRunThatSendsNothing(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)

	res, out, err := handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{
		ProjectID: "tlf", BriefID: "b-1", MasterListID: "101",
		SuppressionListIDs: []string{"301", "302"}, CurrentRegistrantsEvent: edition, CurrentRegistrantsEvents: []string{"KubeCon Japan 2026"},
	})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.True(t, out.DryRun)
	require.NotNil(t, out.WouldRecord)
	assert.Equal(t, "b-1", out.WouldRecord.BriefID)
	assert.Equal(t, "101", out.WouldRecord.MasterListID)
	assert.Equal(t, []string{"301", "302"}, out.WouldRecord.SuppressionListIDs)
	assert.Equal(t, []string{edition, "KubeCon Japan 2026"}, out.WouldRecord.CurrentRegistrantsEvents)
	assert.Equal(t, []string{
		"LFX Standard Suppressions - tlf (only when every standard suppression list id is among suppression_list_ids)",
		edition + " - Current Registrants",
		"KubeCon Japan 2026 - Current Registrants",
	}, out.MayCreate)
	assert.Contains(t, out.Next, "confirm=true")
	assert.Nil(t, out.Audience)
	assert.Equal(t, indented(t, out), textOf(t, res))
	assert.Empty(t, f.calls(), "a dry run makes no request")
}

func TestAttachPreChecksRefuseBeforeAnyRequest(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)
	cases := []struct {
		name string
		args AttachAudienceListsArgs
		want string
	}{
		{"neither", AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", Confirm: true}, "exactly one of master_list_id or include_list_ids"},
		{"both", AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "1", IncludeListIDs: []string{"2"}, Confirm: true}, "are exclusive"},
		{"no brief", AttachAudienceListsArgs{ProjectID: "tlf", MasterListID: "1", Confirm: true}, "brief_id is required"},
		{"yearless edition", AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "1", CurrentRegistrantsEvent: "KubeCon", Confirm: true}, "current_registrants_event must name the event and its year"},
		{"yearless extra edition", AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "1", CurrentRegistrantsEvents: []string{"2026"}, Confirm: true}, "current_registrants_event must name the event and its year"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := handleAttachAudienceLists(context.Background(), nil, tc.args)
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, textOf(t, res), tc.want)
		})
	}
	assert.Empty(t, f.calls())
}

func TestAttachWithConfirmPostsAndMapsTheRecordedAudience(t *testing.T) {
	response := map[string]any{
		"master":               map[string]any{"list_id": "101", "name": "TLF Newsletter", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/101", "size": 1200},
		"suppression_list_ids": []string{"399", "777"},
		"suppression":          map[string]any{"list_id": "399", "name": "LFX Standard Suppressions - tlf", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/399"},
		"audience":             map[string]any{"id": "aud-1", "status": "built", "version": 1, "platform_master_list_id": "101"},
	}
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/attach-existing": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, response) },
	})
	f.install(0)

	res, out, err := handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{
		ProjectID: "tlf", BriefID: "b-1", MasterListID: "101",
		SuppressionListIDs: []string{"301", "302"}, CurrentRegistrantsEvent: edition, CurrentRegistrantsEvents: []string{"KubeCon Japan 2026"},
		InclusionSummary: "TLF Newsletter subscribers", Confirm: true,
	})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.False(t, out.DryRun)
	require.NotNil(t, out.Master)
	assert.Equal(t, "101", out.Master.ListID)
	assert.Equal(t, []string{"399", "777"}, out.SuppressionListIDs)
	require.NotNil(t, out.Suppression)
	assert.Equal(t, "LFX Standard Suppressions - tlf", out.Suppression.Name)
	require.NotNil(t, out.Audience)
	assert.Equal(t, "aud-1", out.Audience.ID)
	assert.Equal(t, int64(1), out.Audience.Version)
	assert.Equal(t, indented(t, out), textOf(t, res))

	calls := f.calls()
	require.Len(t, calls, 1)
	var sent struct {
		Attach map[string]any `json:"attach"`
	}
	require.NoError(t, json.Unmarshal(calls[0].Body, &sent))
	assert.Equal(t, "b-1", sent.Attach["brief_id"])
	assert.Equal(t, "101", sent.Attach["master_list_id"])
	assert.Nil(t, sent.Attach["include_list_ids"])
	assert.Equal(t, []any{"301", "302"}, sent.Attach["suppression_list_ids"])
	assert.Equal(t, edition, sent.Attach["current_registrants_event"])
	assert.Equal(t, []any{"KubeCon Japan 2026"}, sent.Attach["current_registrants_events"])
	assert.Equal(t, "TLF Newsletter subscribers", sent.Attach["inclusion_summary"])
}

func TestAttachIncludeListsAndConflict(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/attach-existing": func(w http.ResponseWriter, _ *http.Request) {
			writeGoaError(w, http.StatusConflict, "a list named LFX Standard Suppressions - tlf is not the standing list")
		},
	})
	f.install(0)

	res, _, err := handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{
		ProjectID: "tlf", BriefID: "b-1", IncludeListIDs: []string{"101", "102"}, Confirm: true,
	})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "failed to attach the lists: conflict: a list named LFX Standard Suppressions - tlf is not the standing list. Do not retry blindly")

	calls := f.calls()
	require.Len(t, calls, 1)
	var sent struct {
		Attach map[string]any `json:"attach"`
	}
	require.NoError(t, json.Unmarshal(calls[0].Body, &sent))
	assert.Nil(t, sent.Attach["master_list_id"])
	assert.Equal(t, []any{"101", "102"}, sent.Attach["include_list_ids"])
}

// TestAttachRefusesABlankIDInsteadOfDroppingIt: a blank suppression id is a standard list the
// lookup could not resolve; dropping it would record an incomplete suppression set.
func TestAttachRefusesABlankIDInsteadOfDroppingIt(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)
	for _, args := range []AttachAudienceListsArgs{
		{ProjectID: "tlf", BriefID: "b-1", MasterListID: "101", SuppressionListIDs: []string{"301", ""}, Confirm: true},
		{ProjectID: "tlf", BriefID: "b-1", IncludeListIDs: []string{"101", " "}},
	} {
		res, _, err := handleAttachAudienceLists(context.Background(), nil, args)
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Contains(t, textOf(t, res), "has a blank entry")
	}
	assert.Empty(t, f.calls())
}

// TestAttachBlankSuppressionMessageNeverSuggestsDroppingIt: a model follows the message, so the
// blank-suppression refusal must say to resolve the list, never to leave it out.
func TestAttachBlankSuppressionMessageNeverSuggestsDroppingIt(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)
	res, _, err := handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{
		ProjectID: "tlf", BriefID: "b-1", MasterListID: "101", SuppressionListIDs: []string{"301", ""}, Confirm: true})
	require.NoError(t, err)
	msg := textOf(t, res)
	assert.Contains(t, msg, "do not attach without it")
	assert.NotContains(t, msg, "deliberately")
	res, _, err = handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{
		ProjectID: "tlf", BriefID: "b-1", IncludeListIDs: []string{"101", ""}})
	require.NoError(t, err)
	assert.NotContains(t, textOf(t, res), "suppression", "an include blank gets its own message")
}

// TestAttachUnconfirmedOnlyWhenTheRequestWasSent: a refused connection never reached the
// service, so it is a plain failure; a timeout after sending is unconfirmed.
func TestAttachUnconfirmedOnlyWhenTheRequestWasSent(t *testing.T) {
	c, err := NewClients(Config{APIURL: "http://127.0.0.1:9", LFXToken: testToken, Timeout: time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	SetClients(c)
	t.Cleanup(func() { SetClients(nil) })
	res, _, err := handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "101", Confirm: true})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "unreachable")
	assert.NotContains(t, textOf(t, res), "not confirmed")

	slow := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/attach-existing": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		},
	})
	slow.install(50 * time.Millisecond)
	res, _, err = handleAttachAudienceLists(context.Background(), nil, AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "101", Confirm: true})
	require.NoError(t, err)
	assert.Contains(t, textOf(t, res), "not confirmed")
}

// TestAttachCancelledBeforeSendingIsAPlainFailure: a call cancelled before the request was
// written did nothing, so it must not be reported as possibly recorded. Whether the request was
// written comes from the transport's own trace, not from the error's shape.
func TestAttachCancelledBeforeSendingIsAPlainFailure(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/attach-existing": func(w http.ResponseWriter, _ *http.Request) {
			t.Error("a pre-cancelled call must not reach the service")
		},
	})
	f.install(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, _, err := handleAttachAudienceLists(ctx, nil, AttachAudienceListsArgs{ProjectID: "tlf", BriefID: "b-1", MasterListID: "101", Confirm: true})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.NotContains(t, textOf(t, res), "not confirmed")
}
