// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// seedNewsletterWithPhoto is seedNewsletter plus one image in last issue's content, below its
// item: the next issue's image slot 1.
func seedNewsletterWithPhoto(rec *hubspotRec) {
	seedNewsletter(rec, "Acme Foundation")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.widgets["old_photo"] = map[string]any{"body": map[string]any{"module_id": 1367093, "link": "https://acme.example/october-meetup",
		"img": map[string]any{"src": "https://f.example/hubfs/october-meetup.png", "alt": "October meetup", "width": 300, "height": 200}}}
	rec.layout = []string{"logo", "old_item", "old_photo", "social", "sent_by", "footer"}
}

const bodyImageCfgPrefix = `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","previewText":"November preview",` +
	`"bodyHtml":"<h1>Acme Newsletter: November</h1><p>Lead-in.</p><p>[Image 1: the team]</p><h2>First item</h2><p>About it.</p>"`

// TestHubSpot_NewsletterKeepsThePreviousIssuesBodyImages: last issue's image stays in the
// draft, where the copy's slot line puts it, and the operator is told it is last issue's.
func TestHubSpot_NewsletterKeepsThePreviousIssuesBodyImages(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithPhoto(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(bodyImageCfgPrefix+`}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !resultContentStaged(t, camp) {
		t.Error("contentStaged = false")
	}
	layout, bodies := draftState(rec)
	if got, want := strings.Join(layout, ","), "logo,staging_body,old_photo,staging_body_2,social,sent_by,footer"; got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	if strings.Contains(bodies["staging_body"], "[Image") || strings.Contains(bodies["staging_body_2"], "[Image") {
		t.Errorf("the slot line must not be written: %v", bodies)
	}
	src, alt, link := headerImageOf(t, rec, "old_photo")
	if src != "https://f.example/hubfs/october-meetup.png" || alt != "October meetup" || link != "https://acme.example/october-meetup" {
		t.Errorf("kept image = %q / %q / %q, want last issue's as it was", src, alt, link)
	}
	if w := resultWarnings(t, camp); len(w) != 1 || w[0] != keptBodyImagesWarning(1, false) {
		t.Errorf("warnings = %v, want the kept-image warning alone", w)
	}
	if n := len(rec.FileUploads()); n != 0 {
		t.Errorf("file uploads = %d, want none for a kept image", n)
	}
}

// TestHubSpot_NewsletterWritesAStoredImageIntoItsSlot: an operator's own image for slot 1,
// stored for the brief, is uploaded once and written into last issue's module for the slot,
// with its alt text and link; nothing of last issue's is kept, so there is no warning.
func TestHubSpot_NewsletterWritesAStoredImageIntoItsSlot(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithPhoto(rec)
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)

	cfg := bodyImageCfgPrefix + `,"bodyImages":[{"assetId":"` + headerAssetID + `","alt":"The November team","link":"https://acme.example/team"}]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if w := resultWarnings(t, camp); len(w) != 0 {
		t.Errorf("an issue with its own image needs no warning, got %v", w)
	}
	uploads := rec.FileUploads()
	if len(uploads) != 1 || !strings.HasPrefix(uploads[0], "newsletter-image-1-"+assets.asset.Checksum[:12]+"-") {
		t.Fatalf("file uploads = %v, want one newsletter-image-1-<checksum>-<hash>.png", uploads)
	}
	layout, _ := draftState(rec)
	if got, want := strings.Join(layout, ","), "logo,staging_body,staging_image_1,staging_body_2,social,sent_by,footer"; got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	src, alt, link := headerImageOf(t, rec, "staging_image_1")
	if !strings.Contains(src, "/email-staging/"+uploads[0]) || alt != "The November team" || link != "https://acme.example/team" {
		t.Errorf("slot 1 = %q / %q / %q, want the hosted upload with this issue's alt and link", src, alt, link)
	}
	if want := "cncf/brief-1/" + strings.ToLower(headerAssetID); len(assets.calls) != 1 || assets.calls[0] != want {
		t.Errorf("asset lookups = %v, want [%s]", assets.calls, want)
	}
}

// TestHubSpot_NewsletterRefusesABadSlotImageBeforeCloning: a wrong asset id in a slot, or too
// many slots, is refused pre-create with nothing cloned.
func TestHubSpot_NewsletterRefusesABadSlotImageBeforeCloning(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithPhoto(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{err: domain.ErrNotFound})

	cfg := bodyImageCfgPrefix + `,"bodyImages":[{},{"assetId":"` + headerAssetID + `"}]}}`
	_, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err == nil || !strings.Contains(err.Error(), "hubspotConfig.bodyImages[1].assetId") || !strings.Contains(err.Error(), "does not exist for this brief") {
		t.Fatalf("err = %v, want a refusal naming the slot's asset", err)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a pre-create refusal must be NoUpstreamCreate, got %T: %v", err, err)
	}

	many := bodyImageCfgPrefix + `,"bodyImages":[` + strings.Repeat(`{"imageUrl":"https://acme.example/x.png"},`, maxBodyImages) + `{}]}}`
	_, err = d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(many))
	if err == nil || !strings.Contains(err.Error(), "at most 10 are accepted") {
		t.Fatalf("err = %v, want the slot-count refusal", err)
	}
	if rec.SawClone() {
		t.Error("the email was cloned before the slot images were checked")
	}
}

// TestHubSpot_NewsletterSaysWhenASlotImageCannotBeHosted: an image link the network guard
// refuses leaves last issue's image in the slot, staged and REPORTED by slot number.
func TestHubSpot_NewsletterSaysWhenASlotImageCannotBeHosted(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithPhoto(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := bodyImageCfgPrefix + `,"bodyImages":[{"imageUrl":"http://[2a01:4f8:808:808::a9fe:a9fe]/team.png"}]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch must stay best-effort on a refused image: %v", err)
	}
	if !resultContentStaged(t, camp) {
		t.Error("the issue itself still lands: contentStaged = false")
	}
	warnings := resultWarnings(t, camp)
	if len(warnings) != 2 || !strings.HasPrefix(warnings[0], "Image 1 could not be added to the draft:") || warnings[1] != keptBodyImagesWarning(1, false) {
		t.Errorf("warnings = %v, want the slot's failure then the kept-image warning", warnings)
	}
	src, _, _ := headerImageOf(t, rec, "old_photo")
	if src != "https://f.example/hubfs/october-meetup.png" {
		t.Errorf("slot 1 = %q, want last issue's image kept", src)
	}
}

// seedNewsletterWithTwoPhotos is seedNewsletterWithPhoto with a second content image after the
// first: slots 1 and 2.
func seedNewsletterWithTwoPhotos(rec *hubspotRec) {
	seedNewsletterWithPhoto(rec)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.widgets["old_photo2"] = map[string]any{"body": map[string]any{"module_id": 1367093,
		"img": map[string]any{"src": "https://f.example/hubfs/october-promo.png", "alt": "October promo", "width": 300, "height": 120}}}
	rec.layout = []string{"logo", "old_item", "old_photo", "old_photo2", "social", "sent_by", "footer"}
}

// imageKeys are the layout's keys that place one of the seeded photos, in order.
func imageKeys(layout []string) []string {
	var out []string
	for _, k := range layout {
		if strings.HasPrefix(k, "old_photo") {
			out = append(out, k)
		}
	}
	return out
}

// TestHubSpot_NewsletterABVariantResolvesSlotsAgainstThePreviousIssue: the issue's body names only
// slot 2 (slot 1 is dropped) or names the slots in reverse. Variant B must resolve [Image N] to the
// previous issue's slots as A does, not to the staged issue's renumbered images, for a
// preview-text-only variant and for one with its own body.
func TestHubSpot_NewsletterABVariantResolvesSlotsAgainstThePreviousIssue(t *testing.T) {
	cases := []struct {
		name        string
		bodyA       string
		extra       string
		wantA       string
		wantVariant string
	}{
		{
			name:        "preview text only, slot 1 dropped",
			bodyA:       `<h1>November</h1><p>[Image 2]</p><h2>First item</h2><p>About it.</p>`,
			extra:       `"previewTextB":"B preview"`,
			wantA:       "old_photo2",
			wantVariant: "old_photo2",
		},
		{
			name:        "own body, slots reordered",
			bodyA:       `<h1>November</h1><p>[Image 2]</p><h2>First item</h2><p>About it.</p><p>[Image 1]</p>`,
			extra:       `"bodyHtmlB":"<h1>November B</h1><p>[Image 1]</p><h2>Item B</h2><p>B.</p><p>[Image 2]</p>"`,
			wantA:       "old_photo2,old_photo",
			wantVariant: "old_photo,old_photo2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := hubspotServer(t)
			seedNewsletterWithTwoPhotos(rec)
			aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
			d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

			body, _ := json.Marshal(tc.bodyA)
			cfg := `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","previewText":"November preview",` +
				`"abTestEnabled":true,"subjectB":"B",` + tc.extra + `,"bodyHtml":` + string(body) + `}}`
			if _, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			layout, _ := draftState(rec)
			if got := strings.Join(imageKeys(layout), ","); got != tc.wantA {
				t.Errorf("issue images = %s, want %s (layout %v)", got, tc.wantA, layout)
			}
			variantLayout, _ := rec.variantDraftState()
			if got := strings.Join(imageKeys(variantLayout), ","); got != tc.wantVariant {
				t.Errorf("variant images = %s, want %s (layout %v)", got, tc.wantVariant, variantLayout)
			}
		})
	}
}

