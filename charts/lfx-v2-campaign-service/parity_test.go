// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package charts_test holds chart-level invariants that can't be expressed in the
// templates themselves. The central one is route/rule PARITY: the HTTPRoute selects
// this service's project-nested paths with a few RE2 regexes (one per family, as the
// independent `path` matches of one rule — each under the Gateway API's 1024-byte value
// cap, which TestRouteRegexValuesFitTheGatewayAPICap pins), while the Heimdall
// RuleSet authorizes the SAME path set as an enumerated list of Traefik path
// patterns. If the two drift — a path the route forwards but the RuleSet does not
// authorize — Heimdall is default-deny (a request matching no rule is REJECTED, per
// specs/002-deployment-config/research.md), so that path becomes UNREACHABLE through
// the gateway rather than an unauthenticated bypass: the FGA check
// never gets the chance to run because Heimdall rejects the request first. (The
// inverse drift — a path the RuleSet authorizes but the route does not forward — is
// dead config.) Nothing but this test couples the two
// hand-maintained matchers, so it renders both with `helm template` and checks them
// two ways: (1) a curated accepted/rejected table both matchers must agree on, and
// (2) a WITNESS derivation that couples the assertions to the matchers' own content —
// concrete example paths enumerated from the route regex's AST must each be ruled,
// and a witness built from each RuleSet pattern must match the route. The witness
// check is what catches a ONE-SIDED matcher edit (e.g. adding `tiktok-ads/campaign-ref`
// to only the route regex): a static table can miss it, but an enumerated witness
// for the new alternative will match the route and not the RuleSet, failing parity.
package charts_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
)

// chartDir is the package directory, which IS the chart root (the test lives at the
// chart root so `helm template .` resolves without a repo-relative path.)
const chartDir = "."

// helmTemplate renders one template file of the chart and returns its YAML. It skips
// the test when helm is unavailable (local envs without helm) but FAILS on a real
// render error — a broken template must not be silently skipped.
func helmTemplate(t *testing.T, showOnly string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart parity test: %v", err)
	}
	out, err := exec.Command("helm", "template", chartDir, "--show-only", showOnly).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %s failed: %v\n%s", showOnly, err, out)
	}
	return string(out)
}

// routePathValueCap is Gateway API's limit on an HTTPPathMatch value, for every match
// type: `+kubebuilder:validation:MaxLength=1024` on HTTPPathMatch.Value (gateway-api
// apis/v1/httproute_types.go), enforced by the API server from the CRD schema. A value over
// it is not a slow route or a warning; the whole HTTPRoute is REFUSED on apply, and the
// cluster keeps the previous one. v1.0.44 shipped a 1052-byte selector that way: the
// Deployment and RuleSet applied, the route did not, and lead-forms, lists/describe,
// brand-newsletters and newsletter-brands answered the gateway's bare 404 in production
// while the service served them. `helm template` cannot see a CRD limit, so
// TestRouteRegexValuesFitTheGatewayAPICap pins it here.
const routePathValueCap = 1024

// extractRouteRegexValues pulls every RegularExpression path-match value anchored at
// /projects/ out of the rendered HTTPRoute, as raw strings, in template order. The
// selector is split into one value per family (each ORed as a `path` match of the same
// rule) to stay under routePathValueCap, so there are several. A value line looks like:
//
//	value: ^/projects/[^/]+/(...)$
func extractRouteRegexValues(t *testing.T, httproute string) []string {
	t.Helper()
	var values []string
	for _, line := range strings.Split(httproute, "\n") {
		s := strings.TrimSpace(line)
		// The project-nested selector's values are the only RE2 values anchored at /projects/.
		if strings.HasPrefix(s, "value:") && strings.Contains(s, "^/projects/") {
			values = append(values, strings.TrimSpace(strings.TrimPrefix(s, "value:")))
		}
	}
	if len(values) == 0 {
		t.Fatalf("no RegularExpression /projects/ value found in rendered HTTPRoute:\n%s", httproute)
	}
	return values
}

// extractRouteRegexRaw joins the selector's values into ONE regex that matches exactly
// what the rule forwards: a rule matches when ANY of its `path` matches does (Traefik
// builds one router per match, all to the same backend), so the union is the rule. Each
// value keeps its own ^…$ anchors inside a non-capturing group, which is also what lets
// enumerateMatches walk the union as one AST with one alternation per value.
func extractRouteRegexRaw(t *testing.T, httproute string) string {
	t.Helper()
	values := extractRouteRegexValues(t, httproute)
	groups := make([]string, 0, len(values))
	for _, v := range values {
		groups = append(groups, "(?:"+v+")")
	}
	return strings.Join(groups, "|")
}

// extractRouteRegex pulls the selector (the union of its values) and compiles it.
func extractRouteRegex(t *testing.T, httproute string) *regexp.Regexp {
	t.Helper()
	raw := extractRouteRegexRaw(t, httproute)
	re, err := regexp.Compile(raw)
	if err != nil {
		t.Fatalf("route regex %q does not compile: %v", raw, err)
	}
	return re
}

// TestRouteRegexValuesFitTheGatewayAPICap pins every selector value under
// routePathValueCap, the one chart-level limit `helm template` and the parity checks are
// blind to. It fails BEFORE a release can ship a route the API server will refuse — the
// failure that left production on a stale route from v1.0.44. Each value is also
// required to compile on its own and to be anchored, so a split cannot leave a family
// unanchored (an unanchored value would forward sub-paths the RuleSet never rules).
func TestRouteRegexValuesFitTheGatewayAPICap(t *testing.T) {
	values := extractRouteRegexValues(t, helmTemplate(t, "templates/httproute.yaml"))
	for i, v := range values {
		if n := len(v); n > routePathValueCap {
			t.Errorf("HTTPRoute path value %d is %d bytes, over Gateway API's %d-byte cap: the API server refuses the whole HTTPRoute and the cluster keeps the previous one. Split the family into another `path` match of the same rule:\n%s", i, n, routePathValueCap, v)
		}
		if !strings.HasPrefix(v, "^/projects/[^/]+/") || !strings.HasSuffix(v, "$") {
			t.Errorf("HTTPRoute path value %d must be anchored as ^/projects/[^/]+/…$ so it selects whole campaign paths only:\n%s", i, v)
		}
		if _, err := regexp.Compile(v); err != nil {
			t.Errorf("HTTPRoute path value %d does not compile on its own: %v\n%s", i, err, v)
		}
	}
}

// projectAPIRuleID is the Heimdall rule id whose paths must be in parity with the
// route regex. Scoping extraction to THIS rule (not "any /projects/ path anywhere")
// is the security point: the invariant is specifically that each forwarded path is
// gated on campaign_manager for project:{projectId}. A path moved into an allow_all,
// deny_all, or differently-scoped rule must FAIL parity, not silently satisfy it.
const projectAPIRuleID = "rule:lfx:lfx-v2-campaign-service:project-api"

// marketingOpsRuleID is the second FGA-gated rule: the same project-scoped check as
// project-api, on relation global_marketing_ops instead of campaign_manager. It holds the
// reads that list data of every foundation on the shared LF Google Ads customer, which a
// project's executive_director (part of campaign_manager) must not see (#486).
const marketingOpsRuleID = "rule:lfx:lfx-v2-campaign-service:marketing-ops-api"

// marketingOpsWriteRuleID is the third FGA-gated rule: global_marketing_ops like
// marketing-ops-api, on POST only, for the one write on the shared LF account the
// executive_director must not make (#947, the Reddit retargeting audience create). Its own rule
// keeps marketing-ops-api GET only.
const marketingOpsWriteRuleID = "rule:lfx:lfx-v2-campaign-service:marketing-ops-write-api"

// redditRetargetingAudiencesPath is the Reddit retargeting audience create (#947). It makes an
// audience on the shared LF Reddit ad account, so it is ruled by marketing-ops-write-api only, on
// POST only, and TestRedditRetargetingAudienceCreateIsAMarketingOpsWrite pins that.
const redditRetargetingAudiencesPath = "/projects/:projectId/reddit-ads/retargeting-audiences"

// linkedInLeadFormDraftsPath is the LinkedIn Lead Gen Form create (#1067). It writes a form on the
// account a LinkedIn create uses, the LF system account for every project without its own, so it
// is ruled by marketing-ops-write-api only, on POST only.
const linkedInLeadFormDraftsPath = "/projects/:projectId/linkedin-ads/lead-form-drafts"

// linkedInConversionRulesPath is the LinkedIn conversion rule create (#1073), on the same account
// as the lead form create, so it is ruled the same way.
const linkedInConversionRulesPath = "/projects/:projectId/linkedin-ads/conversion-rules"

// metaLeadFormCreationsPath is the Meta Instant Form create (#1149). It makes a live form on the Page a
// Meta create uses, the shared LF Page for every project without its own connection, so it is ruled
// the same way. Its path is its own because the GET list at metaLeadFormsPath is in a GET-only rule.
const metaLeadFormCreationsPath = "/projects/:projectId/meta-ads/lead-form-creations"

// metaAudienceCreationsPath is the Meta custom audience create (#1207), on the shared LF ad account for
// every project without its own connection. Its path is its own because the GET list at
// meta-ads/custom-audiences is in a GET-only rule.
const metaAudienceCreationsPath = "/projects/:projectId/meta-ads/custom-audience-creations"

// metaConversionEventsPath sends conversion events to a pixel of the same ad account (#1211).
const metaConversionEventsPath = "/projects/:projectId/meta-ads/conversion-events"

// redditConversionEventsPath sends conversion events to a pixel of the shared Reddit ad account (#1213).
const redditConversionEventsPath = "/projects/:projectId/reddit-ads/conversion-events"

// The Reddit customer list writes (#1214): make a list on the shared ad account, and change who is on one.
const (
	redditCustomerListsPath       = "/projects/:projectId/reddit-ads/customer-lists"
	redditCustomerListChangesPath = "/projects/:projectId/reddit-ads/customer-list-changes"
)

// marketingOpsWritePaths is every path the marketing-ops-write-api rule must hold, in order.
var marketingOpsWritePaths = []string{redditRetargetingAudiencesPath, linkedInLeadFormDraftsPath, linkedInConversionRulesPath, metaLeadFormCreationsPath, metaAudienceCreationsPath, metaConversionEventsPath, redditConversionEventsPath, redditCustomerListsPath, redditCustomerListChangesPath}

// conversionActionsPath is the Google conversion-action list (#458). It lists every
// foundation's actions on the shared customer, so it is ruled by marketing-ops-api only, and
// TestConversionActionsIsAMarketingOpsRead pins that.
const conversionActionsPath = "/projects/:projectId/google-ads/conversion-actions"

// googleAudiencesPath is the Google audience list (#496: custom audiences, combined audiences,
// Audience resources, user interests). It lists every foundation's audiences on the shared
// customer, so it is ruled by marketing-ops-api only, and TestGoogleAudiencesIsAMarketingOpsRead
// pins that.
const googleAudiencesPath = "/projects/:projectId/google-ads/audiences"

// userListsPath is the Google user-list read. It lists every foundation's user lists on the
// shared customer (it used to answer 409 there), so it is ruled by marketing-ops-api only, and
// TestUserListsIsAMarketingOpsRead pins that.
const userListsPath = "/projects/:projectId/google-ads/user-lists"

// sharedNegativeKeywordListsPath is the Google shared negative keyword list picker (#714). It
// lists every foundation's ENABLED NEGATIVE_KEYWORDS shared sets on the shared customer, so it is
// ruled by marketing-ops-api only, and TestSharedNegativeKeywordListsIsAMarketingOpsRead pins that.
const sharedNegativeKeywordListsPath = "/projects/:projectId/google-ads/shared-negative-keyword-lists"

// TestMetaTargetingSearchIsACampaignManagerRead pins the Meta targeting search (#550) to
// project-api (campaign_manager): it answers Meta's own taxonomy, identical for every token, so
// marketing-ops-api must not take it over from the foundation campaign managers who build Meta
// campaigns.
func TestMetaTargetingSearchIsACampaignManagerRead(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const path = "/projects/p1/meta-ads/targeting-search"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule must match %s", projectAPIRuleID, path)
	}
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; the targeting search is a campaign_manager read", marketingOpsRuleID, p, path)
		}
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// TestRedditTargetingSearchIsACampaignManagerRead pins the Reddit targeting search (#870) to
// project-api (campaign_manager): it answers Reddit's own taxonomy, identical for every token, so
// marketing-ops-api must not take it over from the foundation campaign managers who build Reddit
// campaigns.
func TestRedditTargetingSearchIsACampaignManagerRead(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const path = "/projects/p1/reddit-ads/targeting-search"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule must match %s", projectAPIRuleID, path)
	}
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; the targeting search is a campaign_manager read", marketingOpsRuleID, p, path)
		}
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// TestLinkedInTargetingTypeaheadIsACampaignManagerRead pins the LinkedIn targeting typeahead
// (#585) to project-api (campaign_manager): it answers LinkedIn's own taxonomy, identical for
// every token, so marketing-ops-api must not take it over from the foundation campaign managers
// who build LinkedIn campaigns.
func TestLinkedInTargetingTypeaheadIsACampaignManagerRead(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const path = "/projects/p1/linkedin-ads/targeting-entities"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule must match %s", projectAPIRuleID, path)
	}
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; the typeahead is a campaign_manager read", marketingOpsRuleID, p, path)
		}
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// The LinkedIn audience forecast (#985) is a campaign_manager read, like the create whose targeting
// it forecasts, and the route forwards it.
func TestLinkedInAudienceForecastIsACampaignManagerRead(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const path = "/projects/p1/linkedin-ads/audience-forecast"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule must match %s", projectAPIRuleID, path)
	}
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; the forecast is a campaign_manager read", marketingOpsRuleID, p, path)
		}
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// The Meta audience estimate (#1128) is a campaign_manager read, like the create whose targeting it
// sizes, and the route forwards it.
func TestMetaAudienceEstimateIsACampaignManagerRead(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const path = "/projects/p1/meta-ads/audience-estimate"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule must match %s", projectAPIRuleID, path)
	}
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; the estimate is a campaign_manager read", marketingOpsRuleID, p, path)
		}
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// metaCustomAudiencesPath is the Meta custom-audience read (#550). It lists every foundation's
// audiences on the shared Meta ad account, so it is ruled by marketing-ops-api only, and
// TestMetaCustomAudiencesIsAMarketingOpsRead pins that.
const metaCustomAudiencesPath = "/projects/:projectId/meta-ads/custom-audiences"

