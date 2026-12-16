// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

const goodHubSpotCreds = `{"PrivateAppToken":"pat-123"}`

func activeHubSpotConn(creds string) *model.Connection {
	return &model.Connection{
		Provider:             model.ProviderHubSpot,
		AccountID:            "8112310",
		EncryptedCredentials: []byte(creds),
		ProviderConfig:       map[string]string{"portal_id": "8112310"},
		Status:               model.StatusActive,
	}
}

// fakeAudienceReader is an in-memory audienceReader for the dispatcher tests.
type fakeAudienceReader struct {
	auds []*model.CampaignAudience
	err  error
}

func (f fakeAudienceReader) ListAudiences(context.Context, string, string) ([]*model.CampaignAudience, error) {
	return f.auds, f.err
}

// builtHubSpotAudience returns a newest-first list with one BUILT HubSpot audience.
// builtHubSpotAudience stamps BuiltInPortalID with the portal the fake server reports
// (`{"hubId":8112310}`), because Dispatch now refuses a send whose audience cannot be proven to
// belong to the portal it authenticates against. Leaving it empty would make every dispatch test
// exercise the provenance refusal instead of the path it was written for — see
// builtHubSpotAudienceInPortal for the tests that want a different portal on purpose.
func builtHubSpotAudience(masterList string, suppression []string) []*model.CampaignAudience {
	return builtHubSpotAudienceInPortal(masterList, suppression, "8112310")
}

// builtHubSpotAudienceInPortal is the explicit form: an audience built in a NAMED portal, or in
// none at all when portalID is empty.
func builtHubSpotAudienceInPortal(masterList string, suppression []string, portalID string) []*model.CampaignAudience {
	raw, _ := json.Marshal(suppression)
	return []*model.CampaignAudience{{
		ID: "aud-1", Platform: model.ProviderHubSpot, Status: model.AudienceBuilt,
		PlatformMasterListID: masterList, SuppressionListIDs: raw,
		BuiltInPortalID: portalID,
	}}
}

// hubspotServer fakes the HubSpot API for the clone + set-send-list + content flow.
//
// The draft it serves is a DRAG_AND_DROP email, because that is what every template in the LF
// portal is: a `content.flexAreas` layout tree naming module ids, beside a `content.widgets` map
// holding the modules themselves. The fake models the two HubSpot behaviours a simpler stub hid,
// and which together produced a staged email with nothing inside it at all:
//
//   - Content is AUTHORITATIVE, not merged. A content PATCH REPLACES the widget map, so a payload
//     naming two widgets of a 33-widget draft leaves a draft holding two widgets. `Dropped()`
//     reports what a payload discarded, and the client is expected to discard nothing.
//   - Reading order lives in flexAreas and nowhere else. The widget map is a JSON object with no
//     order of its own, so a fake serving widgets alone could not tell a caller that reads the
//     layout from one that iterates the map at random.
//
// It is STATEFUL: a reader sees the effect of an earlier write, which is what makes write ORDER
// observable — the whole claim of the content-vs-tagging test.
//
// hubspotRec captures what the fake server saw. Every field is written by the HANDLER goroutine
// and read by the TEST goroutine, so all access is mutex-guarded: httptest.Server.Close only
// synchronizes at the deferred Close, which runs AFTER the assertions (same guard as
// meta_test.go).
type hubspotRec struct {
	mu sync.Mutex
	// failSubject makes the subject PATCH answer 400, as a rejected subject write would.
	failSubject bool
	// failFrom makes the sender PATCH answer 400; fromSet is the last sender PATCH's `from`;
	// patchKinds is every draft PATCH in order ("send-list", "subject", "from", "content").
	failFrom   bool
	fromSet    map[string]any
	patchKinds []string
	// standing, when set, is the project's standing standard suppression list the fake portal
	// holds: its id, found by a search for its name, and its filter, read back by GetList.
	standingID     string
	standingName   string
	standingFilter json.RawMessage
	listSearches   int
	// searchMisses makes the list search never find the standing list (index lag, a rename).
	searchMisses bool
	// sendListFilters are the filters GetList returns for other lists (the send lists).
	sendListFilters map[string]json.RawMessage
	// listReads counts GetList calls per list id; missingLists answer 404; staticLists answer as
	// MANUAL lists with no filterBranch.
	listReads    map[string]int
	missingLists map[string]bool
	staticLists  map[string]bool
	sendListBody map[string]any
	sawClone     bool
	sawSendList  bool
	// tokenInfoCalls counts hits on the token-info endpoint. Dispatch must make exactly ONE:
	// the cross-portal guard verifies the portal and RETURNS it for the provenance stamp, so a
	// second call would be the duplicate that regression removed.
	tokenInfoCalls int
	taggedHTML     string
	subjectSet     string
	bodyHTMLSet    string
	// widgets is content.widgets as the draft currently holds it: module id -> the whole module
	// object, body and scaffolding included. Seeded by seed(), then REPLACED by every content
	// PATCH, exactly as HubSpot treats it.
	widgets map[string]map[string]any
	// layout is the reading order content.flexAreas places the module ids in.
	layout []string
	// onlyEmptyWidget makes the draft's SINGLE rich-text block empty -- the most unambiguous
	// shape there is, and the one an operator most expects the generated body to fill.
	onlyEmptyWidget bool
	// imageWidget adds a header IMAGE module above the rich-text block -- the ordinary template
	// shape. It has a body object but no `html` key, so counting object-bodied modules reported
	// two blocks and the body write silently no-opped.
	imageWidget bool
	// abVariantFails makes the ab-test/create-variation endpoint return 429, exercising the
	// best-effort contract: a failed variant must not fail the dispatch.
	abVariantFails bool
	// abVariantRefused makes ab-test/create-variation answer a DEFINITE 400 (nothing created),
	// where abVariantFails's 429 is ambiguous (hubspot.IsUnconfirmed). createVariationCalls
	// counts the creation requests.
	abVariantRefused     bool
	createVariationCalls int
	// variantContentFails makes a content write to the variant (id "998") answer 500: the
	// variant exists but could not be finished.
	variantContentFails bool
	// sawCreateVariation / createVariationBody / variantWidgets record what the fake variant
	// (id "998") saw, independent of the clone's own rec state above.
	sawCreateVariation  bool
	createVariationBody map[string]any
	variantWidgets      map[string]map[string]any
	variantLayout       []string
	variantTaggedHTML   string
	variantSubjectSet   string
	variantBodyHTMLSet  string
	variantPreviewText  string
	// sourceEmailType is the `type` the fake reports for the SOURCE email (id "555") on a plain
	// GET /marketing/v3/emails/555 -- the read PreflightCreate makes. Empty omits the key, the
	// shape the pre-check must fail open on. sourceEmailStatus, when non-zero, makes that GET
	// answer with the status and no body instead (a lookup failure). sourceEmailGets counts the
	// GETs, because "the pre-check made no HubSpot call" is itself a behaviour worth pinning.
	sourceEmailType   string
	sourceEmailStatus int
	sourceEmailGets   int
	// sourceEmailTo is the `to` object the fake reports on that same GET: the source email's
	// lists and the two recipient settings beside them. Nil omits the key, the shape of an email
	// that states no settings.
	sourceEmailTo map[string]any
	// sendListAnswer, when set, is the body the fake answers the send-list PATCH with, in place
	// of the bare draft: a portal that reports the recipient settings it ended up with.
	sendListAnswer string
	// fileUploads are the file names POSTed to the file manager, in order; fileUploadFails makes
	// that route answer 500, as a file manager that refuses the upload would.
	fileUploads     []string
	fileUploadFails bool
}

// FileUploads is what reached the fake file manager, in order.
func (r *hubspotRec) FileUploads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.fileUploads...)
}

// richModule is a rich-text drag-and-drop module: a body carrying `html`, plus the scaffolding
// a placed module needs. The scaffolding is here so that a write which dropped it would be
// visible — sending a bare `{body:{html}}` for a placed module is what made HubSpot discard the
// two widgets the old client did name.
func richModule(html string) map[string]any {
	return map[string]any{
		"path":           "@hubspot/rich_text",
		"module_id":      1,
		"schema_version": 2,
		"hs_wrapper_css": map[string]any{"padding-top": "10px"},
		"body":           map[string]any{"html": html},
	}
}

// seed builds the draft the flags describe, once, on first access. Callers hold the lock.
func (r *hubspotRec) seed() {
	if r.widgets != nil {
		return
	}
	body1 := `<a href="https://events.lfx.dev/reg">Register</a>`
	if r.onlyEmptyWidget {
		body1 = "   "
	}
	r.widgets = map[string]map[string]any{"module_1": richModule(body1)}
	r.layout = []string{"module_1"}

	if r.imageWidget {
		r.widgets["module_hdr"] = map[string]any{
			"path":      "@hubspot/email/dnd/image",
			"module_id": 2,
			"body":      map[string]any{"src": "https://img.example/logo.png", "alt": "logo"},
		}
		r.layout = append([]string{"module_hdr"}, r.layout...)
	}
	// A template-level module the layout does not place, and which is not rich text at all. The
	// real template's preview_text is exactly this, and it was the ONE widget that survived the
	// destructive write — so a fixture without it cannot tell "everything survived" from
	// "everything unplaced was lost".
	r.widgets["preview_text"] = map[string]any{"body": map[string]any{"value": "See you there"}}
}

// variantDraftPayload renders the fake variant email's (id "998") draft: one placed rich-text
// block, mirroring the clone's own seed shape closely enough for applyEmailContent to have
// somewhere to write.
func (r *hubspotRec) variantDraftPayload() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.variantWidgets == nil {
		r.variantWidgets = map[string]map[string]any{"module_v1": richModule("<p>variant template body</p>")}
	}
	if r.variantLayout == nil {
		r.variantLayout = []string{"module_v1"}
	}
	// One section per placed widget, as draftPayload renders the clone: a variant copied from a
	// newsletter clone keeps its header and footer sections apart from the content between them.
	sections := make([]any, 0, len(r.variantLayout))
	for _, id := range r.variantLayout {
		sections = append(sections, map[string]any{
			"id":      "section_" + id,
			"columns": []any{map[string]any{"id": "column_" + id, "width": 12, "widgets": []string{id}}},
		})
	}
	content := map[string]any{
		"templatePath":  "@hubspot/email/dnd/Start_from_scratch.html",
		"styleSettings": map[string]any{"backgroundColor": "#ffffff"},
		"flexAreas":     map[string]any{"main": map[string]any{"boxed": true, "sections": sections}},
		"widgets":       r.variantWidgets,
	}
	payload, _ := json.Marshal(map[string]any{
		"id":                "998",
		"emailTemplateMode": "DRAG_AND_DROP",
		"content":           content,
	})
	return payload
}

// applyVariantContent replays a content PATCH against the fake variant email (id "998"), mirroring
// applyContent's classification but keeping the variant's captures separate from the clone's.
func (r *hubspotRec) applyVariantContent(raw string, content map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.variantWidgets == nil {
		r.variantWidgets = map[string]map[string]any{"module_v1": richModule("<p>variant template body</p>")}
	}
	before := map[string]string{}
	for key, w := range r.variantWidgets {
		body, _ := w["body"].(map[string]any)
		if html, ok := body["html"].(string); ok {
			before[key] = html
		}
	}
	submitted, _ := content["widgets"].(map[string]any)
	next := make(map[string]map[string]any, len(submitted))
	for key, v := range submitted {
		wm, _ := v.(map[string]any)
		next[key] = wm
	}
	r.variantWidgets = next
	// Same staleness fix as applyContent: a full rebuild submits its own flexAreas, so later
	// GETs must echo the widget ids THIS patch actually placed.
	if placed := flexAreaWidgetIDs(content["flexAreas"]); placed != nil {
		r.variantLayout = placed
	}
	for key, w := range r.variantWidgets {
		body, _ := w["body"].(map[string]any)
		html, _ := body["html"].(string)
		if before[key] == html {
			continue
		}
		if strings.Contains(html, "utm_") {
			r.variantTaggedHTML = raw
			continue
		}
		// Same reasoning as applyContent: only "staging_body" is the caller's generated body.
		if key != "staging_body" {
			continue
		}
		r.variantBodyHTMLSet = html
	}
	if body, _ := r.variantWidgets["preview_text"]["body"].(map[string]any); body != nil {
		r.variantPreviewText = fmt.Sprint(body["value"])
	}
}

