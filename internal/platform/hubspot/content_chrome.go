// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// ErrNoBrandChrome reports that a draft carries no footer this client recognises (no social
// "follow" module and no email-footer module placed in its layout), so there is no header and
// footer to keep around new content. Nothing was written. A caller that still wants the content
// applied falls back to RebuildEmailContent, which writes the standard footer.
var ErrNoBrandChrome = errors.New("hubspot: the email has no footer modules to keep around new content")

// ErrNoNewsletterContent reports a newsletter body with nothing to write: no visible text and
// either no [Image N] slot line (HasNewsletterContent) or no image for any slot it names
// (NewsletterBodyPlaces). Nothing is written, because the write would only delete the previous
// issue's content.
var ErrNoNewsletterContent = errors.New("hubspot: the newsletter body has no text and no image to place")

// ReplaceEmailBodyInput is what ReplaceEmailBodyKeepingChrome writes between a draft's own header
// and footer.
type ReplaceEmailBodyInput struct {
	// BodyHTML is the new content. It is written as one rich-text module per top-level <h2>
	// section, so each item of a newsletter can be moved, edited or deleted on its own in the
	// HubSpot editor. Inline `style` attributes are dropped: the draft's own style settings (the
	// brand's fonts, heading sizes and link colour) then apply, as they do to text typed there.
	BodyHTML string
	// ButtonText and ButtonURL add one button after the content. Empty ButtonURL adds none.
	ButtonText string
	ButtonURL  string
	// PreviewText is the inbox preheader. Empty keeps the draft's own.
	PreviewText string
	// HeaderImage replaces the image the draft opens with: in place when the header has one, so
	// the header keeps its own section and module settings, else as one image section ahead of
	// the content. nil keeps the draft's own header as it is. Src is a URL HubSpot already hosts.
	HeaderImage *HeaderImage
	// BodyImages fills the content's image slots, in slot order: entry i is slot i+1's image, a
	// URL HubSpot already hosts, written into the previous issue's module for that slot (or as a
	// new module past its images). An entry with an empty Src keeps the previous issue's image
	// in that slot. nil keeps every slot's image. See content_images.go for the slots.
	BodyImages []HeaderImage
}

// KeptChrome reports what ReplaceEmailBodyKeepingChrome kept and wrote.
type KeptChrome struct {
	// HeaderImage is the image above the content, nil when the draft opens with none: the kept
	// one, or the supplied one when HeaderReplaced.
	HeaderImage *HeaderImage
	// HeaderReplaced reports that the input's HeaderImage was written, in place of the draft's
	// own or as a new section.
	HeaderReplaced bool
	// HeaderSections and FooterSections count the layout sections kept as they were.
	HeaderSections int
	FooterSections int
	// ContentModules counts the rich-text modules of the body's text written between them, after
	// the module cap (capTextModules). A body of slot lines alone has none; the module that then
	// carries the write's marker holds no text and is not counted.
	ContentModules int
	// ContentKeys are the widget keys this call wrote, the button and this issue's own images
	// included, in reading order. A previous issue's image kept in its slot is not written.
	ContentKeys []string
	// BodyImages are the image modules between the header and footer after the write, in reading
	// order: the previous issue's kept in their slots, and this issue's own (Replaced).
	BodyImages []BodyImageOutcome
	// BodyImagesDropped counts the previous issue's images left out of the draft because the body
	// named its slots (see imageSlotMarker) and gave those images none.
	BodyImagesDropped int
	// ImageRowsKept counts the previous issue's image-only sections (a logo grid) kept whole,
	// columns included, because every image in them was kept in order (keptImageRow).
	ImageRowsKept int
}

// Widget kinds, as far as keeping a draft's header and footer needs to tell modules apart.
type widgetKind int

const (
	kindOther widgetKind = iota
	kindRichText
	kindImage
	kindButton
	kindDivider
	kindSocial
	kindFooter
)

// chromeWidget is one widget decoded far enough to classify it. HubSpot writes a module's path
// and id inside its body; some editors also (or only) write them on the widget itself.
type chromeWidget struct {
	ModuleID json.Number                `json:"module_id"`
	Path     string                     `json:"path"`
	Body     map[string]json.RawMessage `json:"body"`
}

func (w chromeWidget) path() string {
	var p string
	if raw, ok := w.Body["path"]; ok {
		_ = json.Unmarshal(raw, &p)
	}
	if p == "" {
		p = w.Path
	}
	return strings.ToLower(p)
}

func (w chromeWidget) moduleID() string {
	if raw, ok := w.Body["module_id"]; ok {
		var n json.Number
		if json.Unmarshal(raw, &n) == nil && n.String() != "" {
			return n.String()
		}
	}
	return w.ModuleID.String()
}

