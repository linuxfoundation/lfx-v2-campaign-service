// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const (
	editList55 = "customers/1234567890/sharedSets/55"
	editList66 = "customers/1234567890/sharedSets/66"
)

// negEditDispatcher answers each googleAds:search by the resource it reads (campaign_criterion,
// campaign_shared_set, shared_set) and each :mutate with mutateStatus/mutateBody, recording every
// request.
func negEditDispatcher(t *testing.T, answers map[string]string, mutateStatus int, mutateBody string) (*GoogleAdsDispatcher, func() []budgetRequest) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []budgetRequest
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, ":mutate") {
			w.WriteHeader(mutateStatus)
			_, _ = io.WriteString(w, mutateBody)
			return
		}
		for _, from := range []string{"FROM campaign_criterion", "FROM campaign_shared_set", "FROM shared_set"} {
			if strings.Contains(string(body), from) {
				_, _ = io.WriteString(w, answers[from])
				return
			}
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	return d, func() []budgetRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]budgetRequest(nil), seen...)
	}
}

// attachedRow renders one campaign_shared_set row.
func attachedRow(id string) string {
	return `{"campaign":{"id":"777"},"campaignSharedSet":{"status":"ENABLED"},"sharedSet":{"id":"` + id +
		`","resourceName":"customers/1234567890/sharedSets/` + id + `","name":"List ` + id + `","type":"NEGATIVE_KEYWORDS"}}`
}

func negEditMutates(reqs []budgetRequest) int {
	n := 0
	for _, r := range reqs {
		if strings.Contains(r.Path, ":mutate") {
			n++
		}
	}
	return n
}

func TestGoogleAds_ReadGoogleNegatives(t *testing.T) {
	d, _ := negEditDispatcher(t, map[string]string{
		"FROM campaign_criterion":  negSearchJSON(negRow("11", "free", "PHRASE")),
		"FROM campaign_shared_set": negSearchJSON(attachedRow("55")),
	}, http.StatusOK, "")
	got, err := d.ReadGoogleNegatives(context.Background(), "proj", model.ProviderGoogleAds, negCampaign())
	if err != nil {
		t.Fatalf("ReadGoogleNegatives: %v", err)
	}
	if len(got.NegativeKeywords) != 1 || got.NegativeKeywords[0] != (model.GoogleNegativeKeyword{CriterionID: "11", Text: "free", MatchType: "Phrase"}) {
		t.Errorf("negatives = %+v", got.NegativeKeywords)
	}
	if len(got.SharedNegativeLists) != 1 || got.SharedNegativeLists[0].ResourceName != editList55 {
		t.Errorf("lists = %+v", got.SharedNegativeLists)
	}
}

func TestGoogleAds_ReadGoogleNegatives_ProvenanceFailsClosed(t *testing.T) {
	d, reqs := negEditDispatcher(t, nil, http.StatusOK, "")
	c := negCampaign()
	c.Result = nil
	_, err := d.ReadGoogleNegatives(context.Background(), "proj", model.ProviderGoogleAds, c)
	if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) {
		t.Fatalf("err = %v, want ErrCampaignProvenanceUnknown", err)
	}
	if len(reqs()) != 0 {
		t.Error("Google was contacted")
	}
}

func TestGoogleAds_RemoveGoogleNegativeKeywords(t *testing.T) {
	answers := map[string]string{"FROM campaign_criterion": negSearchJSON(negRow("11", "free", "BROAD"), negRow("12", "cheap", "EXACT"))}

	t.Run("gate off is unsupported before Google", func(t *testing.T) {
		t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "")
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.RemoveGoogleNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"11"})
		if !errors.Is(err, domain.ErrGoogleNegativesUnsupported) || len(reqs()) != 0 {
			t.Fatalf("err = %v, requests = %d", err, len(reqs()))
		}
	})
	t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "true")

	t.Run("removes the campaign's own criteria", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~12"}]}`)
		out, err := d.RemoveGoogleNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"12"})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(out) != 1 || out[0].Outcome != model.KeywordOutcomeApplied || out[0].ID != "12" {
			t.Errorf("out = %+v", out)
		}
		if negEditMutates(reqs()) != 1 {
			t.Errorf("mutates = %d, want 1", negEditMutates(reqs()))
		}
	})
	t.Run("a criterion the campaign does not hold is refused before the mutate", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.RemoveGoogleNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"11", "99"})
		if !errors.Is(err, domain.ErrGoogleNegativesInvalid) || negEditMutates(reqs()) != 0 {
			t.Fatalf("err = %v, mutates = %d", err, negEditMutates(reqs()))
		}
	})
	t.Run("an unconfirmed mutate is an unconfirmed error, not a list of unknowns", func(t *testing.T) {
		d, _ := negEditDispatcher(t, answers, http.StatusOK, `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~99"}]}`)
		_, err := d.RemoveGoogleNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"11"})
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() {
			t.Fatalf("err = %v, want an unconfirmed error", err)
		}
	})
	t.Run("a refused mutate is FAILED REJECTED", func(t *testing.T) {
		d, _ := negEditDispatcher(t, answers, http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
		out, err := d.RemoveGoogleNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"11"})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if out[0].Outcome != model.KeywordOutcomeFailed || out[0].ErrorCode != model.KeywordTargetingErrRejected {
			t.Errorf("out = %+v", out)
		}
	})
}