// copyWidgets deep-copies a widget map through JSON, so a later PATCH against the copy cannot
// reach into the original's nested maps.
func copyWidgets(widgets map[string]map[string]any) map[string]map[string]any {
	if widgets == nil {
		return nil
	}
	raw, _ := json.Marshal(widgets)
	var out map[string]map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// variantDraftState is the fake variant as it stands: the keys its layout places and its
// rich-text bodies, the counterpart of draftState for the clone.
func (r *hubspotRec) variantDraftState() ([]string, map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	bodies := make(map[string]string, len(r.variantWidgets))
	for key, w := range r.variantWidgets {
		body, _ := w["body"].(map[string]any)
		if html, ok := body["html"].(string); ok {
			bodies[key] = html
		}
	}
	return append([]string(nil), r.variantLayout...), bodies
}

// SawCreateVariation / CreateVariationBody / VariantTaggedHTML / VariantBodyHTML /
// VariantSubject read the variant captures under the lock.
func (r *hubspotRec) SawCreateVariation() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sawCreateVariation
}
func (r *hubspotRec) CreateVariationBody() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createVariationBody
}
func (r *hubspotRec) VariantTaggedHTML() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.variantTaggedHTML
}
func (r *hubspotRec) VariantBodyHTML() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.variantBodyHTMLSet
}
func (r *hubspotRec) VariantSubject() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.variantSubjectSet
}
func (r *hubspotRec) VariantPreviewText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.variantPreviewText
}

func (r *hubspotRec) markClone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sawClone = true
}

func (r *hubspotRec) markSendList(body map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sawSendList = true
	r.sendListBody = body
}

// markSubject records a PATCH that set the draft's subject (LFXV2-2775 content apply).
func (r *hubspotRec) markSubject(v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subjectSet = v
}

// draftPayload renders the draft as the GET .../draft response.
func (r *hubspotRec) draftPayload() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seed()
	sections := make([]any, 0, len(r.layout))
	for _, id := range r.layout {
		sections = append(sections, map[string]any{
			"id":      "section_" + id,
			"columns": []any{map[string]any{"id": "column_" + id, "width": 12, "widgets": []string{id}}},
		})
	}
	content := map[string]any{
		"templatePath":  "@hubspot/email/dnd/Start_from_scratch.html",
		"styleSettings": map[string]any{"backgroundColor": "#ffffff"},
		"flexAreas":     map[string]any{"main": map[string]any{"boxed": true, "sections": sections}},
		"widgets":       r.widgets,
	}
	mode := "DRAG_AND_DROP"
	payload, _ := json.Marshal(map[string]any{
		"id":                "999",
		"emailTemplateMode": mode,
		"content":           content,
	})
	return payload
}

// applyContent replays a content PATCH the way HubSpot does: the submitted content REPLACES the
// draft's, and what it did not name is gone. It then classifies the write by what changed — a
// tagged body carries utm_ parameters, a freshly applied one does not — since the content apply
// and the UTM tagger PATCH the same path.
func (r *hubspotRec) applyContent(raw string, content map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seed()

	before := r.richBodies()
	submitted, _ := content["widgets"].(map[string]any)
	next := make(map[string]map[string]any, len(submitted))
	for key, v := range submitted {
		wm, _ := v.(map[string]any)
		next[key] = wm
	}
	r.widgets = next
	// A full content rebuild submits its own flexAreas, not the seeded r.layout, so later GETs
	// must echo the widget ids THIS patch actually placed — otherwise draftPayload() keeps
	// rendering the stale seeded layout and verifyContentSaved sees widgets nothing references.
	if placed := flexAreaWidgetIDs(content["flexAreas"]); placed != nil {
		r.layout = placed
	}

	for key, html := range r.richBodies() {
		if before[key] == html {
			continue
		}
		if strings.Contains(html, "utm_") {
			r.taggedHTML = raw
			continue
		}
		// A full content rebuild replaces the ENTIRE widget tree in one PATCH, so several
		// widgets look "changed" at once (the body, the footer, the sponsor header) — only
		// "staging_body" (see content.go's addBodySection) is the caller's GENERATED body; the
		// rest are the rebuild's own fixed furniture and must not overwrite that capture.
		if key != "staging_body" {
			continue
		}
		r.bodyHTMLSet = html
	}
}

// flexAreaWidgetIDs flattens a submitted content.flexAreas value into the widget ids it places,
// in section/column reading order, or nil if the value isn't a flexAreas-shaped map (e.g. a
// send-list or subject-only PATCH, which carries no flexAreas at all).
func flexAreaWidgetIDs(flex any) []string {
	areas, ok := flex.(map[string]any)
	if !ok {
		return nil
	}
	var ids []string
	for _, area := range areas {
		areaMap, _ := area.(map[string]any)
		sections, _ := areaMap["sections"].([]any)
		for _, sec := range sections {
			secMap, _ := sec.(map[string]any)
			cols, _ := secMap["columns"].([]any)
			for _, col := range cols {
				colMap, _ := col.(map[string]any)
				widgets, _ := colMap["widgets"].([]any)
				for _, w := range widgets {
					if id, ok := w.(string); ok {
						ids = append(ids, id)
					}
				}
			}
		}
	}
	return ids
}

// richBodies is the draft's rich-text bodies keyed by module id. Callers hold the lock.
func (r *hubspotRec) richBodies() map[string]string {
	out := make(map[string]string, len(r.widgets))
	for key, w := range r.widgets {
		body, _ := w["body"].(map[string]any)
		if html, ok := body["html"].(string); ok {
			out[key] = html
		}
	}
	return out
}

// snapshotContent is the subject and the body html the content apply wrote.
func (r *hubspotRec) snapshotContent() (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.subjectSet, r.bodyHTMLSet
}

// SawClone / SawSendList / SendListBody / TaggedHTML read the captures under the lock.
func (r *hubspotRec) SawClone() bool    { r.mu.Lock(); defer r.mu.Unlock(); return r.sawClone }
func (r *hubspotRec) SawSendList() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.sawSendList }
func (r *hubspotRec) SendListBody() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sendListBody
}
func (r *hubspotRec) TaggedHTML() string { r.mu.Lock(); defer r.mu.Unlock(); return r.taggedHTML }

// SourceEmailGets is how many times the source-email read (PreflightCreate) reached the fake.
func (r *hubspotRec) SourceEmailGets() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sourceEmailGets
}

func hubspotServer(t *testing.T) (*httptest.Server, *hubspotRec) {
	t.Helper()
	rec := &hubspotRec{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/crm/v3/lists/search":
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec.mu.Lock()
			rec.listSearches++
			lists := []map[string]any{}
			if rec.standingID != "" && body.Query == rec.standingName && !rec.searchMisses {
				lists = append(lists, map[string]any{"listId": rec.standingID, "name": rec.standingName, "objectTypeId": "0-1"})
			}
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"lists": lists, "hasMore": false})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/crm/v3/lists/"):
			rec.mu.Lock()
			id, name, filter := rec.standingID, rec.standingName, rec.standingFilter
			asked := strings.TrimPrefix(r.URL.Path, "/crm/v3/lists/")
			sendFilter, isSend := rec.sendListFilters[asked]
			rec.mu.Unlock()
			rec.mu.Lock()
			if rec.listReads == nil {
				rec.listReads = map[string]int{}
			}
			rec.listReads[asked]++
			missing, static := rec.missingLists[asked], rec.staticLists[asked]
			rec.mu.Unlock()
			if missing {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if static {
				_ = json.NewEncoder(w).Encode(map[string]any{"list": map[string]any{
					"listId": asked, "name": "static " + asked, "objectTypeId": "0-1", "processingType": "MANUAL"}})
				return
			}
			switch {
			case isSend:
				id, name, filter = asked, "send list "+asked, sendFilter
			case asked != id || id == "":
				// Any other list exists, named for its id, with an empty union filter.
				id, name, filter = asked, "list "+asked, json.RawMessage(`{"filterBranchType":"OR","filterBranches":[],"filters":[]}`)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": map[string]any{
				"listId": id, "name": name, "objectTypeId": "0-1", "processingType": "DYNAMIC", "filterBranch": filter}})
		case r.Method == http.MethodPost && r.URL.Path == hubSpotTokenInfoPath:
			rec.mu.Lock()
			rec.tokenInfoCalls++
			rec.mu.Unlock()
			// The provenance lookup Dispatch makes before it creates anything: the portal
			// the TOKEN authenticates against, which is what gets recorded in Result.
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone":
			rec.markClone()
			_, _ = io.WriteString(w, `{"id":"999","name":"KubeCon NA 2026 — brief-1","state":"DRAFT"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/files/v3/files":
			// The file manager: records the file's name and answers with where it is hosted.
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				t.Errorf("file upload is not multipart: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, header, err := r.FormFile("file")
			if err != nil {
				t.Errorf("file upload carries no file part: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.mu.Lock()
			rec.fileUploads = append(rec.fileUploads, header.Filename)
			fails := rec.fileUploadFails
			rec.mu.Unlock()
			if fails {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"status":"error","message":"file manager unavailable"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-1", "url": "https://f.example/hubfs/email-staging/" + header.Filename})
		case r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/ab-test/create-variation":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			rec.mu.Lock()
			rec.sawCreateVariation = true
			rec.createVariationCalls++
			rec.createVariationBody = body
			fails := rec.abVariantFails
			refused := rec.abVariantRefused
			if refused {
				rec.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"status":"error","message":"this email cannot have a variation"}`)
				return
			}
			if !fails {
				// HubSpot makes the variant as a copy of the parent as it stands: the clone's
				// widgets and layout after its own content apply, chrome included.
				rec.variantWidgets, rec.variantLayout = copyWidgets(rec.widgets), append([]string(nil), rec.layout...)
			}
			rec.mu.Unlock()
			if fails {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"id":"998","name":"KubeCon NA 2026 — brief-1 - Variant B","state":"DRAFT_AB_VARIANT"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/marketing/v3/emails/555":
			// The EXACT path (no /draft suffix): this is the source-email read PreflightCreate
			// makes, which the generic draft cases below must not be able to answer.
			rec.mu.Lock()
			rec.sourceEmailGets++
			emailType, status, to := rec.sourceEmailType, rec.sourceEmailStatus, rec.sourceEmailTo
			rec.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			email := map[string]any{"id": "555", "name": "Template"}
			if emailType != "" {
				email["type"] = emailType
			}
			if to != nil {
				email["to"] = to
			}
			_ = json.NewEncoder(w).Encode(email)
		case r.Method == http.MethodGet && r.URL.Path == "/marketing/v3/emails/998/draft":
			_, _ = w.Write(rec.variantDraftPayload())
		case r.Method == http.MethodPatch && r.URL.Path == "/marketing/v3/emails/998/draft":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			rec.mu.Lock()
			contentFails := rec.variantContentFails
			rec.mu.Unlock()
			if contentFails && body["content"] != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"message":"internal error"}`)
				return
			}
			switch {
			case body["content"] != nil:
				content, _ := body["content"].(map[string]any)
				rec.applyVariantContent(string(raw), content)
			case body["subject"] != nil:
				rec.mu.Lock()
				rec.variantSubjectSet = fmt.Sprint(body["subject"])
				rec.mu.Unlock()
			}
			_, _ = io.WriteString(w, `{"id":"998","name":"KubeCon NA 2026 — brief-1 - Variant B","state":"DRAFT_AB_VARIANT"}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/marketing/v3/emails/") && strings.HasSuffix(r.URL.Path, "/draft"):
			_, _ = w.Write(rec.draftPayload())
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/marketing/v3/emails/") && strings.HasSuffix(r.URL.Path, "/draft"):
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			// The send-list PATCH, the subject PATCH and the content PATCHes hit the same path;
			// tell them apart by which key the payload carries rather than by call order.
			rec.mu.Lock()
			switch {
			case body["content"] != nil:
				rec.patchKinds = append(rec.patchKinds, "content")
			case body["subject"] != nil:
				rec.patchKinds = append(rec.patchKinds, "subject")
			case body["from"] != nil:
				rec.patchKinds = append(rec.patchKinds, "from")
			default:
				rec.patchKinds = append(rec.patchKinds, "send-list")
			}
			rec.mu.Unlock()
			switch {
			case body["from"] != nil && body["subject"] == nil && body["content"] == nil:
				if rec.failFrom {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":"error","message":"rejected"}`)
					return
				}
				rec.mu.Lock()
				rec.fromSet, _ = body["from"].(map[string]any)
				rec.mu.Unlock()
			case body["content"] != nil:
				content, _ := body["content"].(map[string]any)
				rec.applyContent(string(raw), content)
			case body["subject"] != nil:
				if rec.failSubject {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":"error","message":"rejected"}`)
					return
				}
				rec.markSubject(fmt.Sprint(body["subject"]))
			default:
				rec.markSendList(body)
				rec.mu.Lock()
				answer := rec.sendListAnswer
				rec.mu.Unlock()
				if answer != "" {
					_, _ = io.WriteString(w, answer)
					return
				}
			}
			_, _ = io.WriteString(w, `{"id":"999","name":"KubeCon NA 2026 — brief-1","state":"DRAFT"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// ---- pre-create paths: must release the claim -----------------------------

// hubSpotTokenInfoPath mirrors the platform client's private-apps token-info endpoint.
// Duplicated rather than exported: these tests assert the wire path this dispatcher
// actually causes, and reading the constant from the package under test would make
// that assertion vacuous.
const hubSpotTokenInfoPath = "/oauth/v2/private-apps/get/access-token-info"

func TestHubSpot_PreCreateErrorsReleaseClaim(t *testing.T) {
	builtAuds := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)
	cases := map[string]struct {
		repo   connReader
		enc    domain.Encryptor
		aud    audienceReader
		config json.RawMessage
	}{
		"missing connection":     {fakeConnReader{err: domain.ErrNotFound}, identityEncryptor{}, builtAuds, cfg},
		"decrypt fails":          {fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, errEncryptor{}, builtAuds, cfg},
		"incomplete credentials": {fakeConnReader{conn: activeHubSpotConn(`{"PrivateAppToken":""}`)}, identityEncryptor{}, builtAuds, cfg},
		"inactive connection":    {fakeConnReader{conn: &model.Connection{Provider: model.ProviderHubSpot, AccountID: "1", EncryptedCredentials: []byte(goodHubSpotCreds), Status: model.StatusInactive}}, identityEncryptor{}, builtAuds, cfg},
		"missing sourceEmailId":  {fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, builtAuds, json.RawMessage(`{"hubspotConfig":{}}`)},
		"no audience":            {fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: nil}, cfg},
		"audience not built":     {fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: []*model.CampaignAudience{{Platform: model.ProviderHubSpot, Status: model.AudienceBuilding}}}, cfg},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := NewHubSpotDispatcher(tc.repo, tc.enc, tc.aud)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, tc.config)
			if err == nil {
				t.Fatalf("%s: expected a pre-create error", name)
			}
			if camp != nil {
				t.Errorf("%s: a pre-create failure must return a nil campaign (claim released), got %+v", name, camp)
			}
			var nuc interface{ NoUpstreamCreate() bool }
			if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Errorf("%s: a pre-create failure must be NoUpstreamCreate (claim released), got %T: %v", name, err, err)
			}
		})
	}
}

// TestHubSpot_DispatchClonesAndSetsSendList drives the happy path: clone the template + set the
// send list to the built audience's master list + suppression ids, and map the cloned email to
// the campaign.
func TestHubSpot_DispatchClonesAndSetsSendList(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"9001", "9002"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp == nil || camp.PlatformCampaignID != "999" {
		t.Fatalf("adapter must map the cloned email id, got %+v", camp)
	}
	if camp.Status != campaignStatusCreated {
		t.Errorf("status = %q, want %q", camp.Status, campaignStatusCreated)
	}
	if len(camp.Result) == 0 {
		t.Error("result blob should be populated with the cloned email")
	}
	// The portal the TOKEN authenticates against, recorded at create time. Without it the row
	// cannot say which portal its bare-numeric email id means, and ReadMetrics — which refuses
	// rather than guessing — can never read this campaign again.
	var blob struct {
		PortalID string `json:"portalId"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil {
		t.Fatalf("result blob is not valid JSON: %v", err)
	}
	if blob.PortalID != "8112310" {
		t.Errorf("result portalId = %q, want the portal the token resolves to (8112310)", blob.PortalID)
	}
	if !rec.SawClone() || !rec.SawSendList() {
		t.Fatalf("expected both a clone (%v) and a set-send-list (%v) call", rec.SawClone(), rec.SawSendList())
	}
	// The master list id must reach the send-list payload (the field name is the client's, so
	// assert the value is present somewhere in the recorded body).
	body, _ := json.Marshal(rec.SendListBody())
	if !strings.Contains(string(body), "26724") {
		t.Errorf("send-list payload must carry the audience master list id 26724, got %s", body)
	}
}

