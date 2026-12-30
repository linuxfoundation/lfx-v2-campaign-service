// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestNewsletterBodyMatrix is every shape a newsletter body can take, through both newsletter
// writers: {no text, text} x {no slot lines, slot lines, images supplied with no slot line} x
// {kept chrome, full rebuild}. Each either stages, with its own images where they belong and no
// "[Image N]" text, or is refused with ErrNoNewsletterContent and nothing written. One rule
// (HasNewsletterContent) decides, so the two writers cannot disagree.
func TestNewsletterBodyMatrix(t *testing.T) {
	const own = "https://f.example/hubfs/email-staging/own.png"
	texts := map[string]string{"no text": `<p> </p>`, "text": `<h2>December</h2><p>Lead-in.</p>`}
	type slotCase struct {
		lines    string
		supplied []HeaderImage
	}
	slots := map[string]slotCase{
		"no slots":      {"", nil},
		"slot lines":    {`<p>[Image 1]</p>`, []HeaderImage{{Src: own}}},
		"supplied only": {"", []HeaderImage{{Src: own}}},
	}
	for textName, text := range texts {
		for slotName, sc := range slots {
			for _, path := range []string{"kept chrome", "full rebuild"} {
				name := fmt.Sprintf("%s/%s/%s", textName, slotName, path)
				t.Run(name, func(t *testing.T) {
					c, patches := rebuildTestServer(t, newsletterDraft())
					body := sc.lines + text
					var err error
					if path == "kept chrome" {
						_, _, err = c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{BodyHTML: body, BodyImages: sc.supplied})
					} else {
						_, err = c.RebuildEmailContent(context.Background(), "email-1", RebuildEmailContentInput{BodyHTML: body, ImageSlots: true, BodyImages: sc.supplied})
					}

					wantRefused := textName == "no text" && slotName != "slot lines"
					if wantRefused {
						if !errors.Is(err, ErrNoNewsletterContent) {
							t.Fatalf("err = %v, want ErrNoNewsletterContent", err)
						}
						if n := patches.Load(); n != 0 {
							t.Errorf("a refused body was written (%d PATCHes)", n)
						}
						return
					}
					if err != nil {
						t.Fatalf("a body with content must stage: %v", err)
					}
					widgets, order, _ := savedDraft(t, c)
					for key, w := range widgets {
						if raw, _ := json.Marshal(w); strings.Contains(string(raw), "[Image") {
							t.Errorf("module %s carries a slot line as text: %s", key, raw)
						}
					}
					hasOwn := false
					for _, key := range order {
						raw, _ := json.Marshal(widgets[key])
						if strings.Contains(string(raw), own) {
							hasOwn = true
						}
					}
					if wantOwn := slotName != "no slots"; hasOwn != wantOwn {
						t.Errorf("own image placed = %v, want %v; layout %v", hasOwn, wantOwn, order)
					}
					if textName == "text" && !strings.Contains(fmt.Sprint(widgets), "Lead-in.") {
						t.Errorf("the text was not written: %v", order)
					}
				})
			}
		}
	}
}

// TestNewsletterSlotLinesWithNoImageAreRefused: slot lines alone, none of them with an image, have
// nothing to write, and writing nothing would delete the previous issue's content. Both writers
// refuse before the PATCH. An image supplied for a slot no line names is still content on the
// full rebuild, which places it after the content (#754).
func TestNewsletterSlotLinesWithNoImageAreRefused(t *testing.T) {
	for _, body := range []string{`<p>[Image 7]</p>`, `<p>[Image 7]</p><p> </p>`} {
		for path, write := range map[string]func(*Client, []HeaderImage) error{
			"kept chrome": func(c *Client, images []HeaderImage) error {
				_, _, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{BodyHTML: body, BodyImages: images})
				return err
			},
			"full rebuild": func(c *Client, images []HeaderImage) error {
				_, err := c.RebuildEmailContent(context.Background(), "email-1", RebuildEmailContentInput{BodyHTML: body, ImageSlots: true, BodyImages: images})
				return err
			},
		} {
			t.Run(path+"/"+body, func(t *testing.T) {
				c, patches := rebuildTestServer(t, newsletterDraft())
				if places, err := c.NewsletterBodyPlaces(context.Background(), "email-1", body, nil); err != nil || places {
					t.Errorf("NewsletterBodyPlaces = %v, %v; want false", places, err)
				}
				if err := write(c, nil); !errors.Is(err, ErrNoNewsletterContent) {
					t.Errorf("err = %v, want ErrNoNewsletterContent", err)
				}
				if n := patches.Load(); n != 0 {
					t.Errorf("a refused body was written (%d PATCHes)", n)
				}
				own := []HeaderImage{{Src: "https://f.example/hubfs/email-staging/own.png"}}
				if places, err := c.NewsletterBodyPlaces(context.Background(), "email-1", body, own); err != nil || !places {
					t.Errorf("NewsletterBodyPlaces with an image = %v, %v; want true", places, err)
				}
				if err := write(c, own); err != nil {
					t.Errorf("an image for a slot no line names must stage: %v", err)
				}
			})
		}
	}
}