func TestGoogleAds_ChangeGoogleSharedNegativeLists(t *testing.T) {
	answers := map[string]string{
		"FROM campaign_shared_set": negSearchJSON(attachedRow("66")),
		"FROM shared_set":          `{"results":[{"sharedSet":{"resourceName":"` + editList55 + `","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}}]}`,
	}

	t.Run("gate off is unsupported before Google", func(t *testing.T) {
		t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "")
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList55}, nil)
		if !errors.Is(err, domain.ErrGoogleNegativesUnsupported) || len(reqs()) != 0 {
			t.Fatalf("err = %v, requests = %d", err, len(reqs()))
		}
	})
	t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "true")

	t.Run("attach and detach in one mutate", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK,
			`{"results":[{"resourceName":"customers/1234567890/campaignSharedSets/777~55"},{"resourceName":"customers/1234567890/campaignSharedSets/777~66"}]}`)
		out, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList55}, []string{editList66})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(out) != 2 || out[0].Action != model.SharedNegativeListAttach || out[1].Action != model.SharedNegativeListDetach ||
			out[0].Outcome != model.KeywordOutcomeApplied || out[1].Outcome != model.KeywordOutcomeApplied {
			t.Errorf("out = %+v", out)
		}
		if negEditMutates(reqs()) != 1 {
			t.Errorf("mutates = %d, want 1", negEditMutates(reqs()))
		}
	})
	t.Run("an attached list is ALREADY_PRESENT and nothing is sent", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		out, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList66}, nil)
		if err != nil || out[0].Outcome != model.KeywordOutcomeAlreadyPresent || negEditMutates(reqs()) != 0 {
			t.Fatalf("err = %v, out = %+v, mutates = %d", err, out, negEditMutates(reqs()))
		}
	})
	t.Run("detaching a list the campaign does not have is refused", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), nil, []string{editList55})
		if !errors.Is(err, domain.ErrGoogleNegativesInvalid) || negEditMutates(reqs()) != 0 {
			t.Fatalf("err = %v, mutates = %d", err, negEditMutates(reqs()))
		}
	})
	t.Run("another account's list is refused before Google", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{"customers/999/sharedSets/55"}, nil)
		if !errors.Is(err, domain.ErrGoogleNegativesInvalid) || len(reqs()) != 0 {
			t.Fatalf("err = %v, requests = %d", err, len(reqs()))
		}
	})
	t.Run("an attach the account does not hold as a negative list is refused", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, map[string]string{
			"FROM campaign_shared_set": negSearchJSON(),
			"FROM shared_set":          `{"results":[{"sharedSet":{"resourceName":"` + editList55 + `","type":"NEGATIVE_PLACEMENTS","status":"ENABLED"}}]}`,
		}, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList55}, nil)
		if !errors.Is(err, domain.ErrGoogleNegativesInvalid) || negEditMutates(reqs()) != 0 {
			t.Fatalf("err = %v, mutates = %d", err, negEditMutates(reqs()))
		}
	})
	t.Run("a name not in canonical form is refused before Google", func(t *testing.T) {
		d, reqs := negEditDispatcher(t, answers, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{" " + editList55}, nil)
		if !errors.Is(err, domain.ErrGoogleNegativesInvalid) || len(reqs()) != 0 {
			t.Fatalf("err = %v, requests = %d", err, len(reqs()))
		}
	})
	t.Run("more than 20 lists after the change is refused before the mutate", func(t *testing.T) {
		rows := make([]string, 0, 20)
		for i := 100; i < 120; i++ {
			rows = append(rows, attachedRow(strconv.Itoa(i)))
		}
		d, reqs := negEditDispatcher(t, map[string]string{
			"FROM campaign_shared_set": negSearchJSON(rows...),
			"FROM shared_set":          answers["FROM shared_set"],
		}, http.StatusOK, "")
		_, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList55}, nil)
		if !errors.Is(err, domain.ErrGoogleSharedNegativeListLimit) || negEditMutates(reqs()) != 0 {
			t.Fatalf("err = %v, mutates = %d", err, negEditMutates(reqs()))
		}
	})
	t.Run("an unconfirmed mutate beside an ALREADY_PRESENT attach answers per list", func(t *testing.T) {
		d, _ := negEditDispatcher(t, answers, http.StatusOK, `{"results":[{"resourceName":"customers/1234567890/campaignSharedSets/777~99"}]}`)
		out, err := d.ChangeGoogleSharedNegativeLists(context.Background(), "proj", model.ProviderGoogleAds, negCampaign(), []string{editList66, editList55}, nil)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(out) != 2 || out[0].Outcome != model.KeywordOutcomeAlreadyPresent || out[1].Outcome != model.KeywordOutcomeUnconfirmed {
			t.Errorf("out = %+v", out)
		}
	})
}