// TestHubSpot_ResultBlobCarriesTheClonedEmailAppURL guards the only seam that gets the cloned
// email's human-facing edit link out to a caller polling the job: campaignFromHubSpot restates
// hubspot.Email.AppURL (tagged json:"-" and so silent on its own) under the real JSON key
// "hubspotUrl" in the persisted Result blob. internal/service's hubspotURLFromResult reads that
// same key back out; nothing here proves that side, but a rename of either key would otherwise
// go uncaught by every other test in this suite, which only checks portalId.
func TestHubSpot_ResultBlobCarriesTheClonedEmailAppURL(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"9001", "9002"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	var blob struct {
		HubspotURL string `json:"hubspotUrl"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil {
		t.Fatalf("result blob is not valid JSON: %v", err)
	}
	if !strings.Contains(blob.HubspotURL, "/edit/999") {
		t.Errorf("result hubspotUrl = %q, want the cloned email's (id 999) edit link", blob.HubspotURL)
	}
}

// TestHubSpot_AppliesGeneratedContent: subject and body from the config reach the draft, and the
// body is written BEFORE the UTM tagger so the tags survive (LFXV2-2775).
func TestHubSpot_AppliesGeneratedContent(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","subject":"Three days in Amsterdam","bodyHtml":"<p>Join us</p><a href=\"https://events.lfx.dev/reg\">Register</a>"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	// Recorded, so a send workflow can tell a draft carrying its own copy from one still holding
	// the template's.
	if !resultContentStaged(t, camp) {
		t.Error("result contentStaged = false, want true once the subject and body both landed")
	}

	subject, body := rec.snapshotContent()
	if subject != "Three days in Amsterdam" {
		t.Errorf("subject = %q, want the generated subject", subject)
	}
	if !strings.Contains(body, "Join us") {
		t.Errorf("body = %q, want the generated body", body)
	}

	// ORDER is the claim, not merely that both ran: the tagger rewrites the body's links, so a
	// body written afterwards would discard every utm_ parameter it had just added.
	tagged := rec.TaggedHTML()
	if !strings.Contains(tagged, "utm_") {
		t.Errorf("the tagger must run AFTER the body is applied, so the final draft carries utm parameters; got %q", tagged)
	}
	if !strings.Contains(tagged, "Join us") {
		t.Errorf("the tagged html must be the GENERATED body, not the template's; got %q", tagged)
	}
}

// A template whose ONLY rich-text block is empty must still receive the generated body.
//
// It is the most unambiguous shape there is -- one block, nothing to overwrite -- and it was the
// one case the guard refused: GetEmailHTMLWidgets omitted empty bodies, so `total` was 1 while the
// writable map was empty, leaving the widget unaddressable. Every rich-text widget is now
// returned, empty included, and the caller decides.
func TestHubSpot_SingleEmptyWidgetReceivesTheBody(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.onlyEmptyWidget = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","subject":"Three days in Amsterdam","bodyHtml":"<p>Join us</p>"}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if _, body := rec.snapshotContent(); !strings.Contains(body, "Join us") {
		t.Errorf("body = %q, want the generated body written into the single empty rich-text block", body)
	}
}

// A header IMAGE beside the rich-text block must NOT count as a second widget.
//
// This is the ordinary template shape, and it was silently broken: an image module decodes into
// `struct{ HTML string }` perfectly happily with HTML empty, so counting object-bodied modules
// reported two widgets, the single-widget guard declined, and the generated body was never
// written -- with only an info log to say so. The fix identifies a rich-text widget by the
// PRESENCE of the `html` key, which an image body does not carry.
//
// The inverse of TestHubSpot_EmptySecondWidgetKeepsItsBody: that one pins an undercount, this one
// an overcount, and the same key check has to answer both.
func TestHubSpot_HeaderImageDoesNotBlockTheBodyWrite(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.imageWidget = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","subject":"Three days in Amsterdam","bodyHtml":"<p>Join us</p>"}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	_, body := rec.snapshotContent()
	if !strings.Contains(body, "Join us") {
		t.Errorf("body = %q, want the generated body written despite a header image module", body)
	}
}

// TestHubSpot_ContentAbsentLeavesTemplateCopy: omitting subject/bodyHtml must change nothing —
// this is every campaign that predates LFXV2-2775.
func TestHubSpot_ContentAbsentLeavesTemplateCopy(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if resultContentStaged(t, camp) {
		t.Error("result contentStaged = true, but the draft keeps the template's copy")
	}
	// No copy was supplied, so keeping the template's is the request, not a failure to warn about.
	if w := resultWarnings(t, camp); slices.Contains(w, generatedCopyNotWrittenWarning) {
		t.Errorf("Warnings = %v, want no generated-copy warning when no copy was supplied", w)
	}

	subject, body := rec.snapshotContent()
	if subject != "" {
		t.Errorf("no subject was configured, so none may be PATCHed; got %q", subject)
	}
	if body != "" {
		t.Errorf("no body was configured, so the template's body must be left alone; got %q", body)
	}
}

// TestHubSpot_StagesWithoutEventName: email staging must proceed even when the brief has no
// eventName (unlike the ad adapters, which require it). The clone name falls back to the event
// slug / brief id.
func TestHubSpot_StagesWithoutEventName(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	// A brief whose details carry NO eventName (only a url).
	brief := &model.CampaignBrief{ID: "brief-2", ProjectID: "cncf", EventSlug: "kubecon-na-2026", URL: "https://events.example/kc"}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), brief, model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("staging must succeed without an eventName: %v", err)
	}
	if camp == nil || camp.PlatformCampaignID != "999" || !rec.SawClone() {
		t.Fatalf("expected a cloned email, got %+v (sawClone=%v)", camp, rec.SawClone())
	}
}

// TestHubSpot_MasterInSuppressionRefusedBeforeClone: when the audience master list is also in its
// suppression set (which would exclude the whole audience), the dispatcher must refuse BEFORE any
// HubSpot call — otherwise the clone would be created and then orphaned when SetSendList rejects.
func TestHubSpot_MasterInSuppressionRefusedBeforeClone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		t.Errorf("no HubSpot call should happen when master is in the suppression set: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"26724"})} // master also suppressed
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil {
		t.Fatal("a master-in-suppression audience must be refused")
	}
	if camp != nil {
		t.Errorf("a pre-clone refusal must return a nil campaign (nothing created), got %+v", camp)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a pre-clone conflict must be NoUpstreamCreate (claim released), got %T: %v", err, err)
	}
}

// TestHubSpot_DispatchSendsToEveryIncludeList: an audience attached from several existing lists
// (include_list_ids) sends to ALL of them, in order, not just the first one its
// platform_master_list_id holds. Dropping the rest would stage an email to a subset of the
// audience the brief records, and nothing downstream would notice.
func TestHubSpot_DispatchSendsToEveryIncludeList(t *testing.T) {
	srv, rec := hubspotServer(t)
	auds := builtHubSpotAudience("26724", []string{"9001"})
	auds[0].IncludeListIDs = json.RawMessage(`["26724","26725","26726"]`)
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	to, _ := rec.SendListBody()["to"].(map[string]any)
	ils, _ := to["contactIlsLists"].(map[string]any)
	inc, _ := ils["include"].([]any)
	want := []any{"26724", "26725", "26726"}
	if len(inc) != len(want) {
		t.Fatalf("send-list include = %v, want %v", inc, want)
	}
	for i := range want {
		if inc[i] != want[i] {
			t.Errorf("send-list include[%d] = %v, want %v (full: %v)", i, inc[i], want[i], inc)
		}
	}
	exc, _ := ils["exclude"].([]any)
	if len(exc) != 1 || exc[0] != "9001" {
		t.Errorf("send-list exclude = %v, want [9001]", exc)
	}
}

// TestHubSpot_IncludeListInSuppressionRefusedBeforeClone: the pre-clone overlap check covers every
// include list, not only the master. A later include that is also suppressed would drop that
// whole list from the send, and finding it after CloneEmail would orphan a draft.
func TestHubSpot_IncludeListInSuppressionRefusedBeforeClone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		t.Errorf("no HubSpot call should happen when an include list is suppressed: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	auds := builtHubSpotAudience("26724", []string{"26726"})
	auds[0].IncludeListIDs = json.RawMessage(`["26724","26725","26726"]`)
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil {
		t.Fatal("an include-list-in-suppression audience must be refused")
	}
	if camp != nil {
		t.Errorf("a pre-clone refusal must return a nil campaign, got %+v", camp)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a pre-clone conflict must be NoUpstreamCreate (claim released), got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "26726") {
		t.Errorf("the error should name the conflicting list, got: %v", err)
	}
}

// TestHubSpot_CloneUnconfirmedRetainsClaim: a clone that returns 2xx with no id (UNCONFIRMED —
// a draft may exist) must retain the claim (non-nil name-only partial) with an UNCONFIRMED error.
func TestHubSpot_CloneUnconfirmedRetainsClaim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Answer token-info with the audience's portal, so the cross-portal guard passes and
		// this test reaches the clone it is about of. A canned body for every path would fail
		// the guard first and never exercise the UNCONFIRMED arm.
		if r.URL.Path == hubSpotTokenInfoPath {
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
			return
		}
		_, _ = io.WriteString(w, `{"name":"clone but no id"}`) // 2xx, no id → UNCONFIRMED
	}))
	defer srv.Close()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil {
		t.Fatal("expected an error on an unconfirmed clone")
	}
	if camp == nil {
		t.Fatal("an UNCONFIRMED clone must return a non-nil partial (claim retained), got nil")
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
		t.Errorf("an UNCONFIRMED clone must NOT be NoUpstreamCreate (claim retained): %v", err)
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("error should say UNCONFIRMED, got: %v", err)
	}
	// The partial MUST carry a non-empty Result (the orchestrator persists an id-less orphan
	// only when PlatformCampaignID != "" OR len(Result) > 0) so the maybe-created draft is
	// reconcilable by name; and its status must be `unconfirmed`, not `created`.
	if len(camp.Result) == 0 {
		t.Error("an UNCONFIRMED partial must populate Result (else the orchestrator drops the id-less orphan)")
	}
	if camp.Status != campaignStatusUnconfirmed {
		t.Errorf("status = %q, want %q for an unconfirmed clone", camp.Status, campaignStatusUnconfirmed)
	}
	if camp.CampaignName == "" {
		t.Error("the partial must carry the deterministic clone name for reconcile")
	}
}

// TestHubSpot_SendListFailureIsPartial: the clone succeeds but SetSendList fails — the email
// exists, so the dispatcher must return a non-nil campaign (claim retained) with an error so the
// caller reconciles rather than reporting a clean success.
func TestHubSpot_SendListFailureIsPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// token-info must answer, or the cross-portal guard refuses before the clone and this
		// never reaches the set-send-list failure it is written for.
		if r.URL.Path == hubSpotTokenInfoPath {
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone" {
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
			return
		}
		w.WriteHeader(http.StatusBadGateway) // set-send-list fails
	}))
	defer srv.Close()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud,
		hubspot.WithBaseURL(srv.URL))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil {
		t.Fatal("expected an error when set-send-list fails")
	}
	if camp == nil || camp.PlatformCampaignID != "999" {
		t.Fatalf("a post-clone failure must return the cloned campaign (claim retained), got %+v", camp)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
		t.Errorf("a post-clone failure must NOT be NoUpstreamCreate (the email exists): %v", err)
	}
}

// TestHubSpot_ABTestDisabledCreatesNoVariant pins the opt-in default: the common case (no A/B
// config) must not touch the ab-test endpoint at all, and the Result blob must omit
// abTestVariant entirely rather than persist a null.
func TestHubSpot_ABTestDisabledCreatesNoVariant(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if rec.SawCreateVariation() {
		t.Error("ABTestEnabled=false must never call the ab-test/create-variation endpoint")
	}
	if strings.Contains(string(camp.Result), "abTestVariant") {
		t.Errorf("result blob must omit abTestVariant when no variant was requested, got %s", camp.Result)
	}
}

// TestHubSpot_ABTestEnabledCreatesAndTagsVariant pins the opt-in success path: STEP 3B creates a
// variant of the clone, applies SubjectB/BodyHTMLB to it (a DIFFERENT email than the clone), tags
// its links too, and records it in the Result blob.
func TestHubSpot_ABTestEnabledCreatesAndTagsVariant(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true,"subjectB":"Variant B subject","bodyHtmlB":"<p>Variant B body</p><a href=\"https://events.lfx.dev/reg\">Register</a>"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if !rec.SawCreateVariation() {
		t.Fatal("ABTestEnabled=true must call the ab-test/create-variation endpoint")
	}
	if rec.CreateVariationBody()["contentId"] != "999" {
		t.Errorf("create-variation must target the CLONE's id (999), got %v", rec.CreateVariationBody())
	}
	if name, _ := rec.CreateVariationBody()["variationName"].(string); !strings.Contains(name, "Variant B") {
		t.Errorf("variation name = %q, want it to carry the Variant B suffix", name)
	}
	if rec.VariantSubject() != "Variant B subject" {
		t.Errorf("variant subject = %q, want the configured SubjectB", rec.VariantSubject())
	}
	if !strings.Contains(rec.VariantBodyHTML(), "Variant B body") {
		t.Errorf("variant body = %q, want the configured BodyHTMLB", rec.VariantBodyHTML())
	}
	// The clone's own content must be UNTOUCHED by the variant's copy.
	if _, body := rec.snapshotContent(); strings.Contains(body, "Variant B body") {
		t.Errorf("the clone's body must not carry the variant's copy, got %q", body)
	}
	// The variant is a different email with its own links — it must be tagged too.
	if rec.VariantTaggedHTML() == "" {
		t.Fatal("the variant's links were never tagged: variant traffic would be invisible in the warehouse")
	}
	if !strings.Contains(rec.VariantTaggedHTML(), "utm_") {
		t.Errorf("variant tagged html must carry utm parameters, got %q", rec.VariantTaggedHTML())
	}

	var blob struct {
		ABTestVariant struct {
			ID string `json:"id"`
		} `json:"abTestVariant"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil {
		t.Fatalf("result blob is not valid JSON: %v", err)
	}
	if blob.ABTestVariant.ID != "998" {
		t.Errorf("result abTestVariant.id = %q, want the variant's own id (998)", blob.ABTestVariant.ID)
	}
}

// TestHubSpot_ABTestVariantFailureDoesNotFailTheDispatch pins the best-effort contract: by the
// time STEP 3B runs the campaign is already a complete, working single email, so a failure to
// also stand up a variant must not fail the dispatch.
func TestHubSpot_ABTestVariantFailureDoesNotFailTheDispatch(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.abVariantFails = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true,"subjectB":"Variant B subject"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("a failed variant creation must not fail the dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated {
		t.Errorf("status = %q, want %q even though the variant failed", camp.Status, campaignStatusCreated)
	}
	if strings.Contains(string(camp.Result), "abTestVariant") {
		t.Errorf("result blob must omit abTestVariant when creation failed, got %s", camp.Result)
	}
	// The clone itself must still have been cloned, audienced, and tagged — a working campaign.
	if !rec.SawClone() || !rec.SawSendList() {
		t.Error("the clone and its send list must still succeed despite the variant failure")
	}
}

// The dispatcher offers the A/B pre-check as an optional capability; the orchestrator
// type-asserts for it, so losing the method would silently turn the guard off with no compile
// error anywhere. Pinned here, where the implementation lives.
var _ service.CreatePreflighter = (*HubSpotDispatcher)(nil)

func preflightDispatcher(t *testing.T, srvURL string) *HubSpotDispatcher {
	t.Helper()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	return NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srvURL))
}