// metaLeadFormsPath is the Meta Instant Form list (#550). It lists the forms of the Page on the
// connection a create uses, the shared LF connection for every project without its own, so it is
// ruled by marketing-ops-api only, and TestMetaLeadFormsIsAMarketingOpsRead pins that.
const metaLeadFormsPath = "/projects/:projectId/meta-ads/lead-forms"

// metaPublisherBlockListsPath is the Meta Publisher Block List list (#835). It lists every
// foundation's block lists on the shared Meta ad account, so it is ruled by marketing-ops-api
// only, and TestMetaPublisherBlockListsIsAMarketingOpsRead pins that.
const metaPublisherBlockListsPath = "/projects/:projectId/meta-ads/publisher-block-lists"

// metaSpendingLimitPath is the Meta ad account's spending limit (#1036). Its figures cover every
// foundation's campaigns on the shared Meta ad account, so it is ruled by marketing-ops-api only,
// and TestMetaSpendingLimitIsAMarketingOpsRead pins that.
const metaSpendingLimitPath = "/projects/:projectId/meta-ads/spending-limit"

// metaPixelsPath is the Meta pixel list (#834). It lists every foundation's pixels on the shared
// Meta ad account, so it is ruled by marketing-ops-api only, and TestMetaPixelsIsAMarketingOpsRead
// pins that.
const metaPixelsPath = "/projects/:projectId/meta-ads/pixels"

// metaInstagramAccountsPath is the Meta Instagram account list (#1130). It lists every foundation's
// Instagram accounts on the shared Meta ad account, so it is ruled by marketing-ops-api only, and
// TestMetaInstagramAccountsIsAMarketingOpsRead pins that.
const metaInstagramAccountsPath = "/projects/:projectId/meta-ads/instagram-accounts"

// metaCustomConversionsPath is the Meta custom conversion list (#1138). It lists every foundation's
// custom conversions on the shared Meta ad account, so it is ruled by marketing-ops-api only, and
// TestMetaCustomConversionsIsAMarketingOpsRead pins that.
const metaCustomConversionsPath = "/projects/:projectId/meta-ads/custom-conversions"

// metaPagesPath is the Meta Page list (#1148). It lists every foundation's Pages on the shared
// Meta ad account, so it is ruled by marketing-ops-api only, and TestMetaPagesIsAMarketingOpsRead
// pins that.
const metaPagesPath = "/projects/:projectId/meta-ads/pages"

// redditCustomAudiencesPath is the Reddit custom-audience list (#549). It lists every
// foundation's audiences on the shared LF Reddit ad account, so it is ruled by marketing-ops-api
// only, and TestRedditCustomAudiencesIsAMarketingOpsRead pins that.
const redditCustomAudiencesPath = "/projects/:projectId/reddit-ads/custom-audiences"

// redditPixelsPath is the Reddit pixel list (#549 gap 10). It lists every foundation's pixels on
// the shared LF Reddit ad account, so it is ruled by marketing-ops-api only, and
// TestRedditPixelsIsAMarketingOpsRead pins that.
const redditPixelsPath = "/projects/:projectId/reddit-ads/pixels"

// twitterCustomAudiencesPath is the X custom-audience list (#564). It lists every foundation's
// audiences on the shared LF X ad account, so it is ruled by marketing-ops-api only, and
// TestTwitterCustomAudiencesIsAMarketingOpsRead pins that.
const twitterCustomAudiencesPath = "/projects/:projectId/twitter-ads/custom-audiences"

// microsoftRemarketingListsPath is the Microsoft remarketing-list picker (#563). It lists every
// foundation's remarketing lists on the shared LF Microsoft Advertising account, so it is ruled by
// marketing-ops-api only, and TestMicrosoftRemarketingListsIsAMarketingOpsRead pins that.
const microsoftRemarketingListsPath = "/projects/:projectId/microsoft-ads/remarketing-lists"

// microsoftConversionGoalsPath is the Microsoft conversion-goal picker (#563 gap 7). The goals
// live on the same shared account, so it is ruled by marketing-ops-api only, and
// TestMicrosoftConversionGoalsIsAMarketingOpsRead pins that.
const microsoftConversionGoalsPath = "/projects/:projectId/microsoft-ads/conversion-goals"

// linkedInAudiencesPath and linkedInConversionsPath are the LinkedIn picker reads (#552). They
// read the account a LinkedIn create uses, the LF system account for every project without its
// own connection, so they are ruled by marketing-ops-api only.
const (
	linkedInAudiencesPath   = "/projects/:projectId/linkedin-ads/audiences"
	linkedInConversionsPath = "/projects/:projectId/linkedin-ads/conversions"
	// linkedInLeadFormsPath lists the Lead Gen Forms of the same account (#664).
	linkedInLeadFormsPath = "/projects/:projectId/linkedin-ads/lead-forms"
	// linkedInCampaignGroupsPath lists the campaign groups of the same account (#1066).
	linkedInCampaignGroupsPath = "/projects/:projectId/linkedin-ads/campaign-groups"
	// linkedInAdoptablePath lists every foundation's campaigns in an account the LF system
	// LinkedIn row addresses (#581), so it is ruled by marketing-ops-api only.
	linkedInAdoptablePath = "/projects/:projectId/linkedin-ads/adoptable-campaigns"
)

// marketingOpsPaths is every path the marketing-ops-api rule must hold, in order, and nothing else.
var marketingOpsPaths = []string{conversionActionsPath, googleAudiencesPath, userListsPath, sharedNegativeKeywordListsPath, redditCustomAudiencesPath, redditPixelsPath, twitterCustomAudiencesPath, microsoftRemarketingListsPath, microsoftConversionGoalsPath, linkedInAudiencesPath, linkedInConversionsPath, linkedInLeadFormsPath, linkedInCampaignGroupsPath, linkedInAdoptablePath, metaCustomAudiencesPath, metaLeadFormsPath, metaPixelsPath, metaInstagramAccountsPath, metaCustomConversionsPath, metaPagesPath, metaPublisherBlockListsPath, metaSpendingLimitPath}

// ruleBlock isolates one rendered Heimdall rule (from its `- id: "<id>"` line up to
// the next `- id:` or EOF) so path/authorizer extraction is scoped to a SINGLE rule.
func ruleBlock(t *testing.T, ruleset, ruleID string) string {
	t.Helper()
	lines := strings.Split(ruleset, "\n")
	start := -1
	for i, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "- id:") && strings.Contains(s, ruleID) {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("rule %q not found in rendered RuleSet:\n%s", ruleID, ruleset)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "- id:") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

// extractRulePatterns pulls the Traefik path patterns out of ONLY the two FGA-gated rule
// blocks (project-api and marketing-ops-api). /campaigns, /_campaigns/, and the openapi passthrough entries live in OTHER rules (a
// deny_all placeholder and an allow_all openapi rule) and the route regex deliberately does
// not cover them, so scoping to this rule both excludes them and, crucially, ensures a path is
// counted as "authorized" only when it is under the FGA-gated rule — not any unrelated rule.
// Callers pin both rules' authorizers (assertFGARulesAuthz).
func extractRulePatterns(t *testing.T, ruleset string) []string {
	t.Helper()
	pats := append(rulePatterns(t, ruleset, projectAPIRuleID), rulePatterns(t, ruleset, marketingOpsRuleID)...)
	return append(pats, rulePatterns(t, ruleset, marketingOpsWriteRuleID)...)
}

// rulePatterns pulls the /projects/ Traefik path patterns out of one rule block.
func rulePatterns(t *testing.T, ruleset, ruleID string) []string {
	t.Helper()
	block := ruleBlock(t, ruleset, ruleID)
	var pats []string
	for _, line := range strings.Split(block, "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "- path:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(s, "- path:"))
		if !strings.HasPrefix(p, "/projects/") {
			continue
		}
		pats = append(pats, p)
	}
	if len(pats) == 0 {
		t.Fatalf("no /projects/ path patterns found in the %s rule:\n%s", ruleID, block)
	}
	return pats
}

// TestConversionActionsIsAMarketingOpsRead pins WHERE the conversion-action list is ruled
// (#458, #486): marketing-ops-api holds the path, on GET only; project-api (the
// campaign_manager rule) does not; no other rule matches it; and the route forwards it. The LF
// customer is shared, so the list names every foundation's actions, and campaign_manager
// includes each project's executive_director (lfx-v2-helm model.fga). global_marketing_ops is
// the LF marketing team alone, granted on every project, so no rule needs the ROOT project.
func TestConversionActionsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, conversionActionsPath, "/projects/p1/google-ads/conversion-actions")
}

// TestMetaCustomAudiencesIsAMarketingOpsRead pins the same for the Meta custom-audience list
// (#550): it lists every foundation's custom audiences on the shared Meta ad account, so a
// campaign_manager (executive_director included) must not reach it, while meta-ads/audience (the
// audience insights of the project's own campaigns) stays a project-api read.
func TestMetaCustomAudiencesIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaCustomAudiencesPath, "/projects/p1/meta-ads/custom-audiences")
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const insights = "/projects/p1/meta-ads/audience"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(insights) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule no longer matches %s, the campaign_manager Meta audience insights read", projectAPIRuleID, insights)
	}
}

// TestMetaLeadFormsIsAMarketingOpsRead pins the same for the Meta Instant Form list (#550): the
// forms belong to the Page of the shared LF connection for every project without its own, so a
// campaign_manager (executive_director included) must not reach it.
func TestMetaLeadFormsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaLeadFormsPath, "/projects/p1/meta-ads/lead-forms")
}

// TestMetaPublisherBlockListsIsAMarketingOpsRead pins the same for the Meta Publisher Block List
// list (#835): the shared LF Meta ad account lists every foundation's block lists, so a
// campaign_manager (executive_director included) must not reach it.
func TestMetaPublisherBlockListsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaPublisherBlockListsPath, "/projects/p1/meta-ads/publisher-block-lists")
}

// TestMetaSpendingLimitIsAMarketingOpsRead pins the same for the Meta ad account's spending limit
// (#1036): the figures cover every foundation, so a campaign_manager (executive_director included)
// must not reach it.
func TestMetaSpendingLimitIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaSpendingLimitPath, "/projects/p1/meta-ads/spending-limit")
}

// TestMetaPixelsIsAMarketingOpsRead pins the same for the Meta pixel list (#834): the shared LF
// Meta ad account lists every foundation's pixels, so a campaign_manager (executive_director
// included) must not reach it.
func TestMetaPixelsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaPixelsPath, "/projects/p1/meta-ads/pixels")
}

// TestMetaInstagramAccountsIsAMarketingOpsRead pins the same for the Meta Instagram account list
// (#1130): the shared LF Meta ad account lists every foundation's accounts, so a campaign_manager
// (executive_director included) must not reach it.
func TestMetaInstagramAccountsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaInstagramAccountsPath, "/projects/p1/meta-ads/instagram-accounts")
}

// TestMetaCustomConversionsIsAMarketingOpsRead pins the same for the Meta custom conversion list
// (#1138): the shared LF Meta ad account lists every foundation's custom conversions, so a
// campaign_manager (executive_director included) must not reach it.
func TestMetaCustomConversionsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaCustomConversionsPath, "/projects/p1/meta-ads/custom-conversions")
}

// TestMetaPagesIsAMarketingOpsRead pins the same for the Meta Page list (#1148): the shared LF
// Meta ad account lists every foundation's Pages, so a campaign_manager (executive_director
// included) must not reach it.
func TestMetaPagesIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, metaPagesPath, "/projects/p1/meta-ads/pages")
}

// TestGoogleAudiencesIsAMarketingOpsRead pins the same for the Google audience list (#496): it
// lists every foundation's custom audiences, combined audiences and Audiences on the shared
// customer, so a campaign_manager (executive_director included) must not reach it. The
// singular google-ads/audience (the audience performance read of the project's own campaigns)
// stays a project-api path and must not be swept along with it.
func TestGoogleAudiencesIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, googleAudiencesPath, "/projects/p1/google-ads/audiences")
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const perf = "/projects/p1/google-ads/audience"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(perf) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule no longer matches %s, the campaign_manager audience performance read", projectAPIRuleID, perf)
	}
}

// TestLinkedInPickersAreMarketingOpsReads pins the same for the LinkedIn ad-segment and
// conversion-rule pickers (#552). The singular linkedin-ads/audience (the demographics read of
// the project's own campaigns) stays a project-api path.
func TestLinkedInPickersAreMarketingOpsReads(t *testing.T) {
	assertMarketingOpsRead(t, linkedInAudiencesPath, "/projects/p1/linkedin-ads/audiences")
	assertMarketingOpsRead(t, linkedInConversionsPath, "/projects/p1/linkedin-ads/conversions")
	assertMarketingOpsRead(t, linkedInLeadFormsPath, "/projects/p1/linkedin-ads/lead-forms")
	assertMarketingOpsRead(t, linkedInCampaignGroupsPath, "/projects/p1/linkedin-ads/campaign-groups")
}

// TestLinkedInAdoptableCampaignsIsAMarketingOpsRead pins the #581 adoption candidate list: it
// reads an account the LF system row addresses and lists every foundation's campaigns there, so a
// campaign_manager (executive_director included) must not reach it.
func TestLinkedInAdoptableCampaignsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, linkedInAdoptablePath, "/projects/p1/linkedin-ads/adoptable-campaigns")
}

// TestUserListsIsAMarketingOpsRead pins the same for the Google user-list read: on the shared
// customer it answers every foundation's HubSpot CRM and website visitor lists, so a
// campaign_manager (executive_director included) must not reach it.
func TestUserListsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, userListsPath, "/projects/p1/google-ads/user-lists")
}

