// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

func senderDispatch(t *testing.T, rec *hubspotRec, srvURL, cfg string) (*model.Campaign, error) {
	t.Helper()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srvURL))
	return d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
}

// TestHubSpot_ConfiguredSenderIsWrittenAfterTheSendList (STEP 2B): fromName and replyTo reach the
// draft as HubSpot's v3 `from` object, after the send list, so a refused sender write never
// leaves the draft unaddressed.
func TestHubSpot_ConfiguredSenderIsWrittenAfterTheSendList(t *testing.T) {
	srv, rec := hubspotServer(t)
	_, err := senderDispatch(t, rec, srv.URL, `{"hubspotConfig":{"sourceEmailId":"555","fromName":"Events Team","replyTo":"team@example.org"}}`)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.fromSet["fromName"] != "Events Team" || rec.fromSet["replyTo"] != "team@example.org" {
		t.Fatalf("sender not written as from{fromName, replyTo}: %v", rec.fromSet)
	}
	send, from := slices.Index(rec.patchKinds, "send-list"), slices.Index(rec.patchKinds, "from")
	if send < 0 || from < send {
		t.Errorf("the sender must be written after the send list; PATCH order %v", rec.patchKinds)
	}
}

// TestHubSpot_NoSenderConfiguredWritesNone: every path but the email configuration sends no
// sender, and the clone must keep its source's.
func TestHubSpot_NoSenderConfiguredWritesNone(t *testing.T) {
	srv, rec := hubspotServer(t)
	if _, err := senderDispatch(t, rec, srv.URL, `{"hubspotConfig":{"sourceEmailId":"555"}}`); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if slices.Contains(rec.patchKinds, "from") {
		t.Errorf("no sender configured, but one was written: %v", rec.patchKinds)
	}
}

// TestHubSpot_RefusedSenderIsAWarningNotAFailure: the draft is cloned and addressed, so a refused
// sender write is reported in the job's warnings and the dispatch still succeeds.
func TestHubSpot_RefusedSenderIsAWarningNotAFailure(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.failFrom = true
	camp, err := senderDispatch(t, rec, srv.URL, `{"hubspotConfig":{"sourceEmailId":"555","fromName":"Events Team"}}`)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.Contains(string(camp.Result), "The sender could not be set on the draft") {
		t.Errorf("a refused sender write must reach the job's warnings; result %s", camp.Result)
	}
}

// TestHubSpot_ExpectedAudienceBindsTheDispatch: the email configuration's stage binds the job to
// the audience row it recorded; a different newest audience is refused before anything is created.
func TestHubSpot_ExpectedAudienceBindsTheDispatch(t *testing.T) {
	srv, rec := hubspotServer(t)
	auds := builtHubSpotAudience("26724", nil) // ID "aud-1", version 0
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","expectedAudienceId":"aud-2","expectedAudienceVersion":0}}`))
	if err == nil || !strings.Contains(err.Error(), "audience changed after the email configuration was approved") {
		t.Fatalf("a different audience must be refused, got %v", err)
	}
	if rec.SawClone() {
		t.Fatal("nothing may be created when the audience changed")
	}

	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","expectedAudienceId":"aud-1","expectedAudienceVersion":0}}`)); err != nil {
		t.Fatalf("the recorded audience dispatches: %v", err)
	}
}
