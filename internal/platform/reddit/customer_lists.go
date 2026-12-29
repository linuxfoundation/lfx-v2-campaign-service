// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/conversiondata"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Customer list audiences (#1214): create_custom_audience with type CUSTOMER_LIST, and
// update_custom_audience_users (PATCH /custom_audiences/{audience_id}/users, 204), both under the adsedit scope, from
// Reddit's public v3 OpenAPI document (https://ads-api.reddit.com/api/v3/openapi.json, copy of 2026-12-29). Never run
// live. People are named only by the SHA-256 hash of their email. No error holds a hash, and nothing is stored.

const (
	// CustomerListType is the custom audience type of a customer list.
	CustomerListType = "CUSTOMER_LIST"
	// CustomerListAdd and CustomerListRemove are the document's update actions.
	CustomerListAdd    = "ADD"
	CustomerListRemove = "REMOVE"

	// CustomerListNameMin is the document's minimum; the maximum is MaxRetargetingAudienceNameLen, this service's.
	CustomerListNameMin = 3
	// CustomerListHashesMax is the document's maxItems on user_data.
	CustomerListHashesMax = 2500

	customerListCheckTimeout = 10 * time.Second
	customerListEmailColumn  = "EMAIL_SHA256"
)

// ErrCustomerListInvalid marks input the rules refuse. Its text names a field and a rule, never a value.
var ErrCustomerListInvalid = errors.New("invalid reddit customer list")

func customerListInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCustomerListInvalid}, args...)...)
}

// NormalizeCustomerListName checks a new list's name and returns it trimmed.
func NormalizeCustomerListName(name string) (string, error) {
	out := strings.TrimSpace(name)
	if n := utf8.RuneCountInString(out); !utf8.ValidString(out) || n < CustomerListNameMin || n > MaxRetargetingAudienceNameLen {
		return "", customerListInvalid("name must be %d to %d characters after trimming", CustomerListNameMin, MaxRetargetingAudienceNameLen)
	}
	if strings.IndexFunc(out, unicode.IsControl) >= 0 {
		return "", customerListInvalid("name must not contain control characters")
	}
	if strings.Contains(out, "@") {
		return "", customerListInvalid("name must not contain an @, since it must not hold an email address")
	}
	return out, nil
}

// CustomerListChange adds people to a customer list or removes them, each named by the SHA-256 hash of their email.
type CustomerListChange struct {
	AudienceID   string
	Action       string
	HashedEmails []string
}

// CheckCustomerListChange checks a change against every rule. Nothing is trimmed: a hash or an id is sent as given.
func CheckCustomerListChange(in CustomerListChange) error {
	if !ValidCustomAudienceID(in.AudienceID) {
		return customerListInvalid("audience_id must be a Reddit custom audience id")
	}
	if in.Action != CustomerListAdd && in.Action != CustomerListRemove {
		return customerListInvalid("action must be %s or %s", CustomerListAdd, CustomerListRemove)
	}
	if n := len(in.HashedEmails); n < 1 || n > CustomerListHashesMax {
		return customerListInvalid("hashed_emails must hold 1 to %d hashes", CustomerListHashesMax)
	}
	seen := make(map[string]struct{}, len(in.HashedEmails))
	for i, h := range in.HashedEmails {
		if err := conversiondata.CheckHash(h); err != nil {
			return customerListInvalid("hashed_emails[%d] %s", i, err.Error())
		}
		if _, dup := seen[h]; dup {
			return customerListInvalid("hashed_emails[%d] repeats an earlier hash", i)
		}
		seen[h] = struct{}{}
	}
	return nil
}

// CreateCustomerList makes one empty CUSTOMER_LIST audience on the client's ad account. The POST makes a new audience
// each time it is sent, so it is sent once; its failures are CreateRetargetingAudience's, with a refused token refresh a
// *CustomerListNotChangedError.
func (c *Client) CreateCustomerList(ctx context.Context, name string) (*CreatedAudience, error) {
	name, err := NormalizeCustomerListName(name)
	if err != nil {
		return nil, err
	}
	accountID := c.account.AccountID
	if ValidateAccountID(accountID) != nil {
		return nil, fmt.Errorf("create reddit customer list: the connection's ad account id is not usable: %w", domain.ErrConnectionNotUsable)
	}
	body := retargetingAudienceCreateWire{Name: name, Type: CustomerListType}
	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/custom_audiences", map[string]any{"data": body})
	if err != nil {
		if refused := tokenRefusal(err); refused != "" {
			return nil, &CustomerListNotChangedError{Definite: true, msg: "no list was created: " + refused}
		}
		return nil, fmt.Errorf("create reddit customer list: %w", err)
	}
	return parseCreatedAudience(resp, RetargetingAudience{Name: name, Type: CustomerListType})
}

