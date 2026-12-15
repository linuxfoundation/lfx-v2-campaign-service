// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const currencyTestAccount = "509430019"

// #788 review: the service logs a failed currency read's error verbatim, and the monitor's logs
// leave account ids out, so no error AccountCurrency returns may name the account, whatever way
// the read fails.
func TestAccountCurrency_ErrorsNeverNameTheAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "5xx", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}},
		{name: "403 echoing the path", handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"no access to `+r.URL.Path+`"}`)
		}},
		{name: "malformed JSON", handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":`)
		}},
		{name: "repeated key", handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":509430019,"currency":"USD","currency":"EUR"}`)
		}},
		{name: "another account", handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":111,"currency":"USD"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
			_, err := c.AccountCurrency(context.Background(), currencyTestAccount)
			if err == nil {
				t.Fatal("want an error")
			}
			if strings.Contains(err.Error(), currencyTestAccount) {
				t.Errorf("error %q names the account", err)
			}
		})
	}

	t.Run("transport failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		srv.Close() // connection refused
		c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
		_, err := c.AccountCurrency(context.Background(), currencyTestAccount)
		if err == nil || strings.Contains(err.Error(), currencyTestAccount) {
			t.Errorf("err = %v, want an error that does not name the account", err)
		}
	})
	t.Run("malformed id", func(t *testing.T) {
		c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL("http://127.0.0.1:1"))
		_, err := c.AccountCurrency(context.Background(), "50943x019")
		if !errors.Is(err, ErrInvalidAccountID) || strings.Contains(err.Error(), "50943x019") {
			t.Errorf("err = %v, want ErrInvalidAccountID without the id", err)
		}
	})
}

// The happy path reads the documented currency field of the requested account.
func TestAccountCurrency_ReadsTheAccountsCurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/adAccounts/"+currencyTestAccount {
			t.Errorf("path = %s, want /adAccounts/%s", r.URL.Path, currencyTestAccount)
		}
		_, _ = io.WriteString(w, `{"id":509430019,"name":"LF Events","currency":"JPY"}`)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	got, err := c.AccountCurrency(context.Background(), currencyTestAccount)
	if err != nil || got != "JPY" {
		t.Errorf("AccountCurrency = %q, %v; want JPY", got, err)
	}
}
