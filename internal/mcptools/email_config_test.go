// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
)

const cfgPath = "/projects/tlf/briefs/0b8c4e0a-1111-4000-8000-000000000001/email-config"
const cfgBrief = "0b8c4e0a-1111-4000-8000-000000000001"

func configBody(status string, version int64) map[string]any {
	return map[string]any{
		"id": "0b8c4e0a-2222-4000-8000-000000000002", "brief_id": cfgBrief, "status": status, "version": version,
		"config": map[string]any{
			"sender":   map[string]any{"from_name": "Events Team", "reply_to": "team@example.org", "provenance": "given"},
			"copy":     map[string]any{"subject": "Join us"},
			"audience": map[string]any{"include_list_ids": []string{"101"}, "include_list_names": []string{"TLF Newsletter"}, "mandatory_suppression_list_ids": []string{"900"}, "mandatory_suppression_list_names": []string{"LF Global Opt-Outs"}, "suppress_current_registrants": false, "extra_exclusions_confirmed": true},
			"footer":   map[string]any{"mode": "keep_template_chrome"},
			"schedule": map[string]any{"send_at": "2026-12-15T09:00:00-08:00", "recorded_only": true},
			"template": map[string]any{"source_email_id": "555", "name": "TLF Newsletter - November"},
		},
		"missing": []map[string]any{{"field": "copy.body_html", "question": "The newsletter needs its body.", "required": true,
			"candidates": []map[string]any{{"id": "x", "label": "X"}}}},
		"warnings": []string{},
		"summary":  []string{"Sender: Events Team", "Schedule: recorded, not applied"},
	}
}

func TestResolveEmailConfigurationSendsOnlyWhatWasStated(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/resolve": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, configBody("draft", 3)) },
	})
	f.install(0)
	name := "Events Team"
	args := EmailConfigInputArgs{ProjectID: "tlf", BriefID: cfgBrief}
	args.Sender = &struct {
		FromName *string `json:"from_name,omitempty" jsonschema:"Sender name recipients see."`
		ReplyTo  *string `json:"reply_to,omitempty" jsonschema:"Reply-to address."`
	}{FromName: &name}

	res, out, err := handleResolveEmailConfiguration(context.Background(), nil, args)
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	assert.Equal(t, int64(3), out.Version)
	require.Len(t, out.Missing, 1)
	assert.Equal(t, "copy.body_html", out.Missing[0].Field)
	assert.Equal(t, []string{"TLF Newsletter (101)"}, out.SendTo)
	assert.Equal(t, []string{"LF Global Opt-Outs (900)"}, out.Mandatory)

	calls := f.calls()
	require.Len(t, calls, 1)
	var body map[string]any
	require.NoError(t, json.Unmarshal(calls[0].Body, &body))
	assert.Equal(t, map[string]any{"sender": map[string]any{"from_name": "Events Team"}}, body,
		"an unstated field is not sent, so the server keeps what was stated before")
}

func TestApproveWithoutConfirmMakesNoRequest(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)
	for _, args := range []ApproveEmailConfigArgs{
		{ProjectID: "tlf", BriefID: cfgBrief, ConfigVersion: 4},
		{ProjectID: "tlf", BriefID: cfgBrief, Confirm: true},
	} {
		res, _, err := handleApproveEmailConfiguration(context.Background(), nil, args)
		require.NoError(t, err)
		assert.True(t, res.IsError)
	}
	assert.Empty(t, f.calls(), "approval is refused locally without confirm and a version")
}

func TestApproveConflictIsReportedNotRetried(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/approve": func(w http.ResponseWriter, _ *http.Request) {
			writeGoaError(w, http.StatusConflict, "this email configuration changed since it was read")
		},
	})
	f.install(0)
	res, _, err := handleApproveEmailConfiguration(context.Background(), nil, ApproveEmailConfigArgs{ProjectID: "tlf", BriefID: cfgBrief, ConfigVersion: 4, Confirm: true})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "changed since it was read")
	assert.Len(t, f.calls(), 1)
}