// TestSharedNegativeKeywordListsIsAMarketingOpsRead pins the same for the Google shared negative
// keyword list picker (#714): on the shared customer it answers every foundation's negative keyword
// lists, so a campaign_manager (executive_director included) must not reach it.
func TestSharedNegativeKeywordListsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, sharedNegativeKeywordListsPath, "/projects/p1/google-ads/shared-negative-keyword-lists")
}

// TestTwitterCustomAudiencesIsAMarketingOpsRead pins the same for the X custom-audience list
// (#564): it lists every foundation's custom audiences on the shared LF X ad account, so a
// campaign_manager (executive_director included) must not reach it. The sibling
// twitter-ads/audience insights read stays a project-api path.
func TestTwitterCustomAudiencesIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, twitterCustomAudiencesPath, "/projects/p1/twitter-ads/custom-audiences")
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	const insights = "/projects/p1/twitter-ads/audience"
	matched := false
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(insights) {
			matched = true
		}
	}
	if !matched {
		t.Errorf("%s rule no longer matches %s, the campaign_manager X audience insights read", projectAPIRuleID, insights)
	}
}

// TestMicrosoftRemarketingListsIsAMarketingOpsRead pins the same for the Microsoft
// remarketing-list picker (#563): it lists every foundation's lists on the shared LF Microsoft
// Advertising account, so a campaign_manager (executive_director included) must not reach it. The
// sibling microsoft-ads/audience and microsoft-ads/keywords reads stay project-api paths.
func TestMicrosoftRemarketingListsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, microsoftRemarketingListsPath, "/projects/p1/microsoft-ads/remarketing-lists")
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	for _, sibling := range []string{"/projects/p1/microsoft-ads/audience", "/projects/p1/microsoft-ads/keywords"} {
		matched := false
		for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
			if ruleMatcher(t, p).MatchString(sibling) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("%s rule no longer matches %s, a campaign_manager read", projectAPIRuleID, sibling)
		}
	}
}

// TestMicrosoftConversionGoalsIsAMarketingOpsRead pins the same for the Microsoft conversion-goal
// picker (#563 gap 7): every foundation's goals on the shared LF Microsoft Advertising account.
func TestMicrosoftConversionGoalsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, microsoftConversionGoalsPath, "/projects/p1/microsoft-ads/conversion-goals")
}

// TestRedditPixelsIsAMarketingOpsRead pins the same for the Reddit pixel list (#549 gap 10): it
// lists every foundation's pixels on the shared LF Reddit ad account, so a campaign_manager
// (executive_director included) must not reach it.
func TestRedditPixelsIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, redditPixelsPath, "/projects/p1/reddit-ads/pixels")
}

// TestRedditCustomAudiencesIsAMarketingOpsRead pins the same for the Reddit custom-audience list
// (#549): it lists every foundation's custom audiences on the shared LF Reddit ad account, so a
// campaign_manager (executive_director included) must not reach it. The sibling reddit-ads/audience
// and reddit-ads/keywords performance reads stay project-api paths.
func TestRedditCustomAudiencesIsAMarketingOpsRead(t *testing.T) {
	assertMarketingOpsRead(t, redditCustomAudiencesPath, "/projects/p1/reddit-ads/custom-audiences")
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	for _, sibling := range []string{"/projects/p1/reddit-ads/audience", "/projects/p1/reddit-ads/keywords"} {
		matched := false
		for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
			if ruleMatcher(t, p).MatchString(sibling) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("%s rule no longer matches %s, a campaign_manager read", projectAPIRuleID, sibling)
		}
	}
}

// TestMarketingOpsRuleHoldsExactlyItsReads pins the marketing-ops-api rule's whole path set, so
// a path added to it (taking it away from campaign_manager callers) or dropped from it (leaving
// it unruled) fails here.
func TestMarketingOpsRuleHoldsExactlyItsReads(t *testing.T) {
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	got := rulePatterns(t, ruleset, marketingOpsRuleID)
	if strings.Join(got, ",") != strings.Join(marketingOpsPaths, ",") {
		t.Errorf("%s rule must hold exactly %v, got %v", marketingOpsRuleID, marketingOpsPaths, got)
	}
}

// assertMarketingOpsRead pins one marketing-ops read: marketing-ops-api holds pattern, on GET
// only, with the global_marketing_ops authorizers; no project-api pattern matches path; the
// pattern appears once in the rendered RuleSet; and the route forwards path.
func assertMarketingOpsRead(t *testing.T, pattern, path string) {
	t.Helper()
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	routeRe := extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml"))

	assertMarketingOpsAuthz(t, ruleset)
	held := false
	for _, p := range rulePatterns(t, ruleset, marketingOpsRuleID) {
		if p == pattern {
			held = true
		}
	}
	if !held {
		t.Errorf("%s rule must hold %s", marketingOpsRuleID, pattern)
	}
	for _, p := range rulePatterns(t, ruleset, projectAPIRuleID) {
		if ruleMatcher(t, p).MatchString(path) {
			t.Errorf("%s rule pattern %s matches %s; a campaign_manager (executive_director included) must not reach it", projectAPIRuleID, p, path)
		}
	}
	// Counted as a whole route line, so a sibling path that merely starts with this one
	// (google-ads/audiences is not google-ads/audience) is not miscounted.
	if n := strings.Count(ruleset, "- path: "+pattern+"\n"); n != 1 {
		t.Errorf("%s appears %d times in the rendered RuleSet, want once (marketing-ops-api only)", pattern, n)
	}
	block := ruleBlock(t, ruleset, marketingOpsRuleID)
	m, r := strings.Index(block, "methods:"), strings.Index(block, "routes:")
	if m < 0 || r < m {
		t.Fatalf("%s rule must carry match.methods before match.routes:\n%s", marketingOpsRuleID, block)
	}
	methods := block[m:r]
	if strings.Count(methods, "- ") != 1 || !strings.Contains(methods, "- GET") {
		t.Errorf("%s rule must match GET only:\n%s", marketingOpsRuleID, methods)
	}
	for _, banned := range []string{"root-campaign-admin", "writer_guard", "rootProjectUid"} {
		if strings.Contains(ruleset, banned) {
			t.Errorf("the rendered RuleSet still contains %q; no route is ROOT-only", banned)
		}
	}
	if !routeRe.MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// assertRuleAuthz verifies an FGA-gated rule actually enforces the claimed
// security invariant: an openfga_check authorizer with the given relation on
// object project:{projectId}. Without this, the path-parity checks could pass on a
// rule that was silently downgraded to allow_all/deny_all or re-scoped to a different
// relation/object — the exact regression the parity test exists to catch.
//
// LFXV2-3324 introduced project_slug_resolver_contextualizer as an upstream
// contextualizer that resolves project slug to UID; the object field now reads the
// resolved .Outputs.project_slug_resolver_contextualizer.uid, not the raw capture.
// This function must assert the contextualizer runs AND that the object field
// specifically uses the resolved UID, not merely that the raw capture appears
// somewhere in the block (which would still pass even if someone accidentally reverted
// the object field back to the slug).
//
// It also pins the second, UUID-branch openfga_check (raw Captures.projectId object,
// no contextualizer/resolver involved) and the exact-negation relationship between the
// two branches' if: guards. Without this, a future edit could drop or mis-guard the
// UUID-branch check entirely — every UUID-form :projectId (the historical
// migration-000003 rows) would then fall through both slug-branch guards and reach no
// openfga_check at all, an authz bypass that the slug-only assertions above would not
// catch.
func assertRuleAuthz(t *testing.T, ruleset, ruleID, relation string) {
	t.Helper()
	assertRuleBlockAuthz(t, ruleBlock(t, ruleset, ruleID), ruleID, relation)
}

// assertRuleBlockAuthz is assertRuleAuthz on an already-extracted rule block.
func assertRuleBlockAuthz(t *testing.T, block, ruleID, relation string) {
	t.Helper()
	if got := strings.Count(block, "authorizer: openfga_check"); got != 2 {
		t.Errorf("%s rule must have exactly 2 openfga_check authorizers (one per UUID/slug branch), got %d:\n%s", ruleID, got, block)
	}
	if got := strings.Count(block, "relation: "+relation+"\n"); got != 2 {
		t.Errorf("%s rule must gate both branches on relation %s, got %d occurrences:\n%s", ruleID, relation, got, block)
	}
	if got := strings.Count(block, "relation: "); got != 2 {
		t.Errorf("%s rule must name exactly 2 relations (both %s), got %d:\n%s", ruleID, relation, got, block)
	}
	// The contextualizer must be present to resolve the project slug to a UID.
	if !strings.Contains(block, "contextualizer: project_slug_resolver_contextualizer") {
		t.Errorf("%s rule must include project_slug_resolver_contextualizer to resolve project slug to UID:\n%s", ruleID, block)
	}

	// Pin PAIRING, not just presence: an inverted-branch edit (resolved-UID object
	// under the positive/UUID guard, raw-capture object under the negative/slug guard)
	// is a total lockout, but would still satisfy independent substring checks for
	// "two openfga_check", "two campaign_manager", both objects, and both guards. Each
	// openfga_check ENTRY must carry its own matching guard+object pair.
	entries := openfgaCheckEntries(t, block)
	if len(entries) != 2 {
		t.Fatalf("%s rule must have exactly 2 openfga_check entries to pin, got %d:\n%s", ruleID, len(entries), block)
	}
	var sawSlugBranch, sawUUIDBranch bool
	for _, e := range entries {
		negative := strings.Contains(e, `if: '!Request.URL.Captures.projectId.matches(`)
		positive := !negative && strings.Contains(e, `if: 'Request.URL.Captures.projectId.matches(`)
		resolvedObject := strings.Contains(e, "object: \"project:") && strings.Contains(e, ".Outputs.project_slug_resolver_contextualizer.uid")
		rawObject := strings.Contains(e, "object: \"project:{{- .Request.URL.Captures.projectId -}}\"")
		switch {
		case negative:
			sawSlugBranch = true
			if !resolvedObject {
				t.Errorf("%s rule's negative-guard (slug branch) openfga_check must scope object to the resolved .Outputs.project_slug_resolver_contextualizer.uid, not the raw capture:\n%s", ruleID, e)
			}
			if rawObject {
				t.Errorf("%s rule's negative-guard (slug branch) openfga_check must NOT use the raw Captures.projectId object (that belongs to the UUID branch):\n%s", ruleID, e)
			}
		case positive:
			sawUUIDBranch = true
			if !rawObject {
				t.Errorf("%s rule's positive-guard (UUID branch) openfga_check must scope object to the raw project:{{- .Request.URL.Captures.projectId -}} capture, not the resolver's Outputs:\n%s", ruleID, e)
			}
			if resolvedObject {
				t.Errorf("%s rule's positive-guard (UUID branch) openfga_check must NOT reference the resolver's Outputs (undocumented/unsafe when the contextualizer is skipped):\n%s", ruleID, e)
			}
		default:
			t.Errorf("%s rule's openfga_check entry must have an if: guard that is either the negative (slug) or positive (UUID) Captures.projectId match:\n%s", ruleID, e)
		}
	}
	if !sawSlugBranch {
		t.Errorf("%s rule must have a negative if: guard (slug branch) on Captures.projectId:\n%s", ruleID, block)
	}
	if !sawUUIDBranch {
		t.Errorf("%s rule must have a positive if: guard (UUID branch) on Captures.projectId:\n%s", ruleID, block)
	}

	// The resolver contextualizer itself must carry the negative (slug) guard — a
	// contextualizer left unguarded, or guarded on the wrong condition, would run the
	// slug-only resolver against a UUID capture (404, fail-closed lockout) or skip
	// resolution for an actual slug (empty Outputs feeding the slug-branch object).
	if !strings.Contains(block, `contextualizer: project_slug_resolver_contextualizer`) ||
		!strings.Contains(block, "contextualizer: project_slug_resolver_contextualizer\n          if: '!Request.URL.Captures.projectId.matches(") {
		t.Errorf("%s rule's project_slug_resolver_contextualizer must carry the negative (slug) if: guard on Captures.projectId:\n%s", ruleID, block)
	}
}

// assertProjectAPIAuthz pins project-api: campaign_manager on project:{projectId}.
func assertProjectAPIAuthz(t *testing.T, ruleset string) {
	t.Helper()
	block := ruleBlock(t, ruleset, projectAPIRuleID)
	block = assertAccountScopeAuthz(t, block)
	assertRuleBlockAuthz(t, block, projectAPIRuleID, "campaign_manager")
}

// assertAccountScopeAuthz pins that project-api adds NOTHING to campaign_manager for the
// account monitors' scope=account read (#748): every openfga_check entry in the block checks
// campaign_manager, and none is conditioned on the request's query or on an /account-monitor
// path. Before #748 two such entries required global_marketing_ops. It returns the block as is,
// for assertRuleBlockAuthz's own pinning of the two campaign_manager entries.
func assertAccountScopeAuthz(t *testing.T, block string) string {
	t.Helper()
	for _, e := range openfgaCheckEntries(t, block) {
		if !strings.Contains(e, "relation: campaign_manager\n") || strings.Contains(e, "Request.URL.Query") ||
			strings.Contains(e, "Request.URL.RawQuery") || strings.Contains(e, "account-monitor") {
			t.Errorf("project-api must check only campaign_manager, with no scope or account-monitor condition (#748):\n%s", e)
		}
	}
	return block
}

// assertMarketingOpsAuthz pins marketing-ops-api: global_marketing_ops on
// project:{projectId}, with the same slug/UUID branches as project-api.
func assertMarketingOpsAuthz(t *testing.T, ruleset string) {
	t.Helper()
	assertRuleAuthz(t, ruleset, marketingOpsRuleID, "global_marketing_ops")
}

// assertFGARulesAuthz pins the three FGA-gated rules, the ones extractRulePatterns reads.
func assertFGARulesAuthz(t *testing.T, ruleset string) {
	t.Helper()
	assertProjectAPIAuthz(t, ruleset)
	assertMarketingOpsAuthz(t, ruleset)
	assertRuleAuthz(t, ruleset, marketingOpsWriteRuleID, "global_marketing_ops")
}

// TestRedditRetargetingAudienceCreateIsAMarketingOpsWrite pins WHERE the Reddit retargeting
// audience create is ruled (#947): marketing-ops-write-api holds exactly this path, on POST only,
// gated on global_marketing_ops; neither project-api nor marketing-ops-api matches it; the path
// appears once in the RuleSet; and the route forwards it.
func TestRedditRetargetingAudienceCreateIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, redditRetargetingAudiencesPath, "/projects/p1/reddit-ads/retargeting-audiences")
}