// TestHubSpot_PreflightCreateRefusesATimeZoneSourceForAnABTest is the guard itself. HubSpot will
// not build an A/B variant for an email that sends "based on recipients' time zones", and the
// send mode is copied from the template by the clone -- so the template picked as sourceEmailId
// decides it. The refusal must be the typed sentinel the service maps to a 409, and it must come
// BEFORE anything is created.
func TestHubSpot_PreflightCreateRefusesATimeZoneSourceForAnABTest(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.sourceEmailType = hubspot.EmailTypeLocalTime
	d := preflightDispatcher(t, srv.URL)

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true,"subjectB":"B"}}`)
	err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, cfg)
	if !errors.Is(err, domain.ErrABTestUnsupportedSendType) {
		t.Fatalf("a LOCALTIME source with an A/B test must be refused with ErrABTestUnsupportedSendType, got: %v", err)
	}
	if rec.SourceEmailGets() != 1 {
		t.Errorf("source email reads = %d, want exactly 1", rec.SourceEmailGets())
	}
	if rec.SawClone() || rec.SawCreateVariation() {
		t.Error("the pre-check is read-only: it must never clone an email or create a variant")
	}
}

// Every type other than the one known-bad one must pass: the guard refuses what HubSpot is known
// to reject and nothing else, so a type it has never heard of is not a reason to block a create.
func TestHubSpot_PreflightCreateAllowsAnythingButATimeZoneSource(t *testing.T) {
	for _, emailType := range []string{"BATCH_EMAIL", "AB_EMAIL", "AUTOMATED_EMAIL", "SOME_FUTURE_TYPE"} {
		t.Run(emailType, func(t *testing.T) {
			srv, rec := hubspotServer(t)
			rec.sourceEmailType = emailType
			d := preflightDispatcher(t, srv.URL)

			cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true}}`)
			if err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, cfg); err != nil {
				t.Fatalf("a %s source must pass the A/B pre-check, got: %v", emailType, err)
			}
			if rec.SourceEmailGets() != 1 {
				t.Errorf("source email reads = %d, want exactly 1", rec.SourceEmailGets())
			}
		})
	}
}

// A response that carries no type has not been observed against a live portal. If it happens,
// the pre-check cannot say anything either way, and refusing every A/B create on that basis
// would be worse than the silent single email it replaces -- so it passes.
func TestHubSpot_PreflightCreateFailsOpenWhenHubSpotReportsNoType(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.sourceEmailType = ""
	d := preflightDispatcher(t, srv.URL)

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true}}`)
	if err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, cfg); err != nil {
		t.Fatalf("a source with no reported type must pass (fail open), got: %v", err)
	}
	if rec.SourceEmailGets() != 1 {
		t.Errorf("source email reads = %d, want exactly 1", rec.SourceEmailGets())
	}
}

// A lookup that fails is returned as an ordinary error -- NOT the sentinel -- so the orchestrator
// can tell "HubSpot says no" from "we could not ask" and fail open on the second.
func TestHubSpot_PreflightCreateLookupFailureIsNotTheSentinel(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.sourceEmailStatus = http.StatusNotFound
	d := preflightDispatcher(t, srv.URL)

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true}}`)
	err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, cfg)
	if err == nil {
		t.Fatal("a failed source-email read must be reported to the caller")
	}
	if errors.Is(err, domain.ErrABTestUnsupportedSendType) {
		t.Errorf("a failed lookup must never look like a refusal, got: %v", err)
	}
}