func TestStageEmailDraftWaitsForTheDraftURLAndWarnings(t *testing.T) {
	jobID := "0b8c4e0a-3333-4000-8000-000000000003"
	polls := 0
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/stage": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusAccepted, map[string]any{"job_id": jobID, "configuration": configBody("staged", 6), "note": "A HubSpot DRAFT is being created."})
		},
		"GET /projects/tlf/jobs/" + jobID: func(w http.ResponseWriter, _ *http.Request) {
			polls++
			if polls == 1 {
				writeJSON(w, 200, map[string]any{"job_id": jobID, "status": "running", "result": []any{}})
				return
			}
			writeJSON(w, 200, map[string]any{"job_id": jobID, "status": "succeeded", "result": []any{map[string]any{
				"platform": "hubspot", "ok": true, "hubspot_url": "https://app.hubspot.com/email/1/edit/999",
				"warnings": []string{"The sender could not be set on the draft"},
			}}})
		},
	})
	f.install(0)

	res, out, err := handleStageEmailDraft(context.Background(), nil, StageEmailDraftArgs{ProjectID: "tlf", BriefID: cfgBrief, ConfigVersion: 5})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	assert.Equal(t, "succeeded", out.JobStatus)
	assert.Equal(t, "https://app.hubspot.com/email/1/edit/999", out.DraftURL)
	assert.Equal(t, []string{"The sender could not be set on the draft"}, out.Warnings)
	assert.Equal(t, "2026-12-15T09:00:00-08:00", out.SendAt)
	assert.Contains(t, out.Note, "DRAFT")
}

// TestGetEmailConfigurationReportsTheStagedJob: after a lost stage answer, reading the
// configuration recovers the job's status and draft URL without a separate job tool.
func TestGetEmailConfigurationReportsTheStagedJob(t *testing.T) {
	jobID := "0b8c4e0a-3333-4000-8000-000000000003"
	body := configBody("staged", 6)
	body["staged_job_id"] = jobID
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET " + cfgPath: func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, body) },
		"GET /projects/tlf/jobs/" + jobID: func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"job_id": jobID, "status": "succeeded", "result": []any{map[string]any{
				"platform": "hubspot", "ok": true, "hubspot_url": "https://app.hubspot.com/email/1/edit/999",
			}}})
		},
	})
	f.install(0)
	res, out, err := handleGetEmailConfiguration(context.Background(), nil, EmailConfigRef{ProjectID: "tlf", BriefID: cfgBrief})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	require.NotNil(t, out.StagedJob)
	assert.Equal(t, "succeeded", out.StagedJob.JobStatus)
	assert.Equal(t, "https://app.hubspot.com/email/1/edit/999", out.StagedJob.DraftURL)
}

func TestReadEmailGuidanceIsTheProcedure(t *testing.T) {
	res, out, err := handleReadEmailGuidance(context.Background(), nil, struct{}{})
	require.NoError(t, err)
	assert.Equal(t, out.Guidance, textOf(t, res))
	for _, must := range []string{"explicit yes", "confirm: true", "Never supply suppressions", "recorded, not applied"} {
		assert.Contains(t, out.Guidance, must)
	}
}

func TestSectionsHTMLEscapesTextAndKeepsHTML(t *testing.T) {
	h, txt, url, btn := "<p>Hello</p>", "a < b", "https://events.example.org/r?a=1&b=2", "Register"
	got := sectionsHTML([]*briefs.EmailCopySection{
		{Type: "rich_text", HTML: &h},
		{Type: "text", Text: &txt},
		{Type: "button", Text: &btn, URL: &url},
		nil,
	})
	assert.Equal(t, `<p>Hello</p><p>a &lt; b</p><p><a href="https://events.example.org/r?a=1&amp;b=2">Register</a></p>`, got)
	assert.False(t, strings.Contains(got, "<script"))
}

