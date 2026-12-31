// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/sync/errgroup"
)

// newsletterKeyword is the word a brand's newsletter carries in its HubSpot email name. The
// naming convention is "<YY>Q<N> - <Brand> - Newsletter - <Month>", and the legacy
// emailcreationskill found the clone source the same way (lookup_brand_history with the type
// hint "newsletter").
const newsletterKeyword = "newsletter"

// IsBrandNewsletter reports whether an email NAME is one of the brand's newsletters: the brand
// NewsletterBrandFromName reads from the name equals the given brand, ignoring case. Matched on
// the name only, not the subject: subjects of event emails routinely say "in our newsletter",
// while the internal name is the operator's own label for what the email is.
//
// Equality with the SAME parser that lists the brands, not containment: the brand comes from
// that listing, and containment let "LF" match the LF Education and LF Japan newsletters, so the
// wrong issue became the template. An empty brand matches nothing.
func IsBrandNewsletter(name, brand string) bool {
	brand = strings.TrimSpace(brand)
	if brand == "" {
		return false
	}
	parsed, ok := NewsletterBrandFromName(name)
	return ok && strings.EqualFold(parsed, brand)
}

// markedTestSend matches a name whose own label says the send was a test: "(test)",
// "(Marketing Ops Test)", "[TEST]". Only inside brackets, so "June Newsletter - A/B test", a real
// issue sent as an A/B test, is not one.
var markedTestSend = regexp.MustCompile(`(?i)[(\[][^)\]]*\btest\b[^)\]]*[)\]]`)

// isSentIssue reports whether an email is an ISSUE a brand sent to its subscribers: sent, by
// LastSent's gates, and neither of the two things the live LF portal also names "newsletter".
//
//   - An automated email. "22 - LF Standards - Newsletter Form" and "... - Newsletter Form - Thank
//     You" are the follow-ups a sign-up form sends, in state AUTOMATED. They listed "LF Standards"
//     and "Zephyr" as newsletter brands, and such an email has no send list to reuse.
//   - A send its own name marks as a test. "... Summer Newsletter (Marketing Ops Test)" was
//     PUBLISHED, to a test list; as the brand's latest issue it would have made a test list the
//     next issue's audience.
func isSentIssue(email hubspot.Email, now time.Time) bool {
	if !isPublished(email.State) || sentInTheFuture(string(email.PublishDate), now) {
		return false
	}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(email.State)), "AUTOMATED") {
		return false
	}
	return !markedTestSend.MatchString(email.Name)
}

// IsSentBrandIssue reports whether an email is an issue the brand SENT: exactly the rows the
// newsletter picker offers for that brand (isSentIssue's send gates plus IsBrandNewsletter's
// name rule). It is the gate for an email id a brief NAMES as a reference, which is
// caller-supplied and so has to be checked against what the picker could have listed.
func IsSentBrandIssue(email hubspot.Email, brand string, now time.Time) bool {
	return isSentIssue(email, now) && IsBrandNewsletter(email.Name, brand)
}

