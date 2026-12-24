// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ─── add one Meta ad (#1105) ───

// metaAddAPI fakes campaign 555 / ad set 888 under act_777 with the ads 901 (ACTIVE) and 902. Every
// request is logged in order; answers replaces the answer of a "METHOD path" entry.
type metaAddAPI struct {
	mu      sync.Mutex
	log     []string
	bodies  map[string]map[string]any
	answers map[string]metaAddAnswer
}

type metaAddAnswer struct {
	status int
	body   string
}

func (a *metaAddAPI) start(t *testing.T) string {
	t.Helper()
	a.bodies = map[string]map[string]any{}
	ad := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"adset_id":"888","campaign_id":"555","account_id":"777","status":"ACTIVE"}`, id)
	}
	defaults := map[string]string{
		"GET /555":                  `{"id":"555","status":"PAUSED","account_id":"777","objective":"OUTCOME_TRAFFIC"}`,
		"GET /888":                  `{"id":"888","campaign_id":"555","status":"PAUSED","targeting":{"geo_locations":{"countries":["US"]}}}`,
		"GET /901":                  ad("901"),
		"GET /888/ads":              `{"data":[` + ad("901") + `,` + ad("902") + `]}`,
		"GET /4242":                 `{"id":"4242","page":{"id":"987654321"},"status":"ACTIVE"}`,
		"POST /act_777/adimages":    `{"images":{"creative":{"hash":"HASH_OK"}}}`,
		"POST /act_777/advideos":    `{"id":"9100"}`,
		"GET /9100":                 `{"id":"9100","status":{"video_status":"ready"}}`,
		"GET /9100/thumbnails":      `{"data":[{"uri":"https://scontent.example/t.jpg?sig=SECRET"}]}`,
		"POST /act_777/adcreatives": `{"id":"7001"}`,
		"POST /act_777/ads":         `{"id":"903"}`,
		"POST /903":                 `{"success":true}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.log = append(a.log, key)
		var body map[string]any
		if json.Unmarshal(raw, &body) == nil {
			a.bodies[key] = body
		}
		w.Header().Set("Content-Type", "application/json")
		if ans, ok := a.answers[key]; ok {
			if ans.status != 0 {
				w.WriteHeader(ans.status)
			}
			_, _ = io.WriteString(w, ans.body)
			return
		}
		ans, ok := defaults[key]
		if !ok {
			t.Errorf("unexpected %s", key)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		_, _ = io.WriteString(w, ans)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (a *metaAddAPI) writes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, l := range a.log {
		if strings.HasPrefix(l, "POST") {
			out = append(out, l)
		}
	}
	return out
}

// requests is every request so far, in order.
func (a *metaAddAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.log)
}

// body is the last JSON body sent to a "METHOD path" entry.
func (a *metaAddAPI) body(key string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bodies[key]
}

const metaAddSnapshotJSON = `{"objective":"traffic","callToAction":"SIGN_UP","instagramUserId":"17840000000000001","variants":[{"Headline":"H"}]}`

func metaAddRow() *model.Campaign {
	return &model.Campaign{
		PlatformCampaignID: "555",
		Result:             []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888"}`),
		ConfigSnapshot:     []byte(metaAddSnapshotJSON),
	}
}

func metaAddBrief() *model.CampaignBrief {
	return &model.CampaignBrief{ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu", URL: "https://events.example.org/register?a=1",
		EventDetails: json.RawMessage(`{"eventName":"KubeCon EU","registrationUrl":"https://events.example.org/register?a=1"}`)}
}

func metaAdd(mut ...func(*model.MetaAdAdd)) model.MetaAdAdd {
	a := model.MetaAdAdd{PrimaryText: "Join us", Headline: "KubeCon", Description: "Cloud native"}
	for _, m := range mut {
		m(&a)
	}
	return a
}