// TestHubSpot_EventEmailIgnoresBodyImages: bodyImages is a newsletter-only field. An event email
// naming an asset id that does not exist is not refused over it, and nothing is loaded for it.
func TestHubSpot_EventEmailIgnoresBodyImages(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := `{"hubspotConfig":{"sourceEmailId":"555","subject":"Join us","bodyHtml":"<p>Hello</p>","bodyImages":[{"assetId":"not-a-uuid"}]}}`
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, json.RawMessage(cfg)); err != nil {
		t.Fatalf("an event email must not be refused over bodyImages, a newsletter-only field: %v", err)
	}
	if !rec.SawClone() {
		t.Error("the event email must be staged")
	}
}

// seedFooterlessNewsletterWithPhoto is seedNewsletterWithPhoto on a clone with no footer this
// service recognises: its content is written by the full rebuild.
func seedFooterlessNewsletterWithPhoto(rec *hubspotRec) {
	seedNewsletterWithPhoto(rec)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.layout = []string{"logo", "old_item", "old_photo"}
}

// TestHubSpot_FooterlessNewsletterWritesItsSlotImagesAsModules: the full rebuild has no previous
// issue's image modules to keep, so a slot line with an image of this issue's own is written as
// that image in an image module of its own, where the next issue reads its slots from. Never the
// literal "[Image N]", and never an image buried in the text.
func TestHubSpot_FooterlessNewsletterWritesItsSlotImagesAsModules(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)

	cfg := bodyImageCfgPrefix + `,"bodyImages":[{"assetId":"` + headerAssetID + `","alt":"The November team","link":"https://acme.example/team"}]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	uploads := rec.FileUploads()
	if len(uploads) != 1 {
		t.Fatalf("file uploads = %v, want the slot image hosted once", uploads)
	}
	layout, bodies := draftState(rec)
	joined := strings.Join(layout, ",")
	if !strings.Contains(joined, "staging_body,staging_image_1,staging_body_2") {
		t.Fatalf("layout = %s, want the slot image as its own module between the text modules", joined)
	}
	src, alt, link := headerImageOf(t, rec, "staging_image_1")
	if !strings.Contains(src, "/email-staging/"+uploads[0]) || alt != "The November team" || link != "https://acme.example/team" {
		t.Errorf("slot 1 = %q / %q / %q, want the hosted upload with its alt and link", src, alt, link)
	}
	for key, b := range bodies {
		if strings.Contains(b, "[Image") || strings.Contains(b, "<img") {
			t.Errorf("module %s carries the slot in its text: %q", key, b)
		}
	}
	for _, w := range resultWarnings(t, camp) {
		if strings.Contains(w, "image slot") {
			t.Errorf("every slot had an image, want no slots-left-out warning, got %q", w)
		}
	}
}

// TestHubSpot_FooterlessNewsletterSaysWhichSlotsWereLeftOut: with no image of its own, a slot
// line in a rebuilt draft is removed (the previous issue's image cannot be carried over) and the
// operator is told.
func TestHubSpot_FooterlessNewsletterSaysWhichSlotsWereLeftOut(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(bodyImageCfgPrefix+`}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	_, bodies := draftState(rec)
	for key, b := range bodies {
		if strings.Contains(b, "[Image") {
			t.Errorf("module %s carries the literal slot line: %q", key, b)
		}
	}
	found := false
	for _, w := range resultWarnings(t, camp) {
		if w == newsletterSlotsNotKeptWarning(1, false) {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %v, want the slots-left-out warning", resultWarnings(t, camp))
	}
}

