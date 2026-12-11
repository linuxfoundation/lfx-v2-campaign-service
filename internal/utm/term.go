// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utm

import "strings"

// CampaignNameTerm is the utm_term a paid ad's destination carries: the campaign's own name, with
// each " | " delimiter written as "_", every other run of whitespace as "-", and the whole
// lower-cased. "Events | KubeCon Japan 2026 | APAC" gives "events_kubecon-japan-2026_apac".
//
// LinkedIn has always tagged its ads this way, and the team's hand-built Google event campaigns
// carry the same shape, so one campaign name reads the same in every platform's sessions. The
// value is a plain query value: the caller's query encoder escapes it (a "+" or "&" in a name is
// escaped there, not dropped here).
func CampaignNameTerm(campaignName string) string {
	term := strings.ReplaceAll(campaignName, " | ", "_")
	term = strings.Join(strings.Fields(term), "-")
	return strings.ToLower(term)
}
