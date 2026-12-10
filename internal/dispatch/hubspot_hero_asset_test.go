// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// headerAssetID is the stored asset the tests below name; its spelling is deliberately upper
// case so the canonical form written back to the config can be told from the caller's.
const headerAssetID = "0F3B8D6C-6A4E-4C1B-9A0E-1D2C3B4A5F60"

// storedHeaderImage is a stored PNG asset: real image bytes, since the upload sniffs them.
func storedHeaderImage(t *testing.T) *fakeCreativeAssets {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 0x35, G: 0x1c, B: 0x75, A: 0xff})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return &fakeCreativeAssets{asset: &model.CreativeAsset{
		ID: strings.ToLower(headerAssetID), ProjectID: "cncf", BriefID: "brief-1",
		MimeType: model.MimeTypePNG, Bytes: buf.Bytes(), ByteSize: int64(buf.Len()),
		Checksum: hex.EncodeToString(sum[:]),
	}}
}

// headerAssetCfg is newsletterCfg plus a stored header image, its link and its alt text.
const headerAssetCfg = `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","previewText":"November preview",` +
	`"heroAssetId":"` + headerAssetID + `","heroLinkUrl":"https://acme.example/november","heroImageAlt":"Acme Newsletter: November",` +
	`"bodyHtml":"<h1>Acme Newsletter: November</h1><p>Lead-in.</p><h2>First item</h2><p>About it.</p>"}}`

// headerImageOf is the image module `key` as the fake draft holds it: its src, alt and link.
func headerImageOf(t *testing.T, rec *hubspotRec, key string) (src, alt, link string) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	body, _ := rec.widgets[key]["body"].(map[string]any)
	img, _ := body["img"].(map[string]any)
	if img == nil {
		t.Fatalf("module %q has no image body: %v", key, rec.widgets[key])
	}
	src, _ = img["src"].(string)
	alt, _ = img["alt"].(string)
	link, _ = body["link"].(string)
	return src, alt, link
}

// TestHubSpot_NewsletterWritesAStoredHeaderImageIntoTheHeader is the image issue: an operator's
// own header image, stored for the brief, is uploaded to the portal ONCE and written into the
// previous issue's header module, which keeps its place and its settings. The previous issue's
// issue-specific banner name draws no warning, because the header is now this issue's own.
func TestHubSpot_NewsletterWritesAStoredHeaderImageIntoTheHeader(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletter(rec, "Acme Newsletter banner October 2026")
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)

	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(headerAssetCfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !resultContentStaged(t, camp) {
		t.Error("result contentStaged = false, want true")
	}
	if w := resultWarnings(t, camp); len(w) != 0 {
		t.Errorf("a header this issue supplied needs no warning, got %v", w)
	}

	uploads := rec.FileUploads()
	if len(uploads) != 1 {
		t.Fatalf("file uploads = %v, want exactly one", uploads)
	}
	if !strings.HasPrefix(uploads[0], "header-image-"+assets.asset.Checksum[:12]+"-") || !strings.HasSuffix(uploads[0], ".png") {
		t.Errorf("uploaded as %q, want header-image-<checksum>-<hash>.png", uploads[0])
	}
	layout, _ := draftState(rec)
	if got, want := strings.Join(layout, ","), "logo,staging_body,staging_body_2,social,sent_by,footer"; got != want {
		t.Fatalf("layout = %s\nwant     %s (the header module keeps its place; no second image section)", got, want)
	}
	src, alt, link := headerImageOf(t, rec, "logo")
	if !strings.Contains(src, "/email-staging/"+uploads[0]) {
		t.Errorf("header src = %q, want the hosted upload", src)
	}
	if alt != "Acme Newsletter: November" || link != "https://acme.example/november" {
		t.Errorf("header alt/link = %q / %q, want this issue's", alt, link)
	}
	// Scoped to the dispatching brief, by the canonical id.
	if want := "cncf/brief-1/" + strings.ToLower(headerAssetID); len(assets.calls) != 1 || assets.calls[0] != want {
		t.Errorf("asset lookups = %v, want [%s]", assets.calls, want)
	}
}

