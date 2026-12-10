// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// A newsletter issue's body has IMAGE SLOTS: one per image module the previous issue carried
// between its header and footer, in reading order, numbered from 1. The staged draft keeps
// those modules (ReplaceEmailBodyKeepingChrome used to drop them with the rest of the content),
// and an issue can fill a slot with an image of its own (ReplaceEmailBodyInput.BodyImages).
//
// Where a slot sits in the NEW content is said by a slot line in the body, a paragraph of the
// form `[Image 1]` or `[Image 1: what it shows]` (imageSlotMarker), which the newsletter
// surface writes into the generated copy at the previous image's relative position and the
// operator can move or delete in the editor. A body with no slot lines at all (hand-written
// copy, or copy drafted before slots existed) places each kept image where the previous issue
// had it, by its position among the text blocks. A body with slot lines is taken at its word:
// a previous image whose line was removed is left out of the draft.

// imageSlotMarker is the visible text of a slot line: "[Image N]" or "[Image N: caption]",
// case-insensitive, nothing else in the paragraph.
var imageSlotMarker = regexp.MustCompile(`(?i)^\[\s*image\s+(\d{1,3})\s*(?::[^\]]*)?\]$`)

// ContentImage is an image module between a draft's header and footer, as the newsletter
// surface reads it from a brand's newest issue: what the image is, and where it sat.
type ContentImage struct {
	Image HeaderImage
	// Position is where the image sat among the content's text blocks, 0 (above the first) to
	// 1 (below the last): the number of text blocks above it over the content's total, so a
	// new issue with a different number of blocks puts the slot at the same relative place.
	Position float64
}

// BodyImageOutcome is one image module the content holds after ReplaceEmailBodyKeepingChrome:
// the previous issue's, kept in its slot, or this issue's own (Replaced).
type BodyImageOutcome struct {
	Image HeaderImage
	Slot  int
	// Replaced reports that the input supplied this slot's image; false is a kept module.
	Replaced bool
	Key      string
}

// bodyPiece is one piece of a body split at its slot lines: html, or a slot number.
type bodyPiece struct {
	html string
	slot int
}

// contentImage is one image module of the content being replaced, where it was and what it is.
type contentImage struct {
	key     string
	section chromeSection
	// alone reports that the section holds nothing but this image, so the section itself can be
	// kept byte for byte.
	alone      bool
	image      HeaderImage
	textBefore int
}

// slotFill is what goes into one slot: the previous issue's image, the supplied one, or the
// supplied one written into the previous module.
type slotFill struct {
	slot     int
	prev     *contentImage
	supplied *HeaderImage
}

// layoutItem is one module of the new content, in order: a text chunk or an image slot.
type layoutItem struct {
	chunk int
	image *slotFill
}

// contentImagesOf lists the content's image modules in reading order, each with how many text
// blocks sit above it, and the content's text block total.
func contentImagesOf(content []chromeSection, widgets map[string]chromeWidget) (images []contentImage, textTotal int) {
	for _, s := range content {
		for _, key := range s.widgets {
			w := widgets[key]
			switch w.kind() {
			case kindRichText:
				textTotal++
			case kindImage:
				img := headerImageOf(w)
				if strings.TrimSpace(img.Src) == "" {
					continue
				}
				images = append(images, contentImage{
					key:        key,
					section:    s,
					alone:      len(s.widgets) == 1,
					image:      *img,
					textBefore: textTotal,
				})
			}
		}
	}
	return images, textTotal
}

// contentImageHints is contentImagesOf for a draft read whole, as ContentImage values.
func contentImageHints(content map[string]json.RawMessage) []ContentImage {
	layout, err := decodeChromeLayout(content)
	if err != nil {
		return nil
	}
	footerStart := footerStartIndex(layout.sections, layout.widgets)
	if footerStart < 0 {
		return nil
	}
	headerEnd, _ := headerEndIndex(layout.sections[:footerStart], layout.widgets)
	images, textTotal := contentImagesOf(layout.sections[headerEnd:footerStart], layout.widgets)
	out := make([]ContentImage, 0, len(images))
	for _, img := range images {
		pos := 1.0
		if textTotal > 0 {
			pos = float64(img.textBefore) / float64(textTotal)
		}
		out = append(out, ContentImage{Image: img.image, Position: pos})
	}
	return out
}