// BrandNewsletters reports the brand's most recently SENT newsletters, newest first, with the
// lists each one targeted. The newest is the template a new issue clones; the rest are content
// references, and their lists are the precedent for the new issue's audience.
//
// It is LastSent's walk with a simpler rule: there is no event, so no tiers -- a row either is
// this brand's newsletter or it is not. The send gates are LastSent's, for LastSent's reasons:
// only a state that means the email went out counts, a booked send is not precedent, and the
// authoritative per-email date read runs again before a row is returned.
func (x *AudienceExplorer) BrandNewsletters(ctx context.Context, projectID, brand string, limit int) (sent []audience.LastSentEmail, err error) {
	brand = strings.TrimSpace(brand)
	if brand == "" {
		return []audience.LastSentEmail{}, nil
	}
	// A whole-portal read has to fail BEFORE the caller's own deadline: the BFF cuts this request
	// at 120 s, and an answer after that is work nobody receives.
	ctx, cancel := context.WithTimeout(ctx, brandNewslettersDeadline)
	defer cancel()
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	if limit <= 0 {
		limit = 3
	}
	now := x.now()

	// The brand picker has just walked the portal for every newsletter name and cached what it
	// matched; this brand's issues are a subset of those rows, so a walk read moments ago is not
	// repeated. Only moments: this listing picks the issue the next one is cloned from, so a walk
	// older than newsletterIssuesMaxAge is read again (newsletterIssuesMaxAge says why).
	walk, werr := x.newsletterWalk(ctx, client, projectID, now, newsletterIssuesMaxAge)
	if werr != nil {
		return nil, werr
	}
	searchBounded := walk.bounded

	// The send gates run here, not in the walk's predicate, for the reason LastSent gives:
	// gating inside the predicate turns "matched, but only drafts" into the walk's
	// false-absence error on a portal past the scan bound.
	seen := map[string]struct{}{}
	candidates := make([]ranked, 0, 8)
	for _, email := range walk.rows {
		if !IsBrandNewsletter(email.Name, brand) {
			continue
		}
		if _, dup := seen[email.ID]; dup {
			continue
		}
		seen[email.ID] = struct{}{}
		if !isSentIssue(email, now) {
			continue
		}
		sentAt := hubspot.ParseEmailTime(string(email.PublishDate))
		candidates = append(candidates, ranked{email: email, sentAt: sentAt})
	}
	if searchBounded && len(candidates) == 0 {
		return nil, fmt.Errorf("brand newsletters: the email search stopped at its scan bound and every row it matched was a draft or a scheduled send: %w", hubspot.ErrSearchIncomplete)
	}

	sort.SliceStable(candidates, func(i, j int) bool { return beforeInSendOrder(candidates[i], candidates[j]) })
	candidates = newsletterShortlist(candidates, limit)

	shortlisted := readSendDates(ctx, client, candidates, now, func(id string, lerr error) {
		slog.WarnContext(ctx, "could not read a brand newsletter's lists",
			"project_id", projectID, "email_id", id, "error", lerr)
	})
	if searchBounded && len(shortlisted) == 0 {
		return nil, fmt.Errorf("brand newsletters: the email search stopped at its scan bound and every row it matched proved not to be a send: %w", hubspot.ErrSearchIncomplete)
	}

	sort.SliceStable(shortlisted, func(i, j int) bool {
		return beforeInSendOrder(shortlisted[i].row, shortlisted[j].row)
	})
	if len(shortlisted) > limit {
		shortlisted = shortlisted[:limit]
	}

	// The rows' list names and the newest issue's draft are independent reads; they run side by
	// side, each slot written by exactly one goroutine.
	out := make([]audience.LastSentEmail, len(shortlisted))
	var hints newestIssueHints
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(hubspotFanout)
	for i, r := range shortlisted {
		g.Go(func() error {
			out[i] = x.newsletterRow(gctx, client, r)
			return nil
		})
	}
	if len(shortlisted) > 0 {
		newest := shortlisted[0].row.email.ID
		g.Go(func() error {
			hints = x.readNewestIssueHints(gctx, client, projectID, newest)
			return nil
		})
	}
	_ = g.Wait()
	if len(out) > 0 {
		out[0].SourceURL = hints.sourceURL
		out[0].HeaderImage = hints.header
		out[0].BodyImages = hints.bodyImages
	}
	return out, nil
}

// brandNewslettersDeadline bounds one brand-newsletters read. Under the BFF's 120 s cutoff with
// room for the error to travel; above the walk's worst case (20 pages at ~0.8 s) plus the
// per-row reads behind it.
const brandNewslettersDeadline = 90 * time.Second

// newsletterShortlistHeadroom is how many candidates past `limit` have their authoritative send
// date read when the walk already dated them. Two, not shortlistHeadroom's twelve: an issue's
// list-row publishDate is the date it went out, and the authoritative read moves a row only
// when that date was missing -- and every undated candidate is read anyway (newsletterShortlist).
const newsletterShortlistHeadroom = 2

// newsletterShortlist is the candidates BrandNewsletters reads the send date of: the newest
// `limit` dated candidates plus a little headroom, and every candidate the walk could not date,
// capped together at maxSendDateReads (also the cap on a portal that dates nothing).
//
// `candidates` is in projected send order, which puts every undated candidate after every
// dated one. The two groups are taken separately: cutting one prefix of the joined list keeps
// the dated head and drops the undated tail whenever the dated rows outnumber the cut, and an
// undated row is exactly the one whose authoritative date can make it the newest send.
func newsletterShortlist(candidates []ranked, limit int) []ranked {
	split := len(candidates)
	for i, c := range candidates {
		if c.sentAt.IsZero() {
			split = i
			break
		}
	}
	dated, undated := candidates[:split], candidates[split:]
	if head := limit + newsletterShortlistHeadroom; len(dated) > head {
		dated = dated[:head]
	}
	if len(dated) > maxSendDateReads {
		dated = dated[:maxSendDateReads]
	}
	if room := maxSendDateReads - len(dated); len(undated) > room {
		undated = undated[:room]
	}
	out := make([]ranked, 0, len(dated)+len(undated))
	return append(append(out, dated...), undated...)
}

