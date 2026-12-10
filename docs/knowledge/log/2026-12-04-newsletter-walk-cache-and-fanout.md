# 2026-12-04 — Brand newsletters reuse the brand walk and read side by side

**Update** — `get-audience-brand-newsletters` took 25-40 s on the LF portal after the brand
picker had already taken as long: `BrandNewsletters` walked the portal's marketing emails
again (the same 20 pages `NewsletterBrands` had just read and cached only the brand names
of), then read send lists one at a time for fifteen candidates to return three, then resolved
each row's list names one at a time, then read the newest issue's draft for its source site.

- **One walk, cached with its rows** (`audience_newsletters.go`). `newsletterWalk` is the
  walk both methods share; `cachedNewsletterWalk` keeps the matched rows and the bounded
  flag beside the derived brand listing (`newsletterBrandsOf`), same TTL, same credential
  binding, same "bounded and nothing sent is `ErrSearchIncomplete`, not cached" rule.
  `BrandNewsletters` selects its brand's issues from those rows.
- **A narrower shortlist** (`newsletterShortlist`). The limit, two of headroom, and every
  candidate the walk could not date, capped at `maxSendDateReads`: a dated list row's
  publishDate is the send date, so the authoritative read moves only undated rows. LastSent's
  twelve of headroom is untouched for the event path.
- **Bounded fan-out** (`audience_fanout.go`). `readSendDates` reads the shortlist's send lists
  through an `errgroup` of `hubspotFanout` = 4, results by index so the order holds; the
  rows' list names (`newsletterRow`) and the newest issue's draft resolve in a second group.
  A failed read still marks its row, a future authoritative date still drops it.
- **One draft read** (`hubspot.Client.NewestIssueHints`). The newest issue's draft is decoded
  once for its rich-text blocks (the `SourceURL`) and its leading header image, now reported
  as the row's optional `header_image {src, alt, link}` (`AudienceHeaderImage` in
  `design/audience_builder.go`, `audience.HeaderImage` on `LastSentEmail`) so the UI can offer
  "keep last issue's header" with a thumbnail and the staging path can replace it later.
- **A deadline** (`brandNewslettersDeadline`, 90 s) under the BFF's 120 s cutoff.

No new route: the HTTPRoute selector is unchanged. Tests: `audience_newsletters_walk_test.go`.
Concept: [internal/dispatch](../code/internal-dispatch.md) § "Which sent emails are a brand's
newsletter issues".