// kind classifies a widget by what it is, read from its module path first and its body shape
// second: modules placed by older editors carry no path at all, only a module id and a body.
func (w chromeWidget) kind() widgetKind {
	p, id := w.path(), w.moduleID()
	switch {
	case strings.Contains(p, "email_footer") || id == fmt.Sprint(moduleIDEmailFooter):
		return kindFooter
	case strings.Contains(p, "follow_me") || id == fmt.Sprint(moduleIDFollowMe):
		return kindSocial
	}
	if _, ok := w.Body["social"]; ok {
		return kindSocial
	}
	if raw, ok := w.Body["html"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return kindRichText
		}
	}
	if _, ok := w.Body["img"]; ok {
		return kindImage
	}
	if _, ok := w.Body["destination"]; ok || strings.Contains(p, "button") || id == fmt.Sprint(moduleIDButton) {
		return kindButton
	}
	if _, ok := w.Body["line_type"]; ok || strings.Contains(p, "divider") || id == fmt.Sprint(moduleIDEmailDivider) {
		return kindDivider
	}
	return kindOther
}

func (w chromeWidget) html() string {
	var s string
	if raw, ok := w.Body["html"]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// isStandardRichText reports whether the widget is HubSpot's own rich-text module, the one whose
// text takes the email's style settings. A raw-HTML module also carries `html`, but it renders
// its markup as written, so it is no template for new prose.
func (w chromeWidget) isStandardRichText() bool {
	if w.kind() != kindRichText {
		return false
	}
	if p := w.path(); p != "" {
		return strings.Contains(p, "rich_text")
	}
	return w.moduleID() == fmt.Sprint(moduleIDRichText)
}

// chromeSection is one layout section: its raw JSON, kept byte for byte when the section is
// kept, and the widget keys it places.
type chromeSection struct {
	raw     json.RawMessage
	widgets []string
	style   json.RawMessage
}

// followLeadIn matches the short heading a footer opens with ("Follow Us", "Connect with us!").
var followLeadIn = regexp.MustCompile(`(?i)\b(follow|connect with|stay connected|stay in touch|join the conversation|find us)\b`)

// maxFollowLeadInRunes bounds the text of a section counted as the footer's lead-in. The longest
// seen in the LF portal is one sentence under a "Follow Us" heading, about 180 characters.
const maxFollowLeadInRunes = 300

// maxContentModules bounds how many rich-text modules one body is split into. Further headings
// are merged into a neighbouring module of the same text run rather than dropped, never across an
// image (capTextModules).
const maxContentModules = 40

// ReplaceEmailBodyKeepingChrome replaces the CONTENT of an email draft and keeps its header and
// footer: the sections above the first text block (a view-in-browser line, the brand's logo or
// banner) and the trailing run that starts at the first social or footer module (the follow-us
// heading, social links, "sent by" line and the footer module). Everything between them is
// removed and the new content written in its place. The draft's template path, style settings
// and each kept section's own style are sent back unchanged. MUTATING, non-idempotent.
//
// It exists for a recurring newsletter, where the draft is a clone of the brand's previous issue.
// RebuildEmailContent replaces the whole tree and writes the standard Linux Foundation Events
// footer, which put LF's social links and "sent by" line under another brand's newsletter.
//
// The read and the write are two requests, with the lost-update window SetEmailHTMLWidgets
// documents. The write is verified by verifyContentSaved, exactly as a full rebuild is.
//
// ErrNoBrandChrome is returned, with nothing written, when the draft has no footer to keep.
func (c *Client) ReplaceEmailBodyKeepingChrome(ctx context.Context, id string, in ReplaceEmailBodyInput) (*Email, KeptChrome, error) {
	var kept KeptChrome
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, kept, fmt.Errorf("hubspot: ReplaceEmailBodyKeepingChrome requires a non-empty id")
	}
	body := stripInlineStyles(stripStagedMarkers(in.BodyHTML))
	if !HasNewsletterContent(body) {
		return nil, kept, fmt.Errorf("%w: email %s", ErrNoNewsletterContent, id)
	}

	current, err := c.readDraftContent(ctx, id)
	if err != nil {
		return nil, kept, fmt.Errorf("hubspot: read email %s draft before replacing its content: %w", id, err)
	}
	layout, err := decodeChromeLayout(current.Content)
	if err != nil {
		if errors.Is(err, ErrNoBrandChrome) {
			return nil, kept, fmt.Errorf("%w: email %s places no modules", ErrNoBrandChrome, id)
		}
		return nil, kept, fmt.Errorf("hubspot: decode email %s layout: %w", id, err)
	}
	areaName, area, sections, widgets, rawWidgets := layout.areaName, layout.area, layout.sections, layout.widgets, layout.rawWidgets

	footerStart := footerStartIndex(sections, widgets)
	if footerStart < 0 {
		return nil, kept, fmt.Errorf("%w: email %s", ErrNoBrandChrome, id)
	}
	headerEnd, headerImage := headerEndIndex(sections[:footerStart], widgets)
	content := sections[headerEnd:footerStart]

	// The previous issue's images stay in the draft, each in its slot (content_images.go); the
	// new text goes around them, or where the body's slot lines put them.
	prevImages, textTotal := contentImagesOf(content, widgets)
	chunks, items, dropped := planContentLayout(body, prevImages, textTotal, in.BodyImages)
	if len(items) == 0 {
		// Slot lines alone, and no slot has an image, this issue's or the previous one's. Written, it
		// would delete the previous issue's content and put nothing in its place (#754).
		return nil, kept, fmt.Errorf("%w: email %s", ErrNoNewsletterContent, id)
	}
	kept.BodyImagesDropped = dropped
	// The module cap merges text only within a run between two images, so every image keeps its
	// exact place among the text (capTextModules).
	chunks, items = capTextModules(chunks, items, maxContentModules)
	kept.ContentModules = len(chunks)
	// A body of slot lines alone has images and no text: it is valid, and the marker that proves
	// this write landed (verifyContentSaved) rides a rich-text module holding the marker alone,
	// after the content, as the full rebuild writes one (addSlottedBodySections).
	if len(chunks) == 0 {
		items = append(items, layoutItem{chunk: 0})
		chunks = append(chunks, "")
	}

	// What the new modules are modelled on: the previous issue's first rich-text module (its
	// padding and module settings), the style of the section it sat in (the content area's
	// background), and its first button. Each falls back to this client's defaults.
	textTemplate, sectionStyle, buttonTemplate := contentTemplates(content, rawWidgets, widgets)

	newWidgets := map[string]json.RawMessage{}
	placed := map[string]any{}
	keep := func(secs []chromeSection) {
		for _, s := range secs {
			for _, key := range s.widgets {
				if raw, ok := rawWidgets[key]; ok {
					newWidgets[key] = raw
					placed[key] = nil
				}
			}
		}
	}
	keep(sections[:headerEnd])
	keep(sections[footerStart:])

	newSections := make([]json.RawMessage, 0, len(sections)+len(chunks)+2)
	for _, s := range sections[:headerEnd] {
		newSections = append(newSections, s.raw)
	}

	// A supplied header image goes where the brand's own sits: into that module, so the header
	// keeps its section and module settings; a draft that opens with text gets one image section
	// ahead of the content instead.
	if img := in.HeaderImage; img != nil && strings.TrimSpace(img.Src) != "" {
		if key := headerImageKey(sections[:headerEnd], widgets); key != "" {
			replaced, written, rerr := replaceImageWidget(rawWidgets[key], *img)
			if rerr != nil {
				return nil, kept, fmt.Errorf("hubspot: replace email %s header image: %w", id, rerr)
			}
			newWidgets[key] = replaced
			headerImage = &written
		} else {
			const key = "staging_header_image"
			rawImage, style, written, herr := headerImageWidget(*img)
			if herr != nil {
				return nil, kept, fmt.Errorf("hubspot: build email %s header image: %w", id, herr)
			}
			newWidgets[key] = rawImage
			placed[key] = nil
			sec, merr := marshalSection("section-staging-header", "col-header-0", key, style)
			if merr != nil {
				return nil, kept, fmt.Errorf("hubspot: build email %s header section: %w", id, merr)
			}
			newSections = append(newSections, sec)
			headerImage = &written
		}
		kept.HeaderReplaced = true
	}

	// A previous issue's image kept in its slot keeps its key, so no image this write supplies
	// may take that key, wherever the kept one sits in reading order (imageSlotKey).
	keptImageKeys := map[string]bool{}
	for _, it := range items {
		if it.image != nil && it.image.supplied == nil && it.image.prev != nil {
			keptImageKeys[it.image.prev.key] = true
		}
	}
	taken := func(key string) bool {
		if keptImageKeys[key] {
			return true
		}
		_, used := placed[key]
		return used
	}
	bodyToken := ""
	// An image above the first text block of a draft with no header image is the one the next
	// issue's headerEndIndex would take for the header: it is where a kept legacy key must not go.
	opensHeaderless := headerImage == nil
	textWritten := false
	for i := 0; i < len(items); i++ {
		it := items[i]
		if it.image != nil {
			// A row of images kept whole — last issue's project-logo grid, three logos across one
			// section — stays one section, its columns with it. Written one image per section,
			// as a kept image that shared its section otherwise is, the grid would stack: six
			// logos in six rows, as the PyTorch newsletter's did.
			if run := keptImageRow(items[i:], opensHeaderless && !textWritten); run > 0 {
				for _, row := range items[i : i+run] {
					key := row.image.prev.key
					newWidgets[key] = rawWidgets[key]
					placed[key] = nil
					kept.BodyImages = append(kept.BodyImages, BodyImageOutcome{Image: row.image.prev.image, Slot: row.image.slot, Key: key})
				}
				kept.ImageRowsKept++
				newSections = append(newSections, it.image.prev.section.raw)
				i += run - 1
				continue
			}
			sec, outcome, ierr := c.imageSlotSection(it.image, rawWidgets, sectionStyle, taken, opensHeaderless && !textWritten)
			if ierr != nil {
				return nil, kept, fmt.Errorf("hubspot: build email %s image slot %d: %w", id, it.image.slot, ierr)
			}
			newWidgets[outcome.Key] = sec.widget
			placed[outcome.Key] = nil
			if outcome.Replaced {
				kept.ContentKeys = append(kept.ContentKeys, outcome.Key)
			}
			kept.BodyImages = append(kept.BodyImages, outcome)
			newSections = append(newSections, sec.section)
			continue
		}
		textWritten = true
		i, chunk := it.chunk, chunks[it.chunk]
		key, sectionID, columnID := bodyWidgetKey, "section-staging-body", "col-body-0"
		if i > 0 {
			key = fmt.Sprintf("%s_%d", bodyWidgetKey, i+1)
			sectionID = fmt.Sprintf("section-staging-body-%d", i+1)
			columnID = fmt.Sprintf("col-body-%d", i)
		}
		if i == 0 {
			// The marker rides the first module, under the key verifyContentSaved reads.
			marker := stagedBodyMarker(in.BodyHTML)
			bodyToken = strings.TrimSuffix(strings.TrimPrefix(marker, "<!-- "), " -->")
			chunk = strings.TrimRight(chunk, " \t\r\n") + "\n" + marker
		}
		rawWidget, werr := richTextWidgetLike(textTemplate, chunk)
		if werr != nil {
			return nil, kept, fmt.Errorf("hubspot: build email %s content module: %w", id, werr)
		}
		newWidgets[key] = rawWidget
		placed[key] = nil
		kept.ContentKeys = append(kept.ContentKeys, key)
		sec, merr := marshalSection(sectionID, columnID, key, sectionStyle)
		if merr != nil {
			return nil, kept, fmt.Errorf("hubspot: build email %s content section: %w", id, merr)
		}
		newSections = append(newSections, sec)
	}

	if dest := strings.TrimSpace(in.ButtonURL); dest != "" {
		const key = "staging_button"
		rawButton, berr := buttonWidgetLike(buttonTemplate, in.ButtonText, dest)
		if berr != nil {
			return nil, kept, fmt.Errorf("hubspot: build email %s button: %w", id, berr)
		}
		newWidgets[key] = rawButton
		placed[key] = nil
		kept.ContentKeys = append(kept.ContentKeys, key)
		sec, merr := marshalSection("section-staging-button", "col-button-0", key, sectionStyle)
		if merr != nil {
			return nil, kept, fmt.Errorf("hubspot: build email %s button section: %w", id, merr)
		}
		newSections = append(newSections, sec)
	}

	for _, s := range sections[footerStart:] {
		newSections = append(newSections, s.raw)
	}

	if text := strings.TrimSpace(in.PreviewText); text != "" {
		raw, _ := json.Marshal(map[string]any{"body": map[string]any{"value": text}})
		newWidgets["preview_text"] = raw
	} else if raw, ok := rawWidgets["preview_text"]; ok {
		newWidgets["preview_text"] = raw
	}

	encodedSections, err := json.Marshal(newSections)
	if err != nil {
		return nil, kept, fmt.Errorf("hubspot: encode email %s sections: %w", id, err)
	}
	area["sections"] = encodedSections
	encodedArea, err := json.Marshal(area)
	if err != nil {
		return nil, kept, fmt.Errorf("hubspot: encode email %s layout: %w", id, err)
	}
	// Only the area that was read is rebuilt. A second flex area has never been observed on a
	// drag-and-drop email; were one present, its modules would no longer be in the widget map,
	// so it is dropped rather than left pointing at them.
	newContent := map[string]json.RawMessage{}
	for k, v := range current.Content {
		newContent[k] = v
	}
	encodedWidgets, err := json.Marshal(newWidgets)
	if err != nil {
		return nil, kept, fmt.Errorf("hubspot: encode email %s widgets: %w", id, err)
	}
	encodedFlex, err := json.Marshal(map[string]json.RawMessage{areaName: encodedArea})
	if err != nil {
		return nil, kept, fmt.Errorf("hubspot: encode email %s flex areas: %w", id, err)
	}
	newContent["widgets"] = encodedWidgets
	newContent["flexAreas"] = encodedFlex

	email, err := c.patchEmail(ctx, id, map[string]any{"content": newContent})
	if err != nil {
		return nil, kept, err
	}
	kept.HeaderImage = headerImage
	kept.HeaderSections = headerEnd
	kept.FooterSections = len(sections) - footerStart

	if verr := c.verifyContentSaved(ctx, id, placed, bodyToken); verr != nil {
		if errors.Is(verr, errVerifyReadFailed) {
			return email, kept, verr
		}
		return email, kept, fmt.Errorf("%w: %w", ErrContentNotPersisted, verr)
	}
	return email, kept, nil
}

