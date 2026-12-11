// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"strings"
	"testing"
)

// imageModule is an image module's img object and link as the saved draft holds them.
func imageModule(t *testing.T, widgets map[string]map[string]any, key string) (img map[string]any, link string) {
	t.Helper()
	body, _ := widgets[key]["body"].(map[string]any)
	img, _ = body["img"].(map[string]any)
	if img == nil {
		t.Fatalf("module %q is not an image module: %v", key, widgets[key])
	}
	link, _ = body["link"].(string)
	return img, link
}

// TestReplaceEmailBodyKeepingChrome_ReplacesTheHeaderImageInPlace: a supplied header image goes
// into the module the brand's header already has, so the header keeps its section, its module
// settings and its place; only the file, its link and (when given) its alt text change. The
// stored size of the previous file is dropped so the editor measures the new one.
func TestReplaceEmailBodyKeepingChrome_ReplacesTheHeaderImageInPlace(t *testing.T) {
	c, _ := rebuildTestServer(t, newsletterDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:    `<h1>Acme Newsletter: November</h1><p>Lead-in.</p>`,
		HeaderImage: &HeaderImage{Src: "https://f.example/hubfs/email-staging/november.png", Link: "https://acme.example/november"},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, order, _ := savedDraft(t, c)

	if order[0] != "logo" || strings.Contains(strings.Join(order, ","), "staging_header_image") {
		t.Fatalf("layout = %v, want the brand's own header module first and no inserted image section", order)
	}
	img, link := imageModule(t, widgets, "logo")
	if img["src"] != "https://f.example/hubfs/email-staging/november.png" || link != "https://acme.example/november" {
		t.Errorf("header = %v -> %q, want the supplied file and link", img, link)
	}
	if img["alt"] != "Acme Foundation" {
		t.Errorf("alt = %v, want the previous alt kept when none is supplied", img["alt"])
	}
	if _, stale := img["height"]; stale || img["width"] != float64(emailContentWidth) {
		t.Errorf("size = %v x %v, want the content width and no stored height", img["width"], img["height"])
	}
	body, _ := widgets["logo"]["body"].(map[string]any)
	if body["module_id"] != float64(1367093) {
		t.Errorf("the module's own settings were lost: %v", body)
	}
	if !kept.HeaderReplaced || kept.HeaderImage == nil || kept.HeaderImage.Src != "https://f.example/hubfs/email-staging/november.png" || kept.HeaderImage.Alt != "Acme Foundation" {
		t.Errorf("kept = %+v, want HeaderReplaced with the written image", kept)
	}
}

// TestReplaceEmailBodyKeepingChrome_InsertsAHeaderImageWhenTheDraftOpensWithText: a previous
// issue with no header image gets one image section ahead of the content, in the shape the full
// rebuild gives a hero, and the footer stays where it was.
func TestReplaceEmailBodyKeepingChrome_InsertsAHeaderImageWhenTheDraftOpensWithText(t *testing.T) {
	draft := newsletterDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	delete(widgets, "logo")
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	main["sections"] = sections[1:]
	c, _ := rebuildTestServer(t, draft)

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:    `<h1>Acme Newsletter: November</h1><p>Lead-in.</p>`,
		HeaderImage: &HeaderImage{Src: "https://f.example/hubfs/email-staging/november.png", Alt: "  "},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	saved, order, _ := savedDraft(t, c)

	want := "staging_header_image,staging_body,old_image,follow_title,social,rule,sent_by,footer"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	img, link := imageModule(t, saved, "staging_header_image")
	if img["src"] != "https://f.example/hubfs/email-staging/november.png" || img["alt"] != "Newsletter header" || link != "" {
		t.Errorf("inserted header = %v -> %q, want the file, the fallback alt and no link", img, link)
	}
	if !kept.HeaderReplaced || kept.HeaderSections != 0 || kept.HeaderImage == nil || kept.HeaderImage.Alt != "Newsletter header" {
		t.Errorf("kept = %+v, want HeaderReplaced over no kept header section", kept)
	}
}

// TestReplaceEmailBodyKeepingChrome_NoHeaderImageKeepsTheDraftsOwn pins the default: nil leaves
// the previous issue's header exactly as it was, and HeaderReplaced is false.
func TestReplaceEmailBodyKeepingChrome_NoHeaderImageKeepsTheDraftsOwn(t *testing.T) {
	c, _ := rebuildTestServer(t, newsletterDraft())
	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<p>Lead-in.</p>`,
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, _, _ := savedDraft(t, c)
	img, _ := imageModule(t, widgets, "logo")
	if img["src"] != "https://f.example/acme-logo.png" || kept.HeaderReplaced {
		t.Errorf("header = %v, replaced = %v; want the previous header untouched", img, kept.HeaderReplaced)
	}
}