// TestLinkedInLeadFormCreateIsAMarketingOpsWrite pins the same for the LinkedIn Lead Gen Form
// create (#1067).
func TestLinkedInLeadFormCreateIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, linkedInLeadFormDraftsPath, "/projects/p1/linkedin-ads/lead-form-drafts")
}

// TestLinkedInConversionCreateIsAMarketingOpsWrite pins the same for the LinkedIn conversion rule
// create (#1073).
func TestLinkedInConversionCreateIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, linkedInConversionRulesPath, "/projects/p1/linkedin-ads/conversion-rules")
}

// TestMetaLeadFormCreateIsAMarketingOpsWrite pins the same for the Meta Instant Form create (#1149).
func TestMetaLeadFormCreateIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, metaLeadFormCreationsPath, "/projects/p1/meta-ads/lead-form-creations")
}

// TestMetaAudienceCreateIsAMarketingOpsWrite pins the same for the Meta custom audience create (#1207).
func TestMetaAudienceCreateIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, metaAudienceCreationsPath, "/projects/p1/meta-ads/custom-audience-creations")
}

// TestMetaConversionEventsIsAMarketingOpsWrite pins the same for the Meta conversion event send (#1211).
func TestMetaConversionEventsIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, metaConversionEventsPath, "/projects/p1/meta-ads/conversion-events")
}

// TestRedditConversionEventsIsAMarketingOpsWrite pins the same for the Reddit conversion event send (#1213).
func TestRedditConversionEventsIsAMarketingOpsWrite(t *testing.T) {
	assertMarketingOpsWrite(t, redditConversionEventsPath, "/projects/p1/reddit-ads/conversion-events")
}

// TestRedditCustomerListsAreMarketingOpsWrites pins the same for both customer list writes (#1214).
func TestRedditCustomerListsAreMarketingOpsWrites(t *testing.T) {
	assertMarketingOpsWrite(t, redditCustomerListsPath, "/projects/p1/reddit-ads/customer-lists")
	assertMarketingOpsWrite(t, redditCustomerListChangesPath, "/projects/p1/reddit-ads/customer-list-changes")
}

// assertMarketingOpsWrite pins one marketing-ops write: marketing-ops-write-api holds exactly
// marketingOpsWritePaths, on POST only, gated on global_marketing_ops; neither project-api nor
// marketing-ops-api matches path; pattern appears once in the RuleSet; and the route forwards it.
func assertMarketingOpsWrite(t *testing.T, pattern, path string) {
	t.Helper()
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	assertRuleAuthz(t, ruleset, marketingOpsWriteRuleID, "global_marketing_ops")
	if got := rulePatterns(t, ruleset, marketingOpsWriteRuleID); !slices.Equal(got, marketingOpsWritePaths) {
		t.Errorf("%s rule must hold exactly %v, got %v", marketingOpsWriteRuleID, marketingOpsWritePaths, got)
	}
	for _, id := range []string{projectAPIRuleID, marketingOpsRuleID} {
		for _, p := range rulePatterns(t, ruleset, id) {
			if ruleMatcher(t, p).MatchString(path) {
				t.Errorf("%s rule pattern %s matches %s; only global_marketing_ops may write to the shared account", id, p, path)
			}
		}
	}
	if n := strings.Count(ruleset, "- path: "+pattern+"\n"); n != 1 {
		t.Errorf("%s appears %d times in the rendered RuleSet, want once (marketing-ops-write-api only)", pattern, n)
	}
	block := ruleBlock(t, ruleset, marketingOpsWriteRuleID)
	m, r := strings.Index(block, "methods:"), strings.Index(block, "routes:")
	if m < 0 || r < m {
		t.Fatalf("%s rule must carry match.methods before match.routes:\n%s", marketingOpsWriteRuleID, block)
	}
	if methods := block[m:r]; strings.Count(methods, "- ") != 1 || !strings.Contains(methods, "- POST") {
		t.Errorf("%s rule must match POST only:\n%s", marketingOpsWriteRuleID, methods)
	}
	if !extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml")).MatchString(path) {
		t.Errorf("the route regex does not forward %s", path)
	}
}

// openfgaCheckEntries splits a rule block into its individual `- authorizer:
// openfga_check` execute-step entries, each running from its `- authorizer:` line up
// to (but not including) the next execute-step line (`- authorizer:` or
// `- contextualizer:`) or the end of the block. Scoping assertions to a SINGLE entry
// (rather than the whole block) is what lets pairing — not just presence — be pinned:
// each entry's own if: guard must match its own object.
func openfgaCheckEntries(t *testing.T, block string) []string {
	t.Helper()
	lines := strings.Split(block, "\n")
	var starts []int
	for i, line := range lines {
		s := strings.TrimSpace(line)
		if s == "- authorizer: openfga_check" {
			starts = append(starts, i)
		}
	}
	var entries []string
	for _, start := range starts {
		end := len(lines)
		for i := start + 1; i < len(lines); i++ {
			s := strings.TrimSpace(lines[i])
			if strings.HasPrefix(s, "- authorizer:") || strings.HasPrefix(s, "- contextualizer:") || strings.HasPrefix(s, "- authenticator:") {
				end = i
				break
			}
		}
		entries = append(entries, strings.Join(lines[start:end], "\n"))
	}
	return entries
}