// chromeLayout is a draft's content decoded as far as keeping its chrome needs: the area being
// rebuilt, its sections, and its widgets both classified and raw.
type chromeLayout struct {
	areaName   string
	area       map[string]json.RawMessage
	sections   []chromeSection
	widgets    map[string]chromeWidget
	rawWidgets map[string]json.RawMessage
}

// decodeChromeLayout decodes a draft's content. ErrNoBrandChrome when it places no modules.
func decodeChromeLayout(content map[string]json.RawMessage) (*chromeLayout, error) {
	var flex map[string]json.RawMessage
	if uerr := json.Unmarshal(content["flexAreas"], &flex); uerr != nil || len(flex) == 0 {
		return nil, ErrNoBrandChrome
	}
	out := &chromeLayout{areaName: mainAreaName(flex)}
	if uerr := json.Unmarshal(flex[out.areaName], &out.area); uerr != nil {
		return nil, uerr
	}
	var rawSections []json.RawMessage
	if uerr := json.Unmarshal(out.area["sections"], &rawSections); uerr != nil {
		return nil, fmt.Errorf("sections: %w", uerr)
	}
	if uerr := json.Unmarshal(content["widgets"], &out.rawWidgets); uerr != nil {
		return nil, fmt.Errorf("widgets: %w", uerr)
	}
	out.widgets = make(map[string]chromeWidget, len(out.rawWidgets))
	for key, raw := range out.rawWidgets {
		var w chromeWidget
		if json.Unmarshal(raw, &w) == nil {
			out.widgets[key] = w
		}
	}
	out.sections = make([]chromeSection, 0, len(rawSections))
	for _, raw := range rawSections {
		out.sections = append(out.sections, decodeChromeSection(raw))
	}
	return out, nil
}

