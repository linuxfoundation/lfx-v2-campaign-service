// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

const (
	// maxCapture bounds what is kept of any one body for -raw. The platform client still reads
	// the whole response under its own limits; only the copy is capped.
	maxCapture = 256 << 10
	// clientTimeout is a backstop: each platform client applies its own per-request deadline,
	// and the run as a whole is bounded by -timeout.
	clientTimeout = 2 * time.Minute
)

// postRule is one POST a read is allowed to make: a name for the policy's documentation and
// tests, and the path it matches (lower-cased, trailing slash trimmed).
type postRule struct {
	name  string
	match func(path string) bool
}

var (
	// redditReportPathRe is Reddit's report query (POST /ad_accounts/{id}/reports): the one
	// non-token POST of the Reddit campaign metrics, audience and keyword reads. It builds a
	// report from delivery data and changes nothing in the account.
	redditReportPathRe = regexp.MustCompile(`(?i)/ad_accounts/[^/]+/reports$`)
	// twitterStatsJobPathRe is X's asynchronous stats job create (POST
	// /{version}/stats/jobs/accounts/{id}). It is a write only in that it creates an analytics
	// JOB — a request to X to compute delivery statistics into a results file; it changes no
	// campaign, line item, budget or targeting, and X expires the job on its own. The X account
	// monitor and the X audience read are both made of these (internal/platform/twitter
	// monitor.go and audience.go), so verifying either needs it. The job STATUS read on the same
	// path is a GET.
	twitterStatsJobPathRe = regexp.MustCompile(`(?i)^(/[^/]+)*/[0-9]+/stats/jobs/accounts/[a-z0-9]+$`)
)

// The named POST rules. Each one is a read in a platform's own dialect; nothing here creates,
// updates or deletes a campaign, ad, budget, targeting or keyword.
var (
	ruleTokenExchange = postRule{"oauth token exchange", isTokenEndpoint}
	ruleRedditReport  = postRule{"reddit report query", redditReportPathRe.MatchString}
	// Microsoft Reporting's submit and poll build and fetch a report file.
	ruleMicrosoftReportSubmit = postRule{"microsoft reporting submit", suffixRule("/generatereport/submit")}
	ruleMicrosoftReportPoll   = postRule{"microsoft reporting poll", suffixRule("/generatereport/poll")}
	// Microsoft's v13 REST API reads by POST: Campaigns/QueryByAccountId is the account
	// monitor's live campaign list (microsoft.Client.ListAccountCampaigns), a query by account
	// id. The create endpoint is POST .../Campaigns, which this rule does not match.
	ruleMicrosoftCampaignQuery = postRule{"microsoft campaign query by account", suffixRule("/campaignmanagement/v13/campaigns/querybyaccountid")}
	// AdGroups/QueryByCampaignId is the account monitor's flight read (#1122,
	// microsoft.Client.ReadCampaignFlights): one campaign's ad groups, by campaign id. The ad group
	// create is POST .../AdGroups, which this rule does not match.
	ruleMicrosoftAdGroupQuery = postRule{"microsoft ad group query by campaign", suffixRule("/campaignmanagement/v13/adgroups/querybycampaignid")}
	// CustomerManagement Account/Query is the account monitor's currency read
	// (microsoft.Client.AccountCurrency): one account looked up by id.
	ruleMicrosoftAccountQuery = postRule{"microsoft account query", suffixRule("/customermanagement/v13/account/query")}
	ruleTwitterStatsJob       = postRule{"x stats job create", twitterStatsJobPathRe.MatchString}
)

func suffixRule(suffix string) func(string) bool {
	return func(p string) bool { return strings.HasSuffix(p, suffix) }
}

// postAllowlist is, per read AND provider, the POSTs that read is made of — and nothing more,
// so a run can never send a POST only another read, or another platform's client, needs. Every
// read also allows GET and HEAD. A (read, provider) pair absent here admits no POST at all.
var postAllowlist = map[readMode]map[model.Provider][]postRule{
	readMetrics: {
		model.ProviderRedditAds:    {ruleTokenExchange, ruleRedditReport},
		model.ProviderMicrosoftAds: {ruleTokenExchange, ruleMicrosoftReportSubmit, ruleMicrosoftReportPoll},
		// X signs every request with OAuth 1.0a and reads stats by GET: no POST at all.
		model.ProviderTwitterAds:  {},
		model.ProviderLinkedInAds: {ruleTokenExchange},
		model.ProviderMetaAds:     {ruleTokenExchange},
	},
	readAudience: {
		// Reddit's audience read is the report query, one per breakdown.
		model.ProviderRedditAds: {ruleTokenExchange, ruleRedditReport},
		// Microsoft's is a Reporting submit/poll (AgeGenderAudienceReportRequest).
		model.ProviderMicrosoftAds: {ruleTokenExchange, ruleMicrosoftReportSubmit, ruleMicrosoftReportPoll},
		// X's is stats jobs (AGE, GENDER, PLATFORMS).
		model.ProviderTwitterAds: {ruleTwitterStatsJob},
	},
	readKeywords: {
		model.ProviderRedditAds: {ruleTokenExchange, ruleRedditReport},
		// KeywordPerformanceReportRequest.
		model.ProviderMicrosoftAds: {ruleTokenExchange, ruleMicrosoftReportSubmit, ruleMicrosoftReportPoll},
	},
	readAccountMonitor: {
		// Microsoft's monitor lists campaigns, reads the currency and each campaign's ad group
		// flight, and builds a Reporting report.
		model.ProviderMicrosoftAds: {ruleTokenExchange, ruleMicrosoftReportSubmit, ruleMicrosoftReportPoll,
			ruleMicrosoftCampaignQuery, ruleMicrosoftAccountQuery, ruleMicrosoftAdGroupQuery},
		// X's lists campaigns by GET and builds stats jobs.
		model.ProviderTwitterAds: {ruleTwitterStatsJob},
	},
}