// ruleMatcher compiles a Traefik-style path pattern into a Go regexp. Traefik's
// matcher tokens used here:
//   - :name         a single path segment placeholder (no slash) — e.g. :projectId
//   - **            the free wildcard: ANY suffix, including zero segments and slashes
//   - *             a single path segment (no slash)
//
// Everything else is matched literally. The result is anchored (^…$) so a pattern
// matches a whole path, mirroring how Heimdall evaluates a rule entry.
func ruleMatcher(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	var b strings.Builder
	b.WriteString("^")
	segments := strings.Split(pattern, "/")
	for i, seg := range segments {
		if i > 0 {
			b.WriteString("/")
		}
		switch {
		case seg == "**":
			// Free wildcard: any suffix. Because a leading "/" was already written for
			// this position, allow it to also consume that slash+everything (so
			// "/briefs/**" matches "/briefs" itself, matching the enumerated bare-base
			// entry's intent — but we keep bare bases as their own patterns too).
			b.WriteString(".*")
		case seg == "*":
			b.WriteString("[^/]+")
		case strings.HasPrefix(seg, ":"):
			b.WriteString("[^/]+")
		default:
			b.WriteString(regexp.QuoteMeta(seg))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		t.Fatalf("rule pattern %q compiled to invalid regex %q: %v", pattern, b.String(), err)
	}
	return re
}

// anyRuleMatches reports whether ANY RuleSet entry authorizes the path (Heimdall
// authorizes a request if any rule entry matches).
func anyRuleMatches(matchers []*regexp.Regexp, path string) bool {
	for _, m := range matchers {
		if m.MatchString(path) {
			return true
		}
	}
	return false
}

// TestProjectAPIRuleEnforcesCampaignManager asserts the project-api rule enforces the
// exact security invariant the parity tests assume: two openfga_check entries on
// relation campaign_manager, each paired with the correct object (the resolved UID
// for the slug branch, the raw capture for the UUID branch). Named separately so a
// downgrade of the rule to allow_all/deny_all — or a re-scope to a different
// relation/object — fails loudly even if the path lists still line up.
func TestProjectAPIRuleEnforcesCampaignManager(t *testing.T) {
	assertProjectAPIAuthz(t, helmTemplate(t, "templates/ruleset.yaml"))
}

// TestRouteRuleSetParity asserts every path the HTTPRoute regex forwards is also
// authorized by a RuleSet entry, and vice versa — the chart↔route parity invariant.
// A drift here is a security bug: a forwarded-but-unruled path skips the FGA check.
func TestRouteRuleSetParity(t *testing.T) {
	routeRe := extractRouteRegex(t, helmTemplate(t, "templates/httproute.yaml"))
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	// The paths are only meaningfully "authorized" if the project-api rule still gates
	// on campaign_manager for the correct object per branch (resolved UID for slug,
	// raw capture for UUID); assert that before trusting parity.
	assertFGARulesAuthz(t, ruleset)
	rulePats := extractRulePatterns(t, ruleset)
	ruleMatchers := make([]*regexp.Regexp, 0, len(rulePats))
	for _, p := range rulePats {
		ruleMatchers = append(ruleMatchers, ruleMatcher(t, p))
	}

	// Curated table: accepted paths MUST match both matchers; rejected paths MUST
	// match neither. The point is the equality routeMatch == ruleMatch on every row,
	// PLUS confirming accepted rows are genuinely matched (not both-false).
	cases := []struct {
		path   string
		accept bool
	}{
		// --- accepted: connection CRUD + test + set-credential, every provider ---
		{"/projects/p1/connection-google-ads", true},
		{"/projects/p1/connection-google-ads/test", true},
		{"/projects/p1/connection-google-ads/set-credential", true},
		// Account discovery. Unlike /test and /set-credential this is NOT shared by the
		// whole connection-* family — only the providers whose dispatcher implements
		// AccountLister have it, so each needs its own route/rule entry on both sides.
		// The hubspot row below pins that the alternation was not widened to every
		// connection provider by accident.
		{"/projects/p1/connection-google-ads/accounts", true},
		{"/projects/p1/connection-meta-ads/accounts", true},
		{"/projects/p1/connection-linkedin-ads/accounts", true},
		{"/projects/p1/connection-microsoft-ads/accounts", true},
		// X/Twitter joined the discovery branch with LFXV2-3319, which added
		// twitter.ListAdAccounts and TwitterDispatcher.ListAccounts. This row is what
		// fails if only one chart side is edited.
		{"/projects/p1/connection-twitter-ads/accounts", true},
		// Reddit joined with LFXV2-2665 (reddit.ListAdAccounts, RedditDispatcher.ListAccounts).
		{"/projects/p1/connection-reddit-ads/accounts", true},
		{"/projects/p1/connection-reddit-ads/accounts/x", false},
		// HubSpot's extra sub-path is /emails, not /accounts (LFXV2-3197): the connection is
		// already portal-scoped by its token, so there is no account to discover — the choice
		// is which marketing email a campaign clones. It gets its own branch for that reason,
		// and the two negative rows below pin that neither path leaked into the other's
		// providers.
		{"/projects/p1/connection-hubspot/emails", true},
		// The hero-image upload (survey/report emails) is its own sub-path on both chart sides.
		{"/projects/p1/connection-hubspot/images", true},
		// Account-scoped monitor reads (LFX One BFF /api/campaigns/*/monitor port):
		// ruled for exactly the six providers with a monitor dispatcher —
		// google-ads, linkedin-ads, meta-ads and reddit-ads (AccountMetricsReader) and
		// microsoft-ads and twitter-ads (AccountReportReader, report-backed) — plus hubspot's
		// email monitor on its own branch (below). The hubspot /accounts rejected row further
		// down pins that the discovery alternation was not widened to every connection
		// provider by accident.
		{"/projects/p1/connection-google-ads/account-monitor", true},
		{"/projects/p1/connection-linkedin-ads/account-monitor", true},
		{"/projects/p1/connection-meta-ads/account-monitor", true},
		{"/projects/p1/connection-reddit-ads/account-monitor", true},
		{"/projects/p1/connection-microsoft-ads/account-monitor", true},
		// X joined with its report-backed monitor (LFXV2-2665): stats jobs, served from a
		// saved copy. This row is what fails if only one chart side is edited.
		{"/projects/p1/connection-twitter-ads/account-monitor", true},
		// HubSpot's email monitor (LFXV2-2665) is on the hubspot branch, not the ad-provider
		// discovery branch: project-scoped to the emails this service recorded, no account_id.
		{"/projects/p1/connection-hubspot/account-monitor", true},
		{"/projects/abc-123/connection-linkedin-ads", true},
		{"/projects/p1/connection-meta-ads/test", true},
		{"/projects/p1/connection-reddit-ads/set-credential", true},
		{"/projects/p1/connection-twitter-ads", true},
		{"/projects/p1/connection-microsoft-ads/test", true},
		{"/projects/p1/connection-hubspot/set-credential", true},
		// --- accepted: briefs/jobs base + descendants ---
		{"/projects/p1/briefs", true},
		{"/projects/p1/briefs/b-42", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9", true},
		// The campaign status-toggle (LFXV2-2806) is a deeper subroute under a campaign; it
		// inherits the `briefs(/.*)?` HTTPRoute match and the `/briefs/**` campaign_manager
		// rule. This row pins that coverage so a future narrowing of the briefs match/rule
		// can't leave the /status endpoint routed-but-unauthorized (or unreachable).
		{"/projects/p1/briefs/b-42/campaigns/c-9/status", true},
		// The campaign metrics read (LFXV2-3001) is the same shape as /status above: a
		// deeper subroute under a campaign, inheriting the `briefs(/.*)?` HTTPRoute match
		// and the `/briefs/**` campaign_manager rule rather than a separate route/rule
		// entry. This row pins that coverage the same way.
		{"/projects/p1/briefs/b-42/campaigns/c-9/metrics", true},
		// The campaign settings readback (LFXV2-3067) is the same shape again — a deeper
		// subroute under a campaign, inheriting the same match and rule rather than adding
		// its own. Pinned here for the same reason: a narrowing that unroutes it would
		// otherwise be caught by nothing, and an unroutable read is indistinguishable from
		// a platform that cannot be reached.
		{"/projects/p1/briefs/b-42/campaigns/c-9/settings", true},
		// The Google Ad Strength read (#768), get-campaign-ad-strength.
		{"/projects/p1/briefs/b-42/campaigns/c-9/ad-strength", true},
		// keyword-actions (LFXV2-2641) is the same shape again, and it is the one route in
		// this set that MUTATES what serves: it pauses or removes live keywords, and REMOVE
		// is irreversible upstream. Pinned for exactly the reason the rows above are — a
		// future narrowing of the briefs match/rule must fail here loudly rather than leave
		// a spend-affecting mutation routed-but-unauthorized.
		{"/projects/p1/briefs/b-42/campaigns/c-9/keyword-actions", true},
		// The campaign budget write (LFXV2-2665) is the same shape again, and it is the
		// second spend-affecting mutation in this set: it changes how much a live campaign
		// may spend. Pinned for the same reason as keyword-actions — a narrowing of the
		// briefs match/rule must fail here loudly rather than leave a money-moving endpoint
		// routed-but-unauthorized, or unreachable.
		{"/projects/p1/briefs/b-42/campaigns/c-9/budget", true},
		// The campaign bid write (LFXV2-2665) is the third spend-affecting mutation in this
		// set — it changes what a live campaign pays per click — and is pinned for the budget
		// row's reason.
		{"/projects/p1/briefs/b-42/campaigns/c-9/bid", true},
		// abandon-campaign (#774) retires an unresolved create's row so its slot can be created
		// again. It inherits the briefs match and the campaign_manager rule (the service adds the
		// global_marketing_ops check); this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/abandon", true},
		// The LinkedIn targeting update (#666, update-campaign-targeting) replaces a live campaign's
		// audience. It inherits the briefs match and the campaign_manager rule (its segment facets
		// are ops-gated in the service); this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/targeting", true},
		// The LinkedIn end-date update (#873, update-campaign-schedule) moves a live campaign's end,
		// and with it how long it spends. It inherits the briefs match and the campaign_manager rule;
		// this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/schedule", true},
		// add-negative-keywords (LFXV2-2665) is the fourth spend-affecting campaign mutation in
		// this set, and the same shape again: it inherits the briefs match and the campaign_manager
		// rule rather than adding its own, and this row is what fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/negative-keywords", true},
		// The Reddit / X keyword-TARGETING read and its removal (LFXV2-2665), the fifth
		// spend-affecting campaign mutation in this set — the removal is the only one two segments
		// below the campaign. Both inherit the briefs match and the campaign_manager rule; these
		// rows fail if a narrowing drops either.
		{"/projects/p1/briefs/b-42/campaigns/c-9/keyword-targeting", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/keyword-targeting/removals", true},
		// The Google negatives read and its two spend-affecting mutations, negative keyword removal
		// and shared negative list attach / detach (G29, #955): all three inherit the briefs match
		// and the campaign_manager rule; these rows fail if a narrowing drops any.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-negatives", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/negative-keywords/removals", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/shared-negative-lists", true},
		// The X positive keyword add (#564 gap 12, add-keyword-targeting), the removal's
		// counterpart and the same depth: it can WIDEN delivery on a live line item. It inherits
		// the briefs match and the campaign_manager rule; this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/keyword-targeting/additions", true},
		// The Meta ad-set read and the per-ad-set pause/resume (LFXV2-2665): list-meta-ad-sets one
		// segment below the campaign, toggle-meta-ad-set-status three (the ad set id, then
		// /status). The toggle changes a live ad set's delivery. Both inherit the briefs match and
		// the campaign_manager rule rather than adding their own; these rows fail if a narrowing
		// drops either.
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ad-sets", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ad-sets/120210000000000888/status", true},
		// The read-only ad listing under one ad set (list-meta-ads, decision D7 first step), three
		// segments below the campaign. Like the ad-set read it inherits the briefs match and the
		// campaign_manager rule; this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ad-sets/120210000000000888/ads", true},
		// The per-ad pause/resume (toggle-meta-ad-status, #550), five segments below the campaign and
		// the deepest spend-affecting mutation in this set. Like the ad-set toggle it inherits the
		// briefs match and the campaign_manager rule; this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ad-sets/120210000000000888/ads/120210000000000999/status", true},
		// The read-only ad preview (get-meta-ad-preview, #1132) inherits the same match and rule.
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ad-sets/120210000000000888/ads/120210000000000999/preview", true},
		// The preview of an ad before it exists (preview-meta-ad-draft, #1185), directly under the brief.
		{"/projects/p1/briefs/b-42/meta-ad-draft-preview", true},
		// The Reddit per-ad-group and per-ad pause/resume (cs#900) inherit the same briefs match and
		// campaign_manager rule; these rows fail if a narrowing drops them.
		{"/projects/p1/briefs/b-42/campaigns/c-9/reddit-ad-groups/2054937812345678901/status", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/reddit-ads/2054937812345678999/status", true},
		// The LinkedIn per-creative pause/resume (cs#982) inherits the same briefs match and
		// campaign_manager rule; this row fails if a narrowing drops it.
		{"/projects/p1/briefs/b-42/campaigns/c-9/linkedin-creatives/412345678/status", true},
		// The Google Ads per-ad pause/resume and its list (#1021) inherit the same briefs match and
		// campaign_manager rule; these rows fail if a narrowing drops them.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ad-groups/150000000001/ads/700000000001/status", true},
		// The per-ad-group pause/resume (#1111) inherits the same match and rule.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ad-groups/150000000001/status", true},
		// The ad group add (#1116), the collection path of the same family.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ad-groups", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ads", true},
		// The Google Ads location read and change (#1060) inherit the same briefs match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-locations", true},
		// The Google Ads sitelink, callout and snippet read and change (#1069), the same match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-campaign-assets", true},
		// The Google Ads search theme read and change (#1076) inherit the same briefs match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-search-themes", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-asset-groups/6543210987/search-themes", true},
		// The Google Ads ad schedule read and change (#1079) inherit the same briefs match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ad-schedules", true},
		// The Google Ads ad text read and change (#1101) inherit the same briefs match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/google-ad-groups/150000000001/ads/700000000001/text", true},
		// The Google Ads recommendations read and its apply or dismiss (#1098), the same match.
		{"/projects/p1/briefs/b-42/campaigns/c-9/recommendations", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/recommendations/changes", true},
		// The LinkedIn creative add (cs#1035), the collection path of the same family.
		{"/projects/p1/briefs/b-42/campaigns/c-9/linkedin-creatives", true},
		// Adding an ad to a Meta campaign (#1105).
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-ads", true},
		// The automated rules of a Meta campaign (#1209): list and create, delete, and on or off.
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-rules", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-rules/120211601088930006", true},
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-rules/120211601088930006/status", true},
		// The leads of a Meta campaign (#1210).
		{"/projects/p1/briefs/b-42/campaigns/c-9/meta-leads", true},
		// The LinkedIn campaign archive (cs#1040).
		{"/projects/p1/briefs/b-42/campaigns/c-9/linkedin-archive", true},
		// The read-only list of a Reddit campaign's recorded ad groups and ads (cs#911), one segment
		// below the campaign, inherits the same briefs match and campaign_manager rule as the levers.
		{"/projects/p1/briefs/b-42/campaigns/c-9/reddit-entities", true},
		// The per-ad creative change (cs#945), a spend-affecting mutation beside the per-ad status
		// lever, inherits the same briefs match and campaign_manager rule.
		{"/projects/p1/briefs/b-42/campaigns/c-9/reddit-ads/2054937812345678999/creative", true},
		// campaign_audiences (LFXV2-2783) is subordinate to a brief, so it inherits both
		// the HTTPRoute `briefs(/.*)?` match and the Heimdall `/briefs/**` campaign_manager
		// rule — no separate route/rule entry. These rows pin that coverage so a future
		// narrowing of the briefs match/rule can't silently unroute or de-authorize it.
		{"/projects/p1/briefs/b-42/audiences", true},
		{"/projects/p1/briefs/b-42/audiences/a-9", true},
		{"/projects/p1/jobs", true},
		{"/projects/p1/jobs/j-1/status", true},
		// --- accepted: hubspot base + descendants ---
		{"/projects/p1/hubspot", true},
		{"/projects/p1/hubspot/utm", true},
		// --- accepted: the google-ads reads (keywords, audience, campaign-ref) and lookups ---
		{"/projects/p1/google-ads/keywords", true},
		{"/projects/p1/google-ads/audience", true},
		{"/projects/p1/google-ads/campaign-ref", true},
		{"/projects/p1/google-ads/geo-targets", true},
		{"/projects/p1/google-ads/user-lists", true},
		// The conversion-action picker (#458) is ruled at the base path only, and only for
		// google-ads: no other provider serves it, and it is not a connection sub-path.
		{"/projects/p1/google-ads/conversion-actions", true},
		{"/projects/p1/google-ads/audiences", true},
		{"/projects/p1/google-ads/audiences/x", false},
		{"/projects/p1/meta-ads/custom-audiences", true},
		{"/projects/p1/meta-ads/custom-audiences/x", false},
		// The Meta targeting search (#550): a campaign_manager read at the base path only.
		{"/projects/p1/meta-ads/targeting-search", true},
		{"/projects/p1/meta-ads/targeting-search/x", false},
		{"/projects/p1/linkedin-ads/targeting-search", false},
		// The Meta audience estimate (#1128): a campaign_manager read at the base path only.
		{"/projects/p1/meta-ads/audience-estimate", true},
		{"/projects/p1/meta-ads/audience-estimate/x", false},
		// The Meta Instant Form list (#550): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/lead-forms", true},
		{"/projects/p1/meta-ads/lead-forms/x", false},
		// The Meta Instant Form create (#1149): a marketing-ops write at the base path only.
		{"/projects/p1/meta-ads/lead-form-creations", true},
		{"/projects/p1/meta-ads/lead-form-creations/x", false},
		{"/projects/p1/linkedin-ads/lead-form-creations", false},
		// The Meta custom audience create (#1207), the same.
		{"/projects/p1/meta-ads/custom-audience-creations", true},
		{"/projects/p1/meta-ads/custom-audience-creations/x", false},
		{"/projects/p1/reddit-ads/custom-audience-creations", false},
		// The Meta conversion event send (#1211), the same.
		{"/projects/p1/meta-ads/conversion-events", true},
		{"/projects/p1/meta-ads/conversion-events/x", false},
		// The Reddit conversion event send (#1213), the same.
		{"/projects/p1/reddit-ads/conversion-events", true},
		{"/projects/p1/reddit-ads/conversion-events/x", false},
		{"/projects/p1/twitter-ads/conversion-events", false},
		// The Reddit customer list writes (#1214), the same.
		{"/projects/p1/reddit-ads/customer-lists", true},
		{"/projects/p1/reddit-ads/customer-list-changes", true},
		{"/projects/p1/reddit-ads/customer-lists/x", false},
		{"/projects/p1/reddit-ads/customer-list", false},
		{"/projects/p1/meta-ads/customer-lists", false},
		// The Meta Publisher Block List list (#835): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/publisher-block-lists", true},
		{"/projects/p1/meta-ads/publisher-block-lists/x", false},
		// The Meta ad account's spending limit (#1036): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/spending-limit", true},
		{"/projects/p1/meta-ads/spending-limit/x", false},
		// The Meta pixel list (#834): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/pixels", true},
		{"/projects/p1/meta-ads/pixels/x", false},
		// The Meta Instagram account list (#1130): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/instagram-accounts", true},
		{"/projects/p1/meta-ads/instagram-accounts/x", false},
		// The Meta custom conversion list (#1138): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/custom-conversions", true},
		{"/projects/p1/meta-ads/custom-conversions/x", false},
		// The Meta Page list (#1148): a marketing-ops read at the base path only.
		{"/projects/p1/meta-ads/pages", true},
		{"/projects/p1/meta-ads/pages/x", false},
		{"/projects/p1/reddit-ads/lead-forms", false},
		{"/projects/p1/twitter-ads/custom-audiences", true},
		{"/projects/p1/twitter-ads/custom-audiences/x", false},
		{"/projects/p1/reddit-ads/pixels", true},
		{"/projects/p1/reddit-ads/pixels/x", false},
		// The Reddit targeting search (#870): a campaign_manager read at the base path only.
		{"/projects/p1/reddit-ads/targeting-search", true},
		{"/projects/p1/reddit-ads/targeting-search/x", false},
		{"/projects/p1/google-ads/pixels", false},
		{"/projects/p1/google-ads/conversion-actions/x", false},
		// The shared negative keyword list picker (#714): a marketing-ops read at the base path
		// only, and only for google-ads.
		{"/projects/p1/google-ads/shared-negative-keyword-lists", true},
		{"/projects/p1/google-ads/shared-negative-keyword-lists/x", false},
		{"/projects/p1/microsoft-ads/shared-negative-keyword-lists", false},
		{"/projects/p1/microsoft-ads/conversion-actions", false},
		{"/projects/p1/connection-google-ads/conversion-actions", false},
		{"/projects/p1/microsoft-ads/keywords", true},
		{"/projects/p1/microsoft-ads/audience", true},
		{"/projects/p1/microsoft-ads/audience/x", false},
		{"/projects/p1/microsoft-ads/keywords/x", false},
		{"/projects/p1/microsoft-ads/campaign-ref", true},
		{"/projects/p1/microsoft-ads/campaign-ref/x", false},
		{"/projects/p1/microsoft-ads/remarketing-lists", true},
		{"/projects/p1/microsoft-ads/remarketing-lists/x", false},
		{"/projects/p1/microsoft-ads/conversion-goals", true},
		{"/projects/p1/microsoft-ads/conversion-goals/x", false},
		// The Meta, Reddit, X and LinkedIn audience reads (LFXV2-2665).
		{"/projects/p1/meta-ads/audience", true},
		{"/projects/p1/meta-ads/audience/x", false},
		{"/projects/p1/twitter-ads/audience", true},
		{"/projects/p1/twitter-ads/audience/x", false},
		{"/projects/p1/reddit-ads/audience", true},
		{"/projects/p1/reddit-ads/audience/x", false},
		{"/projects/p1/reddit-ads/audiences", false},
		{"/projects/p1/linkedin-ads/audience", true},
		{"/projects/p1/linkedin-ads/audience/x", false},
		{"/projects/p1/linkedin-ads/audiences", true},
		{"/projects/p1/linkedin-ads/conversions", true},
		{"/projects/p1/linkedin-ads/adoptable-campaigns", true},
		{"/projects/p1/linkedin-ads/adoptable-campaigns/x", false},
		{"/projects/p1/linkedin-ads/audiences/x", false},
		{"/projects/p1/linkedin-ads/conversions/x", false},
		{"/projects/p1/linkedin-ads/lead-forms", true},
		{"/projects/p1/linkedin-ads/lead-forms/x", false},
		{"/projects/p1/linkedin-ads/campaign-groups", true},
		{"/projects/p1/linkedin-ads/campaign-groups/x", false},
		// The LinkedIn targeting typeahead (#585): a campaign_manager read at the base path only.
		{"/projects/p1/linkedin-ads/targeting-entities", true},
		{"/projects/p1/linkedin-ads/targeting-entities/x", false},
		{"/projects/p1/meta-ads/targeting-entities", false},
		{"/projects/p1/meta-ads/conversions", false},
		// The Reddit keyword performance read (LFXV2-2665).
		{"/projects/p1/reddit-ads/keywords", true},
		{"/projects/p1/reddit-ads/keywords/x", false},
		{"/projects/p1/twitter-ads/keywords", false},
		// The Meta, Reddit, X and LinkedIn twins (LFXV2-2665).
		{"/projects/p1/meta-ads/campaign-ref", true},
		{"/projects/p1/reddit-ads/campaign-ref", true},
		{"/projects/p1/twitter-ads/campaign-ref", true},
		{"/projects/p1/linkedin-ads/campaign-ref", true},
		{"/projects/p1/reddit-ads/campaign-ref/x", false},
		{"/projects/p1/linkedin-ads/campaign-ref/x", false},
		// The LinkedIn create-account read (#581).
		{"/projects/p1/linkedin-ads/create-account", true},
		{"/projects/p1/linkedin-ads/create-account/x", false},
		{"/projects/p1/hubspot-ads/campaign-ref", false},
		// --- accepted: event-page pre-fill (LFXV2-3043) ---
		// A SIBLING of /briefs, not a descendant, so unlike /status and /metrics above it
		// inherits nothing: it needs its own alternation branch in the HTTPRoute regex AND
		// its own RuleSet entry. This row is what fails if a future edit adds only one.
		{"/projects/p1/fetch-event-url", true},
		// --- accepted: survey send series ---
		// Another single-path sibling of /briefs: its own branch on BOTH sides.
		{"/projects/p1/send-workflows", true},
		// --- accepted: audience builder (LFXV2-2770) ---
		// Another sibling of /briefs that inherits nothing, and unlike fetch-event-url it is
		// a family of nineteen leaves rather than one path. Each leaf is enumerated on BOTH
		// sides deliberately (no free ** or (/.*)? tail) because compose-master and
		// custom/create create real contact lists in a production portal and are not
		// idempotent. Six of them are two segments deep, which the rows below pin explicitly.
		{"/projects/p1/audience-builder/capabilities", true},
		// The event picker's listing. This row is what fails if the leaf is on one side only.
		{"/projects/p1/audience-builder/events", true},
		{"/projects/p1/audience-builder/discover", true},
		{"/projects/p1/audience-builder/lists/search", true},
		{"/projects/p1/audience-builder/lists/describe", true},
		{"/projects/p1/audience-builder/suppression-lists", true},
		{"/projects/p1/audience-builder/last-sent", true},
		{"/projects/p1/audience-builder/brand-newsletters", true},
		{"/projects/p1/audience-builder/newsletter-brands", true},
		{"/projects/p1/audience-builder/existing-master-lists", true},
		{"/projects/p1/audience-builder/preview-count", true},
		{"/projects/p1/audience-builder/compose-master", true},
		{"/projects/p1/audience-builder/attach-existing", true},
		{"/projects/p1/audience-builder/qa/run", true},
		{"/projects/p1/audience-builder/custom/interpret", true},
		{"/projects/p1/audience-builder/custom/preview", true},
		{"/projects/p1/audience-builder/custom/create", true},
		// The brand master list leaves: a read of the portal's masters, the plan of a brand's
		// own, and its create. The plan row is what fails if the two-segment leaf is on one
		// side only.
		{"/projects/p1/audience-builder/master-lists", true},
		{"/projects/p1/audience-builder/master-lists/plan", true},

		// --- rejected: another service's project subpaths (project-service owns these) ---
		{"/projects/p1", false},
		{"/projects/p1/committees", false},
		{"/projects/p1/meetings/m-1", false},
		// --- rejected: unknown provider / unknown connection action ---
		{"/projects/p1/connection-tiktok-ads", false},
		{"/projects/p1/connection-google-ads/delete", false},
		// hubspot has no ad account, so no discovery. linkedin-ads, microsoft-ads,
		// twitter-ads and reddit-ads used to sit here and each gained discovery; this row is
		// what fails if the discovery branch is widened to every connection-* provider.
		{"/projects/p1/connection-hubspot/accounts", false},
		{"/projects/p1/connection-google-ads/emails", false},
		// hubspot's account-monitor is accepted (above); its discovery-shaped siblings are not.
		{"/projects/p1/connection-hubspot/account-monitor/x", false},
		// /images is a leaf, not a prefix: nothing under it is routed or ruled.
		{"/projects/p1/connection-hubspot/images/x", false},
		// ...and it is hubspot's alone: no ad provider has an image upload here.
		{"/projects/p1/connection-meta-ads/images", false},
		// --- rejected: keywords/audience on the wrong provider ---
		{"/projects/p1/meta-ads/keywords", false},
		{"/projects/p1/linkedin-ads/keywords", false},
		// --- rejected: per-provider /metrics (2026-10-13) ---
		// The chart used to route and rule /{provider}/metrics for five providers, but no
		// design/ method serves that path — metrics are served per campaign and per brief,
		// under /briefs/** (pinned above). Routing an unserved path only widened the gateway
		// surface to a 404, so both matchers dropped it together; these rows fail if either
		// side re-adds it alone or both re-add it without a handler.
		{"/projects/p1/google-ads/metrics", false},
		{"/projects/p1/linkedin-ads/metrics", false},
		{"/projects/p1/meta-ads/metrics", false},
		{"/projects/p1/reddit-ads/metrics", false},
		{"/projects/p1/twitter-ads/metrics", false},
		{"/projects/p1/hubspot-ads/metrics", false},
		// The branch is an exact alternative, not a prefix: nothing hangs off it.
		{"/projects/p1/fetch-event-url/anything", false},
		{"/projects/p1/send-workflows/x", false},
		// The audience-builder branch is an enumeration, not a prefix: the bare base serves
		// nothing, an unknown leaf serves nothing, and POST /signal-list is specified but
		// deliberately unimplemented, so routing it would let a caller reach a handler that
		// does not exist. These rows are what fail if a future edit relaxes the branch to a
		// free tail on either side.
		{"/projects/p1/audience-builder", false},
		{"/projects/p1/audience-builder/", false},
		{"/projects/p1/audience-builder/signal-list", false},
		{"/projects/p1/audience-builder/events/anything", false},
		{"/projects/p1/audience-builder/compose-master/anything", false},
		{"/projects/p1/audience-builder/custom", false},
		{"/projects/p1/audience-builder/custom/delete", false},
		{"/projects/p1/audience-builder/custom/create/anything", false},
		{"/projects/p1/audience-builder/lists", false},
		{"/projects/p1/audience-builder/lists/describe/anything", false},
		{"/projects/p1/audience-builder/master-lists/anything", false},
		{"/projects/p1/audience-builder/master-lists/plan/anything", false},
		// --- rejected: missing projectId segment / not project-nested ---
		{"/projects//briefs", false},
		{"/briefs/b-1", false},
		{"/campaigns", false}, // routed, but by the /campaigns rule, not the /projects/ regex
	}

	for _, tc := range cases {
		routeMatch := routeRe.MatchString(tc.path)
		ruleMatch := anyRuleMatches(ruleMatchers, tc.path)
		if routeMatch != ruleMatch {
			t.Errorf("PARITY VIOLATION for %q: HTTPRoute match=%v but RuleSet match=%v — a forwarded path that is (un)authorized inconsistently",
				tc.path, routeMatch, ruleMatch)
		}
		if routeMatch != tc.accept {
			t.Errorf("HTTPRoute match for %q = %v, want %v", tc.path, routeMatch, tc.accept)
		}
		if ruleMatch != tc.accept {
			t.Errorf("RuleSet match for %q = %v, want %v", tc.path, ruleMatch, tc.accept)
		}
	}
}

// enumerateMatches returns a bounded set of concrete strings that the compiled
// regex fully matches, by walking the parsed regexp AST. It expands alternations
// (every branch) and concatenations (cartesian across sub-parts), collapses the
// open-ended pieces the route uses — `[^/]+` (a projectId segment) and `.*` (a
// free descendant suffix) — to fixed witness literals, and treats `?`/star/plus as
// "zero or one representative occurrence". The point is not to enumerate the
// infinite language but to emit at least one witness per ALTERNATION LEAF, so a new
// branch added to the regex necessarily yields a new witness path — which the
// parity assertion then requires the RuleSet to also match. The cap guards against
// a combinatorial blow-up if the regex ever grows many independent option groups.
func enumerateMatches(t *testing.T, pattern string) []string {
	t.Helper()
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		t.Fatalf("cannot parse route regex for enumeration: %v", err)
	}
	const cap = 512
	out := expand(re.Simplify())
	if len(out) > cap {
		t.Fatalf("route regex enumerated to %d witnesses (> cap %d) — the regex likely grew independent option groups; raise the cap or curate witnesses", len(out), cap)
	}
	// Drop the anchors that OpLiteral can't carry; MatchString re-applies them.
	for i, s := range out {
		out[i] = strings.TrimSuffix(strings.TrimPrefix(s, "^"), "$")
	}
	return out
}

// expand returns the set of representative match strings for one regexp AST node.
func expand(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpLiteral:
		return []string{string(re.Rune)}
	case syntax.OpCharClass:
		// The only char classes this regex uses are `[^/]` (a path segment char) and
		// implicit ones; a single representative char suffices for a witness segment.
		return []string{"x"}
	case syntax.OpAnyCharNotNL, syntax.OpAnyChar:
		return []string{"x"}
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText, syntax.OpEmptyMatch:
		return []string{""}
	case syntax.OpCapture:
		return expand(re.Sub[0])
	case syntax.OpConcat:
		acc := []string{""}
		for _, sub := range re.Sub {
			parts := expand(sub)
			next := make([]string, 0, len(acc)*len(parts))
			for _, a := range acc {
				for _, p := range parts {
					next = append(next, a+p)
				}
			}
			acc = next
		}
		return acc
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			out = append(out, expand(sub)...)
		}
		return out
	case syntax.OpQuest, syntax.OpStar:
		// zero OR one representative occurrence.
		out := []string{""}
		out = append(out, expand(re.Sub[0])...)
		return out
	case syntax.OpPlus:
		// one representative occurrence (a `[^/]+` segment or a `.*`-derived suffix).
		return expand(re.Sub[0])
	default:
		// Fall back to a single opaque witness so an unexpected op doesn't silently
		// drop a branch; the caller's assertions will surface any mismatch.
		return []string{"x"}
	}
}