// slotSection is one image slot as it is written: the module and the section placing it.
type slotSection struct {
	widget  json.RawMessage
	section json.RawMessage
}

// imageSlotSection writes one image slot: the supplied image into the previous issue's module
// (replaceImageWidget, so the module keeps its settings) or as a new module when the previous
// issue had none for the slot; else the previous issue's module, kept as it was, in its own
// section when that section held nothing else. A kept module placed above the first text block
// of a draft with no header image (aboveText) whose key is not a slot key is re-keyed into the slot family (isSlotImageKey), so
// the next issue does not read it as the header.
//
// taken reports a key already placed or held by a kept image; a written slot's key avoids it.
func (c *Client) imageSlotSection(fill *slotFill, rawWidgets map[string]json.RawMessage, contentStyle json.RawMessage, taken func(string) bool, aboveText bool) (slotSection, BodyImageOutcome, error) {
	var key string
	if fill.supplied != nil {
		key = imageSlotKey(fill.slot, taken)
	}
	var out slotSection
	var written HeaderImage
	var style json.RawMessage
	var err error
	switch {
	case fill.supplied != nil && fill.prev != nil:
		out.widget, written, err = replaceImageWidget(rawWidgets[fill.prev.key], *fill.supplied)
		style = fill.prev.section.style
	case fill.supplied != nil:
		out.widget, written, err = bodyImageWidget(*fill.supplied)
		style = contentStyle
	default:
		key = fill.prev.key
		out.widget, written = rawWidgets[key], fill.prev.image
		switch {
		case aboveText && !isSlotImageKey(key):
			// A kept image under a key this service did not write (a hand-built issue's module),
			// placed above every text block, is re-keyed into the slot family: there a legacy key
			// would read as the header on the next issue (headerEndIndex) and drop out of the
			// slots. Below the first text block nothing can misread it, so it keeps its key. Its
			// own section names the old key, so it is placed in a new one with that section's style.
			key = imageSlotKey(fill.slot, taken)
			style = fill.prev.section.style
		case fill.prev.alone:
			out.section = fill.prev.section.raw
		default:
			style = fill.prev.section.style
		}
	}
	if err != nil {
		return slotSection{}, BodyImageOutcome{}, err
	}
	if out.section == nil {
		sectionID, columnID := slotSectionIDs(key)
		if fill.supplied == nil {
			// A kept image that shared its section gets one of its own, named for its kept key,
			// which no written slot can take, so no two sections share an id either.
			kept := strings.ReplaceAll(key, "_", "-")
			sectionID, columnID = "section-kept-"+kept, "col-kept-"+kept
		}
		if out.section, err = marshalSection(sectionID, columnID, key, style); err != nil {
			return slotSection{}, BodyImageOutcome{}, err
		}
	}
	return out, BodyImageOutcome{Image: written, Slot: fill.slot, Replaced: fill.supplied != nil, Key: key}, nil
}