// isTokenEndpoint reports whether path is an OAuth token exchange: Reddit's /api/v1/access_token,
// Microsoft's /oauth2/v2.0/token, LinkedIn's /oauth/v2/accessToken.
func isTokenEndpoint(path string) bool {
	p := strings.ToLower(strings.TrimRight(path, "/"))
	return strings.HasSuffix(p, "/access_token") || strings.HasSuffix(p, "/token") || strings.HasSuffix(p, "/accesstoken")
}

// allowedRequest is the read-only policy every upstream request of a `read` run must pass
// before it is sent. GET and HEAD are reads. A POST is admitted only where that read is made of
// POSTs (postAllowlist). Every other method and path — any create, update, PATCH, PUT or
// DELETE — is refused without contacting the platform.
func allowedRequest(read readMode, provider model.Provider, method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		p := strings.ToLower(strings.TrimRight(path, "/"))
		for _, r := range postAllowlist[read][provider] {
			if r.match(p) {
				return true
			}
		}
	}
	return false
}

// exchange is one upstream request and what came back, as captured for -raw. Every field set
// after the exchange is listed is written under recorder.mu: a request can outlive the read that
// made it (an asynchronous token refresh past the caller's timeout), and print renders under the
// same lock (PR #362 review).
type exchange struct {
	method, url string
	token       bool // an OAuth token exchange: bodies withheld entirely
	reqBody     []byte
	// done is set once the request was refused, failed or answered; until then it is pending.
	done    bool
	status  int
	refused bool
	err     string
	resp    *cappedBuffer
}

// recorder is the HTTP layer every platform client in a run is built on: it enforces
// allowedRequest, harvests credential-bearing headers and token-exchange results into the secret
// set, and keeps a capped copy of every exchange for -raw.
type recorder struct {
	base    http.RoundTripper
	secrets *secretSet
	// read and provider select the POST allowlist that applies.
	read     readMode
	provider model.Provider

	mu        sync.Mutex
	exchanges []*exchange
}

func newRecorder(secrets *secretSet, read readMode, provider model.Provider) *recorder {
	return &recorder{base: http.DefaultTransport, secrets: secrets, read: read, provider: provider}
}

// client returns the *http.Client handed to the platform clients. They force their own
// no-redirect policy on whatever client they are given.
func (r *recorder) client() *http.Client {
	return &http.Client{Transport: r, Timeout: clientTimeout}
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	ex := &exchange{method: req.Method, url: displayURL(req.URL), token: isTokenEndpoint(req.URL.Path)}
	r.mu.Lock()
	r.exchanges = append(r.exchanges, ex)
	r.mu.Unlock()

	for name, vals := range req.Header {
		if secretKeyRe.MatchString(name) {
			for _, v := range vals {
				r.secrets.addHeaderValue(v)
			}
		}
	}
	// displayURL withholds a secret-named query value, but an upstream body can echo it on its
	// own (a download failure naming its `sig`), so it is recorded for the scrub too (PR #362
	// review).
	for name, vals := range req.URL.Query() {
		if secretKeyRe.MatchString(name) {
			for _, v := range vals {
				r.secrets.add(v)
			}
		}
	}
	if !allowedRequest(r.read, r.provider, req.Method, req.URL.Path) {
		r.update(func() { ex.refused, ex.done = true, true })
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: refused to send %s %s", errReadOnly, req.Method, ex.url)
	}
	if !ex.token && req.GetBody != nil {
		// A copy, so the request itself is not consumed. Token exchange bodies are never
		// copied: they are the client secret and refresh token.
		if rc, err := req.GetBody(); err == nil {
			body, _ := io.ReadAll(io.LimitReader(rc, maxCapture))
			_ = rc.Close()
			r.update(func() { ex.reqBody = body })
		}
	}

	resp, err := r.base.RoundTrip(req)
	if err != nil {
		r.update(func() { ex.err, ex.done = err.Error(), true })
		return nil, err
	}
	r.update(func() { ex.status, ex.done = resp.StatusCode, true })
	if ex.token {
		// Record the issued tokens so they are scrubbed wherever they reappear. The body is
		// read whole (a token response is small) and handed back unchanged.
		// cap+1, so an oversized body is refused rather than handed back cut short as if
		// it were the whole response (io.LimitReader reports EOF, not an error, at the cap).
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxCapture+1))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if len(body) > maxCapture {
			return nil, fmt.Errorf("token exchange response exceeds %d bytes", maxCapture)
		}
		var doc any
		if json.Unmarshal(body, &doc) == nil {
			r.secrets.addIssuedTokens(doc)
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}
	buf := &cappedBuffer{}
	r.update(func() { ex.resp = buf })
	resp.Body = &teeBody{ReadCloser: resp.Body, copy: buf}
	return resp, nil
}

