// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

// Live search theme change (C20 / G33, #1076): read a Performance Max campaign's asset groups and
// their search themes, and set ONE asset group's themes to a new list in ONE
// assetGroupSignals:mutate that removes what is no longer wanted and creates what is new. The
// themes follow the create path's rules (validateSearchThemes, pmax_signals.go), including the
// maxSearchThemes ceiling. The audience signal and every asset are left as they are.
//
// The asset group is named by the caller even though the create makes one per campaign today, so
// a campaign with several groups (C31) needs no new contract.

// ErrSearchThemesRefused marks a search theme assetGroupSignals:mutate Google DEFINITELY refused:
// the batch is atomic, so nothing was changed. Google's own error codes are not surfaced.
var ErrSearchThemesRefused = errors.New("google ads refused the search theme change")

// MaxSearchThemes is the per-asset-group search theme ceiling the change and the create enforce.
const MaxSearchThemes = maxSearchThemes

// maxSearchThemeAssetGroups bounds the asset group read: far above the one group a create makes
// and the 100 Google allows per campaign, so a longer answer is refused rather than truncated.
const maxSearchThemeAssetGroups = 100

// SearchTheme is one search theme signal an asset group holds.
type SearchTheme struct {
	// CriterionID is the trailing segment of the signal's assetGroupSignals/{group}~{criterion}.
	CriterionID string
	// Text is the theme as Google reports it.
	Text string
}

// SearchThemeAssetGroup is one asset group of a Performance Max campaign and its signals.
type SearchThemeAssetGroup struct {
	// ID and Name are asset_group.id and asset_group.name.
	ID   string
	Name string
	// Status is asset_group.status (ENABLED, PAUSED); never REMOVED.
	Status string
	// Themes are the search theme signals, sorted by text.
	Themes []SearchTheme
	// AudienceSignals is how many audience signals the group holds; never changed here.
	AudienceSignals int
}

// ThemeTexts returns the theme texts, sorted. Never nil.
func (g *SearchThemeAssetGroup) ThemeTexts() []string {
	out := []string{}
	if g == nil {
		return out
	}
	for _, t := range g.Themes {
		out = append(out, t.Text)
	}
	sort.Strings(out)
	return out
}

