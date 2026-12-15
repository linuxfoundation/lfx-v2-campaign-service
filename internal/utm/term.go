// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utm

import "strings"

// termDropped are the name characters CampaignNameTerm leaves out of utm_term (#790): a "+"
// reaches reports as "%2B" ("kubecon-+-cloudnativecon"), and "&" is the query separator, which
// marketing does not want inside a value even escaped. Each is read as a space, so it folds into
// the hyphen between its neighbours: "KubeCon + CloudNativeCon" gives "kubecon-cloudnativecon".
var termDropped = strings.NewReplacer("+", " ", "&", " ")

// CampaignNameTerm is the utm_term a paid ad's destination carries: the campaign's own name, with
// each " | " delimiter written as "_", every other run of whitespace as "-", "+" and "&" dropped,
// and the whole lower-cased. "Events | KubeCon + CloudNativeCon NA 2027 | NA" gives
// "events_kubecon-cloudnativecon-na-2027_na".
//
// LinkedIn has always tagged its ads this way, and the team's hand-built Google event campaigns
// carry the same shape, so one campaign name reads the same in every platform's sessions. The
// value is a plain query value: the caller's query encoder escapes anything else it needs to.
func CampaignNameTerm(campaignName string) string {
	segments := strings.Split(campaignName, " | ")
	for i, segment := range segments {
		segments[i] = strings.Join(strings.Fields(termDropped.Replace(segment)), "-")
	}
	return strings.ToLower(strings.Join(segments, "_"))
}
