// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// twoImageDraft is newsletterDraft with a second content image, between two text blocks: the
// October issue read as [intro + button] [photo] [second item] [promo image] then the footer.
func twoImageDraft() map[string]any {
	draft := newsletterDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	widgets["old_item2"] = map[string]any{"body": map[string]any{"path": "@hubspot/rich_text", "module_id": 1155639, "html": "<h2>Second October item</h2><p>Stale</p>"}}
	widgets["old_promo"] = map[string]any{"body": map[string]any{"module_id": 1367093, "img": map[string]any{"src": "https://f.example/promo-oct.png", "alt": "October promo", "width": 300, "height": 120}, "link": "https://acme.example/promo"}}
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	one := func(id, widget string) map[string]any {
		return map[string]any{"id": id, "style": map[string]any{"backgroundColor": "#EEEDF6"}, "columns": []any{map[string]any{"id": id + "-col", "width": 12, "widgets": []string{widget}}}}
	}
	// s-logo, s-intro, s-image, [s-item2, s-promo], footer...
	main["sections"] = append(append(append([]any{}, sections[:3]...), one("s-item2", "old_item2"), one("s-promo", "old_promo")), sections[3:]...)
	return draft
}

func TestSplitAtImageSlots(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []bodyPiece
	}{
		{"no slot line", `<h2>A</h2><p>text</p>`, []bodyPiece{{html: `<h2>A</h2><p>text</p>`}}},
		{"plain marker", `<p>Lead</p><p>[Image 1]</p><h2>B</h2>`, []bodyPiece{{html: `<p>Lead</p>`}, {slot: 1}, {html: `<h2>B</h2>`}}},
		{"captioned, emphasised, odd case", `<p><em>[image 2: Attendees at the meetup]</em></p><p>after</p>`, []bodyPiece{{slot: 2}, {html: `<p>after</p>`}}},
		{"a bracket with more text is prose", `<p>[Image 1] is where the photo goes</p>`, []bodyPiece{{html: `<p>[Image 1] is where the photo goes</p>`}}},
		{"nested in a quote it is prose", `<blockquote><p>[Image 1]</p></blockquote>`, []bodyPiece{{html: `<blockquote><p>[Image 1]</p></blockquote>`}}},
		{"adjacent slots", `<p>[Image 1]</p><p>[Image 2]</p>`, []bodyPiece{{slot: 1}, {slot: 2}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitAtImageSlots(tc.body)
			if len(got) != len(tc.want) {
				t.Fatalf("pieces = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("piece %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestReplaceEmailBodyKeepingChrome_SlotLinesPlaceTheKeptImages: the body's slot lines say
// where each of last issue's images goes, and the lines themselves are not written.
func TestReplaceEmailBodyKeepingChrome_SlotLinesPlaceTheKeptImages(t *testing.T) {
	c, _ := rebuildTestServer(t, twoImageDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<h1>November</h1><p>[Image 2: the promo]</p><p>Lead-in.</p><h2>First item</h2><p>About it.</p><p>[Image 1]</p><h2>Second item</h2><p>More.</p>`,
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, order, _ := savedDraft(t, c)
	want := "logo,staging_body,old_promo,staging_body_2,staging_body_3,old_image,staging_body_4,follow_title,social,rule,sent_by,footer"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	for key, html := range map[string]string{"staging_body": "November", "staging_body_2": "Lead-in.", "staging_body_3": "First item", "staging_body_4": "Second item"} {
		if got := widgetHTML(t, widgets, key); !strings.Contains(got, html) || strings.Contains(got, "[Image") {
			t.Errorf("%s = %q, want %q and no slot line", key, got, html)
		}
	}
	img, link := imageModule(t, widgets, "old_promo")
	if img["src"] != "https://f.example/promo-oct.png" || img["width"] != float64(300) || link != "https://acme.example/promo" {
		t.Errorf("a kept image must be kept as it was: %v -> %q", img, link)
	}
	if len(kept.BodyImages) != 2 || kept.BodyImages[0].Slot != 2 || kept.BodyImages[1].Slot != 1 || kept.BodyImages[0].Replaced || kept.BodyImagesDropped != 0 {
		t.Errorf("kept.BodyImages = %+v (dropped %d)", kept.BodyImages, kept.BodyImagesDropped)
	}
}

// TestReplaceEmailBodyKeepingChrome_SuppliedImagesFillTheirSlots: an image supplied for a slot
// goes into last issue's module for it (settings kept, size reset), a slot past last issue's
// images gets a new module, and a slot line removed from the body drops that image.
func TestReplaceEmailBodyKeepingChrome_SuppliedImagesFillTheirSlots(t *testing.T) {
	c, _ := rebuildTestServer(t, twoImageDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<h1>November</h1><p>[Image 1: team photo]</p><p>Lead-in.</p><p>[Image 3]</p>`,
		BodyImages: []HeaderImage{
			{Src: "https://f.example/hubfs/email-staging/team.png", Alt: "The team", Link: "https://acme.example/team"},
			{},
			{Src: "https://f.example/hubfs/email-staging/extra.png"},
		},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, order, _ := savedDraft(t, c)
	want := "logo,staging_body,staging_image_1,staging_body_2,staging_image_3,follow_title,social,rule,sent_by,footer"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	img, link := imageModule(t, widgets, "staging_image_1")
	if img["src"] != "https://f.example/hubfs/email-staging/team.png" || img["alt"] != "The team" || link != "https://acme.example/team" {
		t.Errorf("slot 1 = %v -> %q, want the supplied image", img, link)
	}
	if _, stale := img["height"]; stale || img["width"] != float64(emailContentWidth) {
		t.Errorf("slot 1 size = %v x %v, want the content width and no stored height", img["width"], img["height"])
	}
	if body, _ := widgets["staging_image_1"]["body"].(map[string]any); body["module_id"] != float64(1367093) {
		t.Errorf("slot 1 should be written into last issue's module, keeping its settings: %v", body)
	}
	extra, _ := imageModule(t, widgets, "staging_image_3")
	if extra["src"] != "https://f.example/hubfs/email-staging/extra.png" || extra["alt"] != "Newsletter image" {
		t.Errorf("slot 3 = %v, want a new module with the fallback alt", extra)
	}
	if _, stillThere := widgets["old_promo"]; stillThere {
		t.Errorf("slot 2's line was removed from the body, so its image must be dropped")
	}
	if kept.BodyImagesDropped != 1 || len(kept.BodyImages) != 2 || !kept.BodyImages[0].Replaced || !kept.BodyImages[1].Replaced {
		t.Errorf("kept.BodyImages = %+v, dropped %d; want two own images and one dropped", kept.BodyImages, kept.BodyImagesDropped)
	}
	if keys := strings.Join(kept.ContentKeys, ","); !strings.Contains(keys, "staging_image_1") || !strings.Contains(keys, "staging_image_3") {
		t.Errorf("own images are this write's: %s", keys)
	}
}

// TestReplaceEmailBodyKeepingChrome_NoSlotLinesPlaceImagesWhereTheyWere: a body with no slot
// line (hand-written, or drafted before slots) keeps every image at its previous relative
// place, and a supplied image for a slot the body did not place still lands, after the text.
func TestReplaceEmailBodyKeepingChrome_NoSlotLinesPlaceImagesWhereTheyWere(t *testing.T) {
	c, _ := rebuildTestServer(t, twoImageDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:   `<h1>November</h1><h2>A</h2><p>a</p><h2>B</h2><p>b</p><h2>C</h2><p>c</p>`,
		BodyImages: []HeaderImage{{}, {}, {Src: "https://f.example/hubfs/email-staging/extra.png"}},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	_, order, _ := savedDraft(t, c)
	// Image 1 sat after 1 of 2 text blocks: after 2 of the 4 new chunks. Image 2 sat after
	// both: after the last chunk. The unplaced supplied image follows the content.
	want := "logo,staging_body,staging_body_2,old_image,staging_body_3,staging_body_4,old_promo,staging_image_3,follow_title,social,rule,sent_by,footer"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	if kept.BodyImagesDropped != 0 || len(kept.BodyImages) != 3 {
		t.Errorf("kept.BodyImages = %+v, dropped %d", kept.BodyImages, kept.BodyImagesDropped)
	}
}

// TestNewestIssueHints_ReportsTheBodyImages: the newest issue's content images, with where each
// sat among its text blocks, so the next issue can put its slots at the same places.
func TestNewestIssueHints_ReportsTheBodyImages(t *testing.T) {
	c, _ := rebuildTestServer(t, twoImageDraft())
	issue, err := c.NewestIssueHints(context.Background(), "email-1")
	if err != nil {
		t.Fatalf("NewestIssueHints: %v", err)
	}
	if !issue.HasHeader || issue.Header.Alt != "Acme Foundation" {
		t.Errorf("header = %+v, %v", issue.Header, issue.HasHeader)
	}
	if len(issue.BodyImages) != 2 {
		t.Fatalf("body images = %+v, want the two content images and not the logo", issue.BodyImages)
	}
	if issue.BodyImages[0].Image.Src != "https://f.example/october.png" || issue.BodyImages[0].Position != 0.5 {
		t.Errorf("image 1 = %+v, want october.png halfway down", issue.BodyImages[0])
	}
	if issue.BodyImages[1].Image.Alt != "October promo" || issue.BodyImages[1].Image.Link != "https://acme.example/promo" || issue.BodyImages[1].Position != 1 {
		t.Errorf("image 2 = %+v, want the promo below the last block", issue.BodyImages[1])
	}
	raw, _ := json.Marshal(issue.BodyImages)
	if strings.Contains(string(raw), "acme-logo") {
		t.Errorf("the header is not a body image: %s", raw)
	}
}

// renameDraftWidget gives a draft's widget another key, in the widget map and in the layout.
func renameDraftWidget(t *testing.T, draft map[string]any, from, to string) {
	t.Helper()
	widgets, _ := draft["widgets"].(map[string]any)
	widgets[to] = widgets[from]
	delete(widgets, from)
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	for _, s := range sections {
		sec, _ := s.(map[string]any)
		cols, _ := sec["columns"].([]any)
		for _, c := range cols {
			col, _ := c.(map[string]any)
			switch ws := col["widgets"].(type) {
			case []string:
				for i, w := range ws {
					if w == from {
						ws[i] = to
					}
				}
			case []any:
				for i, w := range ws {
					if w == from {
						ws[i] = to
					}
				}
			}
		}
	}
}

// TestReplaceEmailBodyKeepingChrome_KeptStagedKeyDoesNotCollide: last issue was itself staged
// here, so its images carry staging_image_* keys numbered by ITS slots, out of order with this
// issue's. A kept image keeps its key; an image supplied for another slot must not take it.
func TestReplaceEmailBodyKeepingChrome_KeptStagedKeyDoesNotCollide(t *testing.T) {
	draft := twoImageDraft()
	// Reading slot 1 carries the key of last issue's slot 2; reading slot 2 that of its slot 1.
	renameDraftWidget(t, draft, "old_image", "staging_image_2")
	renameDraftWidget(t, draft, "old_promo", "staging_image_1")
	c, _ := rebuildTestServer(t, draft)

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:   `<h1>December</h1><p>[Image 1]</p><p>Lead-in.</p><p>[Image 2]</p><h2>Item</h2><p>More.</p>`,
		BodyImages: []HeaderImage{{}, {Src: "https://f.example/hubfs/email-staging/dec.png"}},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, order, _ := savedDraft(t, c)
	seen := map[string]int{}
	for _, key := range order {
		seen[key]++
	}
	for key, n := range seen {
		if n > 1 {
			t.Fatalf("widget %s is placed %d times: %v", key, n, order)
		}
	}
	keptImg, _ := imageModule(t, widgets, "staging_image_2")
	if keptImg["src"] == "https://f.example/hubfs/email-staging/dec.png" {
		t.Fatalf("the kept image under staging_image_2 was overwritten by slot 2's supplied image")
	}
	if len(kept.BodyImages) != 2 || kept.BodyImages[0].Replaced || kept.BodyImages[0].Key != "staging_image_2" || !kept.BodyImages[1].Replaced {
		t.Fatalf("kept.BodyImages = %+v", kept.BodyImages)
	}
	own := kept.BodyImages[1].Key
	if own == "staging_image_2" {
		t.Fatalf("slot 2's key %q collides with the kept image", own)
	}
	ownImg, _ := imageModule(t, widgets, own)
	if ownImg["src"] != "https://f.example/hubfs/email-staging/dec.png" {
		t.Errorf("slot 2 (%s) = %v, want the supplied image", own, ownImg)
	}
	if keys := strings.Join(kept.ContentKeys, ","); strings.Contains(","+keys+",", ",staging_image_2,") {
		t.Errorf("a kept image is not this write's own content: %s", keys)
	}
}

// TestReplaceEmailBodyKeepingChrome_TopSlotImageIsNotTheHeader: last issue had no header image and
// its body opened with [Image 1], so a slot image this service wrote is the draft's first section.
// The next issue must read it as content slot 1, not as the brand's header.
func TestReplaceEmailBodyKeepingChrome_TopSlotImageIsNotTheHeader(t *testing.T) {
	draft := newsletterDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	widgets["staging_image_1"] = map[string]any{"body": map[string]any{"module_id": 1367093, "img": map[string]any{"src": "https://f.example/hubfs/email-staging/nov-photo.png", "alt": "November photo"}}}
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	first, _ := sections[0].(map[string]any)
	first["columns"] = []any{map[string]any{"id": "s-logo-col", "width": 12, "widgets": []string{"staging_image_1"}}}
	delete(widgets, "logo")
	c, _ := rebuildTestServer(t, draft)

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:   `<p>[Image 1]</p><h1>December</h1><p>Lead-in.</p><p>[Image 2]</p>`,
		BodyImages: []HeaderImage{{Src: "https://f.example/hubfs/email-staging/dec-photo.png"}},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	if kept.HeaderSections != 0 || kept.HeaderImage != nil {
		t.Errorf("header = %d sections, image %+v; a slot image must not be read as the header", kept.HeaderSections, kept.HeaderImage)
	}
	if len(kept.BodyImages) == 0 || kept.BodyImages[0].Slot != 1 || !kept.BodyImages[0].Replaced || kept.BodyImages[0].Image.Src != "https://f.example/hubfs/email-staging/dec-photo.png" {
		t.Errorf("kept.BodyImages = %+v, want slot 1 (last issue's top image) replaced by the supplied one", kept.BodyImages)
	}
}

// headerlessDraft is newsletterDraft without its logo section: the issue opens with text.
func headerlessDraft() map[string]any {
	draft := newsletterDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	delete(widgets, "logo")
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	main["sections"] = append([]any{}, sections[1:]...)
	return draft
}

// TestNewestIssueHints_TopSlotImageIsNotTheHeader: the reader draws the header boundary the
// writer does. A headerless issue that opens with a slot image this service placed reports no
// header, so the picker never offers that photo as both "last issue's header" and slot 1.
func TestNewestIssueHints_TopSlotImageIsNotTheHeader(t *testing.T) {
	draft := headerlessDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	widgets["staging_image_1"] = map[string]any{"body": map[string]any{"module_id": 1367093, "img": map[string]any{"src": "https://f.example/nov-photo.png", "alt": "November photo"}}}
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	top := map[string]any{"id": "s-top", "columns": []any{map[string]any{"id": "s-top-col", "width": 12, "widgets": []string{"staging_image_1"}}}}
	main["sections"] = append([]any{top}, sections...)
	c, _ := rebuildTestServer(t, draft)

	issue, err := c.NewestIssueHints(context.Background(), "email-1")
	if err != nil {
		t.Fatalf("NewestIssueHints: %v", err)
	}
	if issue.HasHeader {
		t.Errorf("header = %+v; a slot image above the text is content, not the header", issue.Header)
	}
	if len(issue.BodyImages) == 0 || issue.BodyImages[0].Image.Src != "https://f.example/nov-photo.png" {
		t.Errorf("body images = %+v, want the top slot image as slot 1", issue.BodyImages)
	}
}

// TestReplaceEmailBodyKeepingChrome_KeptLegacyImageMovedToTheTopStaysASlot: a hand-built issue's
// image (a key this service did not write) that the body moves above every text block of a
// headerless issue is re-keyed into the slot family. Kept under its old key, the next issue would
// read it as the header and lose it from the slots.
func TestReplaceEmailBodyKeepingChrome_KeptLegacyImageMovedToTheTopStaysASlot(t *testing.T) {
	c, _ := rebuildTestServer(t, headerlessDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<p>[Image 1]</p><h2>December</h2><p>Lead-in.</p>`,
	})
	if err != nil {
		t.Fatalf("first issue: %v", err)
	}
	if len(kept.BodyImages) != 1 || !isSlotImageKey(kept.BodyImages[0].Key) || kept.BodyImages[0].Replaced {
		t.Fatalf("kept.BodyImages = %+v, want last issue's image kept under a slot key", kept.BodyImages)
	}

	issue, err := c.NewestIssueHints(context.Background(), "email-1")
	if err != nil {
		t.Fatalf("NewestIssueHints: %v", err)
	}
	if issue.HasHeader || len(issue.BodyImages) != 1 || issue.BodyImages[0].Image.Src != "https://f.example/october.png" {
		t.Fatalf("next issue reads header %v (%+v) and slots %+v; the moved image must stay slot 1", issue.HasHeader, issue.Header, issue.BodyImages)
	}

	_, kept, err = c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<h2>January</h2><p>Lead-in.</p><p>[Image 1]</p>`,
	})
	if err != nil {
		t.Fatalf("second issue: %v", err)
	}
	if kept.HeaderImage != nil || len(kept.BodyImages) != 1 || kept.BodyImages[0].Image.Src != "https://f.example/october.png" {
		t.Errorf("second issue: header %+v, images %+v; the image must still be slot 1", kept.HeaderImage, kept.BodyImages)
	}
}

func TestUnfilledImageSlots(t *testing.T) {
	supplied := []HeaderImage{{Src: "https://f.example/one.png"}, {}}
	body := `<p>Lead</p><p>[Image 1]</p><p>[Image 2: the old promo]</p><p>[Image 3]</p><p>[Image 3]</p><p>End</p>`
	if n := UnfilledImageSlots(body, supplied); n != 2 {
		t.Errorf("unfilled = %d, want 2 (slot 2 has no Src, slot 3 has no entry; slot 3 named twice counts once)", n)
	}
	if n := UnfilledImageSlots(`<p>No slots</p>`, nil); n != 0 {
		t.Errorf("a body without slot lines has %d unfilled slots", n)
	}
}

// TestRebuildEmailContent_SlotImagesAreModulesTheNextIssueReads: the full rebuild of a
// newsletter writes each slot's image as an image module of its own, between the text modules
// in the slot lines' order, with a supplied image no line names after the content and before the
// button, and a slot line with no image left out. The round trip holds: reading the rebuilt draft
// as the previous issue reports those modules as its slots, in order.
func TestRebuildEmailContent_SlotImagesAreModulesTheNextIssueReads(t *testing.T) {
	c, _ := rebuildTestServer(t, newsletterDraft())
	images := []HeaderImage{
		{Src: "https://f.example/hubfs/email-staging/team.png", Alt: "The team", Link: "https://acme.example/team"},
		{},
		{Src: "https://f.example/hubfs/email-staging/extra.png"},
	}
	if _, err := c.RebuildEmailContent(context.Background(), "email-1", RebuildEmailContentInput{
		BodyHTML:   `<h1>December</h1><p>Lead-in.</p><p>[Image 1]</p><h2>Item</h2><p>About it.</p><p>[Image 2]</p>`,
		ButtonText: "Read more",
		ButtonURL:  "https://acme.example/december",
		ImageSlots: true,
		BodyImages: images,
	}); err != nil {
		t.Fatalf("RebuildEmailContent: %v", err)
	}
	widgets, order, _ := savedDraft(t, c)
	got := strings.Join(order, ",")
	if !strings.HasPrefix(got, "staging_body,staging_image_1,staging_body_2,staging_image_3,staging_button,") {
		t.Fatalf("layout = %s\nwant text, slot 1, text, the unnamed slot 3, then the button", got)
	}
	for key, w := range widgets {
		if raw, _ := json.Marshal(w); strings.Contains(string(raw), "[Image") {
			t.Errorf("module %s carries a slot line as text: %s", key, raw)
		}
	}

	issue, err := c.NewestIssueHints(context.Background(), "email-1")
	if err != nil {
		t.Fatalf("NewestIssueHints: %v", err)
	}
	if len(issue.BodyImages) != 2 || issue.BodyImages[0].Image.Src != images[0].Src || issue.BodyImages[0].Image.Link != images[0].Link || issue.BodyImages[1].Image.Src != images[2].Src {
		t.Errorf("next issue's slots = %+v, want the two rebuilt image modules in order", issue.BodyImages)
	}
}

// logoGridDraft is newsletterDraft with last issue's project-logo grid under its content: two
// three-column sections of one logo each, as the PyTorch Foundation newsletter carries, then a
// second text block, then the footer run.
func logoGridDraft() map[string]any {
	draft := newsletterDraft()
	widgets, _ := draft["widgets"].(map[string]any)
	logos := []string{"pytorch", "vllm", "deepspeed", "ray", "helion", "safetensors"}
	for _, name := range logos {
		widgets["logo_"+name] = map[string]any{"body": map[string]any{"module_id": 1367093, "img": map[string]any{"src": "https://f.example/logos/" + name + ".png", "alt": name, "width": 160}, "link": "https://" + name + ".example/"}}
	}
	widgets["old_item2"] = map[string]any{"body": map[string]any{"path": "@hubspot/rich_text", "module_id": 1155639, "html": "<h2>Second October item</h2><p>Stale</p>"}}
	row := func(id string, keys ...string) map[string]any {
		cols := make([]any, 0, len(keys))
		for i, key := range keys {
			cols = append(cols, map[string]any{"id": fmt.Sprintf("%s-col-%d", id, i), "width": 4, "widgets": []string{key}})
		}
		return map[string]any{"id": id, "style": map[string]any{"backgroundType": "CONTENT", "paddingTop": "10px"}, "columns": cols}
	}
	main, _ := draft["flexAreas"].(map[string]any)["main"].(map[string]any)
	sections, _ := main["sections"].([]any)
	item2 := map[string]any{"id": "s-item2", "columns": []any{map[string]any{"id": "s-item2-col", "width": 12, "widgets": []string{"old_item2"}}}}
	// s-logo, s-intro, s-image, [s-grid-1, s-grid-2, s-item2], footer...
	main["sections"] = append(append(append([]any{}, sections[:3]...),
		row("s-grid-1", "logo_pytorch", "logo_vllm", "logo_deepspeed"),
		row("s-grid-2", "logo_ray", "logo_helion", "logo_safetensors"),
		item2), sections[3:]...)
	return draft
}

// savedSections reads the saved draft's sections back as id -> the widget keys of each column.
func savedSections(t *testing.T, doc rawEmailContent) (ids []string, columns map[string][][]string) {
	t.Helper()
	var flex map[string]struct {
		Sections []struct {
			ID      string `json:"id"`
			Columns []struct {
				Widgets []string `json:"widgets"`
				Width   int      `json:"width"`
			} `json:"columns"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(doc.Content["flexAreas"], &flex); err != nil {
		t.Fatalf("decode saved flex areas: %v", err)
	}
	columns = map[string][][]string{}
	for _, sec := range flex["main"].Sections {
		ids = append(ids, sec.ID)
		for _, col := range sec.Columns {
			columns[sec.ID] = append(columns[sec.ID], col.Widgets)
		}
	}
	return ids, columns
}

// TestReplaceEmailBodyKeepingChrome_KeptLogoGridKeepsItsColumns is the PyTorch newsletter defect:
// last issue's six project logos sat three across in two sections, and were kept, but each came
// back in a full-width section of its own, so the grid stacked into six rows. A section of
// images kept whole stays one section, columns and all.
func TestReplaceEmailBodyKeepingChrome_KeptLogoGridKeepsItsColumns(t *testing.T) {
	c, _ := rebuildTestServer(t, logoGridDraft())

	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML: `<h1>December</h1><p>Lead-in.</p><h2>First item</h2><p>About it.</p><h2>Second item</h2><p>More.</p>`,
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	widgets, order, doc := savedDraft(t, c)
	ids, columns := savedSections(t, doc)
	for _, id := range []string{"s-grid-1", "s-grid-2"} {
		if len(columns[id]) != 3 {
			t.Fatalf("section %s has %d column(s), want 3: sections %v", id, len(columns[id]), ids)
		}
	}
	if got := strings.Join(columns["s-grid-1"][0], ",") + "|" + strings.Join(columns["s-grid-2"][2], ","); got != "logo_pytorch|logo_safetensors" {
		t.Errorf("grid columns = %q, want the logos where they were", got)
	}
	for _, id := range ids {
		if strings.HasPrefix(id, "section-kept-") {
			t.Errorf("a kept grid image got a section of its own: %s (sections %v)", id, ids)
		}
	}
	// The grid keeps its place among the text: halfway down the text like last issue's image, after it,
	// as it sat in last issue, ahead of the footer.
	want := "logo,staging_body,staging_body_2,old_image,logo_pytorch,logo_vllm,logo_deepspeed,logo_ray,logo_helion,logo_safetensors,staging_body_3,follow_title,social,rule,sent_by,footer"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("layout = %s\nwant     %s", got, want)
	}
	img, link := imageModule(t, widgets, "logo_vllm")
	if img["src"] != "https://f.example/logos/vllm.png" || img["width"] != float64(160) || link != "https://vllm.example/" {
		t.Errorf("a kept logo must be kept as it was: %v -> %q", img, link)
	}
	if kept.ImageRowsKept != 2 || len(kept.BodyImages) != 7 || kept.BodyImagesDropped != 0 {
		t.Errorf("kept = rows %d, images %d, dropped %d; want 2 rows, 7 images, 0 dropped", kept.ImageRowsKept, len(kept.BodyImages), kept.BodyImagesDropped)
	}
	for _, out := range kept.BodyImages {
		if out.Replaced {
			t.Errorf("a kept image reported as replaced: %+v", out)
		}
	}
	if keys := strings.Join(kept.ContentKeys, ","); strings.Contains(keys, "logo_") {
		t.Errorf("kept logos are not this write's own content: %s", keys)
	}
}

// TestReplaceEmailBodyKeepingChrome_PartlyKeptGridFallsBackToRows: the body's slot lines keep two
// of a row's three logos, or replace one; the row cannot be kept as it was, so each image kept
// gets a section of its own as before, and nothing is lost or doubled.
func TestReplaceEmailBodyKeepingChrome_PartlyKeptGridFallsBackToRows(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		images []HeaderImage
		want   string
	}{
		{
			name: "two of three kept",
			// Slots: 1 old_image, 2-4 grid 1, 5-7 grid 2. Grid 2 is kept whole, grid 1 only partly.
			body: `<h1>December</h1><p>[Image 1]</p><p>Lead-in.</p><p>[Image 2]</p><p>[Image 4]</p><p>[Image 5]</p><p>[Image 6]</p><p>[Image 7]</p>`,
			want: "logo,staging_body,old_image,staging_body_2,logo_pytorch,logo_deepspeed,logo_ray,logo_helion,logo_safetensors,follow_title,social,rule,sent_by,footer",
		},
		{
			name:   "one of three replaced",
			body:   `<h1>December</h1><p>[Image 1]</p><p>Lead-in.</p><p>[Image 2]</p><p>[Image 3]</p><p>[Image 4]</p><p>[Image 5]</p><p>[Image 6]</p><p>[Image 7]</p>`,
			images: []HeaderImage{{}, {}, {Src: "https://f.example/hubfs/email-staging/new-vllm.png"}},
			want:   "logo,staging_body,old_image,staging_body_2,logo_pytorch,staging_image_3,logo_deepspeed,logo_ray,logo_helion,logo_safetensors,follow_title,social,rule,sent_by,footer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := rebuildTestServer(t, logoGridDraft())
			_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{BodyHTML: tc.body, BodyImages: tc.images})
			if err != nil {
				t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
			}
			_, order, doc := savedDraft(t, c)
			if got := strings.Join(order, ","); got != tc.want {
				t.Fatalf("layout = %s\nwant     %s", got, tc.want)
			}
			ids, columns := savedSections(t, doc)
			seen := map[string]bool{}
			for _, id := range ids {
				if seen[id] {
					t.Fatalf("section id %s placed twice: %v", id, ids)
				}
				seen[id] = true
			}
			if len(columns["s-grid-2"]) != 3 {
				t.Errorf("the grid kept whole has %d column(s), want 3: %v", len(columns["s-grid-2"]), ids)
			}
			if _, stacked := columns["s-grid-1"]; stacked {
				t.Errorf("a partly kept grid must not come back as its old section: %v", ids)
			}
			if kept.ImageRowsKept != 1 {
				t.Errorf("ImageRowsKept = %d, want 1", kept.ImageRowsKept)
			}
		})
	}
}