// metaAddFlags turns on every flag a case may need; a case turns one off with t.Setenv after.
func metaAddFlags(t *testing.T) {
	t.Helper()
	for _, env := range []string{constants.EnvMetaCallToActionEnabled, constants.EnvMetaLeadFormsEnabled,
		constants.EnvMetaVideoEnabled, constants.EnvMetaVideoThumbnailEnabled} {
		t.Setenv(env, "true")
	}
	t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, "")
}

func runMetaAdd(t *testing.T, api *metaAddAPI, row *model.Campaign, brief *model.CampaignBrief, add model.MetaAdAdd, asset *model.CreativeAsset) (*model.MetaAdAddResult, error) {
	t.Helper()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{asset: asset})
	return d.AddMetaAd(context.Background(), "cncf", model.ProviderMetaAds, row, brief, add)
}

var metaAddImage = &model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("PNG"), MimeType: "image/png"}

func TestMeta_AddMetaAd_ImageAdIsBuiltAsTheCreateBuildsOne(t *testing.T) {
	metaAddFlags(t)
	t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, "true")
	api := &metaAddAPI{}
	got, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }), metaAddImage)
	if err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if want := (model.MetaAdAddResult{AdSetID: "888", AdID: "903", CreativeID: "7001", Status: "PAUSED"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	wantLog := []string{"GET /555", "GET /888", "GET /888/ads", "POST /act_777/adimages", "POST /act_777/adcreatives", "POST /act_777/ads"}
	if !slices.Equal(api.requests(), wantLog) {
		t.Errorf("requests = %v, want %v", api.requests(), wantLog)
	}
	creative := api.body("POST /act_777/adcreatives")
	spec, _ := creative["object_story_spec"].(map[string]any)
	link, _ := spec["link_data"].(map[string]any)
	cta, _ := link["call_to_action"].(map[string]any)
	if creative["name"] != "KubeCon EU - Variant 3" || creative["instagram_user_id"] != "17840000000000001" || spec["page_id"] != "987654321" ||
		link["image_hash"] != "HASH_OK" || link["message"] != "Join us" || link["name"] != "KubeCon" || link["description"] != "Cloud native" ||
		cta["type"] != "SIGN_UP" || creative["contextual_multi_ads"] == nil {
		t.Errorf("creative = %v", creative)
	}
	if u, _ := link["link"].(string); !strings.Contains(u, "utm_content=variant-3") || !strings.Contains(u, "a=1") || !strings.HasPrefix(u, "https://events.example.org/register?") {
		t.Errorf("link = %v", link["link"])
	}
	ad := api.body("POST /act_777/ads")
	if ad["name"] != "KubeCon EU - Ad 3" || ad["adset_id"] != "888" || ad["status"] != "PAUSED" || fmt.Sprint(ad["creative"]) != "map[creative_id:7001]" {
		t.Errorf("ad = %v", ad)
	}
}

func TestMeta_AddMetaAd_ActivateAndReplaceReadFirst(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{}
	got, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.Activate, a.ReplacesAdID = true, "901" }), nil)
	if err != nil || got.Status != "ACTIVE" {
		t.Fatalf("AddMetaAd = %+v, %v", got, err)
	}
	// The old ad is only read here: the service pauses it through the per-ad lever.
	wantLog := []string{"GET /555", "GET /888", "GET /901", "GET /888/ads", "POST /act_777/adcreatives", "POST /act_777/ads", "POST /903"}
	if !slices.Equal(api.requests(), wantLog) {
		t.Errorf("requests = %v, want %v", api.requests(), wantLog)
	}
	if b := api.body("POST /903"); len(b) != 1 || b["status"] != "ACTIVE" {
		t.Errorf("activate body = %v", b)
	}
}