func TestGetEmailConfigurationReadsTheCurrentVersion(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET " + cfgPath: func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, configBody("approved", 7)) },
	})
	f.install(0)
	res, out, err := handleGetEmailConfiguration(context.Background(), nil, EmailConfigRef{ProjectID: "tlf", BriefID: cfgBrief})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	assert.Equal(t, int64(7), out.Version)
	assert.Equal(t, "approved", out.Status)
}

func TestResolveSendsClear(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/resolve": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, configBody("draft", 2)) },
	})
	f.install(0)
	_, _, err := handleResolveEmailConfiguration(context.Background(), nil, EmailConfigInputArgs{
		ProjectID: "tlf", BriefID: cfgBrief, Clear: []string{"audience.include_list_names"},
	})
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(f.calls()[0].Body, &body))
	assert.Equal(t, []any{"audience.include_list_names"}, body["clear"])
}

// TestValidateKeepsTheCountReason: an unavailable total reads Exact:false, Count:0; without its
// reason it looks like an empty audience just before approval.
func TestValidateKeepsTheCountReason(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/validate": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"ok": true, "blocking": []string{}, "configuration": configBody("validated", 4),
				"count": map[string]any{"exact": false, "count": 0, "estimate": 0, "reason": "HubSpot did not report the list sizes"}})
		},
	})
	f.install(0)
	_, out, err := handleValidateEmailConfiguration(context.Background(), nil, EmailConfigRef{ProjectID: "tlf", BriefID: cfgBrief})
	require.NoError(t, err)
	assert.False(t, out.CountExact)
	assert.Equal(t, "HubSpot did not report the list sizes", out.CountReason)
	require.NotNil(t, out.CountEstimate)
}

// TestStageEmailDraftATransportFailureIsUnconfirmed: a lost answer may hide a queued job, so it
// is never reported as an ordinary failure, and the model is sent to the stored outcome.
func TestStageEmailDraftATransportFailureIsUnconfirmed(t *testing.T) {
	c, err := NewClients(Config{APIURL: "http://127.0.0.1:9", LFXToken: testToken, Timeout: time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	SetClients(c)
	t.Cleanup(func() { SetClients(nil) })
	res, _, err := handleStageEmailDraft(context.Background(), nil, StageEmailDraftArgs{ProjectID: "tlf", BriefID: "b-1", ConfigVersion: 3})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	msg := textOf(t, res)
	assert.Contains(t, msg, "not confirmed")
	assert.Contains(t, msg, "get_email_configuration")
	assert.Contains(t, msg, "staged_job")
	assert.Contains(t, msg, "staged with no staged_job", "staged alone does not mean queued")
	assert.Contains(t, msg, "validated at a newer version")
	assert.NotContains(t, msg, "get-job", "no such tool on this server")
}

// TestStageEmailDraftAReusedDraftIsAFailure: a job that reused another request's draft never ran
// the dispatcher, so none of the approved configuration was applied.
func TestStageEmailDraftAReusedDraftIsAFailure(t *testing.T) {
	jobID := "0b8c4e0a-4444-4000-8000-000000000004"
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST " + cfgPath + "/stage": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusAccepted, map[string]any{"job_id": jobID, "configuration": configBody("staged", 6), "note": "draft"})
		},
		"GET /projects/tlf/jobs/" + jobID: func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"job_id": jobID, "status": "succeeded", "result": []any{map[string]any{
				"platform": "hubspot", "ok": true, "hubspot_url": "https://app.hubspot.com/email/1/edit/777", "reused": true}}})
		},
	})
	f.install(0)
	res, out, err := handleStageEmailDraft(context.Background(), nil, StageEmailDraftArgs{ProjectID: "tlf", BriefID: cfgBrief, ConfigVersion: 5})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, out.Error, "NOT applied")
}