// TestCapTextModules_KeepsEveryImageInPlace is a property test of the module cap. For random
// layouts of text chunks and images, after capping: the text is the same text in the same order,
// no text is moved across an image (the sequence of images relative to the text runs is
// unchanged), and there are at most max(limit, runs) text modules.
func TestCapTextModules_KeepsEveryImageInPlace(t *testing.T) {
	rng := rand.New(rand.NewSource(742))
	// shape renders a layout as text runs and images: "T" per run, "I<slot>" per image.
	shape := func(items []layoutItem) []string {
		var out []string
		for i, it := range items {
			switch {
			case it.image != nil:
				out = append(out, fmt.Sprintf("I%d", it.image.slot))
			case i == 0 || items[i-1].image != nil:
				out = append(out, "T")
			}
		}
		return out
	}
	text := func(chunks []string, items []layoutItem) string {
		var parts []string
		for _, it := range items {
			if it.image == nil {
				parts = append(parts, chunks[it.chunk])
			}
		}
		return strings.Join(parts, "\n")
	}
	for trial := 0; trial < 500; trial++ {
		limit := 1 + rng.Intn(12)
		n := rng.Intn(60)
		var chunks []string
		var items []layoutItem
		slot := 0
		for i := 0; i < n; i++ {
			if rng.Intn(4) == 0 {
				slot++
				items = append(items, layoutItem{chunk: -1, image: &slotFill{slot: slot}})
			}
			items = append(items, layoutItem{chunk: len(chunks)})
			chunks = append(chunks, fmt.Sprintf("<p>chunk %d</p>", i))
		}
		if rng.Intn(2) == 0 {
			slot++
			items = append(items, layoutItem{chunk: -1, image: &slotFill{slot: slot}})
		}
		runs := 0
		for _, s := range shape(items) {
			if s == "T" {
				runs++
			}
		}

		gotChunks, gotItems := capTextModules(chunks, items, limit)

		if a, b := strings.Join(shape(items), " "), strings.Join(shape(gotItems), " "); a != b {
			t.Fatalf("trial %d (limit %d): images moved relative to the text\nbefore %s\nafter  %s", trial, limit, a, b)
		}
		if a, b := text(chunks, items), text(gotChunks, gotItems); a != b {
			t.Fatalf("trial %d: the text changed or was reordered", trial)
		}
		bound := limit
		if runs > bound {
			bound = runs
		}
		if len(gotChunks) > bound {
			t.Fatalf("trial %d: %d text modules, want at most %d (limit %d, %d runs)", trial, len(gotChunks), bound, limit, runs)
		}
		for i, it := range gotItems {
			if it.image == nil && it.chunk != func() int {
				k := 0
				for _, p := range gotItems[:i] {
					if p.image == nil {
						k++
					}
				}
				return k
			}() {
				t.Fatalf("trial %d: chunk indices are not in reading order", trial)
			}
		}
	}
}

// TestReplaceEmailBodyKeepingChrome_CapKeepsAnImageBetweenItsChunks is the reported case: more
// than maxContentModules chunks, with a slot line between chunks 40 and 41. The image stays
// between them; before, chunks 40 and 41 were merged and the image followed both.
func TestReplaceEmailBodyKeepingChrome_CapKeepsAnImageBetweenItsChunks(t *testing.T) {
	c, _ := rebuildTestServer(t, newsletterDraft())
	var b strings.Builder
	for i := 1; i <= maxContentModules+5; i++ {
		fmt.Fprintf(&b, "<h2>Item %d</h2><p>About %d.</p>", i, i)
		if i == maxContentModules {
			b.WriteString("<p>[Image 1]</p>")
		}
	}
	_, kept, err := c.ReplaceEmailBodyKeepingChrome(context.Background(), "email-1", ReplaceEmailBodyInput{
		BodyHTML:   b.String(),
		BodyImages: []HeaderImage{{Src: "https://f.example/hubfs/email-staging/own.png"}},
	})
	if err != nil {
		t.Fatalf("ReplaceEmailBodyKeepingChrome: %v", err)
	}
	if kept.ContentModules > maxContentModules {
		t.Errorf("content modules = %d, want at most %d", kept.ContentModules, maxContentModules)
	}
	widgets, order, _ := savedDraft(t, c)
	before, after := "", ""
	for i, key := range order {
		if strings.HasPrefix(key, "staging_image_") {
			if i > 0 {
				before = fmt.Sprint(widgets[order[i-1]])
			}
			if i+1 < len(order) {
				after = fmt.Sprint(widgets[order[i+1]])
			}
		}
	}
	if !strings.Contains(before, fmt.Sprintf("About %d.", maxContentModules)) || strings.Contains(before, fmt.Sprintf("About %d.", maxContentModules+1)) {
		t.Errorf("the module before the image = %q, want it to end at item %d", before, maxContentModules)
	}
	if !strings.Contains(after, fmt.Sprintf("Item %d", maxContentModules+1)) {
		t.Errorf("the module after the image = %q, want item %d", after, maxContentModules+1)
	}
}
