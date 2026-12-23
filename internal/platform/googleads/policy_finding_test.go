// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// policyFindingBody is the shape Google answers adGroupAds:mutate with when it disapproves
// ad text: a POLICY_FINDING on the second headline under one topic, and the violating text
// echoed back in trigger — caller copy, which must never reach a message.
const policyFindingBody = `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure","errors":[
{"errorCode":{"policyFindingError":"POLICY_FINDING"},
 "message":"The resource has been disapproved since the policy summary includes policy topics of type PROHIBITED.",
 "trigger":{"stringValue":"Register now SECRET-COPY"},
 "location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"create"},{"fieldName":"ad"},{"fieldName":"responsive_display_ad"},{"fieldName":"headlines","index":1},{"fieldName":"text"}]},
 "details":{"policyFindingDetails":{"policyTopicEntries":[{"topic":"EXCLAMATION_MARK","type":"PROHIBITED"}]}}}]}]}}`

// policyViolationBody is the other policy shape: POLICY_ERROR on the long headline, naming the
// policy in key.policyName and externalPolicyName. The second error is an ordinary field error
// that must not be read as a policy finding.
const policyViolationBody = `{"error":{"code":400,"details":[{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure","errors":[
{"errorCode":{"policyViolationError":"POLICY_ERROR"},
 "location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"create"},{"fieldName":"ad"},{"fieldName":"responsive_display_ad"},{"fieldName":"long_headline"},{"fieldName":"text"}]},
 "details":{"policyViolationDetails":{"externalPolicyName":"Capitalization","key":{"policyName":"capitalization","violatingText":"SECRET-COPY"}}}},
{"errorCode":{"fieldError":"REQUIRED"},
 "location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"create"},{"fieldName":"ad"},{"fieldName":"final_urls"}]}}]}]}}`

func TestParsePolicyFindings(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"policy finding names the headline and topic", policyFindingBody, "Google Ads policy refused headline 2 [EXCLAMATION_MARK]"},
		{"policy violation names the long headline and policy", policyViolationBody, "Google Ads policy refused long headline [capitalization]"},
		{"a non-policy error is no finding", `{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[{"errorCode":{"fieldError":"REQUIRED"}}]}]}}`, ""},
		{"an unparseable body is no finding", `{"error":`, ""},
		{
			// A topic that is not identifier-shaped is dropped, never cleaned; the field is
			// still named so the operator knows which copy to change.
			"a hostile topic is dropped",
			`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[{"errorCode":{"policyFindingError":"POLICY_FINDING"},"location":{"fieldPathElements":[{"fieldName":"descriptions","index":0}]},"details":{"policyFindingDetails":{"policyTopicEntries":[{"topic":"https://evil.example/?t=SECRET"}]}}}]}]}}`,
			"Google Ads policy refused description 1",
		},
		{
			"an image finding names its slot and position",
			`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[{"errorCode":{"policyFindingError":"POLICY_FINDING"},"location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"create"},{"fieldName":"ad"},{"fieldName":"responsive_display_ad"},{"fieldName":"marketing_images","index":0},{"fieldName":"asset"}]},"details":{"policyFindingDetails":{"policyTopicEntries":[{"topic":"IMAGE_QUALITY"}]}}}]}]}}`,
			"Google Ads policy refused landscape image 1 [IMAGE_QUALITY]",
		},
		{
			"no location names the ad",
			`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[{"errorCode":{"policyFindingError":"POLICY_FINDING"},"details":{"policyFindingDetails":{"policyTopicEntries":[{"topic":"TRADEMARKS_IN_AD_TEXT"}]}}}]}]}}`,
			"Google Ads policy refused ad [TRADEMARKS_IN_AD_TEXT]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policyReason(parsePolicyFindings([]byte(tc.body)))
			if got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "SECRET") {
				t.Errorf("reason %q carries caller copy or an upstream value", got)
			}
		})
	}
}