// gaqlSearchThemeAssetGroupRow is one row of the asset group read.
type gaqlSearchThemeAssetGroupRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AssetGroup struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"assetGroup"`
}

// gaqlAssetGroupSignalRow is one row of the signal read.
type gaqlAssetGroupSignalRow struct {
	AssetGroupSignal struct {
		ResourceName string `json:"resourceName"`
		AssetGroup   string `json:"assetGroup"`
		SearchTheme  *struct {
			Text string `json:"text"`
		} `json:"searchTheme"`
		Audience *struct {
			Audience string `json:"audience"`
		} `json:"audience"`
	} `json:"assetGroupSignal"`
}

// decodeSearchThemeRow refuses a row that cannot be decoded intact.
func decodeSearchThemeRow(raw json.RawMessage, i int, what, campaignID string, into any) error {
	if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
		return fmt.Errorf("google-ads search themes: %s row %d for campaign %s cannot be decoded intact; refusing to trust it", what, i, campaignID)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("google-ads search themes: decode %s row %d: %w", what, i, err)
	}
	return nil
}

// ListSearchThemeAssetGroups reads a campaign's asset groups that are not REMOVED, sorted by id,
// and the signals of each. A pure read: two GAQL queries. Every filter is re-checked on each row,
// and a row this client cannot vouch for (another campaign or group, a malformed id, a signal
// that is neither a theme nor an audience, a repeated theme) fails the whole read: a theme read as
// absent would be created again, and one read as present would never be removed.
func (c *Client) ListSearchThemeAssetGroups(ctx context.Context, campaignID string) ([]SearchThemeAssetGroup, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT campaign.id, asset_group.id, asset_group.name, asset_group.status FROM asset_group" +
		" WHERE campaign.id = " + campaignID + " AND asset_group.status != '" + StatusRemoved + "'" +
		fmt.Sprintf(" ORDER BY asset_group.id LIMIT %d", maxSearchThemeAssetGroups+1)
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads search themes: read asset groups: %w", err)
	}
	if len(rows) > maxSearchThemeAssetGroups {
		return nil, fmt.Errorf("google-ads search themes: campaign %s reports more than %d asset groups; refusing to read a truncated list", campaignID, maxSearchThemeAssetGroups)
	}
	groups := make([]SearchThemeAssetGroup, 0, len(rows))
	index := map[string]int{} // asset group resource name -> groups index
	prefix := "customers/" + c.account.CustomerID + "/assetGroups/"
	for i, raw := range rows {
		var row gaqlSearchThemeAssetGroupRow
		if dErr := decodeSearchThemeRow(raw, i, "asset group", campaignID, &row); dErr != nil {
			return nil, dErr
		}
		ag := row.AssetGroup
		switch {
		case row.Campaign.ID != campaignID:
			return nil, fmt.Errorf("google-ads search themes: asset group row %d reports campaign %q, not %s; refusing to trust this response", i, capForError(row.Campaign.ID), campaignID)
		case canonicalCampaignID(ag.ID) == "":
			return nil, fmt.Errorf("google-ads search themes: asset group row %d for campaign %s carries an unusable id; refusing to trust this response", i, campaignID)
		case ag.Status == "" || ag.Status == StatusRemoved:
			return nil, fmt.Errorf("google-ads search themes: asset group row %d for campaign %s reports status %q; refusing to trust this response", i, campaignID, capForError(ag.Status))
		}
		if _, dup := index[prefix+ag.ID]; dup {
			return nil, fmt.Errorf("google-ads search themes: campaign %s reports asset group %s twice; refusing to trust this response", campaignID, ag.ID)
		}
		index[prefix+ag.ID] = len(groups)
		groups = append(groups, SearchThemeAssetGroup{ID: ag.ID, Name: ag.Name, Status: ag.Status, Themes: []SearchTheme{}})
	}
	if len(groups) == 0 {
		return groups, nil
	}
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, "'"+prefix+g.ID+"'")
	}
	sigQuery := "SELECT asset_group_signal.asset_group, asset_group_signal.resource_name, " +
		"asset_group_signal.search_theme.text, asset_group_signal.audience.audience FROM asset_group_signal" +
		" WHERE asset_group_signal.asset_group IN (" + strings.Join(names, ", ") + ")"
	sigRows, err := c.gaqlSearch(ctx, sigQuery)
	if err != nil {
		return nil, fmt.Errorf("google-ads search themes: read signals: %w", err)
	}
	seen := map[string]bool{} // group id + "\x00" + theme text
	for i, raw := range sigRows {
		var row gaqlAssetGroupSignalRow
		if dErr := decodeSearchThemeRow(raw, i, "signal", campaignID, &row); dErr != nil {
			return nil, dErr
		}
		s := row.AssetGroupSignal
		gi, ok := index[s.AssetGroup]
		if !ok {
			return nil, fmt.Errorf("google-ads search themes: signal row %d names asset group %q, not one of campaign %s; refusing to trust this response", i, capForError(s.AssetGroup), campaignID)
		}
		g := &groups[gi]
		critID := c.assetGroupSignalCriterionID(s.ResourceName, g.ID)
		if critID == "" {
			return nil, fmt.Errorf("google-ads search themes: signal row %d names %q, not a signal of asset group %s; refusing to trust this response", i, capForError(s.ResourceName), g.ID)
		}
		switch {
		case s.SearchTheme != nil && s.Audience == nil:
			text := s.SearchTheme.Text
			if strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("google-ads search themes: signal row %d of asset group %s carries an empty theme; refusing to trust this response", i, g.ID)
			}
			key := g.ID + "\x00" + text
			if seen[key] {
				return nil, fmt.Errorf("google-ads search themes: asset group %s reports theme %q twice; refusing to trust this response", g.ID, capForError(text))
			}
			seen[key] = true
			g.Themes = append(g.Themes, SearchTheme{CriterionID: critID, Text: text})
		case s.Audience != nil && s.SearchTheme == nil:
			g.AudienceSignals++
		default:
			return nil, fmt.Errorf("google-ads search themes: signal row %d of asset group %s is neither one search theme nor one audience; refusing to trust this response", i, g.ID)
		}
	}
	for i := range groups {
		sort.Slice(groups[i].Themes, func(a, b int) bool { return groups[i].Themes[a].Text < groups[i].Themes[b].Text })
	}
	return groups, nil
}

// SearchThemePlan is a validated live search theme change on one asset group.
type SearchThemePlan struct {
	// assetGroupID is the group the plan was made against.
	assetGroupID string
	// remove are the criterion ids to remove, sorted.
	remove []string
	// add are the theme texts to create, in caller order.
	add []string
	// want is the full theme set after the change, sorted.
	want []string
}

// Removed is how many themes the plan removes.
func (p SearchThemePlan) Removed() int { return len(p.remove) }

// Added is how many themes the plan creates.
func (p SearchThemePlan) Added() int { return len(p.add) }

// Empty reports whether the group already holds exactly the themes asked for.
func (p SearchThemePlan) Empty() bool { return p.Removed() == 0 && p.Added() == 0 }

// Want is the theme set after the change, sorted.
func (p SearchThemePlan) Want() []string { return append([]string{}, p.want...) }

// Matches reports whether a re-read of the group shows exactly the planned themes.
func (p SearchThemePlan) Matches(g *SearchThemeAssetGroup) bool {
	return g != nil && g.ID == p.assetGroupID && equalStrings(g.ThemeTexts(), p.want)
}

// PlanSearchThemeChange validates a live change against the create path's theme rules
// (validateSearchThemes) and diffs it against the group's current themes. themes is the full new
// list; an empty list removes every theme. A theme is kept only when its text is unchanged, so a
// change of case is a remove and a create. The returned error's text is service-authored and
// safe to return to a caller.
func PlanSearchThemeChange(group *SearchThemeAssetGroup, themes []string) (SearchThemePlan, error) {
	if group == nil || group.ID == "" {
		return SearchThemePlan{}, errors.New("google-ads: the asset group's current search themes were not read")
	}
	want, err := validateSearchThemes(themes)
	if err != nil {
		return SearchThemePlan{}, err
	}
	wanted := make(map[string]bool, len(want))
	for _, t := range want {
		wanted[t] = true
	}
	held := make(map[string]bool, len(group.Themes))
	plan := SearchThemePlan{assetGroupID: group.ID, remove: []string{}, add: []string{}}
	for _, t := range group.Themes {
		held[t.Text] = true
		if !wanted[t.Text] {
			plan.remove = append(plan.remove, t.CriterionID)
		}
	}
	sort.Strings(plan.remove)
	for _, t := range want {
		if !held[t] {
			plan.add = append(plan.add, t)
		}
	}
	plan.want = append([]string{}, want...)
	sort.Strings(plan.want)
	return plan, nil
}

// UpdateSearchThemes applies plan to its asset group in ONE atomic assetGroupSignals:mutate
// (partialFailure off): every remove first, then every create, so a group at the
// maxSearchThemes ceiling frees its slots before new themes take them. Sent once: a create is not
// idempotent, so a 429 is never retried. The caller has read the group on this connection and
// planned against it.
//
// Errors: a definite refusal wraps ErrSearchThemesRefused (nothing changed); a failure that may
// have been applied, or a 2xx that does not name each operation's signal, is UNCONFIRMED
// (IsOutcomeUnconfirmed); nothing sent is NotAttempted.
//
// NOT probed live (#1076): the create is the one the 2026-11-03 probe accepted at create
// (createPerformanceMaxSignals), the remove is the standard resource-name remove, and the
// deployment gate stays off until a validateOnly probe on a paused campaign passes. The
// dispatcher re-reads the group after this call.
func (c *Client) UpdateSearchThemes(ctx context.Context, campaignID string, plan SearchThemePlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if plan.Empty() {
		return nil
	}
	if canonicalCampaignID(plan.assetGroupID) == "" {
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: asset group id %q is not the base-10 spelling of a positive integer", capForError(plan.assetGroupID))}
	}
	groupResource := "customers/" + c.account.CustomerID + "/assetGroups/" + plan.assetGroupID
	signalPrefix := "customers/" + c.account.CustomerID + "/assetGroupSignals/" + plan.assetGroupID + "~"
	ops := make([]negativeEditOperation, 0, plan.Removed()+plan.Added())
	removed := make([]string, 0, plan.Removed())
	for _, id := range plan.remove {
		if canonicalCampaignID(id) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: signal criterion id %q is not the base-10 spelling of a positive integer", capForError(id))}
		}
		removed = append(removed, signalPrefix+id)
		ops = append(ops, negativeEditOperation{Remove: signalPrefix + id})
	}
	for _, text := range plan.add {
		ops = append(ops, negativeEditOperation{Create: assetGroupSignalCreate{
			AssetGroup:  groupResource,
			SearchTheme: &searchThemeInfo{Text: text},
		}})
	}
	created := make(map[string]bool, plan.Added())
	err := c.sendNegativeEdit(ctx, "assetGroupSignals:mutate", "search theme change", campaignID, ops,
		func(i int, resourceName string) bool {
			if i < len(removed) {
				return resourceName == removed[i]
			}
			// A created signal's criterion id is Google's to assign; it must be a signal of this
			// asset group under this customer, and no two creates may name the same one.
			id := c.assetGroupSignalCriterionID(resourceName, plan.assetGroupID)
			if id == "" || created[id] {
				return false
			}
			created[id] = true
			return true
		})
	if err == nil || IsOutcomeUnconfirmed(err) {
		return err
	}
	var na interface{ NotAttempted() bool }
	if errors.As(err, &na) && na.NotAttempted() {
		return err
	}
	var ae *apiError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && !onlyConcurrentModification(ae.ErrorCodes) {
		return fmt.Errorf("%w: %w", ErrSearchThemesRefused, err)
	}
	return err
}