// A connection that cannot be used is likewise "could not ask", not "refused": the create itself
// reports it properly, with the connection-specific answer, once Dispatch runs.
func TestHubSpot_PreflightCreateUnusableConnectionIsNotTheSentinel(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.sourceEmailType = hubspot.EmailTypeLocalTime
	conn := activeHubSpotConn(goodHubSpotCreds)
	conn.Status = model.StatusInactive
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true}}`)
	err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, cfg)
	if err == nil || errors.Is(err, domain.ErrABTestUnsupportedSendType) {
		t.Fatalf("an inactive connection must be a non-sentinel error, got: %v", err)
	}
	if rec.SourceEmailGets() != 0 {
		t.Errorf("no HubSpot call may be made on an unusable connection, got %d", rec.SourceEmailGets())
	}
}

// The pre-check exists only for the A/B variant, so a create that does not ask for one must pay
// nothing for it: no connection resolution and no HubSpot round trip, whatever the template is.
// It also says so: ErrPreflightNotApplicable, not nil, because nil would read as "checked and
// fine" and the orchestrator would record an upstream call that never happened.
func TestHubSpot_PreflightCreateMakesNoCallUnlessAnABTestWasRequested(t *testing.T) {
	cases := map[string]string{
		"a/b test off":         `{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":false}}`,
		"a/b flag absent":      `{"hubspotConfig":{"sourceEmailId":"555"}}`,
		"a/b on, no source":    `{"hubspotConfig":{"abTestEnabled":true}}`,
		"a/b on, blank source": `{"hubspotConfig":{"sourceEmailId":"  ","abTestEnabled":true}}`,
		"no hubspot config":    `{}`,
		"empty envelope":       ``,
		"malformed envelope":   `{not json`,
		"malformed hubspot":    `{"hubspotConfig":"x"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			srv, rec := hubspotServer(t)
			// A time-zone source, so a stray lookup would be a refusal rather than a quiet pass.
			rec.sourceEmailType = hubspot.EmailTypeLocalTime
			d := preflightDispatcher(t, srv.URL)

			err := d.PreflightCreate(context.Background(), "proj-1", model.ProviderHubSpot, json.RawMessage(raw))
			if !errors.Is(err, domain.ErrPreflightNotApplicable) {
				t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable: nothing was asked of HubSpot (Dispatch owns reporting a malformed config)", err)
			}
			if rec.SourceEmailGets() != 0 {
				t.Errorf("source email reads = %d, want 0", rec.SourceEmailGets())
			}
		})
	}
}

// TestHubSpot_TagsEmailLinksWithUTM pins that the staged email's links reach HubSpot TAGGED.
// Without this the email sends with bare links, so its sessions land in the warehouse as
// direct/unattributed traffic and the marketing dashboards cannot see the email channel at all
// — the gap this feature exists to close.
func TestHubSpot_TagsEmailLinksWithUTM(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if rec.TaggedHTML() == "" {
		t.Fatal("the draft's links were never written back tagged: the email would send unattributed")
	}
	for _, want := range []string{"utm_source=email", "utm_medium=LF-Events", "utm_campaign="} {
		if !strings.Contains(rec.TaggedHTML(), want) {
			t.Errorf("tagged body missing %q\ngot: %s", want, rec.TaggedHTML())
		}
	}
	// The original destination must survive tagging — a rewritten link that loses its target
	// is far worse than an untagged one.
	if !strings.Contains(rec.TaggedHTML(), "events.lfx.dev/reg") {
		t.Errorf("the link destination was lost\ngot: %s", rec.TaggedHTML())
	}
}

// TestHubSpot_UTMCampaignOverrideReachesTheLinks pins the config override, which lets several
// briefs' emails roll up to one campaign in reporting.
func TestHubSpot_UTMCampaignOverrideReachesTheLinks(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","utmCampaign":"q1-events-push"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.Contains(rec.TaggedHTML(), "utm_campaign=q1-events-push") {
		t.Errorf("the configured campaign must win over the derived one\ngot: %s", rec.TaggedHTML())
	}
}

// TestHubSpot_TaggingFailureDoesNotFailTheDispatch pins the best-effort contract. By the time
// tagging runs the email is cloned AND pointed at the right audience — a working campaign.
// Failing the dispatch would turn a reporting gap into a failed send and still leave the
// configured draft behind.
func TestHubSpot_TaggingFailureDoesNotFailTheDispatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone":
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/draft"):
			// The draft read fails: tagging cannot proceed.
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/draft"):
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("a tagging failure must NOT fail the dispatch: %v", err)
	}
	if camp == nil || camp.PlatformCampaignID != "999" {
		t.Fatalf("the staged email must still be returned, got %+v", camp)
	}
	if camp.Status != campaignStatusCreated {
		t.Errorf("status = %q, want %q — the campaign is complete without tagging", camp.Status, campaignStatusCreated)
	}
}

// TestHubSpot_DispatchBoundsThePortalLookupBelowProviderCallTimeout: the best-effort provenance
// lookup must carry its OWN short deadline (portalLookupTimeout), not the caller's context —
// otherwise sustained throttling on the token-info endpoint (the client's own retry policy can
// wait up to retryMax*maxRetryWait = 180s) could burn the entire 2-minute providerCallTimeout
// before CloneEmail ever runs, handing it an already-cancelled context. Asserted by reading the
// deadline the token-info REQUEST actually carried, not by waiting one out.
func TestHubSpot_DispatchBoundsThePortalLookupBelowProviderCallTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone":
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/draft"):
			_, _ = io.WriteString(w, `{"content":{"widgets":{}}}`)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/draft"):
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	// Captures the DEADLINE the outgoing http.Request's context carried, per path — the
	// server-side r.Context() (an httptest connection-lifetime context) can't reveal this;
	// only the client-side request the RoundTripper sees has the ctx this code actually set.
	deadlines := map[string]time.Time{}
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if dl, ok := req.Context().Deadline(); ok {
			deadlines[req.URL.Path] = dl
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud,
		hubspot.WithBaseURL(srv.URL), hubspot.WithHTTPClient(&http.Client{Transport: rt}))

	before := time.Now()
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	portalDeadline, ok := deadlines[hubSpotTokenInfoPath]
	if !ok {
		t.Fatal("the token-info request must carry a deadline, not the caller's un-timeboxed context")
	}
	if d := portalDeadline.Sub(before); d <= 0 || d > portalLookupTimeout+time.Second {
		t.Errorf("token-info deadline was %v out from Dispatch start, want within (0, portalLookupTimeout=%v]", d, portalLookupTimeout)
	}
	// The clone call, by contrast, is a MUTATING step and must NOT be truncated to the short
	// provenance-lookup budget. It still carries A deadline — every attempt gets its own
	// context.WithTimeout(ctx, c.requestTimeout) inside doRequest, unconditionally, regardless
	// of what the caller's context looked like (see client.go) — so presence/absence of a
	// deadline isn't the right signal. What must hold is that it is bounded by the CLIENT's
	// own per-attempt requestTimeout, not truncated down to the much shorter portalLookupTimeout.
	cloneDeadline, ok := deadlines["/marketing/v3/emails/clone"]
	if !ok {
		t.Fatal("the clone request must carry a deadline (doRequest's per-attempt timeout)")
	}
	if d := cloneDeadline.Sub(before); d <= portalLookupTimeout {
		t.Errorf("clone deadline was only %v out from Dispatch start, want materially more than portalLookupTimeout=%v — it must not have inherited the short portal-lookup budget", d, portalLookupTimeout)
	}
	// providerCallTimeout lives in internal/service (orchestrator.go) and cannot be imported
	// here without a cycle; its value (2m) is duplicated in this assertion so the two stay
	// honest with each other. If that constant changes, this must change too.
	const providerCallTimeoutForTest = 2 * time.Minute
	if portalLookupTimeout >= providerCallTimeoutForTest {
		t.Fatalf("portalLookupTimeout (%v) must stay well under providerCallTimeout (%v) or the guard is pointless", portalLookupTimeout, providerCallTimeoutForTest)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// ConfigSnapshot must not carry the generated copy.
//
// The snapshot column is UNENCRYPTED and is returned through the API, and its purpose is
// provenance: what this campaign was cloned from, and how its links attribute. The generated
// subject and body are caller-supplied content whose `href`s can carry query tokens, and the
// HubSpot draft is the system of record for them -- so persisting them here would put arbitrary
// caller content in a column nobody reading a reconcile row expects to hold any.
//
// Passing `cfg` wholesale to applyCampaignConfig did exactly that.
func TestHubSpot_ConfigSnapshotOmitsTheGeneratedCopy(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	// A body carrying a tokenised link -- the shape that makes this a leak rather than bloat.
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","utmCampaign":"kubecon","subject":"Three days in Amsterdam","bodyHtml":"<a href=\"https://x.example/rsvp?token=SECRET-LINK-TOKEN\">RSVP</a>"}}`)
	out, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	snapshot := string(out.ConfigSnapshot)
	if strings.Contains(snapshot, "SECRET-LINK-TOKEN") || strings.Contains(snapshot, "bodyHtml") {
		t.Errorf("ConfigSnapshot carried the generated body: %s", snapshot)
	}
	if strings.Contains(snapshot, "Three days in Amsterdam") || strings.Contains(snapshot, "subject") {
		t.Errorf("ConfigSnapshot carried the generated subject: %s", snapshot)
	}
	// The provenance fields it EXISTS for must survive, or this test would pass on an empty snapshot.
	if !strings.Contains(snapshot, "555") {
		t.Errorf("ConfigSnapshot lost the source template id: %s", snapshot)
	}
	if !strings.Contains(snapshot, "kubecon") {
		t.Errorf("ConfigSnapshot lost the utm campaign: %s", snapshot)
	}
}

