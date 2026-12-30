// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// jsonString quotes s as a JSON string value.
func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// TestHubSpot_NewsletterVariantBodyMatrix is variant B's half of the body matrix
// (hubspot.TestNewsletterBodyMatrix is the writers'): every shape of bodyHtmlB, on a clone with
// the brand's chrome and on one without. A B body with content of its own is written as B's; one
// with no text and no slot line is no body at all, and B takes the issue's, on BOTH paths. B is
// always finished, and never carries "[Image N]" as text.
func TestHubSpot_NewsletterVariantBodyMatrix(t *testing.T) {
	bodiesB := map[string]string{
		"no text, no slots":   `<p> </p>`,
		"no text, slot lines": `<p>[Image 1]</p>`,
		"text, no slots":      `<h1>B</h1><p>Only Words.</p>`,
		"text, slot lines":    `<h1>B</h1><p>[Image 1]</p><p>Words after.</p>`,
	}
	seeds := map[string]func(*hubspotRec){"kept chrome": seedNewsletterWithPhoto, "full rebuild": seedFooterlessNewsletterWithPhoto}
	for bodyName, bodyB := range bodiesB {
		for seedName, seed := range seeds {
			t.Run(bodyName+"/"+seedName, func(t *testing.T) {
				srv, rec := hubspotServer(t)
				seed(rec)
				assets := storedHeaderImage(t)
				aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
				d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
				d.SetCreativeAssetRepo(assets)

				cfg := bodyImageCfgPrefix + `,"abTestEnabled":true,"subjectB":"B","bodyHtmlB":` + jsonString(bodyB) +
					`,"bodyImages":[{"assetId":"` + headerAssetID + `"}]}}`
				camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
				if err != nil {
					t.Fatalf("Dispatch: %v", err)
				}
				for _, w := range resultWarnings(t, camp) {
					if w == newsletterVariantUnfinishedWarning {
						t.Fatalf("variant B was not finished: %v", resultWarnings(t, camp))
					}
				}
				_, bodies := rec.variantDraftState()
				all := ""
				for key, b := range bodies {
					if strings.Contains(b, "[Image") {
						t.Errorf("variant module %s carries a slot line as text: %q", key, b)
					}
					all += b
				}
				switch bodyName {
				case "no text, no slots":
					if !strings.Contains(all, "First item") {
						t.Errorf("a B body with no content must give way to the issue's; B holds %v", bodies)
					}
				case "text, no slots", "text, slot lines":
					if !strings.Contains(all, "Words") || strings.Contains(all, "First item") {
						t.Errorf("B must carry its own body, not the issue's: %v", bodies)
					}
				}
			})
		}
	}
}