// TestHubSpot_NewsletterResolvesOneAssetOnceAcrossSlotsAndHero: one stored photo named by the
// hero and by all ten slots, in four of uuid.Parse's spellings, is read, held and charged against
// the memory budget once, and uploaded once. The budget here holds that photo once and not twice,
// so charging it per slot refuses the stage.
func TestHubSpot_NewsletterResolvesOneAssetOnceAcrossSlotsAndHero(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithTwoPhotos(rec)
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)
	d.SetAssetReserver(NewAssetReserver(assets.asset.ByteSize+assets.asset.ByteSize/2, 50*time.Millisecond))

	lower := strings.ToLower(headerAssetID)
	spellings := []string{headerAssetID, lower, "{" + lower + "}", "urn:uuid:" + lower, strings.ReplaceAll(lower, "-", "")}
	entries := make([]string, 0, maxBodyImages)
	for i := 0; i < maxBodyImages; i++ {
		entries = append(entries, `{"assetId":"`+spellings[i%len(spellings)]+`"}`)
	}
	cfg := bodyImageCfgPrefix + `,"heroAssetId":"` + headerAssetID + `","bodyImages":[` + strings.Join(entries, ",") + `]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("one image named eleven times must fit a budget that holds it once: %v", err)
	}
	if !resultContentStaged(t, camp) {
		t.Error("contentStaged = false")
	}
	if n := len(assets.calls); n != 1 {
		t.Errorf("asset reads = %d (%v), want the one asset read once", n, assets.calls)
	}
	if uploads := rec.FileUploads(); len(uploads) != 1 {
		t.Errorf("file uploads = %v, want the one asset uploaded once and shared by the hero and every slot", uploads)
	}
}

// TestHubSpot_FooterlessNewsletterVariantSaysWhichOfItsSlotsWereLeftOut: variant B's own body
// can name a slot the issue's does not; under the rebuild that slot is left out of B too, and
// the operator is told about B, not only about A.
func TestHubSpot_FooterlessNewsletterVariantSaysWhichOfItsSlotsWereLeftOut(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","previewText":"November preview",` +
		`"bodyHtml":"<h1>Acme Newsletter: November</h1><p>Lead-in.</p>","abTestEnabled":true,` +
		`"bodyHtmlB":"<h1>November at Acme</h1><p>[Image 1]</p><p>[Image 2]</p><p>Lead-in.</p>"}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	want := newsletterSlotsNotKeptWarning(2, true)
	found := false
	for _, w := range resultWarnings(t, camp) {
		if w == want {
			found = true
		}
		if w == newsletterSlotsNotKeptWarning(2, false) || w == newsletterSlotsNotKeptWarning(1, false) {
			t.Errorf("the issue's own body names no slot, so no issue warning is due: %q", w)
		}
	}
	if !found {
		t.Errorf("warnings = %v, want %q", resultWarnings(t, camp), want)
	}
}

// TestHubSpot_NewsletterVariantCreationThatIsNotConfirmedIsReportedOnce: HubSpot's answer to
// the variant creation is ambiguous (a 429 on a mutating request), so a variant may exist that the
// result cannot name. The operator is told to check before sending, and the creation is not
// attempted again by the fallback, which would make a second variant. Both paths: a footerless
// clone (the rebuild) and a clone with chrome.
func TestHubSpot_NewsletterVariantCreationThatIsNotConfirmedIsReportedOnce(t *testing.T) {
	for name, seed := range map[string]func(*hubspotRec){
		"footerless":  seedFooterlessNewsletterWithPhoto,
		"kept chrome": func(rec *hubspotRec) { seedNewsletter(rec, "Acme Foundation") },
	} {
		t.Run(name, func(t *testing.T) {
			srv, rec := hubspotServer(t)
			seed(rec)
			rec.abVariantFails = true
			aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
			d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

			cfg := strings.Replace(newsletterCfg, `"sourceEmailId":"555",`, `"sourceEmailId":"555","abTestEnabled":true,"subjectB":"B",`, 1)
			camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
			if err != nil {
				t.Fatalf("an unconfirmed variant must not fail the dispatch: %v", err)
			}
			if n := rec.CreateVariationCalls(); n != 1 {
				t.Errorf("variant creation requests = %d, want 1: a second attempt could make a second variant", n)
			}
			n := 0
			for _, w := range resultWarnings(t, camp) {
				if w == abVariantUnconfirmedWarning {
					n++
				}
			}
			if n != 1 {
				t.Errorf("warnings = %v, want the unconfirmed-variant warning once", resultWarnings(t, camp))
			}
		})
	}
}

// TestHubSpot_NewsletterVariantCreationRefusedOutrightIsNotRetried: a definite refusal created
// nothing, so it needs no warning, and the fallback does not try the creation again.
func TestHubSpot_NewsletterVariantCreationRefusedOutrightIsNotRetried(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	rec.abVariantRefused = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := strings.Replace(newsletterCfg, `"sourceEmailId":"555",`, `"sourceEmailId":"555","abTestEnabled":true,"subjectB":"B",`, 1)
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if n := rec.CreateVariationCalls(); n != 1 {
		t.Errorf("variant creation requests = %d, want 1", n)
	}
	for _, w := range resultWarnings(t, camp) {
		if w == abVariantUnconfirmedWarning {
			t.Errorf("a definite refusal created nothing; got %q", w)
		}
	}
}

// TestHubSpot_FooterlessNewsletterVariantGetsTheIssuesSlotImages: on a clone with no footer to
// keep, variant B is rebuilt like the issue, so its [Image N] lines become the slot's own image as
// an image module of the slot family, never the literal text.
func TestHubSpot_FooterlessNewsletterVariantGetsTheIssuesSlotImages(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)

	cfg := bodyImageCfgPrefix + `,"abTestEnabled":true,"subjectB":"B","bodyImages":[{"assetId":"` + headerAssetID + `","alt":"The November team"}]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	layout, bodies := rec.variantDraftState()
	if !strings.Contains(strings.Join(layout, ","), "staging_body,staging_image_1,staging_body_2") {
		t.Fatalf("variant layout = %v, want the slot image as its own module between the text modules", layout)
	}
	for key, b := range bodies {
		if strings.Contains(b, "[Image") {
			t.Errorf("variant module %s carries the literal slot line: %q", key, b)
		}
	}
	var blob struct {
		ABTestVariant struct {
			ID string `json:"id"`
		} `json:"abTestVariant"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil || blob.ABTestVariant.ID != "998" {
		t.Errorf("result abTestVariant = %+v (%v), want the variant's id", blob.ABTestVariant, err)
	}
	for _, w := range resultWarnings(t, camp) {
		if w == newsletterVariantUnfinishedWarning {
			t.Errorf("variant B was finished; got %q", w)
		}
	}
}

// TestHubSpot_FooterlessNewsletterVariantThatCannotBeFinishedIsReported: the rebuild path's half
// of the unfinished-B contract. B is a copy of the previous issue, so a failed rebuild of it may
// leave last issue's copy in the test: its id is kept for repair and the operator is told.
func TestHubSpot_FooterlessNewsletterVariantThatCannotBeFinishedIsReported(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	rec.variantContentFails = true
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := strings.Replace(newsletterCfg, `"sourceEmailId":"555",`, `"sourceEmailId":"555","abTestEnabled":true,"subjectB":"B",`, 1)
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("an unfinished variant must not fail the dispatch: %v", err)
	}
	var blob struct {
		ABTestVariant struct {
			ID string `json:"id"`
		} `json:"abTestVariant"`
	}
	if err := json.Unmarshal(camp.Result, &blob); err != nil || blob.ABTestVariant.ID != "998" {
		t.Errorf("result abTestVariant = %+v (%v), want the variant's id kept for repair", blob.ABTestVariant, err)
	}
	found := false
	for _, w := range resultWarnings(t, camp) {
		if w == newsletterVariantUnfinishedWarning {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %v, want the variant-unfinished warning", resultWarnings(t, camp))
	}
}