// newsletterRow is one returned issue with its list names resolved. listBriefs is sequential
// within the row; rows resolve side by side (BrandNewsletters).
func (x *AudienceExplorer) newsletterRow(ctx context.Context, client *hubspot.Client, r sendDateRead) audience.LastSentEmail {
	row := audience.LastSentEmail{
		EmailID:          r.row.email.ID,
		EmailName:        r.row.email.Name,
		Subject:          r.row.email.Subject,
		HubSpotURL:       sendDetailsURL(client, r.row.email),
		IncludedLists:    []audience.ListBrief{},
		SuppressionLists: []audience.ListBrief{},
	}
	if r.unread {
		row.ListsUnavailable = true
	} else {
		row.IncludedLists = x.listBriefs(ctx, client, r.lists.Include, r.lists.LegacyInclude)
		row.SuppressionLists = x.listBriefs(ctx, client, r.lists.Exclude, r.lists.LegacyExclude)
	}
	if !r.row.sentAt.IsZero() {
		row.SentAt = r.row.sentAt.Format(time.RFC3339)
	}
	return row
}

// newestIssueHints is what one read of the newest issue's draft tells the next issue: where the
// brand publishes (its links) and the header it opens with.
type newestIssueHints struct {
	sourceURL  string
	header     *audience.HeaderImage
	bodyImages []audience.ContentImage
}

// readNewestIssueHints reads the newest issue's draft once. Best-effort: a failure only loses the
// hints, never the listing.
func (x *AudienceExplorer) readNewestIssueHints(ctx context.Context, client *hubspot.Client, projectID, emailID string) newestIssueHints {
	issue, err := client.NewestIssueHints(ctx, emailID)
	if err != nil {
		slog.DebugContext(ctx, "could not read the newest newsletter's draft for its source site, header and images",
			"project_id", projectID, "email_id", emailID, "error", err)
		return newestIssueHints{}
	}
	hints := newestIssueHints{sourceURL: newsletterSourceURL(issue.Blocks)}
	if issue.HasHeader {
		hints.header = &audience.HeaderImage{Src: issue.Header.Src, Alt: issue.Header.Alt, Link: issue.Header.Link}
	}
	for _, img := range issue.BodyImages {
		hints.bodyImages = append(hints.bodyImages, audience.ContentImage{
			HeaderImage: audience.HeaderImage{Src: img.Image.Src, Alt: img.Image.Alt, Link: img.Image.Link},
			Position:    img.Position,
		})
	}
	return hints
}

// newsletterBrandsTTL is how long a project's newsletter walk is served from memory. Long enough
// that opening the brand dropdown, and then picking a brand, is instant after the first read;
// short enough that a brand's first newsletter shows up the same morning.
const newsletterBrandsTTL = 15 * time.Minute

// newsletterIssuesMaxAge is how old a cached walk BrandNewsletters still uses. Its listing is not
// a picker: its newest row is the issue the next one is cloned from, with that issue's audience,
// header and image slots. Served from a 15-minute walk, an issue sent after the walk was read
// would still be offered its predecessor, N-1, as "the previous issue". Two minutes keeps the one
// reuse the shared walk exists for (open the brand dropdown, then pick a brand) and bounds that
// window to a send made in the same two minutes as the staging.
const newsletterIssuesMaxAge = 2 * time.Minute

// cachedNewsletterWalk is one project's walk of its portal for newsletter names: the rows the
// walk matched, whether it stopped at the scan bound, and the brand listing derived from them.
// The rows are kept because BrandNewsletters selects from the same walk, and repeating it was
// the larger half of the surface's wait.
type cachedNewsletterWalk struct {
	at time.Time
	// credential is the fingerprint of the connection the walk was read with. A hit counts only
	// for the same one: a project that connects its own portal, replaces it, or falls back to
	// the shared one must not keep getting the previous portal's newsletters.
	credential string
	// rows are every email whose name parses as a newsletter (NewsletterBrandFromName), in walk
	// order; the send gates have NOT been applied, for the reason BrandNewsletters gives.
	rows    []hubspot.Email
	bounded bool
	brands  []audience.NewsletterBrand
}