// keptImageRow reports how many items at the head of items are the previous issue's images,
// kept as they were, that together make up one whole section: a section holding nothing but
// those images, in that order, two or more of them (one alone is imageSlotSection's case). Such
// a run is written as that section, byte for byte, so a logo grid keeps its columns. 0 when the
// head is anything else: a supplied image, an image whose section also held text, a section
// only partly kept or kept in another order, or (aboveText) a run above every text block of a
// draft with no header image, where imageSlotSection re-keys legacy modules so the next issue
// does not read them as the header.
func keptImageRow(items []layoutItem, aboveText bool) int {
	if aboveText || len(items) == 0 || items[0].image == nil {
		return 0
	}
	first := items[0].image
	if first.supplied != nil || first.prev == nil || first.prev.alone {
		return 0
	}
	section := first.prev.section
	n := len(section.widgets)
	if n < 2 || n > len(items) {
		return 0
	}
	for i := 0; i < n; i++ {
		fill := items[i].image
		if fill == nil || fill.supplied != nil || fill.prev == nil {
			return 0
		}
		if fill.prev.key != section.widgets[i] || !bytes.Equal(fill.prev.section.raw, section.raw) {
			return 0
		}
	}
	return n
}

// mainAreaName picks the flex area to rebuild: `main`, else the first in name order.
func mainAreaName(flex map[string]json.RawMessage) string {
	if _, ok := flex["main"]; ok {
		return "main"
	}
	names := make([]string, 0, len(flex))
	for name := range flex {
		names = append(names, name)
	}
	sort.Strings(names)
	return names[0]
}

