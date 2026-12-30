// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"encoding/json"
	"errors"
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

// HasNewsletterContent reports whether a newsletter body has content of its own: visible text
// outside its slot lines, or at least one [Image N] slot line. A body of slot lines alone is
// content (the issue is its images); a body with neither is not, whatever images were supplied,
// because nothing would say where they go and nothing of the issue's own would be written. Both
// writers and the dispatcher apply it. Slot lines alone also need an image to place, which this
// cannot know from the body: see NewsletterBodyPlaces.
func HasNewsletterContent(body string) bool {
	for _, p := range splitAtImageSlots(body) {
		if p.slot > 0 || len(splitAtTopLevelHeadings(p.html)) > 0 {
			return true
		}
	}
	return false
}

// NewsletterBodyPlaces reports whether writing body into the newsletter draft id would place any
// content: visible text, one of this issue's images, or, when the draft's header and footer are
// kept, an image of the previous issue in a slot the body names. It is false exactly where the
// writers return ErrNoNewsletterContent, and lets a caller find out before it changes anything.
// The draft is read only for slot lines alone with no image of this issue's own. READ-ONLY.
func (c *Client) NewsletterBodyPlaces(ctx context.Context, id, body string, images []HeaderImage) (bool, error) {
	body = stripInlineStyles(stripStagedMarkers(body))
	if !HasNewsletterContent(body) {
		return false, nil
	}
	if _, items, _ := planContentLayout(body, nil, 0, images); len(items) > 0 {
		return true, nil
	}
	for _, img := range images {
		if strings.TrimSpace(img.Src) != "" {
			return true, nil // its slot is not named; the writers place it after the content
		}
	}
	current, err := c.readDraftContent(ctx, id)
	if err != nil {
		return false, fmt.Errorf("hubspot: read email %s draft to check its image slots: %w", id, err)
	}
	layout, err := decodeChromeLayout(current.Content)
	if errors.Is(err, ErrNoBrandChrome) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hubspot: decode email %s layout: %w", id, err)
	}
	footerStart := footerStartIndex(layout.sections, layout.widgets)
	if footerStart < 0 {
		return false, nil // rebuilt from scratch, so the previous issue's images are not kept
	}
	headerEnd, _ := headerEndIndex(layout.sections[:footerStart], layout.widgets)
	prev, textTotal := contentImagesOf(layout.sections[headerEnd:footerStart], layout.widgets)
	_, items, _ := planContentLayout(body, prev, textTotal, images)
	return len(items) > 0, nil
}

// capTextModules holds the content to at most limit rich-text modules without moving any image:
// text is merged only within a RUN (consecutive text chunks with no image between them), never
// across an image, so every image keeps its exact place among the text. Each run keeps at least
// one module; the budget left over goes to the runs in reading order, and a run past its share
// joins its remaining chunks onto its last module. When there are more runs than limit (more
// images between texts than the cap allows) each run is one module and the count is the run
// count: crossing an image to meet the cap would move it.
func capTextModules(chunks []string, items []layoutItem, limit int) ([]string, []layoutItem) {
	if len(chunks) <= limit {
		return chunks, items
	}
	var runs [][]int
	for i, it := range items {
		if it.image != nil {
			continue
		}
		if i > 0 && items[i-1].image == nil && len(runs) > 0 {
			runs[len(runs)-1] = append(runs[len(runs)-1], it.chunk)
			continue
		}
		runs = append(runs, []int{it.chunk})
	}
	spare := limit - len(runs)
	if spare < 0 {
		spare = 0
	}
	// share[r] is how many modules run r keeps.
	share := make([]int, len(runs))
	for r, run := range runs {
		extra := len(run) - 1
		if extra > spare {
			extra = spare
		}
		share[r] = 1 + extra
		spare -= extra
	}
	var outChunks []string
	var outItems []layoutItem
	r := -1
	for i, it := range items {
		if it.image != nil {
			outItems = append(outItems, it)
			continue
		}
		if i > 0 && items[i-1].image == nil && r >= 0 {
			continue // written with its run below
		}
		r++
		run := runs[r]
		keep := share[r]
		for k := 0; k < keep-1; k++ {
			outItems = append(outItems, layoutItem{chunk: len(outChunks)})
			outChunks = append(outChunks, chunks[run[k]])
		}
		rest := make([]string, 0, len(run)-keep+1)
		for _, c := range run[keep-1:] {
			rest = append(rest, chunks[c])
		}
		outItems = append(outItems, layoutItem{chunk: len(outChunks)})
		outChunks = append(outChunks, strings.Join(rest, "\n"))
	}
	return outChunks, outItems
}