// splitAtImageSlots cuts a body at its slot lines: a top-level paragraph whose visible text is
// an imageSlotMarker becomes a slot piece, and the html between slot lines stays as it is. A
// body with no slot line is one html piece.
func splitAtImageSlots(body string) []bodyPiece {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	var pieces []bodyPiece
	var cur strings.Builder
	flushHTML := func() {
		if cur.Len() > 0 {
			pieces = append(pieces, bodyPiece{html: cur.String()})
			cur.Reset()
		}
	}
	z := html.NewTokenizer(strings.NewReader(body))
	depth := 0
	// A top-level paragraph is buffered until its end tag, then kept as html or read as a slot.
	var para strings.Builder
	inPara := false
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		raw := string(z.Raw())
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			nameBytes, _ := z.TagName()
			name := string(nameBytes)
			if inPara {
				para.WriteString(raw)
			} else if tt == html.StartTagToken && depth == 0 && name == "p" {
				inPara = true
				para.Reset()
				para.WriteString(raw)
			} else {
				cur.WriteString(raw)
			}
			if tt == html.StartTagToken && !voidElements[name] {
				depth++
			}
		case html.EndTagToken:
			if depth > 0 {
				depth--
			}
			if inPara {
				para.WriteString(raw)
				if depth == 0 {
					inPara = false
					text := para.String()
					if m := imageSlotMarker.FindStringSubmatch(strings.TrimSpace(visibleText(text))); m != nil {
						flushHTML()
						n, _ := strconv.Atoi(m[1])
						pieces = append(pieces, bodyPiece{slot: n})
					} else {
						cur.WriteString(text)
					}
				}
			} else {
				cur.WriteString(raw)
			}
		default:
			if inPara {
				para.WriteString(raw)
			} else {
				cur.WriteString(raw)
			}
		}
	}
	// A paragraph never closed is html, not a slot line.
	if inPara {
		cur.WriteString(para.String())
	}
	flushHTML()
	return pieces
}

// planContentLayout decides the modules the new content is made of and their order: the body's
// text chunks, and an image in each slot that has one. prev are the content's image modules
// being replaced, textTotal its text block count; supplied are this issue's own images by slot.
//
// Returns the text chunks, the modules in order, and how many of the previous issue's images
// were left out because the body named slots and gave them none.
func planContentLayout(body string, prev []contentImage, textTotal int, supplied []HeaderImage) (chunks []string, items []layoutItem, dropped int) {
	fillFor := func(slot int) *slotFill {
		var p *contentImage
		if slot >= 1 && slot <= len(prev) {
			p = &prev[slot-1]
		}
		var s *HeaderImage
		if slot >= 1 && slot <= len(supplied) && strings.TrimSpace(supplied[slot-1].Src) != "" {
			img := supplied[slot-1]
			s = &img
		}
		if p == nil && s == nil {
			return nil
		}
		return &slotFill{slot: slot, prev: p, supplied: s}
	}
	used := map[int]bool{}
	pieces := splitAtImageSlots(body)
	marked := false
	for _, p := range pieces {
		if p.slot > 0 {
			marked = true
			break
		}
	}

	if marked {
		for _, p := range pieces {
			if p.slot == 0 {
				for _, chunk := range splitAtTopLevelHeadings(p.html) {
					items = append(items, layoutItem{chunk: len(chunks)})
					chunks = append(chunks, chunk)
				}
				continue
			}
			if used[p.slot] {
				continue
			}
			if fill := fillFor(p.slot); fill != nil {
				used[p.slot] = true
				items = append(items, layoutItem{chunk: -1, image: fill})
			}
		}
		for i := range prev {
			if !used[i+1] && (i >= len(supplied) || strings.TrimSpace(supplied[i].Src) == "") {
				dropped++
			}
		}
	} else {
		chunks = splitAtTopLevelHeadings(body)
		for i := range chunks {
			items = append(items, layoutItem{chunk: i})
		}
		// Each previous image goes back where it was, relative to the text: after the chunk at
		// the same fraction of the way down. Inserted in order, so each one lands after the
		// images already placed at the same point.
		placedAt := 0
		for i := range prev {
			at := len(chunks)
			if textTotal > 0 {
				at = int(math.Round(float64(prev[i].textBefore) / float64(textTotal) * float64(len(chunks))))
			}
			if at > len(chunks) {
				at = len(chunks)
			}
			// idx is the position in items after `at` text chunks and the images placed so far.
			idx := at + placedAt
			if idx > len(items) {
				idx = len(items)
			}
			used[i+1] = true
			fill := fillFor(i + 1)
			items = append(items[:idx], append([]layoutItem{{chunk: -1, image: fill}}, items[idx:]...)...)
			placedAt++
		}
	}
	// An image supplied for a slot the body did not place (or a slot past the previous issue's
	// images) is not lost: it goes after the content, ahead of the button.
	for i := range supplied {
		if used[i+1] || strings.TrimSpace(supplied[i].Src) == "" {
			continue
		}
		used[i+1] = true
		items = append(items, layoutItem{chunk: -1, image: fillFor(i + 1)})
	}
	return chunks, items, dropped
}

