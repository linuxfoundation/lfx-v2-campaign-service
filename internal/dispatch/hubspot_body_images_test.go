// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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
	if w := resultWarnings(t, camp); len(w) != 1 || w[0] != keptBodyImagesWarning(1) {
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
	if len(warnings) != 2 || !strings.HasPrefix(warnings[0], "Image 1 could not be added to the draft:") || warnings[1] != keptBodyImagesWarning(1) {
		t.Errorf("warnings = %v, want the slot's failure then the kept-image warning", warnings)
	}
	src, _, _ := headerImageOf(t, rec, "old_photo")
	if src != "https://f.example/hubfs/october-meetup.png" {
		t.Errorf("slot 1 = %q, want last issue's image kept", src)
	}
}