func TestMeta_AddMetaAd_Video(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{}
	got, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }),
		&model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4})
	if err != nil || got.VideoID != "9100" {
		t.Fatalf("AddMetaAd = %+v, %v", got, err)
	}
	spec, _ := api.body("POST /act_777/adcreatives")["object_story_spec"].(map[string]any)
	data, _ := spec["video_data"].(map[string]any)
	if data["video_id"] != "9100" || data["image_url"] != "https://scontent.example/t.jpg?sig=SECRET" || spec["link_data"] != nil {
		t.Errorf("object_story_spec = %v", spec)
	}
}

func leadFormRow() *model.Campaign {
	row := metaAddRow()
	row.ConfigSnapshot = []byte(`{"objective":"leads","leadFormId":"4242","variants":[{"Headline":"H"}]}`)
	row.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","LeadFormID":"4242"}`)
	return row
}

var leadsCampaign = metaAddAnswer{body: `{"id":"555","status":"ACTIVE","account_id":"777","objective":"OUTCOME_LEADS"}`}

func TestMeta_AddMetaAd_LeadFormCampaign(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}}
	if _, err := runMetaAdd(t, api, leadFormRow(), metaAddBrief(), metaAdd(), nil); err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if !slices.Contains(api.requests(), "GET /4242") {
		t.Errorf("the lead form was not read: %v", api.requests())
	}
	if raw, _ := json.Marshal(api.body("POST /act_777/adcreatives")); !strings.Contains(string(raw), `"value":{"lead_gen_form_id":"4242"}`) {
		t.Errorf("creative = %s", raw)
	}
}

// With META_LEAD_FORM_MEDIA_ENABLED on, a video added to a lead form campaign carries its form (#1166).
func TestMeta_AddMetaAd_VideoOnALeadFormCampaign(t *testing.T) {
	metaAddFlags(t)
	t.Setenv(constants.EnvMetaLeadFormMediaEnabled, "true")
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}}
	got, err := runMetaAdd(t, api, leadFormRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }),
		&model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4})
	if err != nil || got.VideoID != "9100" {
		t.Fatalf("AddMetaAd = %+v, %v", got, err)
	}
	raw, _ := json.Marshal(api.body("POST /act_777/adcreatives"))
	if !strings.Contains(string(raw), `"value":{"lead_gen_form_id":"4242","link":"http://fb.me/"}`) || !strings.Contains(string(raw), `"video_id":"9100"`) {
		t.Errorf("creative = %s", raw)
	}
}

// A website leads campaign is OUTCOME_LEADS to Meta, and a new ad for it links to the event page.
func TestMeta_AddMetaAd_WebsiteLeadsCampaign(t *testing.T) {
	metaAddFlags(t)
	row := metaAddRow()
	row.ConfigSnapshot = []byte(websiteLeadsSnapshot)
	row.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","ConversionEvent":"LEAD"}`)
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}}
	if _, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(), nil); err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if raw, _ := json.Marshal(api.body("POST /act_777/adcreatives")); !strings.Contains(string(raw), `"value":{"link":"https://events.example.org/register`) {
		t.Errorf("creative = %s, want the event page on its button", raw)
	}
}

const websiteLeadsSnapshot = `{"objective":"leads","pixelId":"4242","conversionEvent":"lead","variants":[{"Headline":"H"}]}`