// CustomerListNotChangedError reports a change that stopped before anything was sent. Definite is a failure a retry
// repeats; its text then names the remedy. It has no Unwrap, so a failed READ is never taken for a change Reddit may have made.
type CustomerListNotChangedError struct {
	Definite bool
	msg      string
}

func (e *CustomerListNotChangedError) Error() string { return e.msg }

// checkCustomerList proves that the audience is a customer list of the connection's ad account, so a change never
// reaches another account's audience that the token can also edit.
func (c *Client) checkCustomerList(ctx context.Context, audienceID string) error {
	readCtx, cancel := context.WithTimeout(ctx, customerListCheckTimeout)
	defer cancel()
	resp, err := c.request(readCtx, http.MethodGet, "/custom_audiences/"+audienceID, nil)
	if err != nil {
		if refused := tokenRefusal(err); refused != "" {
			return &CustomerListNotChangedError{Definite: true, msg: "nothing was changed: " + refused}
		}
		notChanged := &CustomerListNotChangedError{msg: "the audience could not be read, so nothing was changed"}
		if status, ok := domain.UpstreamStatus(err); ok {
			if status == http.StatusNotFound {
				return domain.PreflightRefusalf("audience_id is not an audience Reddit knows, so nothing was changed")
			}
			notChanged.msg += " (HTTP " + strconv.Itoa(status) + ")"
			if status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
				notChanged.Definite = true
				notChanged.msg += "; check the connection's access to the ad account"
			}
		}
		return notChanged
	}
	var got struct {
		ID          string `json:"id"`
		AdAccountID string `json:"ad_account_id"`
		Type        string `json:"type"`
	}
	if resp == nil || identityjson.Check(resp.raw) != nil || json.Unmarshal(resp.Data, &got) != nil || got.ID != audienceID {
		return &CustomerListNotChangedError{msg: "Reddit's answer about the audience could not be read, so nothing was changed"}
	}
	if got.AdAccountID != c.account.AccountID {
		return domain.PreflightRefusalf("audience_id is not an audience of the connected ad account, so nothing was changed")
	}
	if got.Type != CustomerListType {
		return domain.PreflightRefusalf("audience_id is not a customer list, so nothing was changed")
	}
	return nil
}

// ChangeCustomerList adds people to a customer list of the client's ad account, or removes them. Reddit answers 204
// and names no count. An unclear outcome satisfies IsOutcomeUnconfirmed; the same change can then be sent again, since
// a person is on the list or not. A refusal or failure before the PATCH is a PreflightRefusal or a
// *CustomerListNotChangedError.
func (c *Client) ChangeCustomerList(ctx context.Context, in CustomerListChange) error {
	if err := CheckCustomerListChange(in); err != nil {
		return err
	}
	if ValidateAccountID(c.account.AccountID) != nil {
		return fmt.Errorf("change reddit customer list: the connection's ad account id is not usable: %w", domain.ErrConnectionNotUsable)
	}
	if err := c.checkCustomerList(ctx, in.AudienceID); err != nil {
		return err
	}
	rows := make([][]string, 0, len(in.HashedEmails))
	for _, h := range in.HashedEmails {
		rows = append(rows, []string{h})
	}
	body := map[string]any{"data": map[string]any{"action_type": in.Action, "column_order": []string{customerListEmailColumn}, "user_data": rows}}
	if _, err := c.requestNoThrottleRetry(ctx, http.MethodPatch, "/custom_audiences/"+in.AudienceID+"/users", body); err != nil {
		if refused := tokenRefusal(err); refused != "" {
			return &CustomerListNotChangedError{Definite: true, msg: "nothing was changed: " + refused}
		}
		if _, answered := domain.UpstreamStatus(err); !answered && !IsOutcomeUnconfirmed(err) {
			return &CustomerListNotChangedError{msg: "the change could not be sent to Reddit"}
		}
		return fmt.Errorf("change reddit customer list: %w", err)
	}
	return nil
}