// TestHubSpot_CreateCampaignTagsDomainSentinels pins the translation the SERVICE depends on.
//
// The service classifies a create outcome from domain sentinels alone — it must not import a
// platform client to read unexported error types, which would invert service → dispatch →
// platform. That only works if this layer actually tags them, and nothing else in the chain can
// notice if it stops: the service tests would go on passing against sentinels nobody produces.
func TestHubSpot_CreateCampaignTagsDomainSentinels(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		wantTags    []error
		notWantTags []error
	}{
		{
			name:        "403 is a permission rejection",
			status:      http.StatusForbidden,
			wantTags:    []error{domain.ErrPlatformPermission, domain.ErrPlatformRejected},
			notWantTags: nil,
		},
		{
			name:        "400 is a definite rejection but not a permission one",
			status:      http.StatusBadRequest,
			wantTags:    []error{domain.ErrPlatformRejected},
			notWantTags: []error{domain.ErrPlatformPermission},
		},
		{
			// A 500 MAY have committed the campaign, so it must stay untagged and be treated as
			// unconfirmed upstream. Tagging it would tell the operator nothing was created.
			name:        "500 is left unclassified",
			status:      http.StatusInternalServerError,
			wantTags:    nil,
			notWantTags: []error{domain.ErrPlatformRejected, domain.ErrPlatformPermission},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"message":"nope"}`)
			}))
			defer srv.Close()

			d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{},
				fakeAudienceReader{}, hubspot.WithBaseURL(srv.URL))
			_, err := d.CreateCampaign(context.Background(), "cncf", model.ProviderHubSpot, "KubeCon NA 2027")
			if err == nil {
				t.Fatalf("a %d was reported as success", tc.status)
			}
			for _, want := range tc.wantTags {
				if !errors.Is(err, want) {
					t.Errorf("a %d is not tagged %v, so the service cannot classify it: %v", tc.status, want, err)
				}
			}
			for _, notWant := range tc.notWantTags {
				if errors.Is(err, notWant) {
					t.Errorf("a %d is wrongly tagged %v: %v", tc.status, notWant, err)
				}
			}
		})
	}
}

// TestHubSpot_CreateCampaignTagsANeverSentFailure pins the arm the status table above cannot
// reach: a failure that happens BEFORE any request leaves this process.
//
// It matters because the default is deliberately fail-closed. An untagged error is treated as
// unconfirmed, which is right for anything that might have reached HubSpot — but a dial failure
// or an already-cancelled context proves the campaign was never created, and reporting that as
// "may already exist" sends the operator to hunt for something that does not exist.
func TestHubSpot_CreateCampaignTagsANeverSentFailure(t *testing.T) {
	// A context cancelled before the call begins is the cheapest way to reach preSendError
	// deterministically — no network, no timing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no request should reach HubSpot when the context is already cancelled")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{},
		fakeAudienceReader{}, hubspot.WithBaseURL(srv.URL))
	_, err := d.CreateCampaign(ctx, "cncf", model.ProviderHubSpot, "KubeCon NA 2027")
	if err == nil {
		t.Fatal("a cancelled context was reported as a successful create")
	}
	// The SPECIFIC sentinel, which is what the service branches on. Asserting the broader
	// rejection tag would pass even if this arm stopped tagging never-sent at all, and the
	// service would then answer the name-rejection remedy for a dial failure.
	if !errors.Is(err, domain.ErrPlatformNeverSent) {
		t.Errorf("a never-sent failure is not tagged ErrPlatformNeverSent, so the service cannot "+
			"tell it apart from a rejection and answers the wrong remedy: %v", err)
	}
	// And NOT tagged rejected: the two are mutually exclusive events — HubSpot refusing on the
	// merits versus HubSpot never seeing the request. Reporting both made `definite_rejection`
	// true for a DNS failure in the create's own telemetry.
	if errors.Is(err, domain.ErrPlatformRejected) {
		t.Errorf("a never-sent failure also tagged as a definite rejection, which corrupts "+
			"rejection telemetry and any generic rejection handling: %v", err)
	}
	if errors.Is(err, domain.ErrPlatformPermission) {
		t.Errorf("a never-sent failure tagged as a permission refusal: %v", err)
	}
}

// TestHubSpot_SearchCampaignsCrossesTheSeam covers the dispatcher adapter itself.
//
// The client tests derive Capped and the service tests map it onto the wire, but nothing
// exercised the adapter BETWEEN them. Dropping page.Capped here would leave both of those suites
// green while turning a capped, incomplete search into a plain empty answer — and empty is
// exactly what the UI acts on by offering to create a campaign, in a namespace shared by every
// project configured against that same HubSpot portal — which is not necessarily the LF's own,
// since connections are per project. Every field is asserted for the same reason: a field lost at
// this seam cannot be seen from either side of it.
func TestHubSpot_SearchCampaignsCrossesTheSeam(t *testing.T) {
	const searchPath = "/crm/v3/objects/0-35/search"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == searchPath {
			// total (7) deliberately exceeds the returned rows (1): that is what makes the page
			// capped, and the capped flag is the whole point of this test.
			_, _ = io.WriteString(w, `{"total":7,"results":[{"id":"c-1","properties":{"hs_name":"KubeCon NA 2026","hs_utm":"kubecon-na-2026","hs_start_date":"2026-11-10"}}]}`)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{},
		fakeAudienceReader{}, hubspot.WithBaseURL(srv.URL))

	page, err := d.SearchCampaigns(context.Background(), "cncf", model.ProviderHubSpot, "KubeCon")
	if err != nil {
		t.Fatalf("SearchCampaigns: %v", err)
	}
	if !page.Capped {
		t.Error("Capped was dropped crossing the dispatcher: an incomplete search now reads as a " +
			"complete one, and an absent campaign is what licenses a duplicate create")
	}
	if len(page.Campaigns) != 1 {
		t.Fatalf("got %d campaigns, want 1", len(page.Campaigns))
	}
	got := page.Campaigns[0]
	for _, f := range []struct{ name, got, want string }{
		{"ID", got.ID, "c-1"},
		{"Name", got.Name, "KubeCon NA 2026"},
		{"UTM", got.UTM, "kubecon-na-2026"},
		{"StartDate", got.StartDate, "2026-11-10"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q — lost crossing the dispatcher seam", f.name, f.got, f.want)
		}
	}
}

// TestHubSpot_LatePermissionFailureCarriesTheCredentialOrigin pins that a 401/403 discovered on
// the FIRST REAL CALL -- after credential resolution returned cleanly -- still says which row the
// token came from.
//
// The distinction only became reachable when credsSource.systemConn stopped refusing the email
// channel: a project with no HubSpot connection of its own now runs on the shared LF row. Defects
// that resolution finds ITSELF are tagged by res.systemScoped inside resolveHubSpotClientWithCreds,
// but a permission failure is invisible until the platform answers, and the narrow
// resolveHubSpotClient wrapper discards the resolved before that can happen. Untagged, one expired
// or under-scoped LF token is reported to every fallback foundation as THEIR configuration fault --
// telling each to fix a connection they do not have, while the single operator who can repair it
// hears from nobody.
//
// Both paths are covered because they carry the origin by DIFFERENT mechanisms, and only one of
// them is systemScoped: SearchCampaigns emits ErrConnectionNotUsable, which systemScoped upgrades;
// CreateCampaign emits the platform-rejection taxonomy, which systemScoped is gated against and
// silently passes through, so it joins ErrSystemConnectionOrigin directly.
func TestHubSpot_LatePermissionFailureCarriesTheCredentialOrigin(t *testing.T) {
	newDispatcher := func(t *testing.T, srvURL string, systemOwned bool) *HubSpotDispatcher {
		t.Helper()
		owner := "cncf"
		if systemOwned {
			owner = model.SystemProjectID
		}
		return NewHubSpotDispatcher(
			&scopedConnReader{rows: map[string]*model.Connection{owner: activeHubSpotConn(goodHubSpotCreds)}},
			identityEncryptor{}, fakeAudienceReader{}, hubspot.WithBaseURL(srvURL))
	}

	for _, tc := range []struct {
		name string
		call func(*HubSpotDispatcher) error
		// tagWhenProjectOwned is the sentinel the ordinary (project-owned) case must still carry.
		// Asserting it in BOTH rows is what keeps the origin split additive: a change that
		// tagged the system case by REPLACING the existing classification would pass a
		// system-only assertion and break every consumer switching on the original tag.
		tagWhenProjectOwned error
	}{
		{
			name: "SearchCampaigns",
			call: func(d *HubSpotDispatcher) error {
				_, err := d.SearchCampaigns(context.Background(), "cncf", model.ProviderHubSpot, "KubeCon")
				return err
			},
			tagWhenProjectOwned: domain.ErrConnectionNotUsable,
		},
		{
			name: "SearchEmails",
			call: func(d *HubSpotDispatcher) error {
				_, err := d.SearchEmails(context.Background(), "cncf", model.ProviderHubSpot, "KubeCon")
				return err
			},
			tagWhenProjectOwned: domain.ErrConnectionNotUsable,
		},
		{
			name: "CreateCampaign",
			call: func(d *HubSpotDispatcher) error {
				_, err := d.CreateCampaign(context.Background(), "cncf", model.ProviderHubSpot, "KubeCon NA 2027")
				return err
			},
			tagWhenProjectOwned: domain.ErrPlatformPermission,
		},
		{
			// The hero-image upload shares CreateCampaign's taxonomy (tagHubSpotWriteError), and a
			// missing files scope on the shared LF token is the failure it is most likely to meet.
			name: "UploadImage",
			call: func(d *HubSpotDispatcher) error {
				_, err := d.UploadImage(context.Background(), "cncf", model.ProviderHubSpot,
					model.ImageUpload{ContentType: "image/png", Bytes: uploadTestPNG(t)})
				return err
			},
			tagWhenProjectOwned: domain.ErrPlatformPermission,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"insufficient scope"}`)
			}))
			defer srv.Close()

			t.Run("the LF row's failure is marked system-owned", func(t *testing.T) {
				err := tc.call(newDispatcher(t, srv.URL, true))
				if err == nil {
					t.Fatal("a 403 was reported as success")
				}
				if !errors.Is(err, domain.ErrSystemConnectionOrigin) && !errors.Is(err, domain.ErrSystemConnectionNotUsable) {
					t.Errorf("a 403 on the shared LF token is not marked system-owned, so every "+
						"fallback project is told to fix a connection it does not have: %v", err)
				}
				if !errors.Is(err, tc.tagWhenProjectOwned) {
					t.Errorf("the original classification was REPLACED rather than added to; "+
						"consumers switching on %v now miss this error: %v", tc.tagWhenProjectOwned, err)
				}
			})

			t.Run("a project's own failure stays the project's", func(t *testing.T) {
				err := tc.call(newDispatcher(t, srv.URL, false))
				if err == nil {
					t.Fatal("a 403 was reported as success")
				}
				if !errors.Is(err, tc.tagWhenProjectOwned) {
					t.Errorf("want %v, got %v", tc.tagWhenProjectOwned, err)
				}
				if errors.Is(err, domain.ErrSystemConnectionOrigin) || errors.Is(err, domain.ErrSystemConnectionNotUsable) {
					t.Errorf("a project's OWN connection defect was attributed to the LF system row, "+
						"which sends the one person who can fix it to the wrong place: %v", err)
				}
			})
		})
	}
}

// TestHubSpot_DispatchRefusesAnAudienceFromAnotherPortal pins the cross-portal guard, in both
// forms, and pins that each refuses BEFORE anything is created.
//
// The hazard only became reachable when the reserved-scope fallback began serving the email
// channel: a project with no HubSpot connection builds its audience against the LF portal, then
// connects its own portal, and Dispatch resolves credentials afresh — preferring that new
// connection. The email is cloned in the project's portal while SetSendList is handed list ids
// that exist only in the LF portal. HubSpot answers about ids it cannot see, so the send is a
// partial or a hard failure, and neither row explains why.
//
// Both arms assert notCreated: a refusal after CloneEmail would orphan a draft, which is the
// same reason the master/suppression pre-flight runs before the clone.
func TestHubSpot_DispatchRefusesAnAudienceFromAnotherPortal(t *testing.T) {
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)

	t.Run("built in a different portal", func(t *testing.T) {
		srv, rec := hubspotServer(t)
		d := NewHubSpotDispatcher(
			fakeConnReader{conn: activeHubSpotConn(`{"PrivateAppToken":"pat-good"}`)},
			identityEncryptor{},
			fakeAudienceReader{auds: builtHubSpotAudienceInPortal("26724", nil, "99999999")},
			hubspot.WithBaseURL(srv.URL))

		camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
		if err == nil {
			t.Fatal("dispatch succeeded with an audience built in another portal; its send list does not exist there")
		}
		assertRefusedBeforeCreate(t, camp, err, rec)
		if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
			t.Errorf("err = %v, want ErrCampaignAccountMismatch: the caller must be told to rebuild, not to retry", err)
		}
		// Both portals named, so an operator can see which way the connection moved.
		if !strings.Contains(err.Error(), "99999999") || !strings.Contains(err.Error(), "8112310") {
			t.Errorf("err = %v, want it to name BOTH the audience's portal and the send's", err)
		}
	})

	t.Run("no portal recorded", func(t *testing.T) {
		srv, rec := hubspotServer(t)
		d := NewHubSpotDispatcher(
			fakeConnReader{conn: activeHubSpotConn(`{"PrivateAppToken":"pat-good"}`)},
			identityEncryptor{},
			fakeAudienceReader{auds: builtHubSpotAudienceInPortal("26724", nil, "")},
			hubspot.WithBaseURL(srv.URL))

		camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
		if err == nil {
			t.Fatal("dispatch succeeded with an audience recording no portal; an unprovable tenant must fail closed")
		}
		assertRefusedBeforeCreate(t, camp, err, rec)
		// The NARROWER sentinel: there is no portal to reconnect to, so the remedy is a rebuild.
		// Every audience built before built_in_portal_id existed is in this state, and the column
		// is deliberately not backfilled.
		if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) {
			t.Errorf("err = %v, want ErrCampaignProvenanceUnknown for an unrecorded portal", err)
		}
		if !strings.Contains(err.Error(), "rebuild") {
			t.Errorf("err = %v, want it to say rebuild — there is no portal to reconnect to", err)
		}
	})
}

// assertRefusedBeforeCreate pins that a refusal happened with NOTHING created upstream.
//
// The sentinel alone does not prove that. Moving the guard below CloneEmail would keep every
// errors.Is assertion green while orphaning a draft in HubSpot — a refusal that leaves real state
// behind is a different, worse outcome than one that does not, and only the recorder can tell
// them apart. NoUpstreamCreate is what the orchestrator reads to release the dispatch claim.
func assertRefusedBeforeCreate(t *testing.T, camp *model.Campaign, err error, rec *hubspotRec) {
	t.Helper()
	if camp != nil {
		t.Errorf("campaign = %+v, want nil: a pre-create refusal must return no campaign", camp)
	}
	if rec.SawClone() {
		t.Error("CloneEmail was called before the refusal — a draft is now orphaned in the portal")
	}
	if rec.SawSendList() {
		t.Error("SetSendList was called before the refusal")
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("err = %v, want NoUpstreamCreate() true so the orchestrator releases the claim", err)
	}
}

