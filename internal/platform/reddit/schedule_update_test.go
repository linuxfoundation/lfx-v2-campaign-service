// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

var scheduleTestEnd = time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)

func TestScheduleEndTime_MidnightUTCAsAtCreate(t *testing.T) {
	got, wire, err := ScheduleEndTime("2027-03-31")
	if err != nil || !got.Equal(scheduleTestEnd) || wire != "2027-03-31T00:00:00+00:00" || wire != toISOTimestamp("2027-03-31") {
		t.Fatalf("ScheduleEndTime = %v, %q, %v", got, wire, err)
	}
	for _, bad := range []string{"", "2027-02-30", "2027-3-31", "31/03/2027", "2027-03-31T00:00:00Z"} {
		if _, _, err := ScheduleEndTime(bad); !errors.Is(err, ErrInvalidEndDate) {
			t.Errorf("ScheduleEndTime(%q) err = %v", bad, err)
		}
	}
}

func TestParseTimestamp_Forms(t *testing.T) {
	for _, raw := range []string{"2027-03-31T00:00:00+00:00", "2027-03-31T00:00:00Z", "2027-03-31T00:00:00.000Z", "2027-03-30T19:00:00-05:00"} {
		if got, ok := ParseTimestamp(raw); !ok || !got.Equal(scheduleTestEnd) {
			t.Errorf("ParseTimestamp(%q) = %v, %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"", "2027-03-31", "soon"} {
		if _, ok := ParseTimestamp(raw); ok {
			t.Errorf("ParseTimestamp(%q) accepted", raw)
		}
	}
}

func TestGetAdGroupSchedule_ReadsTheAdGroup(t *testing.T) {
	c, seen := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_test","campaign_id":"t3_c","start_time":"2027-01-01T00:00:00+00:00","end_time":"2027-02-01T00:00:00+00:00"}}`)
	got, err := c.GetAdGroupSchedule(context.Background(), "t5_ag")
	if err != nil {
		t.Fatalf("GetAdGroupSchedule: %v", err)
	}
	if got.CampaignID != "t3_c" || got.EndTime == nil || *got.EndTime != "2027-02-01T00:00:00+00:00" || got.StartTime == nil {
		t.Errorf("unexpected shape: %+v", got)
	}
	if reqs := seen(); len(reqs) != 1 || !strings.HasPrefix(reqs[0], "GET /api/v3/ad_groups/t5_ag") {
		t.Errorf("want one GET of the ad group, got %v", reqs)
	}
}

func TestGetAdGroupSchedule_Shapes(t *testing.T) {
	t.Run("404 is no such ad group", func(t *testing.T) {
		c, _ := budgetTestClient(t, http.StatusNotFound, `{}`)
		if got, err := c.GetAdGroupSchedule(context.Background(), "t5_ag"); err != nil || got != nil {
			t.Fatalf("want (nil, nil), got %+v, %v", got, err)
		}
	})
	t.Run("another account is refused", func(t *testing.T) {
		c, _ := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_other","campaign_id":"t3_c"}}`)
		_, err := c.GetAdGroupSchedule(context.Background(), "t5_ag")
		if !errors.Is(err, ErrEntityAccountMismatch) {
			t.Fatalf("want ErrEntityAccountMismatch, got %v", err)
		}
	})
	t.Run("another ad group's answer is an error", func(t *testing.T) {
		c, _ := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_other","ad_account_id":"t2_test"}}`)
		if _, err := c.GetAdGroupSchedule(context.Background(), "t5_ag"); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestUpdateEndTime_PatchesEndTimeOnly(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		write      func(*Client) error
	}{
		{"campaign", "/api/v3/campaigns/t3_c", func(c *Client) error { return c.UpdateCampaignEndTime(context.Background(), "t3_c", scheduleTestEnd) }},
		{"ad group", "/api/v3/ad_groups/t5_ag", func(c *Client) error { return c.UpdateAdGroupEndTime(context.Background(), "t5_ag", scheduleTestEnd) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := budgetWriteTestClient(t, http.StatusOK, `{"data":{"end_time":"2027-03-31T00:00:00Z"}}`)
			if err := tc.write(c); err != nil {
				t.Fatalf("write: %v", err)
			}
			reqs := seen()
			want := "PATCH " + tc.path + ` {"data":{"end_time":"2027-03-31T00:00:00+00:00"}}`
			if len(reqs) != 1 || reqs[0] != want {
				t.Fatalf("want %q, got %v", want, reqs)
			}
		})
	}
}

func TestUpdateEndTime_Outcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		refused     bool
		unconfirmed bool
	}{
		{"definite 400", http.StatusBadRequest, `{"error":{"message":"bad"}}`, true, false},
		{"definite 422", http.StatusUnprocessableEntity, `{}`, true, false},
		{"5xx", http.StatusBadGateway, `{}`, false, true},
		{"echo with another end", http.StatusOK, `{"data":{"end_time":"2027-04-01T00:00:00+00:00"}}`, false, true},
		{"echo with an unreadable end", http.StatusOK, `{"data":{"end_time":"soon"}}`, false, true},
		{"echo with an explicit null end", http.StatusOK, `{"data":{"end_time":null}}`, false, true},
		{"echo with a non-string end", http.StatusOK, `{"data":{"end_time":1806451200}}`, false, true},
		{"duplicated end_time key", http.StatusOK, `{"data":{"end_time":"2027-04-01T00:00:00+00:00","end_time":"2027-03-31T00:00:00+00:00"}}`, false, true},
		{"duplicated data envelope", http.StatusOK, `{"data":{"id":"t5_other"},"data":{}}`, false, true},
		{"duplicated id key", http.StatusOK, `{"data":{"id":"t5_other","id":"t5_ag"}}`, false, true},
		{"echo for another ad group", http.StatusOK, `{"data":{"id":"t5_other"}}`, false, true},
		{"echo under another account", http.StatusOK, `{"data":{"ad_account_id":"t2_other"}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := budgetWriteTestClient(t, tc.status, tc.body)
			err := c.UpdateAdGroupEndTime(context.Background(), "t5_ag", scheduleTestEnd)
			if err == nil {
				t.Fatal("accepted")
			}
			if errors.Is(err, ErrScheduleRefused) != tc.refused || IsOutcomeUnconfirmed(err) != tc.unconfirmed {
				t.Fatalf("refused=%v unconfirmed=%v: %v", errors.Is(err, ErrScheduleRefused), IsOutcomeUnconfirmed(err), err)
			}
		})
	}
}

// An echo that omits end_time makes no claim about it: the 2xx is the confirmation.
func TestUpdateEndTime_OmittedEndInTheEchoIsAccepted(t *testing.T) {
	c, _ := budgetWriteTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_test"}}`)
	if err := c.UpdateAdGroupEndTime(context.Background(), "t5_ag", scheduleTestEnd); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestUpdateEndTime_OwnershipReadFailureSendsNothing(t *testing.T) {
	c, seen := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_other"}}`)
	err := c.UpdateAdGroupEndTime(context.Background(), "t5_ag", scheduleTestEnd)
	if !errors.Is(err, ErrEntityAccountMismatch) || IsOutcomeUnconfirmed(err) {
		t.Fatalf("want a definite account mismatch, got %v", err)
	}
	for _, r := range seen() {
		if strings.HasPrefix(r, "PATCH") {
			t.Fatalf("a PATCH was sent: %v", seen())
		}
	}
}