// Every refusal writes nothing. reads is how many requests may have been sent: 0 for one decided
// before Meta is contacted, -1 for one that needs a read.
// metaAddGoalResult is a create's result with a chosen goal and one ad, a video when videoID is set.
func metaAddGoalResult(goal, videoID string) string {
	return fmt.Sprintf(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","OptimizationGoal":%q,"Ads":[{"Variant":1,"AdID":"901","VideoID":%q}]}`, goal, videoID)
}

// The goal and the kind of the existing ads come from the create's result (#1159), so a snapshot that
// update-campaign replaced neither blocks an ad the ad set can run nor lets another through.
func TestMeta_AddMetaAd_GoalComesFromTheResult(t *testing.T) {
	video := func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }
	image := func(*model.MetaAdAdd) {}
	for name, tc := range map[string]struct {
		result, snapshotGoal string
		add                  func(*model.MetaAdAdd)
	}{
		"video on thruplay":                      {metaAddGoalResult("THRUPLAY", "9100"), "THRUPLAY", video},
		"video on ad recall with videos":         {metaAddGoalResult("AD_RECALL_LIFT", "9100"), "AD_RECALL_LIFT", video},
		"image, goal only in an edited snapshot": {metaAddGoalResult("", ""), "THRUPLAY", image},
		"video on videos, edited snapshot":       {metaAddGoalResult("AD_RECALL_LIFT", "9100"), "", video},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			row := metaAddRow()
			row.Result = []byte(tc.result)
			// Its one variant is an image, whatever the result's ads are.
			row.ConfigSnapshot = []byte(fmt.Sprintf(`{"objective":"awareness","optimizationGoal":%q,"variants":[{"Headline":"H"}]}`, tc.snapshotGoal))
			api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": {body: `{"id":"555","status":"ACTIVE","account_id":"777","objective":"OUTCOME_AWARENESS"}`}}}
			if _, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(tc.add),
				&model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4}); err != nil {
				t.Fatalf("AddMetaAd: %v", err)
			}
		})
	}
}