// ruleWitness turns a RuleSet path pattern into a single concrete witness path by
// substituting each token with a representative value: `:name`/`*` -> one segment,
// `**` -> a two-segment descendant (so it also proves the "any-depth" intent).
func ruleWitness(pattern string) string {
	segs := strings.Split(pattern, "/")
	for i, seg := range segs {
		switch {
		case seg == "**":
			segs[i] = "w1/w2"
		case seg == "*" || strings.HasPrefix(seg, ":"):
			segs[i] = "p1"
		}
	}
	return strings.Join(segs, "/")
}

// TestRouteRuleSetParityWitnesses couples the parity assertion to the matchers' OWN
// content, defeating a one-sided matcher edit that a static table would miss:
//   - every concrete path enumerated from the ROUTE regex's alternation leaves must
//     be authorized by some RuleSet entry (a route-only new branch fails here);
//   - a witness built from every RULESET pattern must match the route regex (a
//     RuleSet-only new entry fails here).
func TestRouteRuleSetParityWitnesses(t *testing.T) {
	routeValue := extractRouteRegexRaw(t, helmTemplate(t, "templates/httproute.yaml"))
	routeRe := regexp.MustCompile(routeValue)
	ruleset := helmTemplate(t, "templates/ruleset.yaml")
	assertFGARulesAuthz(t, ruleset)
	rulePats := extractRulePatterns(t, ruleset)
	ruleMatchers := make([]*regexp.Regexp, 0, len(rulePats))
	for _, p := range rulePats {
		ruleMatchers = append(ruleMatchers, ruleMatcher(t, p))
	}

	// Direction 1: every route-regex leaf witness must be ruled.
	witnesses := enumerateMatches(t, routeValue)
	if len(witnesses) == 0 {
		t.Fatal("route regex enumerated to zero witnesses")
	}
	for _, w := range witnesses {
		if !routeRe.MatchString(w) {
			t.Fatalf("internal error: enumerated witness %q does not match its own route regex", w)
		}
		if !anyRuleMatches(ruleMatchers, w) {
			t.Errorf("route regex forwards %q but NO RuleSet entry authorizes it — one-sided route edit (Heimdall default-deny makes this path UNREACHABLE through the gateway)", w)
		}
	}

	// Direction 2: a witness from every RuleSet pattern must be forwarded by the route.
	for _, p := range rulePats {
		w := ruleWitness(p)
		if !routeRe.MatchString(w) {
			t.Errorf("RuleSet authorizes %q (witness %q) but the route regex does NOT forward it — one-sided RuleSet edit (a dead rule, or a route gap)", p, w)
		}
	}
}