// TestHubSpot_NewsletterWithoutCopyIsNotStagedAndSaysWhy: the issue's half of the matrix that
// cannot stage. A body with no text and no slot line is no copy; the clone is left as it is, and
// the operator is told, with a second line when images were supplied for slots no copy places.
func TestHubSpot_NewsletterWithoutCopyIsNotStagedAndSaysWhy(t *testing.T) {
	const abTest = `,"abTestEnabled":true,"subjectB":"B","bodyHtmlB":"<p>[Image 1]</p><p>B words.</p>"`
	for name, tc := range map[string]struct {
		body   string
		images string
		want   []string
	}{
		"blank body":     {``, ``, []string{newsletterNoCopyWarning}},
		"invisible body": {`<p> </p>`, ``, []string{newsletterNoCopyWarning}},
		"invisible body with an A/B test": {`<p> </p>`, abTest,
			[]string{newsletterNoCopyWarning, newsletterVariantWithoutCopyWarning}},
		"slot lines no image fills":                  {`<p>[Image 7]</p>`, ``, []string{newsletterNoSlotImageWarning}},
		"slot lines no image fills with an A/B test": {`<p>[Image 7]</p>`, abTest, []string{newsletterNoSlotImageWarning, newsletterVariantWithoutCopyWarning}},
		"invisible body with images":                 {`<p> </p>`, `,"bodyImages":[{"imageUrl":"https://acme.example/x.png"}]`, []string{newsletterNoCopyWarning, newsletterImagesWithoutCopyWarning}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rec := hubspotServer(t)
			seedNewsletterWithPhoto(rec)
			aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
			d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

			cfg := `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","bodyHtml":` + jsonString(tc.body) + tc.images + `}}`
			camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if resultContentStaged(t, camp) {
				t.Error("no copy was supplied; contentStaged must be false")
			}
			layout, _ := draftState(rec)
			if got := strings.Join(layout, ","); got != "logo,old_item,old_photo,social,sent_by,footer" {
				t.Errorf("layout = %s, want the clone left as it was", got)
			}
			if n := len(rec.FileUploads()); n != 0 {
				t.Errorf("file uploads = %d, want none for images no copy places", n)
			}
			if _, variant := rec.variantDraftState(); len(variant) != 0 {
				t.Errorf("a variant was created with nothing to test: %v", variant)
			}
			if got := resultWarnings(t, camp); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("warnings = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHubSpot_FooterlessNewsletterWithoutASlotImageIsLeftAlone: on a clone with no footer to keep,
// even a slot the previous issue filled has no image, because the rebuild keeps none. Nothing is
// written, so the operator is not told of a standard footer or of slots left out (#754).
func TestHubSpot_FooterlessNewsletterWithoutASlotImageIsLeftAlone(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedFooterlessNewsletterWithPhoto(rec)
	before, _ := draftState(rec)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := `{"hubspotConfig":{"sourceEmailId":"555","subject":"Acme Newsletter: November","bodyHtml":"<p>[Image 1]</p>"}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if after, _ := draftState(rec); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("layout = %v, want the clone left as it was: %v", after, before)
	}
	if got, want := resultWarnings(t, camp), []string{newsletterNoSlotImageWarning}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("warnings = %v, want %v", got, want)
	}
}

// TestHubSpot_NewsletterVariantWarnsAboutItsOwnKeptImages: the two halves of a test can place
// different slots. The issue fills slot 1 with its own image and keeps nothing of last issue's;
// variant B's own body names slot 2, which only last issue's photo fills. B's outcome draws the
// same warning the issue's would (newsletterWriteWarnings), named as B's.
func TestHubSpot_NewsletterVariantWarnsAboutItsOwnKeptImages(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletterWithTwoPhotos(rec)
	assets := storedHeaderImage(t)
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))
	d.SetCreativeAssetRepo(assets)

	cfg := bodyImageCfgPrefix + `,"abTestEnabled":true,"subjectB":"B","bodyHtmlB":` + jsonString(`<h1>B</h1><p>[Image 2]</p><p>Words.</p>`) +
		`,"bodyImages":[{"assetId":"` + headerAssetID + `"}]}}`
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	warnings := resultWarnings(t, camp)
	if !containsString(warnings, keptBodyImagesWarning(1, true)) {
		t.Errorf("warnings = %v, want B's kept-image warning", warnings)
	}
	if containsString(warnings, keptBodyImagesWarning(1, false)) {
		t.Errorf("the issue replaced its only slot; it keeps nothing of last issue's: %v", warnings)
	}
}

// TestHubSpot_NewsletterHeaderWarningIsToldOnceForBothHalves: both halves keep the same
// issue-specific header, so its warning is computed for each and told once.
func TestHubSpot_NewsletterHeaderWarningIsToldOnceForBothHalves(t *testing.T) {
	srv, rec := hubspotServer(t)
	seedNewsletter(rec, "Acme Newsletter November 2026")
	aud := fakeAudienceReader{auds: builtHubSpotAudience("26724", nil)}
	d := NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{}, aud, hubspot.WithBaseURL(srv.URL))

	cfg := strings.Replace(newsletterCfg, `"sourceEmailId":"555",`, `"sourceEmailId":"555","abTestEnabled":true,"subjectB":"B",`, 1)
	camp, err := d.Dispatch(context.Background(), newsletterBrief(), model.ProviderHubSpot, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	n := 0
	for _, w := range resultWarnings(t, camp) {
		if strings.HasPrefix(w, "The header image was kept from the previous issue") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("header warning told %d times, want once: %v", n, resultWarnings(t, camp))
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