func decodeChromeSection(raw json.RawMessage) chromeSection {
	var s struct {
		Columns []struct {
			Widgets []string `json:"widgets"`
		} `json:"columns"`
		Style json.RawMessage `json:"style"`
	}
	_ = json.Unmarshal(raw, &s)
	out := chromeSection{raw: raw, style: s.Style}
	for _, col := range s.Columns {
		out.widgets = append(out.widgets, col.Widgets...)
	}
	return out
}

// footerStartIndex returns the index of the first section of the footer run, or -1 when the
// layout places neither a social nor a footer module.
//
// The run starts at the first section holding one of those two modules, and reaches back over
// the sections directly above it that are only its lead-in: a short follow-us heading, or a
// divider. A longer text block, an image or a button above the social links is content.
func footerStartIndex(sections []chromeSection, widgets map[string]chromeWidget) int {
	start := -1
	for i, s := range sections {
		for _, key := range s.widgets {
			if k := widgets[key].kind(); k == kindSocial || k == kindFooter {
				start = i
				break
			}
		}
		if start >= 0 {
			break
		}
	}
	for start > 0 && isFooterLeadIn(sections[start-1], widgets) {
		start--
	}
	return start
}

func isFooterLeadIn(s chromeSection, widgets map[string]chromeWidget) bool {
	if len(s.widgets) == 0 {
		return false
	}
	text := ""
	for _, key := range s.widgets {
		w := widgets[key]
		switch w.kind() {
		case kindDivider:
		case kindRichText:
			text += " " + visibleText(w.html())
		default:
			return false
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true // dividers only
	}
	return utf8.RuneCountInString(text) <= maxFollowLeadInRunes && followLeadIn.MatchString(text)
}

// headerEndIndex returns how many leading sections are the header, and the header's image.
//
// A header section holds no text, button or divider: it is a view-in-browser line or other
// template module, or the one image the email opens with. A second image section is content, and
// so is an image this service wrote into a content slot (isSlotImageKey): an issue with no header
// whose body opened with [Image 1] would otherwise hand that image to the next issue as its header.
func headerEndIndex(sections []chromeSection, widgets map[string]chromeWidget) (int, *HeaderImage) {
	var image *HeaderImage
	for i, s := range sections {
		hasImage := false
		for _, key := range s.widgets {
			if isSlotImageKey(key) {
				return i, image
			}
			switch widgets[key].kind() {
			case kindRichText, kindButton, kindDivider, kindSocial, kindFooter:
				return i, image
			case kindImage:
				hasImage = true
			}
		}
		if !hasImage {
			continue
		}
		if image != nil {
			return i, image
		}
		for _, key := range s.widgets {
			if w := widgets[key]; w.kind() == kindImage {
				image = headerImageOf(w)
				break
			}
		}
		if image == nil {
			image = &HeaderImage{}
		}
	}
	return len(sections), image
}

// headerImageKey is the widget key of the image the header opens with, "" when it has none.
func headerImageKey(header []chromeSection, widgets map[string]chromeWidget) string {
	for _, s := range header {
		for _, key := range s.widgets {
			if widgets[key].kind() == kindImage {
				return key
			}
		}
	}
	return ""
}

// emailContentWidth is the width, in pixels, of a drag-and-drop email's content column, and so
// of an image that spans it (addHeroSection sizes a hero the same way).
const emailContentWidth = 600

// replaceImageWidget rewrites an image module's source, alt text and link and returns the
// module and what it now shows. Everything else about the module (its padding, mobile stretch,
// id and path) is kept, so the brand's header keeps its layout. The stored width and height are
// the previous file's: the width is reset to the content column's and the height dropped, so
// the editor sizes the new file rather than fitting it into the old one's box. An empty alt
// keeps the previous one; the link is written as given, empty included.
func replaceImageWidget(raw json.RawMessage, img HeaderImage) (json.RawMessage, HeaderImage, error) {
	var widget map[string]json.RawMessage
	if err := json.Unmarshal(raw, &widget); err != nil {
		return nil, HeaderImage{}, fmt.Errorf("decode image module: %w", err)
	}
	body := map[string]json.RawMessage{}
	if rawBody, ok := widget["body"]; ok {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			return nil, HeaderImage{}, fmt.Errorf("decode image module body: %w", err)
		}
	}
	image := map[string]any{}
	if rawImg, ok := body["img"]; ok {
		_ = json.Unmarshal(rawImg, &image)
	}
	written := HeaderImage{Src: strings.TrimSpace(img.Src), Alt: strings.TrimSpace(img.Alt), Link: strings.TrimSpace(img.Link)}
	if written.Alt == "" {
		if prev, _ := image["alt"].(string); strings.TrimSpace(prev) != "" {
			written.Alt = strings.TrimSpace(prev)
		}
	}
	image["src"] = written.Src
	image["alt"] = written.Alt
	image["width"] = emailContentWidth
	delete(image, "height")
	encodedImage, err := json.Marshal(image)
	if err != nil {
		return nil, HeaderImage{}, err
	}
	body["img"] = encodedImage
	encodedLink, err := json.Marshal(written.Link)
	if err != nil {
		return nil, HeaderImage{}, err
	}
	body["link"] = encodedLink
	encodedBody, err := json.Marshal(body)
	if err != nil {
		return nil, HeaderImage{}, err
	}
	widget["body"] = encodedBody
	out, err := json.Marshal(widget)
	if err != nil {
		return nil, HeaderImage{}, err
	}
	return out, written, nil
}