// TestHubSpot_DispatchRefusesWhenPortalIdentityIsUnreadable pins the FAIL-CLOSED half of the
// cross-portal guard, which nothing else covers.
//
// An earlier version permitted the dispatch when token-info failed, reasoning that a metadata
// outage should not block a send that is otherwise ready. That is wrong in exactly the case the
// guard exists for: a token authenticated against the WRONG portal, plus a transient lookup
// failure, clones the email there and hands it list ids from the audience's portal — the unsafe
// partial send, reached through the guard's own fallback.
//
// An unreadable identity is not a match; it is an unknown. Refusing before any mutation lets the
// caller retry once token-info answers, which costs a delay rather than an orphaned draft.
func TestHubSpot_DispatchRefusesWhenPortalIdentityIsUnreadable(t *testing.T) {
	rec := &hubspotRec{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Everything works EXCEPT portal identity.
		if r.URL.Path == hubSpotTokenInfoPath {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone" {
			rec.mu.Lock()
			rec.sawClone = true
			rec.mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"999","name":"n","state":"DRAFT"}`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	d := NewHubSpotDispatcher(
		fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)},
		identityEncryptor{},
		fakeAudienceReader{auds: builtHubSpotAudienceInPortal("26724", nil, "8112310")},
		hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil {
		t.Fatal("dispatch succeeded while portal identity was unreadable; the send list could not be proven to exist there")
	}
	if rec.SawClone() {
		t.Error("CloneEmail ran despite an unprovable portal — a draft is orphaned, which is what failing closed prevents")
	}
	if camp != nil {
		t.Errorf("campaign = %+v, want nil", camp)
	}
	if !strings.Contains(err.Error(), "retry") {
		t.Errorf("err = %v, want it to say retry: the identity may be readable later, unlike a real mismatch", err)
	}
}

// TestHubSpot_DispatchReadsThePortalOnce pins that the cross-portal guard's verified portal is
// REUSED for the campaign's provenance stamp rather than looked up a second time.
//
// The guard and the stamp both need the same fact -- which portal this token authenticates
// against -- and both used to ask the network for it. That is two retrying round trips per
// dispatch, each bounded at portalLookupTimeout, to learn one thing. The cost is the smaller half:
// the two calls could also DISAGREE in the direction that matters, with the guard proving the
// portal and the stamp then failing to read it, producing a campaign created with no provenance
// for a fact the process had already established. ReadMetrics refuses an unprovenanced campaign,
// so that send was unmeasurable.
//
// Asserting the count rather than the absence of a code path is deliberate: a future edit that
// reintroduces the lookup anywhere on this path fails here, wherever it puts it.
func TestHubSpot_DispatchReadsThePortalOnce(t *testing.T) {
	srv, rec := hubspotServer(t)
	d := NewHubSpotDispatcher(
		fakeConnReader{conn: activeHubSpotConn(`{"PrivateAppToken":"pat-good"}`)},
		identityEncryptor{},
		// Built in the SAME portal the fixture's token reports, so the guard passes and dispatch
		// runs to completion -- the path where a second lookup used to happen.
		fakeAudienceReader{auds: builtHubSpotAudienceInPortal("26724", nil, "8112310")},
		hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot,
		json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	rec.mu.Lock()
	calls := rec.tokenInfoCalls
	rec.mu.Unlock()
	if calls != 1 {
		t.Errorf("token-info was called %d times, want exactly 1: the guard verifies the portal and "+
			"returns it, so the provenance stamp must not ask again", calls)
	}

	// And the stamp must actually carry the verified value -- reusing it is only a win if the
	// campaign ends up provenanced. An empty stamp here would make ReadMetrics refuse.
	if camp == nil {
		t.Fatal("dispatch returned no campaign")
	}
	if got := hubSpotCreationPortalID(camp); got != "8112310" {
		t.Errorf("the campaign recorded portal %q, want the verified 8112310 — reusing the guard's "+
			"value is only a win if the stamp actually carries it, or ReadMetrics refuses the send", got)
	}
}

// TestHubSpot_ConfigSnapshotRecordsThatABTestWasRequested pins the distinction the snapshot
// could not previously make.
//
// ABTestVariant is written only when variant creation SUCCEEDED, and creation is best-effort,
// so before ABTestEnabled was persisted a campaign whose A/B creation failed was byte-identical
// in stored state to one that never asked for a variant. That erased the only signal anyone
// could select on to find the failed ones and retry them.
//
// The assertion is on the REQUEST flag surviving, not on the variant: the variant's absence is
// exactly the case being disambiguated.
func TestHubSpot_ConfigSnapshotRecordsThatABTestWasRequested(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true,"subjectB":"Variant B subject","bodyHtmlB":"<p>B</p>"}}`)
	out, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if !strings.Contains(string(out.ConfigSnapshot), "abTestEnabled") {
		t.Errorf("ConfigSnapshot did not record that an A/B variant was requested: %s", out.ConfigSnapshot)
	}
}

// TestHubSpot_ConfigSnapshotOmitsABTestWhenNotRequested is the other half: omitempty must keep
// the key off a campaign that never asked, so its presence alone is the signal.
func TestHubSpot_ConfigSnapshotOmitsABTestWhenNotRequested(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)
	out, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if strings.Contains(string(out.ConfigSnapshot), "abTestEnabled") {
		t.Errorf("ConfigSnapshot claimed an A/B variant was requested when none was: %s", out.ConfigSnapshot)
	}
}

// TestHubSpot_AContentRevertIsLoggedAsAnErrorNotAWarning pins the distinction the typed error
// exists to make.
//
// HubSpot has, in practice, accepted a content PATCH with a 2xx and silently reverted it. That
// leaves a draft matching neither the template nor the generated copy, and no retry of the same
// payload is known to fix it — unlike a FAILED patch, which leaves the clone intact and is
// retryable. Both used to log the same best-effort WARN, so a draft needing manual repair read
// as a routine degrade.
//
// The assertion is on the log record because that is the only observable: the dispatch stays
// best-effort by design (the campaign exists by this point, and failing it would be worse), so
// the severity and the named error ARE the fix.
func TestHubSpot_AContentRevertIsLoggedAsAnErrorNotAWarning(t *testing.T) {
	// 2xx on the content PATCH, but a re-read that never shows the widgets — HubSpot's silent
	// revert. verifyContentSaved catches it and RebuildEmailContent wraps it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerStandingListReads(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.Method == http.MethodPost && r.URL.Path == "/marketing/v3/emails/clone":
			_, _ = io.WriteString(w, `{"id":"999","name":"cloned","state":"DRAFT"}`)
		case strings.HasSuffix(r.URL.Path, "/draft"):
			// Always the empty content tree, whatever was PATCHed. The PATCH itself 2xxes.
			_, _ = io.WriteString(w, `{"id":"999","content":{"widgets":{},"flexAreas":{"main":{"sections":[]}}}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"999"}`)
		}
	}))
	t.Cleanup(srv.Close)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","subject":"S","bodyHtml":"<p>b</p>"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch should stay best-effort: %v", err)
	}
	// The body write failed, so the row must not claim the draft carries this campaign's copy.
	if resultContentStaged(t, camp) {
		t.Error("result contentStaged = true for a draft whose body write did not persist")
	}
	// And SAID, not only recorded: contentStaged is read by the send workflow alone, so without a warning the operator's
	// page showed a draft holding its template's copy as staged.
	if w := resultWarnings(t, camp); !slices.Contains(w, generatedCopyNotWrittenWarning) {
		t.Errorf("Warnings = %v, want the generated-copy-not-written warning", w)
	}

	logged := buf.String()
	if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "not persisted") {
		t.Errorf("a silently reverted content write was not raised as a named ERROR:\n%s", logged)
	}
}

// TestHubSpot_APreheaderOnlyConfigLeavesTheDraftAlone pins a deliberate GAP, so nobody closes it
// the way I first tried to.
//
// Preview text is only settable through the content tree — hubspot.EmailSettings documents that
// the Marketing Emails v3 object exposes no preheader field — and RebuildEmailContent replaces
// that tree wholesale by design, which is what stops the clone source's stale content leaking
// into the new draft. So a rebuild carrying no body cannot preserve the clone's body: writing an
// empty staging_body blanks it, and omitting the section drops it from the tree entirely. Both
// are data loss; the second only looks quieter.
//
// Not applying a preheader-only change is therefore the CORRECT behaviour today. Asserted so the
// next person who notices the gap finds the reason before re-widening the guard, as I did.
func TestHubSpot_APreheaderOnlyConfigLeavesTheDraftAlone(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","previewText":"Three days in Amsterdam"}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	// The clone's own template widget (module_1, seeded by the fake) survives untouched, which
	// is only true if no rebuild ran -- a rebuild replaces the whole map with staging_* keys.
	rec.mu.Lock()
	_, headerSurvived := rec.widgets["module_1"]
	rec.mu.Unlock()
	if !headerSurvived {
		t.Error("a preheader-only config triggered a full rebuild, replacing the whole widget tree and losing the clone's content")
	}
}

// TestHubSpot_NAT64PrefixesReachTheHeroFetch pins that a hubspot.Option given to
// NewHubSpotDispatcher reaches the image-download guard.
//
// This is the assertion the container test kept claiming and could not make: from
// internal/container the dispatcher's client is unexported and registerDispatchers needs a live
// *postgres.ConnectionRepo, so the option's EFFECT is unobservable there. Here a fake connection
// lets Dispatch run far enough to attempt the hero fetch, which is where the guard applies.
//
// 2a01:4f8:808:808::a9fe:a9fe decodes to 169.254.169.254 at /96 — the metadata endpoint. Without
// the prefix the address cannot be decoded and the guard never sees the IPv4 it encodes.
func TestHubSpot_NAT64PrefixesReachTheHeroFetch(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(
		fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud,
		hubspot.WithBaseURL(srv.URL),
		hubspot.WithNAT64Prefixes("2a01:4f8:808:808::/96"),
	)

	started := time.Now()

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","bodyHtml":"<p>b</p>","heroImageUrl":"http://[2a01:4f8:808:808::a9fe:a9fe]/hero.png"}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg); err != nil {
		t.Fatalf("Dispatch should stay best-effort on a refused hero: %v", err)
	}

	// The upload is best-effort, so the refusal surfaces as the hero simply not being hosted.
	rec.mu.Lock()
	_, heroWritten := rec.widgets["staging_banner"]
	rec.mu.Unlock()
	if heroWritten {
		t.Error("a NAT64-encoded metadata address was fetched and re-hosted as the hero")
	}

	// THIS is the assertion that binds the test; the widget check above is corroboration only.
	//
	// Without the prefix the address cannot be decoded, so the dial is attempted and the fetch
	// times out — the hero goes unwritten EITHER WAY, so the widget check passes whether or not
	// the option was forwarded. Verified by mutation: with this assertion relaxed, deleting
	// hubspot.WithNAT64Prefixes left the test green at 10s (the download timeout). Refusal is
	// immediate; a dial is not. Do not remove this in favour of the widget check alone.
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the address was dialled rather than refused (%s elapsed): the NAT64 prefix did not reach the guard", elapsed)
	}
}

// TestHubSpot_AFailedHeroIsReportedNotSilent pins that a hero which cannot be re-hosted still
// leaves the draft created (best-effort), but is now REPORTED: the persisted Result blob carries
// an operator-readable warning. Before this, the only trace was a server log line, and an
// operator saw a clean "draft created" and found the banner missing only after opening it.
func TestHubSpot_AFailedHeroIsReportedNotSilent(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(
		fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud,
		hubspot.WithBaseURL(srv.URL),
		hubspot.WithNAT64Prefixes("2a01:4f8:808:808::/96"),
	)

	// The address decodes to the metadata endpoint, so the guard refuses it immediately: a
	// deterministic hero failure that needs no network.
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","bodyHtml":"<p>b</p>","heroImageUrl":"http://[2a01:4f8:808:808::a9fe:a9fe]/hero.png"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("a failed hero must stay non-fatal: %v", err)
	}

	var blob struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil {
		t.Fatalf("decode result blob: %v", err)
	}
	if len(blob.Warnings) != 1 || !strings.Contains(blob.Warnings[0], "hero image could not be added") {
		t.Fatalf("Warnings = %v, want one hero warning", blob.Warnings)
	}
	// The address the guard refused must not be echoed into a persisted, API-visible string.
	// Staging again reuses the stored campaign and its warnings, so the warning must send the
	// operator to the HubSpot editor, never suggest a re-stage would retry the upload.
	if !strings.Contains(blob.Warnings[0], "Check the draft's banner in the HubSpot editor") || strings.Contains(blob.Warnings[0], "or stage again") {
		t.Errorf("the warning must point to the HubSpot editor, not a re-stage: %q", blob.Warnings[0])
	}
	// A failed upload does not prove the draft has no banner: the template's may remain.
	if strings.Contains(blob.Warnings[0], "without a hero banner") {
		t.Errorf("the warning must not assert the banner is absent: %q", blob.Warnings[0])
	}
	if strings.Contains(blob.Warnings[0], "169.254") || strings.Contains(blob.Warnings[0], "a9fe") {
		t.Errorf("the warning echoes the refused address: %q", blob.Warnings[0])
	}
}

// TestHubSpot_NoHeroMeansNoWarning pins the other direction: a campaign that never asked for a
// hero must not report one missing.
func TestHubSpot_NoHeroMeansNoWarning(t *testing.T) {
	srv, _ := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(
		fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud,
		hubspot.WithBaseURL(srv.URL),
	)
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","bodyHtml":"<p>b</p>"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if strings.Contains(string(camp.Result), "warnings") {
		t.Errorf("a campaign with no hero reported a warning: %s", camp.Result)
	}
}

// TestHeroFailureReason pins the fixed vocabulary: each failure this package produces maps to a
// sentence an operator can act on, and unknown text falls back to a generic line instead of being
// echoed into a persisted string.
func TestHeroFailureReason(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.New(`hubspot: image format "webp" is not one this service re-hosts`), "format email cannot use"},
		{errors.New("hubspot: source URL did not return a decodable image: boom"), "format email cannot use"},
		{errors.New(`hubspot: source URL did not return an image (content-type "text/html")`), "did not return an image"},
		{errors.New("hubspot: download image from https://x.example/h.jpg: dial tcp: refused"), "could not be downloaded"},
		{errors.New("hubspot: downloaded image exceeds 26214400 bytes"), "too large"},
		// The SSRF guard's refusal, wrapped exactly as fetchImage wraps a client.Do failure
		// (through the dialer's OpError): classified by identity, not as a failed download.
		{fmt.Errorf("hubspot: download image from https://x.example/h.jpg: %w",
			&net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("%w: 169.254.169.254", eventurl.ErrEventURLForbidden)}),
			"network safety check"},
		{errors.New("hubspot: missing private-app token"), "files permission"},
		{errors.New("something unexpected with secret-token-abc"), "did not accept the upload"},
	}
	for _, tc := range cases {
		got := heroFailureReason(tc.err)
		if !strings.Contains(got, tc.want) {
			t.Errorf("heroFailureReason(%q) = %q, want it to contain %q", tc.err, got, tc.want)
		}
		if strings.Contains(got, "secret-token-abc") {
			t.Errorf("heroFailureReason echoed error text: %q", got)
		}
	}
}