// bodyImageWidget is a new image module for a slot the previous issue had no module for, in
// the shape the full rebuild gives a hero.
func bodyImageWidget(img HeaderImage) (widget json.RawMessage, written HeaderImage, err error) {
	written = HeaderImage{Src: strings.TrimSpace(img.Src), Alt: strings.TrimSpace(img.Alt), Link: strings.TrimSpace(img.Link)}
	if written.Alt == "" {
		written.Alt = "Newsletter image"
	}
	widgets := map[string]any{}
	var sections []map[string]any
	addHeroSection(widgets, &sections, written.Src, written.Link, written.Alt)
	if widget, err = json.Marshal(widgets["staging_banner"]); err != nil {
		return nil, HeaderImage{}, err
	}
	return widget, written, nil
}

// imageSlotKey is the widget key of an image this write puts in a slot, unique against taken.
//
// The plain key is "staging_image_<slot>". A previous issue staged by this service already
// carries keys of that shape, numbered by ITS slots, and an image kept from it keeps its key; when
// that issue dropped or reordered slots, a kept key can equal the plain key of a slot this write
// fills, and two sections would then place one widget. A taken key gets a letter suffix.
func imageSlotKey(slot int, taken func(string) bool) string {
	key := fmt.Sprintf("staging_image_%d", slot)
	if taken == nil || !taken(key) {
		return key
	}
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("%s_%s", key, slotKeySuffix(i))
		if !taken(candidate) {
			return candidate
		}
	}
}

// isSlotImageKey reports whether a widget key is one imageSlotKey gives: an image this service
// wrote into a content slot, never part of a header.
func isSlotImageKey(key string) bool { return strings.HasPrefix(key, "staging_image_") }

// slotKeySuffix spells i as letters: a, b, ..., z, aa, ab, ...
func slotKeySuffix(i int) string {
	out := ""
	for {
		out = string(rune('a'+i%26)) + out
		i = i/26 - 1
		if i < 0 {
			return out
		}
	}
}

// slotSectionIDs are the section and column ids a written slot's section takes, derived from its
// widget key so a suffixed key gets ids of its own too.
func slotSectionIDs(key string) (sectionID, columnID string) {
	rest := strings.ReplaceAll(strings.TrimPrefix(key, "staging_image_"), "_", "-")
	return "section-staging-image-" + rest, "col-image-" + rest
}

// RenderImageSlotsInline is the newsletter's slot lines for a body that is written by the full
// rebuild (RebuildEmailContent) rather than between a kept header and footer: the rebuild has no
// previous issue's image modules to keep or replace, so a slot line would otherwise reach the
// draft as the literal text "[Image N]" and this issue's own images would be lost.
//
// Each slot line whose slot has an image of this issue's own (supplied, by slot, with a Src) is
// written as that image in its place, linked when it has a link; every other slot line is
// removed. Returns the body and how many slot lines were removed for want of an image: the
// previous issue's images in those slots cannot be carried over by the rebuild.
func RenderImageSlotsInline(body string, supplied []HeaderImage) (out string, unplaced int) {
	pieces := splitAtImageSlots(body)
	if len(pieces) == 0 {
		return body, 0
	}
	var b strings.Builder
	for _, p := range pieces {
		if p.slot == 0 {
			b.WriteString(p.html)
			continue
		}
		if p.slot > len(supplied) || strings.TrimSpace(supplied[p.slot-1].Src) == "" {
			unplaced++
			continue
		}
		img := supplied[p.slot-1]
		alt := strings.TrimSpace(img.Alt)
		if alt == "" {
			alt = "Newsletter image"
		}
		tag := `<img src="` + html.EscapeString(strings.TrimSpace(img.Src)) + `" alt="` + html.EscapeString(alt) + `" style="max-width:100%;height:auto;">`
		if link := strings.TrimSpace(img.Link); link != "" {
			tag = `<a href="` + html.EscapeString(link) + `">` + tag + `</a>`
		}
		b.WriteString("<p>" + tag + "</p>")
	}
	return b.String(), unplaced
}