// The reason must pass domain.UpstreamReason's backstop shape, or the operator message drops it
// whole and the refusal is as unnamed as before #833.
func TestAPIError_UpstreamReasonPassesTheDomainShape(t *testing.T) {
	ae := &apiError{StatusCode: 400, PolicyFindings: parsePolicyFindings([]byte(policyFindingBody))}
	got, ok := domain.UpstreamReason(ae)
	if !ok || got != "Google Ads policy refused headline 2 [EXCLAMATION_MARK]" {
		t.Errorf("domain.UpstreamReason = %q, %v", got, ok)
	}
	if _, ok := domain.UpstreamReason(&apiError{StatusCode: 400}); ok {
		t.Error("an apiError with no policy finding must carry no reason, so every other message is unchanged")
	}
}

// The cascade end to end against a fake Google: the ad mutate is refused on policy, the
// campaign exists, and the error both names the refused headline and topic and carries them
// to the operator message through domain.UpstreamReason.
func TestCreateDisplayCampaign_PolicyRefusalNamesTheFieldAndTopic(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH, _ := displayAssets()
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(policyFindingBody))
	}
	srv := demandGenTLSServer(t, displayCascade(t, displayImages(t), adGroupH, assetH, refuse))
	c := demandGenClient(t, srv)

	res, err := c.CreateDisplayCampaign(context.Background(), displayInput(srv.URL))
	if err == nil || res == nil {
		t.Fatalf("want the partial and an error, got res=%v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "Google Ads policy refused headline 2 [EXCLAMATION_MARK]") {
		t.Errorf("err = %v, want it to name the headline and the topic", err)
	}
	if strings.Contains(err.Error(), "SECRET-COPY") {
		t.Errorf("err = %v echoes Google's trigger text", err)
	}
	if outcome, ok := CreateOutcome(res, err); !ok || outcome != domain.CreateOutcomeCampaignCreatedSetupIncomplete {
		t.Errorf("CreateOutcome = %q, %v; want setup incomplete — the campaign exists", outcome, ok)
	}
	if r, ok := domain.UpstreamReason(err); !ok || !strings.Contains(r, "headline 2 [EXCLAMATION_MARK]") {
		t.Errorf("domain.UpstreamReason = %q, %v; the operator message needs it", r, ok)
	}
}

// A refusal of every asset must still be named: domain.UpstreamReason drops an over-long
// reason whole, so policyReason stops early and counts the rest.
func TestPolicyReason_StaysInsideTheDomainShape(t *testing.T) {
	findings := make([]policyFinding, maxPolicyFindings)
	for i := range findings {
		findings[i] = policyFinding{Field: fmt.Sprintf("headline %d", i+1), Topics: []string{"DESTINATION_NOT_WORKING", "Destination mismatch policy"}}
	}
	got := policyReason(findings)
	if !strings.HasPrefix(got, "Google Ads policy refused headline 1 [") || !strings.Contains(got, " more") {
		t.Errorf("reason = %q, want the first findings named and the rest counted", got)
	}
	if r, ok := domain.UpstreamReason(&apiError{StatusCode: 400, PolicyFindings: findings}); !ok || r != got {
		t.Errorf("domain.UpstreamReason = %q, %v; an over-long reason is dropped whole", r, ok)
	}
}

// One finding with more topics than fit keeps its field name and the topics that do fit,
// rather than collapsing to "refused ; and 1 more".
func TestPolicyReason_OneHugeFindingKeepsItsField(t *testing.T) {
	topics := make([]string, 40)
	for i := range topics {
		topics[i] = fmt.Sprintf("POLICY_TOPIC_NUMBER_%02d", i)
	}
	got := policyReason([]policyFinding{{Field: "headline 1", Topics: topics}})
	if !strings.HasPrefix(got, "Google Ads policy refused headline 1 [POLICY_TOPIC_NUMBER_00") || !strings.HasSuffix(got, "]") {
		t.Errorf("reason = %q, want the field kept with the topics that fit", got)
	}
	if _, ok := domain.UpstreamReason(&apiError{StatusCode: 400, PolicyFindings: []policyFinding{{Field: "headline 1", Topics: topics}}}); !ok {
		t.Errorf("reason of %d characters fails domain's shape", len(got))
	}
}
