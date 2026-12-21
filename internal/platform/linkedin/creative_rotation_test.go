// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Creative rotation (#963).

func TestValidateCreativeSelection(t *testing.T) {
	for _, tc := range []struct {
		v       string
		refused bool
	}{
		{"", false},
		{CreativeSelectionOptimized, false},
		{CreativeSelectionRoundRobin, false},
		{"round_robin", true},
		{"RANDOM", true},
	} {
		err := ValidateCreativeSelection(tc.v)
		if got := err != nil; got != tc.refused {
			t.Errorf("ValidateCreativeSelection(%q) = %v, refused %v want %v", tc.v, err, got, tc.refused)
		}
		if err != nil && !errors.Is(err, ErrCreativeSelectionInvalid) {
			t.Errorf("ValidateCreativeSelection(%q) = %v, want ErrCreativeSelectionInvalid", tc.v, err)
		}
	}
}

// TestValidateCreativeSelection_WithholdsSecretShapedInput: the refusal is copied into job
// errors, so a pasted token or signed URL must not be echoed back.
func TestValidateCreativeSelection_WithholdsSecretShapedInput(t *testing.T) {
	for _, v := range []string{
		"https://example.com/a?X-Amz-Signature=deadbeefdeadbeefdeadbeef",
		"Bearer AQXdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
	} {
		err := ValidateCreativeSelection(v)
		if err == nil {
			t.Fatalf("ValidateCreativeSelection(%q) accepted", v)
		}
		if strings.Contains(err.Error(), v) || !strings.Contains(err.Error(), "(value withheld)") {
			t.Errorf("ValidateCreativeSelection(%q) = %v, want the value withheld", v, err)
		}
	}
}

// TestApplyCreativeSelection pins the body: the key only when a value was chosen.
func TestApplyCreativeSelection(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want map[string]any
	}{
		{"", map[string]any{}},
		{CreativeSelectionRoundRobin, map[string]any{"creativeSelection": "ROUND_ROBIN"}},
	} {
		body := map[string]any{}
		applyCreativeSelection(body, tc.v)
		if !reflect.DeepEqual(body, tc.want) {
			t.Errorf("applyCreativeSelection(%q) body = %v, want %v", tc.v, body, tc.want)
		}
	}
}

// TestCreateCampaign_CreativeSelectionRefusedBeforeAnyRequest: the client's own check, for a
// caller that skips the dispatcher's.
func TestCreateCampaign_CreativeSelectionRefusedBeforeAnyRequest(t *testing.T) {
	s := &textAdServer{}
	in := textAdInput()
	in.CreativeSelection = "EVENLY"
	res, err := newTextAdClient(t, s).CreateCampaign(context.Background(), in)
	if res != nil {
		t.Errorf("a partial result for a refused create: %+v", res)
	}
	if msg, pre := domain.AsPreflightRefusal(err); !pre || !strings.Contains(msg, "creativeSelection \"EVENLY\"") {
		t.Fatalf("CreateCampaign = %v, want the pre-flight creativeSelection refusal", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 0 {
		t.Errorf("requests sent for a refused create: %v", s.calls)
	}
}

// TestCreateCampaign_CreativeSelectionReachesTheCampaign: the chosen value is sent, and nothing
// is sent when none was chosen.
func TestCreateCampaign_CreativeSelectionReachesTheCampaign(t *testing.T) {
	for _, v := range []string{"", CreativeSelectionRoundRobin} {
		s := &textAdServer{}
		in := textAdInput()
		in.CreativeSelection = v
		if _, err := newTextAdClient(t, s).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign(%q): %v", v, err)
		}
		s.mu.Lock()
		got, present := s.campaign["creativeSelection"]
		s.mu.Unlock()
		if v == "" && present {
			t.Errorf("creativeSelection = %v, want the key absent", got)
		}
		if v != "" && got != v {
			t.Errorf("creativeSelection = %v, want %q", got, v)
		}
	}
}

// TestCreateCampaign_CreativeSelectionWarnsOnAReusedCampaign: a campaign found by name keeps its
// rotation, so a chosen one is reported as not applied rather than silently dropped.
func TestCreateCampaign_CreativeSelectionWarnsOnAReusedCampaign(t *testing.T) {
	ok, err := newTextAdClient(t, &textAdServer{}).CreateCampaign(context.Background(), textAdInput())
	if err != nil {
		t.Fatalf("clean create: %v", err)
	}
	el, _ := json.Marshal(map[string]any{"elements": []map[string]any{{
		"name": ok.CampaignName, "status": "PAUSED", "id": 555, "type": "TEXT_AD",
		"objectiveType": "WEBSITE_CONVERSION", "optimizationTargetType": "NONE",
		"campaignGroup": "urn:li:sponsoredCampaignGroup:100",
	}}, "metadata": map[string]any{}})
	in := textAdInput()
	in.CreativeSelection = CreativeSelectionOptimized
	res, err := newTextAdClient(t, &textAdServer{existingCampaign: string(el)}).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "creativeSelection NOT applied to reused campaign 555") {
		t.Errorf("no creative rotation warning; steps %v", res.Steps)
	}
}