// UnfilledImageSlots counts the slots a body's slot lines name that have no image of this
// issue's own (supplied, by slot, with a Src), each slot once. Under the full rebuild
// (RebuildEmailContentInput.ImageSlots) those lines are left out, because the rebuild has no
// previous issue's image to keep in them; the caller tells the operator how many.
func UnfilledImageSlots(body string, supplied []HeaderImage) int {
	seen := map[int]bool{}
	n := 0
	for _, p := range splitAtImageSlots(body) {
		if p.slot == 0 || seen[p.slot] {
			continue
		}
		seen[p.slot] = true
		if p.slot > len(supplied) || strings.TrimSpace(supplied[p.slot-1].Src) == "" {
			n++
		}
	}
	return n
}

// addSlottedBodySections writes a newsletter body for the full rebuild, slot lines included: each
// stretch of text between slot lines is its own rich-text module, and each slot line whose slot
// has an image of this issue's own is that image as its own image module, keyed in the slot
// family (imageSlotKey), exactly as ReplaceEmailBodyKeepingChrome writes one. Separate modules,
// not images inside the text: the next issue reads its slots from the image modules between
// header and footer (contentImagesOf), so an image written into rich text would vanish from it.
//
// A slot line with no image is left out (UnfilledImageSlots counts them), and a slot named twice
// is placed once. A supplied image whose slot no line names follows the content, before the
// button, as planContentLayout places one. The marker rides the first text module, under
// bodyWidgetKey, where verifyContentSaved reads it; a body that is only slot lines gets a module
// holding the marker alone. ErrNoNewsletterContent when it has no visible text and no image was
// placed, named slot or not: there is nothing to write (#754).
func addSlottedBodySections(widgets map[string]any, sections *[]map[string]any, bodyHTML string, images []HeaderImage) (token string, err error) {
	bodyHTML = strings.TrimRight(stripStagedMarkers(bodyHTML), " \t\r\n")
	marker := stagedBodyMarker(bodyHTML)
	token = strings.TrimSuffix(strings.TrimPrefix(marker, "<!-- "), " -->")
	taken := func(key string) bool { _, ok := widgets[key]; return ok }

	texts, visible := 0, false
	addText := func(html string) {
		key, sectionID, columnID := bodyWidgetKey, "section-staging-body", "col-body-0"
		if texts > 0 {
			key = fmt.Sprintf("%s_%d", bodyWidgetKey, texts+1)
			sectionID = fmt.Sprintf("section-staging-body-%d", texts+1)
			columnID = fmt.Sprintf("col-body-%d", texts)
		}
		if texts == 0 {
			html = strings.TrimRight(html, " \t\r\n") + "\n" + marker
		}
		texts++
		widgets[key] = richTextWidget(html, "15px", "20px", "10px", "20px")
		*sections = append(*sections, makeSection(sectionID, []widgetColumn{{id: columnID, widgets: []string{key}, width: 12}}, defaultSectionStyle))
	}
	used := map[int]bool{}
	addImage := func(slot int) error {
		used[slot] = true
		widget, _, werr := bodyImageWidget(images[slot-1])
		if werr != nil {
			return werr
		}
		key := imageSlotKey(slot, taken)
		widgets[key] = widget
		sectionID, columnID := slotSectionIDs(key)
		*sections = append(*sections, makeSection(sectionID, []widgetColumn{{id: columnID, widgets: []string{key}, width: 12}}, defaultSectionStyle))
		return nil
	}
	hasImage := func(slot int) bool {
		return slot >= 1 && slot <= len(images) && strings.TrimSpace(images[slot-1].Src) != ""
	}

	for _, p := range splitAtImageSlots(bodyHTML) {
		if p.slot == 0 {
			if strings.TrimSpace(p.html) != "" {
				addText(p.html)
			}
			visible = visible || len(splitAtTopLevelHeadings(p.html)) > 0
			continue
		}
		if !hasImage(p.slot) || used[p.slot] {
			continue
		}
		if err := addImage(p.slot); err != nil {
			return "", err
		}
	}
	if texts == 0 {
		addText("")
	}
	for slot := 1; slot <= len(images); slot++ {
		if hasImage(slot) && !used[slot] {
			if err := addImage(slot); err != nil {
				return "", err
			}
		}
	}
	if !visible && len(used) == 0 {
		return "", ErrNoNewsletterContent
	}
	return token, nil
}