// TestHubSpot_NewsletterRefusesAnUnknownHeaderAssetBeforeCloning: a wrong asset id is the
// operator's to fix, so it is refused pre-create and no draft is left behind in the portal.
func TestHubSpot_NewsletterRefusesAnUnknownHeaderAssetBeforeCloning(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletter(rec, "Acme Foundation")
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{err: domain.ErrNotFound})

	_, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(headerAssetCfg))
	if err == nil || !strings.Contains(err.Error(), "does not exist for this brief") {
		t.Fatalf("err = %v, want a refusal naming the missing asset", err)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Errorf("a pre-create refusal must be NoUpstreamCreate, got %T: %v", err, err)
	}
	rec.mu.Lock()
	cloned := rec.sawClone
	rec.mu.Unlock()
	if cloned {
		t.Error("the email was cloned before the header asset was checked")
	}

	// And without a store at all, the same: refused, nothing created.
	bare := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	_, err = bare.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(headerAssetCfg))
	if err == nil || !strings.Contains(err.Error(), "creative-asset store is not configured") {
		t.Fatalf("err = %v, want the unconfigured-store refusal", err)
	}
}

// TestHubSpot_NewsletterSaysWhenTheHeaderUploadFails pins the best-effort half: the asset was
// accepted, so a file manager that refuses the upload leaves the draft with the previous
// issue's header, staged and REPORTED, never a failed dispatch.
func TestHubSpot_NewsletterSaysWhenTheHeaderUploadFails(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletter(rec, "Acme Foundation")
	rec.mu.Lock()
	rec.fileUploadFails = true
	rec.mu.Unlock()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(storedHeaderImage(t))

	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(headerAssetCfg))
	if err != nil {
		t.Fatalf("Dispatch must stay best-effort on a refused upload: %v", err)
	}
	if !resultContentStaged(t, camp) {
		t.Error("the issue itself still lands: contentStaged = false")
	}
	warnings := resultWarnings(t, camp)
	if len(warnings) != 1 || warnings[0] != heroAssetFailureWarning {
		t.Errorf("warnings = %v, want the upload-failed warning alone", warnings)
	}
	src, _, _ := headerImageOf(t, rec, "logo")
	if src != "https://f.example/hubfs/acme-logo.png" {
		t.Errorf("header src = %q, want the previous issue's kept as it was", src)
	}
}

// TestHubSpot_AnEventEmailTakesItsHeroFromAStoredAsset: the same config field serves the full
// rebuild, where the hosted upload becomes the hero banner in place of a scraped URL.
func TestHubSpot_AnEventEmailTakesItsHeroFromAStoredAsset(t *testing.T) {
	srv, rec := hubspotServer(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(storedHeaderImage(t))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","bodyHtml":"<p>b</p>","heroAssetId":"` + headerAssetID + `",` +
		`"heroImageUrl":"https://ignored.example/hero.png","heroLinkUrl":"https://events.example/kc"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if w := resultWarnings(t, camp); len(w) != 0 {
		t.Errorf("warnings = %v, want none", w)
	}
	uploads := rec.FileUploads()
	if len(uploads) != 1 {
		t.Fatalf("file uploads = %v, want one (the asset), and no download of the ignored URL", uploads)
	}
	src, _, link := headerImageOf(t, rec, "staging_banner")
	if !strings.Contains(src, "/email-staging/"+uploads[0]) || link != "https://events.example/kc" {
		t.Errorf("hero = %q -> %q, want the hosted asset linking to the event", src, link)
	}
}

// TestHubSpot_AnEventEmailSaysItHasNoHeroWhenTheUploadFails: an event email has no previous
// issue's header to keep. A refused upload stages it without a hero, and the warning says that,
// not that a header was kept.
func TestHubSpot_AnEventEmailSaysItHasNoHeroWhenTheUploadFails(t *testing.T) {
	srv, rec := hubspotServer(t)
	rec.mu.Lock()
	rec.fileUploadFails = true
	rec.mu.Unlock()
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(storedHeaderImage(t))

	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","bodyHtml":"<p>b</p>","heroAssetId":"` + headerAssetID + `"}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderHubSpot, cfg)
	if err != nil {
		t.Fatalf("Dispatch must stay best-effort on a refused upload: %v", err)
	}
	if w := resultWarnings(t, camp); len(w) != 1 || w[0] != heroAssetNoHeroWarning {
		t.Errorf("warnings = %v, want the no-hero warning alone", w)
	}
}
