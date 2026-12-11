// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"encoding/json"
	"testing"
)

func decodeRaw(t *testing.T, doc string) map[string]json.RawMessage {
	t.Helper()
	var d rawEmailContent
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return d.Content
}

// TestDraftHeaderImage pins which image counts as the header, by the writer's own boundary
// (headerEndIndex): the image a draft opens with, in a section of its own. Text first, an image
// sharing its section with text, an image beside text in a two-column row, and a slot image
// this service placed are all content.
func TestDraftHeaderImage(t *testing.T) {
	widgets := `"logo":{"body":{"img":{"src":"https://f.hubspot.example/logo.png","alt":"OpenSSF"},"link":"https://openssf.org"}},
		"body":{"body":{"html":"<p>October news</p>"}},
		"photo":{"body":{"img":{"src":"https://f.hubspot.example/photo.png"}}},
		"staging_image_1":{"body":{"img":{"src":"https://f.hubspot.example/slot.png"}}}`
	draft := func(sections string) string {
		return `{"content":{"widgets":{` + widgets + `},"flexAreas":{"main":{"sections":[` + sections + `]}}}}`
	}
	one := func(ws ...string) string {
		out := `{"columns":[`
		for i, w := range ws {
			if i > 0 {
				out += ","
			}
			out += `{"widgets":["` + w + `"]}`
		}
		return out + `]}`
	}

	img, ok := draftHeaderImage(decodeRaw(t, draft(one("logo")+","+one("body")+","+one("photo"))))
	if !ok || img.Src != "https://f.hubspot.example/logo.png" || img.Alt != "OpenSSF" || img.Link != "https://openssf.org" {
		t.Fatalf("draftHeaderImage = %+v, %v; want the logo above the body", img, ok)
	}
	for name, sections := range map[string]string{
		"text first":                  one("body") + "," + one("photo"),
		"image and text in a section": `{"columns":[{"widgets":["photo","body"]}]}`,
		"image beside text in a row":  one("photo", "body"),
		"a slot image on top":         one("staging_image_1") + "," + one("body"),
	} {
		if img, ok := draftHeaderImage(decodeRaw(t, draft(sections))); ok {
			t.Errorf("%s: got header %+v; that image is content", name, img)
		}
	}
}