// TestDeploymentUsesRecreateStrategy pins the rollout strategy, because this service runs
// its own schema migrations at boot and migration 000014 is BACKWARD-INCOMPATIBLE: it drops
// UNIQUE (brief_id, platform), after which the previous release's bare
// `ON CONFLICT (brief_id, platform)` matches no index and errors on every dispatch claim.
//
// Kubernetes' default RollingUpdate surges the new pod BEFORE terminating the old one
// (maxSurge 25% rounds up to 1), so the new pod would migrate the shared database while the
// old pod still serves writes against it. Recreate orders it the other way, so the
// incompatible schema is never live under the old code.
//
// Why this is pinned rather than left to convention: 000013 and 000014 cannot be staged
// apart to remove the need for it. Verified on PostgreSQL 16.10 — with the drop deferred,
// the old full constraint still covers soft-deleted rows, so a re-dispatch after delete is
// SILENTLY swallowed by ON CONFLICT DO NOTHING (RowsAffected 0, read back as "already
// claimed"). So the ordering guarantee has to come from the rollout strategy, and a future
// edit that "restores the default" would quietly reopen the window.
//
// 000014 is no longer the only migration relying on this. 000030 WIDENS the brief unique key
// from (project_id, event_slug) to (project_id, event_slug, delivery_type, stage), and its
// safety rests on the SAME guarantee from the other direction: under Recreate there is no
// overlap in which a pre-000030 pod queries `WHERE project_id=$1 AND event_slug=$2`
// against a table now holding several briefs per event, where it would match an arbitrary member
// of that set. It is also why 000030 can use a plain CREATE UNIQUE INDEX rather than
// CONCURRENTLY, which its multi-statement form forbids anyway.
//
// Recorded here so the pin has TWO named owners: retiring 000014 alone is not sufficient reason
// to relax this, and the next reader should not have to rediscover the second dependency.
func TestDeploymentUsesRecreateStrategy(t *testing.T) {
	deployment := helmTemplate(t, "templates/deployment.yaml")

	// Strip comment lines before asserting. The template's own comments explain WHY
	// RollingUpdate is wrong here, so a naive substring search over the raw render would
	// match the prose rather than the setting.
	var yamlOnly strings.Builder
	for _, line := range strings.Split(deployment, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			yamlOnly.WriteString(line)
			yamlOnly.WriteString("\n")
		}
	}
	rendered := yamlOnly.String()

	if !strings.Contains(rendered, "type: Recreate") {
		t.Errorf("deployment must set `strategy.type: Recreate`; rendered chart does not.\n"+
			"RollingUpdate surges the new pod before terminating the old one, letting the previous "+
			"release run against the post-000014 schema where its bare ON CONFLICT (brief_id, platform) "+
			"fails on every dispatch claim.\nrendered:\n%s", rendered)
	}
	if strings.Contains(rendered, "RollingUpdate") {
		t.Errorf("deployment must NOT use RollingUpdate while a backward-incompatible migration "+
			"(000014, DROP CONSTRAINT) ships in this release.\nrendered:\n%s", rendered)
	}

	// The Recreate flip is only deployable via ArgoCD if the Deployment carries
	// Replace=true: an existing object flipped from the RollingUpdate default keeps an
	// API-server-defaulted strategy.rollingUpdate block that server-side apply will not
	// strip, and rollingUpdate may not coexist with type: Recreate, so a merge/SSA sync is
	// rejected. A full replace discards the orphaned field. Pinning it here keeps the two
	// settings from drifting apart -- Recreate without Replace=true reintroduces the
	// "may not be specified when strategy type is 'Recreate'" cutover failure.
	if !strings.Contains(rendered, "argocd.argoproj.io/sync-options: Replace=true") {
		t.Errorf("deployment must set annotation `argocd.argoproj.io/sync-options: Replace=true` "+
			"so ArgoCD replaces rather than merge-patches the object; otherwise flipping an "+
			"existing RollingUpdate Deployment to Recreate is rejected because the defaulted "+
			"rollingUpdate block cannot coexist with type: Recreate.\nrendered:\n%s", rendered)
	}
}

// TestDeploymentMergesReplaceIntoOperatorSyncOptions pins the hardening half of the
// Replace=true annotation: it is MERGED into an operator-supplied
// argocd.argoproj.io/sync-options rather than emitted as a bare literal. The default render
// in TestDeploymentUsesRecreateStrategy only proves Replace=true is present when
// .Values.annotations is empty; it never exercises the collision path, which is the whole
// point of the merge. Without this a refactor back to a bare literal would keep that test
// green while silently reintroducing the duplicate-map-key drop (last-wins) that reopens the
// forbidden-cutover failure.
func TestDeploymentMergesReplaceIntoOperatorSyncOptions(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}

	// An operator setting sync-options for another reason must keep BOTH their option and
	// Replace=true under ONE key -- a duplicate map key is last-wins and would drop one.
	out, err := exec.Command("helm", "template", chartDir,
		"--show-only", "templates/deployment.yaml",
		"--set", `annotations.argocd\.argoproj\.io/sync-options=Prune=false`,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed with an operator sync-options override: %v\n%s", err, out)
	}
	rendered := string(out)
	if !strings.Contains(rendered, "argocd.argoproj.io/sync-options: Prune=false,Replace=true") {
		t.Errorf("operator sync-options must be preserved AND carry Replace=true; want "+
			"`Prune=false,Replace=true`.\nrendered:\n%s", rendered)
	}
	if n := strings.Count(rendered, "argocd.argoproj.io/sync-options:"); n != 1 {
		t.Errorf("sync-options must render as ONE merged map key, got %d occurrences "+
			"(a duplicate key is last-wins and drops Replace=true).\nrendered:\n%s", n, rendered)
	}

	// Idempotent: an operator who already set Replace=true gets no duplicated token.
	out, err = exec.Command("helm", "template", chartDir,
		"--show-only", "templates/deployment.yaml",
		"--set", `annotations.argocd\.argoproj\.io/sync-options=Replace=true`,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed with a Replace=true override: %v\n%s", err, out)
	}
	if got := string(out); !strings.Contains(got, "argocd.argoproj.io/sync-options: Replace=true") ||
		strings.Contains(got, "Replace=true,Replace=true") {
		t.Errorf("Replace=true merge must be idempotent; want a single Replace=true token.\nrendered:\n%s", got)
	}
}