func TestMeta_AddMetaAd_RefusalsWriteNothing(t *testing.T) {
	snapshot := func(s string) func(*model.Campaign, *model.CampaignBrief) {
		return func(c *model.Campaign, _ *model.CampaignBrief) { c.ConfigSnapshot = []byte(s) }
	}
	result := func(s string) func(*model.Campaign, *model.CampaignBrief) {
		return func(c *model.Campaign, _ *model.CampaignBrief) { c.Result = []byte(s) }
	}
	replace := func(a *model.MetaAdAdd) { a.Activate, a.ReplacesAdID = true, "901" }
	adAnswer := func(adSet, campaign, account, status string) map[string]metaAddAnswer {
		return map[string]metaAddAnswer{"GET /901": {body: fmt.Sprintf(`{"id":"901","adset_id":%q,"campaign_id":%q,"account_id":%q,"status":%q}`, adSet, campaign, account, status)}}
	}
	for name, tc := range map[string]struct {
		row     func(*model.Campaign, *model.CampaignBrief)
		lead    bool
		add     func(*model.MetaAdAdd)
		asset   *model.CreativeAsset
		answers map[string]metaAddAnswer
		env     string // turned off
		is      error
		want    string
		reads   int
	}{
		"adopted":           {row: result(`{"AccountID":"act_777","CampaignID":"555"}`), is: domain.ErrMetaAdAddUnfit, want: "adopted"},
		"carousel snapshot": {row: snapshot(`{"format":"carousel","variants":[{}]}`), is: domain.ErrMetaAdAddUnfit, want: "carousel"},
		"carousel result":   {row: result(`{"AccountID":"act_777","AdSetID":"888","Format":"carousel"}`), is: domain.ErrMetaAdAddUnfit, want: "carousel"},
		"no snapshot":       {row: snapshot(``), is: domain.ErrMetaAdAddUnfit, want: "cannot be read"},
		"snapshot replaced": {row: snapshot(`{"note":"x"}`), is: domain.ErrMetaAdAddUnfit, want: "cannot be read"},
		"unknown objective": {row: snapshot(`{"objective":"sales","variants":[{}]}`), is: domain.ErrMetaAdAddUnfit, want: "objective"},
		"lead form differs": {row: result(`{"AccountID":"act_777","AdSetID":"888","LeadFormID":"1"}`), is: domain.ErrMetaAdAddUnfit, want: "lead form"},
		"website leads snapshot, no event in the result": {row: snapshot(websiteLeadsSnapshot), is: domain.ErrMetaAdAddUnfit, want: "disagree on whether it collects leads"},
		"lead form snapshot, an event in the result":     {lead: true, row: result(`{"AccountID":"act_777","AdSetID":"888","ConversionEvent":"LEAD"}`), is: domain.ErrMetaAdAddUnfit, want: "disagree on whether it collects leads"},
		"custom conversion snapshot, none in the result": {row: snapshot(`{"objective":"leads","customConversionId":"7788","variants":[{}]}`), is: domain.ErrMetaAdAddUnfit, want: "do not name the same custom conversion"},
		"custom conversion result, none in the snapshot": {row: result(`{"AccountID":"act_777","AdSetID":"888","CustomConversionID":"7788"}`), is: domain.ErrMetaAdAddUnfit, want: "do not name the same custom conversion"},
		"another custom conversion": {row: func(c *model.Campaign, _ *model.CampaignBrief) {
			c.ConfigSnapshot = []byte(`{"objective":"conversions","customConversionId":"7788","variants":[{}]}`)
			c.Result = []byte(`{"AccountID":"act_777","AdSetID":"888","CustomConversionID":"99"}`)
		}, is: domain.ErrMetaAdAddUnfit, want: "do not name the same custom conversion"},
		"custom conversion beside a lead form": {row: func(c *model.Campaign, _ *model.CampaignBrief) {
			c.ConfigSnapshot = []byte(`{"objective":"leads","leadFormId":"1","customConversionId":"7788","variants":[{}]}`)
			c.Result = []byte(`{"AccountID":"act_777","AdSetID":"888","CustomConversionID":"7788"}`)
		}, is: domain.ErrMetaAdAddUnfit, want: "disagree on whether it collects leads"},
		"custom conversion, another live objective": {row: func(c *model.Campaign, _ *model.CampaignBrief) {
			c.ConfigSnapshot = []byte(`{"objective":"conversions","customConversionId":"7788","variants":[{"Headline":"H"}]}`)
			c.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","CustomConversionID":"7788"}`)
		}, answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}, is: domain.ErrMetaAdAddUnfit, want: "another objective", reads: -1},
		"button flag off": {env: constants.EnvMetaCallToActionEnabled, is: domain.ErrMetaAdAddUnfit, want: constants.EnvMetaCallToActionEnabled},
		"unknown button":  {row: snapshot(`{"callToAction":"NOPE","variants":[{}]}`), is: domain.ErrMetaAdAddUnfit, want: "callToAction"},
		"blank headline":  {add: func(a *model.MetaAdAdd) { a.Headline = "  " }, is: domain.ErrMetaAdAddInvalid, want: "the new ad must have non-empty"},
		"long headline":   {add: func(a *model.MetaAdAdd) { a.Headline = strings.Repeat("x", 41) }, is: domain.ErrMetaAdAddInvalid, want: "the new ad headline is 41 characters"},
		"no registration url": {row: func(_ *model.Campaign, b *model.CampaignBrief) {
			b.URL, b.EventDetails = "", json.RawMessage(`{"eventName":"KubeCon EU"}`)
		}, is: domain.ErrMetaAdAddInvalid, want: "registration URL"},
		"http landing page": {row: func(_ *model.Campaign, b *model.CampaignBrief) {
			b.URL = "http://events.example.org"
		}, is: domain.ErrMetaAdAddInvalid, want: "HTTPS"},
		"video flag off":     {add: func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }, env: constants.EnvMetaVideoEnabled, is: domain.ErrMetaAdAddInvalid, want: "video_asset_id is disabled"},
		"thumbnail flag off": {add: func(a *model.MetaAdAdd) { a.VideoAssetID, a.ImageAssetID = metaVideoAssetID, metaVideoAssetID }, env: constants.EnvMetaVideoThumbnailEnabled, is: domain.ErrMetaAdAddInvalid, want: "image_asset_id with video_asset_id is disabled"},
		"video on lead form": {lead: true, add: func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }, is: domain.ErrMetaAdAddInvalid, want: `video_asset_id on a lead form campaign is disabled on this deployment (META_LEAD_FORM_MEDIA_ENABLED is not "true")`},
		"missing asset":      {add: func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }, is: domain.ErrMetaAdAddInvalid, want: "the new ad references creative asset"},
		"image on thruplay":  {row: result(metaAddGoalResult("THRUPLAY", "9100")), is: domain.ErrMetaAdAddInvalid, want: "its ads must be videos"},
		"video beside images on ad recall": {row: result(metaAddGoalResult("AD_RECALL_LIFT", "")),
			add: func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }, is: domain.ErrMetaAdAddInvalid, want: "only images or only videos"},
		"image beside videos on ad recall": {row: result(metaAddGoalResult("AD_RECALL_LIFT", "9100")), is: domain.ErrMetaAdAddInvalid, want: "only images or only videos"},
		"video as image":                   {add: func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }, asset: &model.CreativeAsset{Bytes: []byte("x"), MimeType: model.MimeTypeMP4}, is: domain.ErrMetaAdAddInvalid, want: "not an image"},
		"replaced id shape":                {add: func(a *model.MetaAdAdd) { a.ReplacesAdID = "9/1" }, is: domain.ErrMetaAdInvalid},
		"other account":                    {row: result(`{"AccountID":"act_1","CampaignID":"555","AdSetID":"888"}`), is: domain.ErrCampaignAccountMismatch},
		"unknown provenance":               {row: result(`{"CampaignID":"555","AdSetID":"888"}`), is: domain.ErrCampaignProvenanceUnknown},

		"campaign archived":    {answers: map[string]metaAddAnswer{"GET /555": {body: `{"id":"555","status":"ARCHIVED","account_id":"777","objective":"OUTCOME_TRAFFIC"}`}}, is: domain.ErrMetaAdAddUnfit, want: "deleted or archived", reads: -1},
		"ad set deleted":       {answers: map[string]metaAddAnswer{"GET /888": {body: `{"id":"888","campaign_id":"555","status":"DELETED"}`}}, is: domain.ErrMetaAdAddUnfit, want: "the ad set is deleted", reads: -1},
		"ad set elsewhere":     {answers: map[string]metaAddAnswer{"GET /888": {body: `{"id":"888","campaign_id":"556","status":"PAUSED"}`}}, is: domain.ErrMetaAdAddUnfit, want: "not reported under it", reads: -1},
		"campaign elsewhere":   {answers: map[string]metaAddAnswer{"GET /555": {body: `{"id":"555","status":"PAUSED","account_id":"1","objective":"OUTCOME_TRAFFIC"}`}}, is: domain.ErrCampaignAccountMismatch, reads: -1},
		"objective differs":    {answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}, is: domain.ErrMetaAdAddUnfit, want: "another objective", reads: -1},
		"replaced ad set":      {add: replace, answers: adAnswer("889", "555", "777", "ACTIVE"), is: domain.ErrMetaAdNotInAdSet, reads: -1},
		"replaced ad campaign": {add: replace, answers: adAnswer("888", "556", "777", "ACTIVE"), is: domain.ErrMetaAdNotInAdSet, reads: -1},
		"replaced ad account":  {add: replace, answers: adAnswer("888", "555", "1", "ACTIVE"), is: domain.ErrMetaAdNotInAdSet, reads: -1},
		"replaced ad deleted":  {add: replace, answers: adAnswer("888", "555", "777", "DELETED"), is: domain.ErrMetaAdUnwritable, reads: -1},
		"count unreadable":     {answers: map[string]metaAddAnswer{"GET /888/ads": {status: 500, body: `{}`}}, want: "count meta ads", reads: -1},
		"form not active":      {lead: true, answers: map[string]metaAddAnswer{"GET /555": leadsCampaign, "GET /4242": {body: `{"id":"4242","page":{"id":"987654321"},"status":"ARCHIVED"}`}}, is: domain.ErrMetaAdAddUnfit, want: "is not active", reads: -1},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			if tc.env != "" {
				t.Setenv(tc.env, "")
			}
			row, brief := metaAddRow(), metaAddBrief()
			if tc.lead {
				row = leadFormRow()
			}
			if tc.row != nil {
				tc.row(row, brief)
			}
			add := metaAdd()
			if tc.add != nil {
				tc.add(&add)
			}
			api := &metaAddAPI{answers: tc.answers}
			d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
			assets := &fakeCreativeAssets{asset: tc.asset}
			if tc.asset == nil {
				assets.err = domain.ErrNotFound
			}
			d.SetCreativeAssetRepo(assets)
			got, err := d.AddMetaAd(context.Background(), "cncf", model.ProviderMetaAds, row, brief, add)
			if err == nil || got != nil || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("AddMetaAd = %+v, %v; want %v", got, err, tc.is)
			}
			if tc.want != "" {
				msg := err.Error()
				var refusal *domain.PreflightRefusal
				if errors.As(err, &refusal) {
					msg = refusal.OperatorMessage()
				}
				if !strings.Contains(msg, tc.want) || strings.Contains(msg, "variant") || strings.Contains(msg, "videoAssetId") {
					t.Errorf("message %q, want this endpoint's words containing %q", msg, tc.want)
				}
			}
			var we *model.MetaAdAddWriteError
			if w := api.writes(); len(w) != 0 || errors.As(err, &we) {
				t.Errorf("a refusal wrote %v (%v)", w, err)
			}
			if tc.reads == 0 && len(api.requests()) != 0 {
				t.Errorf("Meta was contacted: %v", api.requests())
			}
		})
	}
}