// update applies one change to an exchange under the recorder's lock.
func (r *recorder) update(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// print writes every captured exchange, redacted. It runs after the read, success or failure:
// a failing read's raw response is usually the most useful thing to see.
func (r *recorder) print(out *scrubWriter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out.printf("raw upstream exchanges: %d\n", len(r.exchanges))
	for i, ex := range r.exchanges {
		out.printf("[%d] %s %s", i+1, ex.method, ex.url)
		switch {
		case !ex.done:
			out.printf(" -> pending (no answer when the read ended)\n")
			continue
		case ex.refused:
			out.printf(" -> REFUSED (not a read)\n")
			continue
		case ex.err != "":
			out.printf(" -> transport error: %s\n", ex.err)
			continue
		}
		out.printf(" -> %d\n", ex.status)
		if ex.token {
			out.printf("    (OAuth token exchange: request and response bodies withheld)\n")
			continue
		}
		if len(ex.reqBody) > 0 {
			out.printf("    request body:\n%s\n", indent(redactBody(ex.reqBody, out.secrets)))
		}
		if ex.resp != nil {
			out.printf("    response body:\n%s\n", indent(renderResponse(ex.resp, out.secrets)))
		}
	}
}

// renderResponse decodes a zip (Microsoft's report download) into its files before redaction.
func renderResponse(b *cappedBuffer, secrets *secretSet) string {
	body, truncated := b.snapshot()
	note := ""
	if truncated {
		note = fmt.Sprintf("\n(truncated: only the first %d bytes were kept)", maxCapture)
	}
	if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		// A gzip body (X's stats-job results file). Decoded, bounded, then redacted like any
		// other body; one that was cut off, is corrupt, or decompresses past the cap is
		// withheld, since compressed bytes cannot be redacted.
		return renderGzip(body, truncated, secrets)
	}
	if bytes.HasPrefix(body, []byte("PK\x03\x04")) && !truncated {
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err == nil {
			var sb strings.Builder
			for _, f := range zr.File {
				fmt.Fprintf(&sb, "zip entry %s:\n", f.Name)
				rc, oerr := f.Open()
				if oerr != nil {
					fmt.Fprintf(&sb, "(unreadable: %v)\n", oerr)
					continue
				}
				data, _ := io.ReadAll(io.LimitReader(rc, maxCapture))
				_ = rc.Close()
				sb.WriteString(redactBody(data, secrets))
				sb.WriteString("\n")
			}
			return sb.String()
		}
	}
	return redactBody(body, secrets) + note
}

// withheldGzip stands in for a gzip body that could not be decoded whole within the cap.
const withheldGzip = "(withheld: a gzip body that was truncated, corrupt, or over the capture cap once decompressed — compressed bytes cannot be redacted)"

func renderGzip(body []byte, truncated bool, secrets *secretSet) string {
	if truncated {
		return withheldGzip
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return withheldGzip
	}
	defer func() { _ = zr.Close() }()
	data, err := io.ReadAll(io.LimitReader(zr, maxCapture+1))
	if err != nil || len(data) > maxCapture {
		return withheldGzip
	}
	return "gzip body:\n" + redactBody(data, secrets)
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "      " + l
	}
	return strings.Join(lines, "\n")
}

// cappedBuffer keeps at most maxCapture bytes and remembers whether it dropped any.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

func (c *cappedBuffer) write(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := maxCapture - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return
	}
	if len(p) > room {
		p = p[:room]
		c.truncated = true
	}
	c.buf.Write(p)
}

// snapshot copies what was kept so far, under the buffer's lock: the platform client may still
// be reading the body while it is rendered.
func (c *cappedBuffer) snapshot() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes()), c.truncated
}

// teeBody copies what the platform client reads into the capture buffer.
type teeBody struct {
	io.ReadCloser
	copy *cappedBuffer
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.copy.write(p[:n])
	}
	return n, err
}

// count is how many upstream requests the run attempted, refused ones included.
func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.exchanges)
}