// headerImageWidget is a new image module for a draft that opens with text, in the shape the
// full rebuild gives a hero (addHeroSection), with the section style that goes with it.
func headerImageWidget(img HeaderImage) (widget, style json.RawMessage, written HeaderImage, err error) {
	written = HeaderImage{Src: strings.TrimSpace(img.Src), Alt: strings.TrimSpace(img.Alt), Link: strings.TrimSpace(img.Link)}
	if written.Alt == "" {
		written.Alt = "Newsletter header"
	}
	widgets := map[string]any{}
	var sections []map[string]any
	addHeroSection(widgets, &sections, written.Src, written.Link, written.Alt)
	if widget, err = json.Marshal(widgets["staging_banner"]); err != nil {
		return nil, nil, HeaderImage{}, err
	}
	if style, err = json.Marshal(bannerSectionStyle); err != nil {
		return nil, nil, HeaderImage{}, err
	}
	return widget, style, written, nil
}

func headerImageOf(w chromeWidget) *HeaderImage {
	var img struct {
		Src string `json:"src"`
		Alt string `json:"alt"`
	}
	_ = json.Unmarshal(w.Body["img"], &img)
	link := ""
	if raw, ok := w.Body["link"]; ok {
		_ = json.Unmarshal(raw, &link)
	}
	return &HeaderImage{Src: strings.TrimSpace(img.Src), Alt: strings.TrimSpace(img.Alt), Link: strings.TrimSpace(link)}
}

// contentTemplates finds, in the content being replaced, the modules the new ones are modelled
// on. textTemplate and buttonTemplate are nil when the content has none of that kind;
// sectionStyle is nil when no text section carried a style.
func contentTemplates(content []chromeSection, raw map[string]json.RawMessage, widgets map[string]chromeWidget) (textTemplate, sectionStyle, buttonTemplate json.RawMessage) {
	for _, s := range content {
		for _, key := range s.widgets {
			w := widgets[key]
			switch w.kind() {
			case kindRichText:
				if sectionStyle == nil && len(s.style) > 0 {
					sectionStyle = s.style
				}
				if textTemplate == nil && w.isStandardRichText() {
					textTemplate = raw[key]
				}
			case kindButton:
				if buttonTemplate == nil {
					buttonTemplate = raw[key]
				}
			}
		}
	}
	return textTemplate, sectionStyle, buttonTemplate
}