func TestMeta_AddMetaAd_WriteFailuresNameWhatExists(t *testing.T) {
	const refused = `{"error":{"message":"bad","type":"OAuthException","code":100}}`
	image := func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }
	activate := func(a *model.MetaAdAdd) { a.Activate = true }
	for name, tc := range map[string]struct {
		add    func(*model.MetaAdAdd)
		at     string
		answer metaAddAnswer
		want   model.MetaAdAddWriteError
		writes int
	}{
		"image refused":                {image, "POST /act_777/adimages", metaAddAnswer{400, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia}, 1},
		"image transient 400":          {image, "POST /act_777/adimages", metaAddAnswer{400, `{"error":{"message":"try again","type":"OAuthException","code":2,"is_transient":true}}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, Unconfirmed: true}, 1},
		"image refused with two codes": {image, "POST /act_777/adimages", metaAddAnswer{400, `{"error":{"message":"bad","code":2,"code":100}}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, Unconfirmed: true}, 1},
		"image named two hashes":       {image, "POST /act_777/adimages", metaAddAnswer{200, `{"images":{"creative":{"hash":"A","hash":"B"}}}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, Unconfirmed: true}, 1},
		"image throttled once":         {image, "POST /act_777/adimages", metaAddAnswer{429, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, Unconfirmed: true}, 1},
		"creative refused":             {image, "POST /act_777/adcreatives", metaAddAnswer{400, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, ImageUploaded: true}, 2},
		"creative unconfirmed":         {nil, "POST /act_777/adcreatives", metaAddAnswer{500, `{}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, Unconfirmed: true}, 1},
		"creative id not canonical":    {nil, "POST /act_777/adcreatives", metaAddAnswer{200, `{"id":"7001 "}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, Unconfirmed: true}, 1},
		"creative without an id":       {nil, "POST /act_777/adcreatives", metaAddAnswer{200, `{}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, Unconfirmed: true}, 1},
		"ad refused":                   {nil, "POST /act_777/ads", metaAddAnswer{400, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, CreativeID: "7001"}, 2},
		"ad throttled":                 {nil, "POST /act_777/ads", metaAddAnswer{429, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, Unconfirmed: true, CreativeID: "7001"}, 2},
		"ad id not canonical":          {activate, "POST /act_777/ads", metaAddAnswer{200, `{"id":"x/1"}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, Unconfirmed: true, CreativeID: "7001"}, 2},
		"creative named two ids":       {activate, "POST /act_777/adcreatives", metaAddAnswer{200, `{"id":"7001","id":"7000"}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, Unconfirmed: true}, 1},
		"ad named two ids":             {activate, "POST /act_777/ads", metaAddAnswer{200, `{"id":"903","id":"901"}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, Unconfirmed: true, CreativeID: "7001"}, 2},
		"activate refused":             {activate, "POST /903", metaAddAnswer{400, refused}, model.MetaAdAddWriteError{Stage: model.MetaAdAddActivate, CreativeID: "7001", AdID: "903"}, 3},
		"activate unconfirmed":         {activate, "POST /903", metaAddAnswer{500, `{}`}, model.MetaAdAddWriteError{Stage: model.MetaAdAddActivate, Unconfirmed: true, CreativeID: "7001", AdID: "903"}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			add := metaAdd()
			if tc.add != nil {
				tc.add(&add)
			}
			api := &metaAddAPI{answers: map[string]metaAddAnswer{tc.at: tc.answer}}
			got, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), add, metaAddImage)
			var we *model.MetaAdAddWriteError
			if got != nil || !errors.As(err, &we) {
				t.Fatalf("AddMetaAd = %+v, %v; want a write error", got, err)
			}
			if bare := *model.NewMetaAdAddWriteError(*we, nil); bare != tc.want {
				t.Errorf("write error = %+v, want %+v", bare, tc.want)
			}
			if w := api.writes(); len(w) != tc.writes {
				t.Errorf("writes = %v, want %d, each sent once", w, tc.writes)
			}
		})
	}
}

// Meta's signed thumbnail URL, echoed by a refusal, does not reach the error text.
func TestMeta_AddMetaAd_ThumbnailURLIsScrubbed(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"POST /act_777/adcreatives": {400,
		`{"error":{"message":"cannot fetch https://scontent.example/t.jpg?sig=SECRET","type":"OAuthException","code":100}}`}}}
	_, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }),
		&model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4})
	var we *model.MetaAdAddWriteError
	if !errors.As(err, &we) || we.VideoID != "9100" || we.Stage != model.MetaAdAddCreative || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error = %v (%+v)", err, we)
	}
}

// An unparsed answer to the ACTIVE write does not reach the error text, which is logged.
func TestMeta_AddMetaAd_ActivateErrorCarriesNoRawBody(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"POST /903": {502, `<html>proxy page RAWBODY</html>`}}}
	_, err := runMetaAdd(t, api, metaAddRow(), metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.Activate = true }), nil)
	var we *model.MetaAdAddWriteError
	if !errors.As(err, &we) || we.Stage != model.MetaAdAddActivate || !we.Unconfirmed || strings.Contains(err.Error(), "RAWBODY") || !strings.Contains(err.Error(), "502") {
		t.Fatalf("error = %v (%+v)", err, we)
	}
}

// No room in the shared asset memory is this service's state, not an invalid ad.
func TestMeta_AddMetaAd_NoAssetMemoryIsBusy(t *testing.T) {
	metaAddFlags(t)
	api := &metaAddAPI{}
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{asset: metaAddImage})
	budget := NewAssetReserver(MaxConcurrentVariantAssetBytes, testAssetContentionWait)
	holdWholeAssetBudget(t, budget)
	d.SetAssetReserver(budget)
	_, err := d.AddMetaAd(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), metaAddBrief(),
		metaAdd(func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }))
	if !errors.Is(err, domain.ErrMetaAdAddBusy) || errors.Is(err, domain.ErrMetaAdAddInvalid) || len(api.requests()) != 0 {
		t.Fatalf("error = %v after %v; want ErrMetaAdAddBusy and no request", err, api.requests())
	}
}
