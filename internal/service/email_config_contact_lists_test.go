// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// TestResolveEmailConfig_ANonContactListIsAskedAbout: a company or deal list given by id is neither
// taken nor reported as missing, for the send lists and the exclusions alike.
func TestResolveEmailConfig_ANonContactListIsAskedAbout(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.explorer.objectTypes = map[string]string{"101": "0-2", "950": "0-3"}
	out := h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{
		Kind: sp("lists"), IncludeListIds: []string{"100", "101", "777"}, ExtraSuppressionListIds: []string{"950"},
	}})
	assert.Equal(t, []string{"100"}, out.Config.Audience.IncludeListIds)
	assert.Empty(t, out.Config.Audience.ExtraSuppressionListIds)

	send := question(out, fieldIncludeListIDs)
	require.NotNil(t, send)
	assert.Contains(t, send.Question, "not found in HubSpot: 777.")
	assert.Contains(t, send.Question, "not contact lists, so an email cannot use them: 101.")

	extra := question(out, fieldExtraExclusions)
	require.NotNil(t, extra)
	assert.True(t, extra.Required)
	assert.Contains(t, extra.Question, "not contact lists, so an email cannot use them: 950.")
	assert.NotContains(t, extra.Question, "not found")
}

// TestValidateEmailConfig_BlocksANonContactList: resolve can store an id it could not read, so
// validate refuses the list itself rather than leave it to attach, after the approval is claimed.
func TestValidateEmailConfig_BlocksANonContactList(t *testing.T) {
	for name, tc := range map[string]struct {
		id     string
		extras []string
	}{
		"send list": {id: "100"},
		"exclusion": {id: "950", extras: []string{"950"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newConfigHarness(t, model.DeliveryNewsletter)
			h.readyConfig(t)
			if tc.extras != nil {
				h.resolve(t, &briefs.EmailConfigurationInput{Audience: &briefs.EmailConfigAudienceInput{ExtraSuppressionListIds: tc.extras}})
			}
			require.True(t, h.validate(t).OK, "the same lists pass while they are contact lists")

			h.explorer.objectTypes = map[string]string{tc.id: "0-2"}
			v := h.validate(t)
			assert.False(t, v.OK)
			all := strings.Join(v.Blocking, "\n")
			assert.Contains(t, all, "are not contact lists")
			assert.Contains(t, all, tc.id)
			assert.NotContains(t, all, "missing or unreadable")
		})
	}
}