// quarterCode matches the "26Q2" code the LF naming convention puts first, also when it is
// glued to the next word ("26Q3HPSF").
var quarterCode = regexp.MustCompile(`^\d{2}Q\d`)

// parenthesised drops a bracketed period such as "(Oct 2026)".
var parenthesised = regexp.MustCompile(`\([^)]*\)`)

// periodWords are the words a newsletter name uses for WHEN, never for WHO: months, quarters,
// seasons and cadence. A brand is what is left once they are removed.
var periodWords = map[string]bool{
	"jan": true, "january": true, "feb": true, "february": true, "mar": true, "march": true,
	"apr": true, "april": true, "may": true, "jun": true, "june": true, "jul": true, "july": true,
	"aug": true, "august": true, "sep": true, "sept": true, "september": true, "oct": true,
	"october": true, "nov": true, "november": true, "dec": true, "december": true,
	"q1": true, "q2": true, "q3": true, "q4": true, "spring": true, "summer": true, "fall": true,
	"autumn": true, "winter": true, "edition": true, "quarterly": true, "monthly": true,
}

// isPeriodWord reports whether a word names a time rather than a brand.
func isPeriodWord(word string) bool {
	w := strings.ToLower(strings.Trim(word, ".,:;()[]'\""))
	if w == "" || periodWords[w] {
		return true
	}
	if quarterCode.MatchString(strings.ToUpper(w)) && len(w) == 4 {
		return true
	}
	if len(w) == 4 && strings.Trim(w, "0123456789") == "" {
		return true // a year
	}
	return false
}