// TestEveryConfiguredEnvVarIsWiredInTheChart is a second parity invariant: an environment
// variable the SERVICE reads must be one the CHART actually injects.
//
// The failure mode is silent and total. Snowflake shipped this way: five SNOWFLAKE_* vars were
// read by config.go, none appeared in values.yaml, so on every deployed environment the
// warehouse lookup was disabled, audience groups 5 and 7 never built, and each audience recorded
// "no past editions resolved" — which reads as "this is a first-time event" rather than "this
// feature is not wired". Nothing failed; the feature was simply absent.
//
// Deliberately one-directional. It asserts code ⊆ chart, not the reverse: the chart legitimately
// sets OTEL_* and other vars consumed by libraries rather than by pkg/constants, so requiring
// chart ⊆ code would fail on correct config.
func TestEveryConfiguredEnvVarIsWiredInTheChart(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "pkg", "constants", "constants.go"))
	if err != nil {
		t.Fatalf("read constants: %v", err)
	}
	// Every `EnvSomething = "NAME"` constant is a var the service reads from the environment.
	names := regexp.MustCompile(`Env[A-Za-z0-9_]*\s*=\s*"([A-Z0-9_]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(names) == 0 {
		t.Fatal("found no Env* constants; the extraction regex is stale")
	}

	rendered := helmTemplate(t, "templates/deployment.yaml")

	// Vars that are deliberately NOT chart-injected, each with the reason it is exempt.
	exempt := map[string]string{
		// Local-development escape hatches. Wiring these would make it possible to disable auth
		// in a deployed environment by editing values.yaml, which is exactly what must not be
		// one edit away.
		"JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL": "local dev only; deliberately not deployable",

		// Injecting this would DEFEAT it. It is one discriminator that lets auth.New refuse
		// the mock principal in a deployment: the same override that would enable the bypass
		// must not also be able to conceal the cluster. A chart entry — even one rendering
		// the right value — would put "unset it" back within reach of whoever set the bypass.
		//
		// Absence from the DEFAULT values is not the guarantee, though; an operator override
		// renders just as readily. TestDeploymentRejectsReservedAndBypassEnv pins the
		// template-time guard that refuses the name outright.
		"KUBERNETES_SERVICE_HOST": "kubelet-injected; chart-settable would defeat the auth-bypass guard",

		// Have working in-code defaults, and the chart's own values (service.port, the
		// container's listen address) are the source of truth. Injecting them would create two
		// places to change one setting.
		"PORT":  "defaulted in code; chart sets service.port instead",
		"HOST":  "defaulted in code (listen on all interfaces in a container)",
		"DEBUG": "defaulted off; LOG_LEVEL is the deployed knob",

		// Superseded by the PG* vars, which the chart DOES inject from the ExternalSecret. The
		// app composes the DSN in-process so the password never lands in the pod spec; a
		// DATABASE_URL would defeat that.
		"DATABASE_URL": "superseded by PGHOST/PGUSER/PGPASSWORD/PGDATABASE from the secret",

		// Defaulted in code to the platform issuer ("heimdall"), which is the only issuer
		// this service accepts. Empty does NOT mean "skip the issuer check" — the check is
		// unconditional; leaving the var unset simply selects the default. Injecting it
		// would create a second place to change one value, and a wrong value there would
		// reject every real token.
		"JWT_ISSUER": "defaulted in code to the platform issuer; the check is unconditional",
	}

	for _, m := range names {
		name := m[1]
		if reason, ok := exempt[name]; ok {
			t.Logf("skipping %s: %s", name, reason)
			continue
		}
		if !strings.Contains(rendered, "name: "+name) {
			t.Errorf("%s is read by the service (pkg/constants) but never injected by the chart, "+
				"so the feature behind it is silently disabled in every deployed environment. "+
				"Add it to app.environment in values.yaml, or add it to the exempt map with a reason.",
				name)
		}
	}
}

// TestDeploymentRejectsReservedAndBypassEnv pins the template-time guard.
//
// The runtime refuses to boot with JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL set only when it
// also detects a cluster, and one of the signals it uses for that is
// KUBERNETES_SERVICE_HOST. Because app.environment renders every key it is handed and
// app.extraEnv is appended verbatim, an override could otherwise supply BOTH — the bypass
// plus an explicit empty KUBERNETES_SERVICE_HOST, which takes precedence over the
// kubelet's — and get a pod that accepts any token as the named principal. The render has
// to fail instead, in every input that reaches the container's env.
func TestDeploymentRejectsReservedAndBypassEnv(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}

	const bypassKey = "JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL"
	cases := []struct {
		name string
		set  string
		want string
	}{
		{
			name: "environment declares the kubelet variable",
			set:  "app.environment.KUBERNETES_SERVICE_HOST.value=",
			want: "is reserved",
		},
		{
			// The empty value is the dangerous one, so it gets its own case: a guard keyed on
			// truthiness rather than on the NAME would let this through.
			name: "environment declares a sibling KUBERNETES_ variable",
			set:  "app.environment.KUBERNETES_SERVICE_PORT.value=443",
			want: "is reserved",
		},
		{
			name: "environment sets the auth bypass",
			set:  "app.environment." + bypassKey + ".value=someone@example.com",
			want: "must stay empty",
		},
		{
			name: "extraEnv declares the kubelet variable",
			set:  "app.extraEnv[0].name=KUBERNETES_SERVICE_HOST,app.extraEnv[0].value=",
			want: "is reserved",
		},
		{
			name: "extraEnv sets the auth bypass",
			set:  "app.extraEnv[0].name=" + bypassKey + ",app.extraEnv[0].value=someone@example.com",
			want: "may not set",
		},
		{
			// valueFrom is the same hole through a different door. Both env inputs support
			// it (see the `else if $config.valueFrom` branch in the container env loop), and
			// the value lives in a Secret the template cannot read -- so a guard that only
			// inspects `.value` sees nothing and renders a Deployment whose principal is
			// sourced at runtime. The whole form is refused for this key rather than
			// inspected, because "the template cannot see it" must not read as "it is empty".
			name: "environment sources the auth bypass from a secret",
			set: "app.environment." + bypassKey + ".valueFrom.secretKeyRef.name=creds," +
				"app.environment." + bypassKey + ".valueFrom.secretKeyRef.key=principal",
			want: "may not use valueFrom",
		},
		{
			name: "extraEnv sources the auth bypass from a secret",
			set: "app.extraEnv[0].name=" + bypassKey + "," +
				"app.extraEnv[0].valueFrom.secretKeyRef.name=creds," +
				"app.extraEnv[0].valueFrom.secretKeyRef.key=principal",
			want: "may not set",
		},
		// Helm's scalar typing is the third door. `--set ...value=false` is parsed as a
		// BOOLEAN, and Helm's `default ""` treats boolean false and numeric 0 as empty — so
		// a guard written as `default "" .value` saw nothing while the renderer went on to
		// emit `value: "false"`, a perfectly non-empty container env var. These four cases
		// exist because that bypass was real: it rendered a Deployment carrying the bypass
		// key, which the runtime then refuses to boot with, turning a template-time
		// rejection into a CrashLoopBackOff. Both scalars, both env inputs.
		{
			name: "environment sets the auth bypass to boolean false",
			set:  "app.environment." + bypassKey + ".value=false",
			want: "must stay empty",
		},
		{
			name: "environment sets the auth bypass to numeric zero",
			set:  "app.environment." + bypassKey + ".value=0",
			want: "must stay empty",
		},
		{
			name: "extraEnv sets the auth bypass to boolean false",
			set:  "app.extraEnv[0].name=" + bypassKey + ",app.extraEnv[0].value=false",
			want: "may not set",
		},
		{
			name: "extraEnv sets the auth bypass to numeric zero",
			set:  "app.extraEnv[0].name=" + bypassKey + ",app.extraEnv[0].value=0",
			want: "may not set",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("helm", "template", chartDir,
				"--show-only", "templates/deployment.yaml", "--set", tc.set).CombinedOutput()
			if err == nil {
				t.Fatalf("helm template SUCCEEDED with --set %s; the deployment renders an env "+
					"block that can disable authentication:\n%s", tc.set, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("render failed, but not on the guard: want a message containing %q, got:\n%s",
					tc.want, out)
			}
		})
	}
}

// TestDeploymentStillRendersWithOrdinaryOverrides is the other half: a guard that rejected
// everything would pass the test above while breaking every real deploy.
func TestDeploymentStillRendersWithOrdinaryOverrides(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}
	out, err := exec.Command("helm", "template", chartDir,
		"--show-only", "templates/deployment.yaml",
		"--set", "app.environment.LOG_LEVEL.value=debug",
		"--set", "app.extraEnv[0].name=MY_EXTRA,app.extraEnv[0].value=x",
		// valueFrom is refused only for the bypass key. An ordinary secret-sourced variable
		// is the normal way to inject a credential, so rejecting the FORM rather than the
		// key would break every real deploy — the failure mode a one-sided guard invites.
		"--set", "app.environment.DB_PASSWORD.valueFrom.secretKeyRef.name=creds",
		"--set", "app.environment.DB_PASSWORD.valueFrom.secretKeyRef.key=password",
		"--set", "app.extraEnv[1].name=MY_SECRET",
		"--set", "app.extraEnv[1].valueFrom.secretKeyRef.name=creds",
		"--set", "app.extraEnv[1].valueFrom.secretKeyRef.key=other",
		// The empty default must keep rendering — it is declared so the key is discoverable.
		"--set", "app.environment.JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL.value=",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed on ordinary overrides: %v\n%s", err, out)
	}
	for _, want := range []string{"name: LOG_LEVEL", "name: MY_EXTRA", "name: DB_PASSWORD", "name: MY_SECRET"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("rendered deployment is missing %q:\n%s", want, out)
		}
	}
}

// TestWhitespaceOnlyBypassValueStillRenders is a SEPARATE render invocation on purpose.
// Helm's --set is last-write-wins, so setting the same key twice in one command silently
// discards the earlier value: folded into the test above, the whitespace case would never
// have reached the guard and the trim would have gone untested while appearing covered.
//
// A whitespace-only bypass value belongs with the acceptances rather than the rejections,
// because it is NOT a bypass: config.LoadConfig applies strings.TrimSpace, so " " leaves
// MockLocalPrincipal empty and verification fully on. The guard trims for exactly that
// reason — it has to judge the value the same way the service will, and failing the render
// for a value the service treats as unset would block a deploy over nothing.
func TestWhitespaceOnlyBypassValueStillRenders(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}
	out, err := exec.Command("helm", "template", chartDir,
		"--show-only", "templates/deployment.yaml",
		"--set", "app.environment.JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL.value= ",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed on a whitespace-only bypass value: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "name: JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL") {
		t.Errorf("rendered deployment is missing the bypass key entirely:\n%s", out)
	}
}

// helmTemplateWithSet renders one template file with extra --set arguments, so a
// test can render the chart the way a HOSTILE or careless operator would configure
// it rather than only at its defaults.
func helmTemplateWithSet(t *testing.T, showOnly string, sets ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart test: %v", err)
	}
	args := []string{"template", chartDir, "--show-only", showOnly}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %s %v failed: %v\n%s", showOnly, sets, err, out)
	}
	return string(out)
}

// podAnnotationValues returns every value rendered for the given annotation key in
// the pod template. It returns a SLICE rather than one value on purpose: the bug
// this guards against renders the key TWICE, and a helper that returned only the
// first (or last) match would hide exactly that.
func podAnnotationValues(manifest, key string) []string {
	var out []string
	for _, line := range strings.Split(manifest, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, key+":") {
			out = append(out, strings.TrimSpace(strings.TrimPrefix(trimmed, key+":")))
		}
	}
	return out
}

// TestScrapePortCannotDriftFromServicePort pins the invariant the values.yaml and
// README both assert: prometheus.io/port is DERIVED from service.port and cannot be
// overridden through podAnnotations.
//
// The template renders the derived key and then merges the user's podAnnotations. If
// that map is merged verbatim, a user-set prometheus.io/port renders a SECOND copy of
// the key whose value wins under YAML's last-key-wins rule, silently pointing the
// scraper at a port the container is not listening on. `omit` is what makes the
// documented invariant true rather than merely intended.
func TestScrapePortCannotDriftFromServicePort(t *testing.T) {
	const deployment = "templates/deployment.yaml"

	t.Run("default render derives the port exactly once", func(t *testing.T) {
		got := podAnnotationValues(helmTemplate(t, deployment), "prometheus.io/port")
		if len(got) != 1 {
			t.Fatalf("prometheus.io/port rendered %d times, want exactly 1: %v", len(got), got)
		}
		if got[0] != `"8080"` {
			t.Errorf("prometheus.io/port = %s, want \"8080\" (the default service.port)", got[0])
		}
	})

	t.Run("a user override cannot change or duplicate the key", func(t *testing.T) {
		manifest := helmTemplateWithSet(t, deployment, `podAnnotations.prometheus\.io/port=9999`)
		got := podAnnotationValues(manifest, "prometheus.io/port")
		if len(got) != 1 {
			t.Fatalf("a podAnnotations override rendered prometheus.io/port %d times, want exactly 1: %v", len(got), got)
		}
		if strings.Contains(got[0], "9999") {
			t.Errorf("the scrape port drifted to %s via podAnnotations; it must stay derived from service.port", got[0])
		}
	})

	t.Run("the derived port tracks service.port", func(t *testing.T) {
		manifest := helmTemplateWithSet(t, deployment, "service.port=9090")
		got := podAnnotationValues(manifest, "prometheus.io/port")
		if len(got) != 1 || got[0] != `"9090"` {
			t.Errorf("prometheus.io/port = %v, want [\"9090\"] after setting service.port", got)
		}
	})

	t.Run("unrelated podAnnotations still pass through", func(t *testing.T) {
		manifest := helmTemplateWithSet(t, deployment, `podAnnotations.example\.com/owner=marketing`)
		if got := podAnnotationValues(manifest, "example.com/owner"); len(got) != 1 || got[0] != "marketing" {
			t.Errorf("a non-reserved podAnnotation was dropped: %v", got)
		}
		// The scrape keys set in values.yaml must survive the omit.
		if got := podAnnotationValues(manifest, "prometheus.io/scrape"); len(got) != 1 {
			t.Errorf("prometheus.io/scrape rendered %d times, want 1: %v", len(got), got)
		}
	})
}

// TestDeploymentAllowsMultipleReplicasForXStatsJobs keeps the X stats-job replica check retired.
//
// TWITTER_METRICS_ENABLED gates the X account monitor and the X audience read, which create
// asynchronous stats jobs on ad accounts shared across foundations (X allows 100 concurrent jobs
// per account). Their outstanding-job budget used to be per process, so a per-account Postgres
// lease let one pod create jobs and every other pod answered 503; the chart first refused a
// multi-replica render with the flag on (which would have blocked every ArgoCD sync of a service
// deployed at three replicas, the outage #378 fixed for Reddit), then only warned in NOTES.txt
// (#381). The budget now lives in a ledger every replica shares (postgres.XStatsJobLedger,
// x_stats_job_slots), so any pod serves the reads and the account-wide total still holds: there
// is nothing left to warn about. Every case must render the Deployment carrying the requested
// spec.replicas (a guard that clamps the count is still a guard), and no template may carry the
// old warning or its helper.
func TestDeploymentAllowsMultipleReplicasForXStatsJobs(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}
	const on = "app.environment.TWITTER_METRICS_ENABLED.value=true"
	for _, tc := range []struct {
		name string
		set  []string
		// wantReplicas is the spec.replicas the render must carry, or 0 for the autoscaling
		// cases, where replicaCount is left at its default.
		wantReplicas int
	}{
		{"default (flag off, one replica)", nil, 1},
		{"flag on, one replica", []string{on}, 1},
		// The production shape (lfx-v2-argocd sets replicaCount: 3) with the flag turned on.
		{"flag on, three replicas", []string{on, "replicaCount=3"}, 3},
		{"flag on via extraEnv, two replicas", []string{"app.extraEnv[0].name=TWITTER_METRICS_ENABLED,app.extraEnv[0].value=true", "replicaCount=2"}, 2},
		{"flag from a secret, two replicas", []string{"app.environment.TWITTER_METRICS_ENABLED.value=null", "app.environment.TWITTER_METRICS_ENABLED.valueFrom.secretKeyRef.name=s", "app.environment.TWITTER_METRICS_ENABLED.valueFrom.secretKeyRef.key=k", "replicaCount=2"}, 2},
		{"flag on, autoscaling to four", []string{on, "autoscaling.enabled=true", "autoscaling.maxReplicas=4"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", chartDir}
			for _, s := range tc.set {
				args = append(args, "--set", s)
			}
			out, err := exec.Command("helm", args...).CombinedOutput()
			if err != nil {
				t.Fatalf("refused %v, but no X replica guard may exist: %v\n%s", tc.set, err, out)
			}
			if tc.wantReplicas != 0 {
				if want := fmt.Sprintf("replicas: %d", tc.wantReplicas); !strings.Contains(string(out), want) {
					t.Errorf("rendered %v without %q -- a guard that clamps replicas is still a guard:\n%s", tc.set, want, out)
				}
			}
		})
	}
	templates, err := os.ReadDir(filepath.Join(chartDir, "templates"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range templates {
		b, err := os.ReadFile(filepath.Join(chartDir, "templates", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, retired := range []string{"TWITTER_METRICS_ENABLED is on with more than one replica", `define "lfx-v2-campaign-service.xStatsMultiReplica"`} {
			if strings.Contains(string(b), retired) {
				t.Errorf("templates/%s carries the retired X replica check (%q)", e.Name(), retired)
			}
		}
	}
}

// TestDeploymentAllowsMultipleReplicasForReddit is the inverse of a guard this chart used to
// carry, and exists to keep it retired.
//
// The Reddit reporting budget (internal/platform/reddit/report_budget.go) was a per-process
// ledger, and the ungated Reddit account monitor spends it whatever REDDIT_METRICS_ENABLED says,
// so N replicas each carried a separate 45 against an ad account's 60 a minute. An earlier revision
// turned that into an unconditional `fail` in templates/deployment.yaml. That was wrong twice
// over: the ceiling is only reachable by concurrent user traffic (nothing polls these paths), and
// a render-time fail blocked ArgoCD from generating the manifest AT ALL for a production
// deployment that has long run three replicas — so it held up every unrelated change to this
// service, which is far worse than the 429 it was averting.
//
// These cases therefore assert that multi-replica and autoscaling renders SUCCEED, and — where
// the case sets an explicit replicaCount — that the render actually CARRIES it. Asserting only
// that helm exits 0 would not keep the guard retired: a reinstated guard keyed above this
// table's replica counts, or one that quietly clamps spec.replicas to 1 instead of failing,
// would both pass. The real fix was a shared ledger keyed by ad account in Postgres (#380, now in
// place), not a refusal to deploy — and X's stats jobs later took the same fix in place of their
// lease (TestDeploymentAllowsMultipleReplicasForXStatsJobs). Note the two shortcuts that look like
// fixes and are not — a per-account lease makes non-owner pods refuse, which is intolerable on a
// user-facing endpoint, and dividing the 45 by the replica count leaves less than the 24 one
// audience read already needs.
func TestDeploymentAllowsMultipleReplicasForReddit(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skipf("helm not on PATH; skipping chart guard test: %v", err)
	}
	const on = "app.environment.REDDIT_METRICS_ENABLED.value=true"
	for _, tc := range []struct {
		name string
		set  []string
		// wantReplicas is the spec.replicas the render must carry, or 0 to assert only that
		// the render succeeds (the autoscaling cases, where replicaCount is left at default).
		wantReplicas int
	}{
		{"default (flag off, one replica)", nil, 1},
		{"flag on, one replica", []string{on}, 1},
		// The production shape that the retired guard refused to render.
		{"flag off, three replicas", []string{"replicaCount=3"}, 3},
		{"flag off explicitly, three replicas", []string{"app.environment.REDDIT_METRICS_ENABLED.value=false", "replicaCount=3"}, 3},
		{"flag on, two replicas", []string{on, "replicaCount=2"}, 2},
		{"flag from a secret, two replicas", []string{"app.environment.REDDIT_METRICS_ENABLED.value=null", "app.environment.REDDIT_METRICS_ENABLED.valueFrom.secretKeyRef.name=s", "app.environment.REDDIT_METRICS_ENABLED.valueFrom.secretKeyRef.key=k", "replicaCount=2"}, 2},
		{"flag off, autoscaling to four", []string{"autoscaling.enabled=true", "autoscaling.maxReplicas=4"}, 0},
		{"flag on, autoscaling to four", []string{on, "autoscaling.enabled=true", "autoscaling.maxReplicas=4"}, 0},
		{"flag off, autoscaling with the default max", []string{"autoscaling.enabled=true"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", chartDir, "--show-only", "templates/deployment.yaml"}
			for _, s := range tc.set {
				args = append(args, "--set", s)
			}
			out, err := exec.Command("helm", args...).CombinedOutput()
			if err != nil {
				t.Fatalf("refused %v, but no Reddit replica guard may exist: %v\n%s", tc.set, err, out)
			}
			if tc.wantReplicas == 0 {
				return
			}
			if want := fmt.Sprintf("replicas: %d", tc.wantReplicas); !strings.Contains(string(out), want) {
				t.Errorf("rendered %v without %q -- a guard that clamps replicas is still a guard:\n%s", tc.set, want, out)
			}
		})
	}
}