// richTextWidgetLike returns a rich-text module holding htmlBody: the template with its html
// replaced when there is one, else this client's own rich-text module.
func richTextWidgetLike(template json.RawMessage, htmlBody string) (json.RawMessage, error) {
	if len(template) > 0 {
		if w, err := widgetWithHTML(template, htmlBody); err == nil {
			return w, nil
		}
	}
	return json.Marshal(richTextWidget(htmlBody, "15px", "20px", "10px", "20px"))
}

// buttonWidgetLike returns a button module: the template with its text and destination replaced
// when there is one, so the button keeps the brand's colours, else this client's own button.
func buttonWidgetLike(template json.RawMessage, text, destination string) (json.RawMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		text = "Read More"
	}
	if len(template) > 0 {
		var w map[string]json.RawMessage
		var body map[string]json.RawMessage
		if json.Unmarshal(template, &w) == nil && w != nil && json.Unmarshal(w["body"], &body) == nil && body != nil {
			encodedText, _ := json.Marshal(text)
			encodedDest, _ := json.Marshal(destination)
			body["text"] = encodedText
			body["destination"] = encodedDest
			if encodedBody, err := json.Marshal(body); err == nil {
				w["body"] = encodedBody
				return json.Marshal(w)
			}
		}
	}
	widgets := map[string]any{}
	var sections []map[string]any
	addButtonSection(widgets, &sections, text, destination)
	return json.Marshal(widgets["staging_button"])
}

func marshalSection(sectionID, columnID, widgetKey string, style json.RawMessage) (json.RawMessage, error) {
	section := map[string]any{
		"id":      sectionID,
		"columns": []map[string]any{{"id": columnID, "widgets": []string{widgetKey}, "width": 12}},
	}
	if len(style) > 0 {
		section["style"] = style
	} else {
		section["style"] = defaultSectionStyle
	}
	return json.Marshal(section)
}

// voidElements never take an end tag, so they do not open a level.
var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "source": true, "track": true, "wbr": true,
}

// splitAtTopLevelHeadings cuts a body into the pieces that become separate modules: a new piece
// starts at each <h2> that is not nested in another element, and at each top-level <hr>, which
// is dropped (the module boundary is the divider). Pieces with no visible text are dropped. A
// body with no top-level <h2> is one piece.
func splitAtTopLevelHeadings(body string) []string {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	z := html.NewTokenizer(strings.NewReader(body))
	var pieces []string
	var cur strings.Builder
	flush := func() {
		piece := strings.TrimSpace(cur.String())
		cur.Reset()
		if piece != "" && visibleText(piece) != "" {
			pieces = append(pieces, piece)
		}
	}
	depth := 0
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
			if depth == 0 && (name == "h2" || name == "hr") {
				flush()
				if name == "hr" {
					continue
				}
			}
			cur.WriteString(raw)
			if tt == html.StartTagToken && !voidElements[name] {
				depth++
			}
		case html.EndTagToken:
			cur.WriteString(raw)
			if depth > 0 {
				depth--
			}
		default:
			cur.WriteString(raw)
		}
	}
	flush()
	return pieces
}

// stripInlineStyles removes every `style` attribute and leaves the rest of the markup as it was.
// The generated body arrives dressed in this service's own palette; inside a brand's cloned
// newsletter that palette overrides the brand's fonts and link colour, so it is taken off and
// the draft's style settings apply instead.
func stripInlineStyles(body string) string {
	if !strings.Contains(strings.ToLower(body), "style") {
		return body
	}
	z := html.NewTokenizer(strings.NewReader(body))
	var b strings.Builder
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		// Copied before the tag is read: TagName and TagAttr may rewrite the tokenizer's buffer.
		raw := string(z.Raw())
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			b.WriteString(raw)
			continue
		}
		nameBytes, hasAttr := z.TagName()
		name := string(nameBytes)
		type attr struct{ key, val string }
		var attrs []attr
		hadStyle := false
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			if strings.EqualFold(string(k), "style") {
				hadStyle = true
				continue
			}
			attrs = append(attrs, attr{string(k), string(v)})
		}
		if !hadStyle {
			b.WriteString(raw)
			continue
		}
		b.WriteString("<" + name)
		for _, a := range attrs {
			b.WriteString(" " + a.key + `="` + html.EscapeString(a.val) + `"`)
		}
		if tt == html.SelfClosingTagToken {
			b.WriteString(" /")
		}
		b.WriteString(">")
	}
	return b.String()
}

// visibleText is a fragment's text with its tags removed and its whitespace collapsed.
func visibleText(fragment string) string {
	z := html.NewTokenizer(strings.NewReader(fragment))
	var b strings.Builder
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.TextToken {
			b.WriteString(html.UnescapeString(string(z.Raw())))
			b.WriteString(" ")
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