// cleanBrand strips what a newsletter name wraps around a brand: emoji and symbols, a bracketed
// period, a leading quarter code (also glued), period words, and anything after a colon.
func cleanBrand(raw string) string {
	s := parenthesised.ReplaceAllString(raw, " ")
	if i := strings.Index(s, ":"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimLeftFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	kept := make([]string, 0, 4)
	for _, word := range strings.Fields(s) {
		if loc := quarterCode.FindStringIndex(strings.ToUpper(word)); loc != nil && loc[0] == 0 && len(word) > 4 {
			word = word[4:] // "26Q3HPSF" -> "HPSF"
		}
		if isPeriodWord(word) {
			continue
		}
		kept = append(kept, word)
	}
	brand := strings.TrimSpace(strings.Trim(strings.Join(kept, " "), "-–:,_"))
	// Not a brand: a name that only MENTIONS a newsletter -- an event promo sent "(in the LF
	// Newsletter)" leaves an unbalanced bracket, and a subject-style name a "|" -- or a phrase
	// longer than any brand name in the portal (the longest real ones are three words).
	if strings.ContainsAny(brand, "|()[]") || len(strings.Fields(brand)) > maxBrandWords {
		return ""
	}
	return brand
}

// maxBrandWords is the longest brand cleanBrand accepts, in words.
const maxBrandWords = 4

// NewsletterBrandFromName extracts the brand from a newsletter's HubSpot email name, and whether
// the name is a newsletter at all.
//
// The convention is "<YY>Q<N> - <Brand> - Newsletter - <Month>", so the segment BEFORE the
// newsletter segment is the brand whenever it is not just a period ("26Q2 - PyTorch Foundation -
// November Newsletter 2026", "26Q4 - CNCF - SlashData Reports Newsletter" both name their brand
// there). Otherwise the brand is the words before "Newsletter" in its own segment ("26Q4 - LF
// Newsletter", "(Oct 2026) Valkey Community Newsletter"), cleaned of periods and symbols by
// cleanBrand. A name with nothing left is no brand.
func NewsletterBrandFromName(name string) (string, bool) {
	segments := strings.Split(name, " - ")
	for i, raw := range segments {
		seg := strings.TrimSpace(raw)
		idx := strings.Index(strings.ToLower(seg), newsletterKeyword)
		if idx < 0 {
			continue
		}
		if i > 0 {
			if prev := cleanBrand(segments[i-1]); prev != "" {
				return prev, true
			}
		}
		if brand := cleanBrand(seg[:idx]); brand != "" {
			return brand, true
		}
		return "", false
	}
	return "", false
}

// NewsletterBrands lists the brands that have SENT a newsletter in the project's portal, most
// recently sent first, for the newsletter surface's brand dropdown. Served from a per-project
// cache for newsletterBrandsTTL; see brandsCache.
//
// Only sent emails count, by the same gates as LastSent, so a brand whose only "newsletter" is a
// draft is not offered: the surface clones the previous issue, and a draft is no issue.
func (x *AudienceExplorer) NewsletterBrands(ctx context.Context, projectID string) (out []audience.NewsletterBrand, err error) {
	// The connection is resolved BEFORE the cache is consulted: the cache is keyed by project,
	// and which portal a project reads can change under it.
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()
	walk, werr := x.newsletterWalk(ctx, client, projectID, x.now(), newsletterBrandsTTL)
	if werr != nil {
		return nil, werr
	}
	return walk.brands, nil
}

// newsletterWalk is the project's walk of its portal for newsletter names, from the cache when
// it holds one read with the same credential less than maxAge ago, else read now (and cached).
//
// A bounded walk that found no sent issue at all cannot be told from an unread portal, so that
// one is the recoverable failure BrandNewsletters reports too, and is not cached: the next
// request reads again rather than serving the failure for the TTL.
func (x *AudienceExplorer) newsletterWalk(ctx context.Context, client *hubspot.Client, projectID string, now time.Time, maxAge time.Duration) (cachedNewsletterWalk, error) {
	credential := client.CredentialFingerprint()
	x.brandsMu.Lock()
	hit, ok := x.brandsCache[projectID]
	x.brandsMu.Unlock()
	if ok && hit.credential == credential && now.Sub(hit.at) < maxAge {
		return hit, nil
	}

	emails, bounded, serr := client.SearchEmailsMatchingBounded(ctx, func(e hubspot.Email) bool {
		_, isNewsletter := NewsletterBrandFromName(e.Name)
		return isNewsletter
	})
	if serr != nil {
		return cachedNewsletterWalk{}, serr
	}
	// The walk reads the portal's most recently updated emails and stops at a scan bound. On a
	// large portal it always stops there, so this is a listing of the brands with a RECENT
	// newsletter, which is what the published contract says and what a picker for "the previous
	// issue" needs.
	if bounded {
		slog.InfoContext(ctx, "newsletter brands: the email walk stopped at its scan bound; brands whose issues are all older are not listed",
			"project_id", projectID, "matched", len(emails))
	}
	walk := cachedNewsletterWalk{at: now, credential: credential, rows: emails, bounded: bounded, brands: newsletterBrandsOf(emails, now)}
	if bounded && len(walk.brands) == 0 {
		return cachedNewsletterWalk{}, fmt.Errorf("newsletter brands: the email search stopped at its scan bound and none of the rows it matched was a sent issue, so an empty brand list cannot be distinguished from an unread one: %w", hubspot.ErrSearchIncomplete)
	}

	x.brandsMu.Lock()
	if x.brandsCache == nil {
		x.brandsCache = map[string]cachedNewsletterWalk{}
	}
	x.brandsCache[projectID] = walk
	x.brandsMu.Unlock()
	return walk, nil
}

// newsletterBrandsOf derives the brand listing from the walk's rows: the brands with a SENT
// issue, most recently sent first, each with its newest issue's name and date and its count.
func newsletterBrandsOf(emails []hubspot.Email, now time.Time) []audience.NewsletterBrand {
	type acc struct {
		brand  audience.NewsletterBrand
		sentAt time.Time
	}
	byKey := map[string]*acc{}
	for _, email := range emails {
		if !isSentIssue(email, now) {
			continue
		}
		brand, ok := NewsletterBrandFromName(email.Name)
		if !ok {
			continue
		}
		key := strings.ToLower(brand)
		sentAt := hubspot.ParseEmailTime(string(email.PublishDate))
		cur, seen := byKey[key]
		if !seen {
			cur = &acc{brand: audience.NewsletterBrand{Brand: brand}}
			byKey[key] = cur
		}
		cur.brand.Issues++
		if !seen || sentAt.After(cur.sentAt) {
			cur.sentAt = sentAt
			cur.brand.Brand = brand
			cur.brand.LatestEmailName = email.Name
			cur.brand.LatestSentAt = ""
			if !sentAt.IsZero() {
				cur.brand.LatestSentAt = sentAt.Format(time.RFC3339)
			}
		}
	}

	accs := make([]*acc, 0, len(byKey))
	for _, a := range byKey {
		accs = append(accs, a)
	}
	sort.SliceStable(accs, func(i, j int) bool {
		if !accs[i].sentAt.Equal(accs[j].sentAt) {
			return accs[i].sentAt.After(accs[j].sentAt)
		}
		return strings.ToLower(accs[i].brand.Brand) < strings.ToLower(accs[j].brand.Brand)
	})
	out := make([]audience.NewsletterBrand, 0, len(accs))
	for _, a := range accs {
		out = append(out, a.brand)
	}
	return out
}

// hrefPattern finds the href attributes in a rich-text block.
var hrefPattern = regexp.MustCompile(`(?i)href\s*=\s*["']([^"']+)["']`)

// notASourceHost lists hosts a newsletter links to that are not where the brand publishes:
// social networks, link shorteners, calendar links and HubSpot's own hosting.
var notASourceHost = []string{
	"facebook.com", "linkedin.com", "twitter.com", "x.com", "youtube.com", "youtu.be", "instagram.com",
	"github.com", "hubspot.com", "hubspotlinks.com", "hs-sites.com", "hubs.la", "hubs.ly", "bit.ly",
	"addcal.io", "mastodon.social", "bsky.app", "discord.gg", "slack.com",
}

// newsletterSourceURL is where a newsletter's brand publishes, read from the issue's links: the
// site the issue links to most (sub-sites counted together: training.linuxfoundation.org is
// linuxfoundation.org), as its blog index when the issue links to a blog post there
// ("https://www.linuxfoundation.org/blog"), else its most-linked host. "" when the issue carries
// no usable link.
//
// The most-linked site decides and a blog only qualifies it. An issue links to other sites too
// (a Linux Foundation blog post in a PyTorch Foundation issue), and when any blog post decided,
// that other site's news was put in front of this brand's notes.
func newsletterSourceURL(blocks []hubspot.EmailHTMLBlock) string {
	counts := map[string]int{}
	order := []string{}
	siteDomain := map[string]string{}
	domainCounts := map[string]int{}
	blogs := map[string]string{} // the first blog index linked, per site
	for _, block := range blocks {
		for _, m := range hrefPattern.FindAllStringSubmatch(block.HTML, -1) {
			u, err := url.Parse(strings.TrimSpace(m[1]))
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				continue
			}
			host := strings.ToLower(u.Hostname())
			skip := false
			for _, bad := range notASourceHost {
				if host == bad || strings.HasSuffix(host, "."+bad) {
					skip = true
					break
				}
			}
			if skip || strings.HasPrefix(host, "email.") {
				continue
			}
			site := "https://" + u.Host
			domain := registrableDomain(host)
			if _, seen := blogs[domain]; !seen {
				if idx := strings.Index(strings.ToLower(u.Path), "/blog"); idx >= 0 {
					blogs[domain] = site + u.Path[:idx+len("/blog")]
				}
			}
			if counts[site] == 0 {
				order = append(order, site)
				siteDomain[site] = domain
			}
			counts[site]++
			domainCounts[domain]++
		}
	}
	bestDomain := ""
	for _, site := range order {
		if d := siteDomain[site]; domainCounts[d] > domainCounts[bestDomain] {
			bestDomain = d
		}
	}
	if blog := blogs[bestDomain]; blog != "" {
		return blog
	}
	best := ""
	for _, site := range order {
		if siteDomain[site] == bestDomain && counts[site] > counts[best] {
			best = site
		}
	}
	return best
}

// registrableDomain is the host's effective TLD plus one label under the public suffix list, so
// "www.linuxfoundation.org" and "training.linuxfoundation.org" count as one site,
// "linuxfoundation.org", while "alpha.co.uk" and "beta.co.uk" stay two: the last two labels
// merged every site under a multi-label suffix into one, which outvoted the issue's own site. A
// host the list cannot place (a bare label) counts as itself, and so does an IP address, which the
// list would otherwise cut to its last two octets.
func registrableDomain(host string) string {
	if net.ParseIP(host) != nil {
		return host
	}
	if domain, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return domain
	}
	return host
}
