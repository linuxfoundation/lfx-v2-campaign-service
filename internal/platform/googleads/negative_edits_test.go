// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestListCampaignSharedNegativeKeywordLists_ReadsAttachedLists(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"campaign":{"id":"777"},"campaignSharedSet":{"status":"ENABLED"},
			"sharedSet":{"id":"55","resourceName":"customers/1234567890/sharedSets/55","name":"Brand","type":"NEGATIVE_KEYWORDS"}}]}`
	})
	got, err := c.ListCampaignSharedNegativeKeywordLists(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListCampaignSharedNegativeKeywordLists: %v", err)
	}
	if len(got) != 1 || got[0] != (CampaignSharedNegativeList{ResourceName: "customers/1234567890/sharedSets/55", ID: "55", Name: "Brand"}) {
		t.Fatalf("got %+v", got)
	}
	_, body := last()
	for _, want := range []string{"FROM campaign_shared_set", "campaign.id = 777", "shared_set.type = 'NEGATIVE_KEYWORDS'", "campaign_shared_set.status = 'ENABLED'"} {
		if !strings.Contains(body, want) {
			t.Errorf("query %s lacks %q", body, want)
		}
	}
}

func TestListCampaignSharedNegativeKeywordLists_RefusesUntrustworthyRows(t *testing.T) {
	for name, row := range map[string]string{
		"other campaign": `{"campaign":{"id":"778"},"campaignSharedSet":{"status":"ENABLED"},"sharedSet":{"id":"55","resourceName":"customers/1234567890/sharedSets/55","type":"NEGATIVE_KEYWORDS"}}`,
		"wrong type":     `{"campaign":{"id":"777"},"campaignSharedSet":{"status":"ENABLED"},"sharedSet":{"id":"55","resourceName":"customers/1234567890/sharedSets/55","type":"NEGATIVE_PLACEMENTS"}}`,
		"other account":  `{"campaign":{"id":"777"},"campaignSharedSet":{"status":"ENABLED"},"sharedSet":{"id":"55","resourceName":"customers/999/sharedSets/55","type":"NEGATIVE_KEYWORDS"}}`,
		"removed link":   `{"campaign":{"id":"777"},"campaignSharedSet":{"status":"REMOVED"},"sharedSet":{"id":"55","resourceName":"customers/1234567890/sharedSets/55","type":"NEGATIVE_KEYWORDS"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + row + `]}` })
			if _, err := c.ListCampaignSharedNegativeKeywordLists(context.Background(), "777"); err == nil {
				t.Fatal("want an error for an untrustworthy row")
			}
		})
	}
}

func TestRemoveCampaignNegativeKeywords_SendsOneAtomicRemoveBatch(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11"},{"resourceName":"customers/1234567890/campaignCriteria/777~12"}]}`
	})
	if err := c.RemoveCampaignNegativeKeywords(context.Background(), "777", []string{"11", "12"}); err != nil {
		t.Fatalf("RemoveCampaignNegativeKeywords: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "campaignCriteria:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"operations":[{"remove":"customers/1234567890/campaignCriteria/777~11"},{"remove":"customers/1234567890/campaignCriteria/777~12"}]}`
	if body != want {
		t.Errorf("body = %s\nwant %s", body, want)
	}
}

func TestRemoveCampaignNegativeKeywords_MismatchedAcknowledgementIsUnconfirmed(t *testing.T) {
	c, _ := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~99"}]}`
	})
	err := c.RemoveCampaignNegativeKeywords(context.Background(), "777", []string{"11"})
	if err == nil || !IsOutcomeUnconfirmed(err) {
		t.Fatalf("err = %v, want UNCONFIRMED", err)
	}
}

func TestRemoveCampaignNegativeKeywords_AmbiguousAcknowledgementIsUnconfirmed(t *testing.T) {
	for name, body := range map[string]string{
		"repeated key":    `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~99","resourceName":"customers/1234567890/campaignCriteria/777~11"}]}`,
		"case-folded key": `{"results":[{"resourcename":"customers/1234567890/campaignCriteria/777~99","resourceName":"customers/1234567890/campaignCriteria/777~11"}]}`,
		"unpaired escape": `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11","x":"\ud800"}]}`,
		"invalid utf-8":   "{\"results\":[{\"resourceName\":\"customers/1234567890/campaignCriteria/777~11\",\"x\":\"\xff\"}]}",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return body })
			err := c.RemoveCampaignNegativeKeywords(context.Background(), "777", []string{"11"})
			if err == nil || !IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want UNCONFIRMED", err)
			}
		})
	}
}

func TestRemoveCampaignNegativeKeywords_BadIDIsNotAttempted(t *testing.T) {
	c, _ := negativeKeywordServers(t, func(string) string { return `{}` })
	err := c.RemoveCampaignNegativeKeywords(context.Background(), "777", []string{"1~2"})
	var na interface{ NotAttempted() bool }
	if err == nil || !errors.As(err, &na) || !na.NotAttempted() {
		t.Fatalf("err = %v, want NotAttempted", err)
	}
}

func TestChangeCampaignSharedNegativeKeywordLists_CreatesThenRemoves(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/campaignSharedSets/777~55"},{"resourceName":"customers/1234567890/campaignSharedSets/777~66"}]}`
	})
	err := c.ChangeCampaignSharedNegativeKeywordLists(context.Background(), "777",
		[]string{"customers/1234567890/sharedSets/55"}, []string{"customers/1234567890/sharedSets/66"})
	if err != nil {
		t.Fatalf("ChangeCampaignSharedNegativeKeywordLists: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "campaignSharedSets:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"operations":[{"create":{"campaign":"customers/1234567890/campaigns/777","sharedSet":"customers/1234567890/sharedSets/55"}},{"remove":"customers/1234567890/campaignSharedSets/777~66"}]}`
	if body != want {
		t.Errorf("body = %s\nwant %s", body, want)
	}
}

func TestChangeCampaignSharedNegativeKeywordLists_ForeignListIsNotAttempted(t *testing.T) {
	c, _ := negativeKeywordServers(t, func(string) string { return `{}` })
	err := c.ChangeCampaignSharedNegativeKeywordLists(context.Background(), "777", nil, []string{"customers/999/sharedSets/66"})
	var na interface{ NotAttempted() bool }
	if err == nil || !errors.As(err, &na) || !na.NotAttempted() {
		t.Fatalf("err = %v, want NotAttempted", err)
	}
}