// The project's standing standard list grew, after this audience was recorded, to cover the
// list the audience SENDS to. Dispatch reads it back before anything is created and refuses:
// excluding it would exclude the whole inclusion. Covering only other lists is fine.
func TestHubSpot_DispatchRefusesASendListTheStandingListNowCovers(t *testing.T) {
	covering, err := audience.MasterListFilter([]string{"7001", "26724"})
	if err != nil {
		t.Fatal(err)
	}
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), covering
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"77", "9002"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil || camp != nil {
		t.Fatalf("expected a pre-create refusal, got camp=%v err=%v", camp, err)
	}
	if !strings.Contains(err.Error(), "standing standard suppression list") || !strings.Contains(err.Error(), "26724") {
		t.Errorf("the refusal must name the covered send list and the standing list, got %v", err)
	}
	if rec.SawClone() || rec.SawSendList() {
		t.Error("nothing may be created when the send would exclude its own inclusion")
	}

	// The same standing list covering only other lists is no obstacle.
	fine, _ := audience.MasterListFilter([]string{"7001"})
	srv2, rec2 := hubspotServer(t)
	rec2.standingID, rec2.standingName, rec2.standingFilter = "77", audience.StandardSuppressionName("cncf"), fine
	masterOf, _ := audience.MasterListWithSuppressionsFilter([]string{"500", "501"}, []string{"7001"})
	rec2.sendListFilters = map[string]json.RawMessage{"26724": masterOf}
	d = NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv2.URL))
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !rec2.SawSendList() {
		t.Error("expected the send list to be applied")
	}
}

// A composed audience records its MASTER as the send list. The standing list now covers the
// master's only source list -- not the master itself -- so the send would reach nobody: refused
// before anything is created. A NOT_IN_LIST exclusion of the master is not a source.
func TestHubSpot_DispatchRefusesAMasterWhoseSourceTheStandingListNowCovers(t *testing.T) {
	standing, _ := audience.MasterListFilter([]string{"7001", "500"})
	master, err := audience.MasterListWithSuppressionsFilter([]string{"500"}, []string{"9002"})
	if err != nil {
		t.Fatal(err)
	}
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
	rec.sendListFilters = map[string]json.RawMessage{"26724": master}
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"77", "9002"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	_, err = d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil || !strings.Contains(err.Error(), `includes list "500"`) {
		t.Fatalf("want a refusal naming the covered source list, got %v", err)
	}
	if rec.SawClone() || rec.SawSendList() {
		t.Error("nothing may be created when the send's inclusion is excluded")
	}

	// The standing list covering only the master's EXCLUSION (9002) is not a covered source.
	standingOnExclusion, _ := audience.MasterListFilter([]string{"7001", "9002"})
	srv2, rec2 := hubspotServer(t)
	rec2.standingID, rec2.standingName, rec2.standingFilter = "77", audience.StandardSuppressionName("cncf"), standingOnExclusion
	rec2.sendListFilters = map[string]json.RawMessage{"26724": master}
	d = NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv2.URL))
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !rec2.SawSendList() {
		t.Error("expected the send list to be applied")
	}
}

// A 200-list attach that excludes the standing list is never refused for its size: every list
// is checked by id and only the first audience.MaxSendListFilterReads have their filters read.
func TestHubSpot_DispatchLargeAttachExcludingTheStandingListIsNotRefusedForSize(t *testing.T) {
	standing, _ := audience.MasterListFilter([]string{"7001"})
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
	includes := make([]string, 200)
	for i := range includes {
		includes[i] = fmt.Sprintf("%d", 30000+i)
	}
	auds := builtHubSpotAudience(includes[0], []string{"77"})
	auds[0].IncludeListIDs, _ = json.Marshal(includes)
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))

	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !rec.SawSendList() {
		t.Error("expected the 200-list send to be applied")
	}
	read := 0
	for _, id := range includes {
		read += rec.listReadsOf(id)
	}
	if read > audience.MaxSendListFilterReads {
		t.Fatalf("read %d send lists, want at most %d", read, audience.MaxSendListFilterReads)
	}
}

// Two existing MASTERS attached together, both including list 500, which the standing list now
// covers: the multi-list send is refused, though neither master's own id is covered.
func TestHubSpot_DispatchRefusesAttachedMastersSharingACoveredSource(t *testing.T) {
	standing, _ := audience.MasterListFilter([]string{"7001", "500"})
	master, _ := audience.MasterListFilter([]string{"500"})
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
	rec.sendListFilters = map[string]json.RawMessage{"26724": master, "26725": master}
	auds := builtHubSpotAudience("26724", []string{"77"})
	auds[0].IncludeListIDs, _ = json.Marshal([]string{"26724", "26725"})
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil || !strings.Contains(err.Error(), `includes list "500"`) {
		t.Fatalf("want a refusal naming the covered source, got %v", err)
	}
	if rec.SawClone() {
		t.Error("nothing may be created")
	}
}

// The standing list read back with a null filterBranch is unknown, not "covers nothing": refused
// before anything is created.
func TestHubSpot_DispatchRefusesAStandingListReadWithoutAFilter(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), json.RawMessage(`null`)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"77"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if !errors.Is(err, audience.ErrListFilterUnreadable) {
		t.Fatalf("want ErrListFilterUnreadable, got %v", err)
	}
	if rec.SawClone() {
		t.Error("nothing may be created")
	}
}

// The name search MISSES the standing list (index lag right after it was created, or a rename),
// but the audience still records it as a suppression: it is found among the recorded exclusions
// by reading them, and the master whose only source it covers is refused.
func TestHubSpot_DispatchFindsTheStandingListWhenTheSearchMisses(t *testing.T) {
	standing, _ := audience.MasterListFilter([]string{"7001", "500"})
	master, _ := audience.MasterListFilter([]string{"500"})
	srv, rec := hubspotServer(t)
	// The fake's search answers only for this name, so the real standing name is a miss; its
	// GetList still reports the standing name.
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
	rec.searchMisses = true
	rec.sendListFilters = map[string]json.RawMessage{"26724": master}
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", []string{"9002", "77"})}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil || !strings.Contains(err.Error(), `includes list "500"`) {
		t.Fatalf("want a refusal naming the covered source, got %v", err)
	}
	if rec.SawClone() {
		t.Error("nothing may be created")
	}
}

// listReadsOf is how many times the fake portal answered GetList for id.
func (r *hubspotRec) listReadsOf(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listReads[id]
}

// answerStandingListReads answers the send-time standing-list check's reads for a fake portal
// that holds no standing list: an empty list search, and any list read as an ordinary list with
// an empty union filter. It reports whether it answered.
func answerStandingListReads(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/crm/v3/lists/search":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"lists":[],"hasMore":false}`)
		return true
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/crm/v3/lists/"):
		id := strings.TrimPrefix(r.URL.Path, "/crm/v3/lists/")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"list": map[string]any{
			"listId": id, "name": "list " + id, "objectTypeId": "0-1", "processingType": "DYNAMIC",
			"filterBranch": map[string]any{"filterBranchType": "OR", "filterBranches": []any{}, "filters": []any{}}}})
		return true
	}
	return false
}

// A static (MANUAL) send list has no filterBranch. With no suppressions it dispatches, rather than
// being refused as unreadable; a DYNAMIC list read back without one still refuses.
func TestHubSpot_DispatchSendsToAStaticListWithoutAFilter(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.staticLists = map[string]bool{"26724": true}
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !rec.SawSendList() {
		t.Error("the static list must be sent to")
	}

	srv2, rec2 := hubspotServer(t)
	rec2.sendListFilters = map[string]json.RawMessage{"26724": json.RawMessage(`null`)}
	d = NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv2.URL))
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if !errors.Is(err, audience.ErrListFilterUnreadable) {
		t.Fatalf("a DYNAMIC send list without a filter must refuse, got %v", err)
	}
	if rec2.SawClone() {
		t.Error("nothing may be created")
	}
}

// Master A excludes the standing list itself, master B does not, and the standing list covers
// only B's source: the standing list does not apply to B, so the send proceeds.
func TestHubSpot_DispatchScopesAMastersOwnExclusionsToThatMaster(t *testing.T) {
	standing, _ := audience.MasterListFilter([]string{"500"})
	masterA, _ := audience.MasterListWithSuppressionsFilter([]string{"100"}, []string{"77"})
	masterB, _ := audience.MasterListFilter([]string{"500"})
	srv, rec := hubspotServer(t)
	rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
	rec.sendListFilters = map[string]json.RawMessage{"2001": masterA, "2002": masterB}
	auds := builtHubSpotAudience("2001", nil)
	auds[0].IncludeListIDs, _ = json.Marshal([]string{"2001", "2002"})
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv.URL))
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	// The standing list covering A's own source, which A excludes it from: refused.
	coversA, _ := audience.MasterListFilter([]string{"100"})
	srv2, rec2 := hubspotServer(t)
	rec2.standingID, rec2.standingName, rec2.standingFilter = "77", audience.StandardSuppressionName("cncf"), coversA
	rec2.sendListFilters = map[string]json.RawMessage{"2001": masterA, "2002": masterB}
	d = NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, fakeAudienceReader{auds: auds}, hubspot.WithBaseURL(srv2.URL))
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
	if err == nil || !strings.Contains(err.Error(), `includes list "100"`) {
		t.Fatalf("want a refusal naming A's covered source, got %v", err)
	}
}

// An exclusion inside a master constrains only its OR alternative: in (IN 600) OR (IN 601 AND
// NOT 77), the standing list covering 600 leaves that alternative delivering, so the send
// proceeds; covering 601, the alternative that excludes it, is refused.
func TestHubSpot_DispatchScopesEmbeddedExclusionsToTheirOrBranch(t *testing.T) {
	xy := json.RawMessage(`{"filterBranchType":"OR","filters":[],"filterBranches":[` +
		`{"filterBranchType":"AND","filterBranches":[],"filters":[{"filterType":"IN_LIST","operator":"IN_LIST","listId":"600"}]},` +
		`{"filterBranchType":"AND","filterBranches":[],"filters":[{"filterType":"IN_LIST","operator":"IN_LIST","listId":"601"},{"filterType":"IN_LIST","operator":"NOT_IN_LIST","listId":"77"}]}]}`)
	run := func(covers string) error {
		standing, _ := audience.MasterListFilter([]string{covers})
		srv, rec := hubspotServer(t)
		rec.standingID, rec.standingName, rec.standingFilter = "77", audience.StandardSuppressionName("cncf"), standing
		rec.sendListFilters = map[string]json.RawMessage{"26724": xy}
		d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{},
			fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}, hubspot.WithBaseURL(srv.URL))
		_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555"}}`))
		return err
	}
	if err := run("600"); err != nil {
		t.Fatalf("X's alternative does not exclude the standing list, so the send must proceed: %v", err)
	}
	if err := run("601"); err == nil || !strings.Contains(err.Error(), `includes list "601"`) {
		t.Fatalf("want a refusal naming 601, got %v", err)
	}
}

// resultContentStaged reads the contentStaged flag dispatch records in the campaign result.
func resultContentStaged(t *testing.T, camp *model.Campaign) bool {
	t.Helper()
	if camp == nil {
		t.Fatal("no campaign returned")
	}
	var blob struct {
		ContentStaged bool `json:"contentStaged"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil {
		t.Fatalf("result blob is not valid JSON: %v", err)
	}
	return blob.ContentStaged
}

// TestHubSpot_AFailedSubjectIsNotRecordedAsStagedCopy: the body landing is not enough. A draft
// whose subject write failed still carries the TEMPLATE's subject, so it must not be recorded as
// carrying this campaign's own copy.
func TestHubSpot_AFailedSubjectIsNotRecordedAsStagedCopy(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.failSubject = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","subject":"Three days in Amsterdam","bodyHtml":"<p>Join us</p>"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch should stay best-effort: %v", err)
	}
	if _, body := rec.snapshotContent(); !strings.Contains(body, "Join us") {
		t.Fatalf("precondition: the body should still land, got %q", body)
	}
	if resultContentStaged(t, camp) {
		t.Error("result contentStaged = true although the subject write failed")
	}
}

// CreateVariationCalls counts the A/B variant creation requests, under the lock.
func (r *hubspotRec) CreateVariationCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createVariationCalls
}
