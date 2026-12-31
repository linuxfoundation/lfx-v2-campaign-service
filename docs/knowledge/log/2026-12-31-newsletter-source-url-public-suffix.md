# 2026-12-31 — A newsletter's source site is counted by its registrable domain

**Fix** — `registrableDomain` took the last two labels of a host, so every site under a
multi-label public suffix was one site: alpha.co.uk and beta.co.uk counted together as "co.uk",
and together they outvoted the issue's own .org site in `newsletterSourceURL`. Found by the
pre-PR review of the email-flow branch.

- `registrableDomain` now uses `golang.org/x/net/publicsuffix.EffectiveTLDPlusOne` (x/net was
  already a dependency; `go.mod` is unchanged), with the host itself as the answer for a host the
  list cannot place (a bare label) and for an IP address, which the list would cut to its last two
  octets.
- `TestNewsletterSourceURL` adds the multi-label-suffix shape (two co.uk sites lose to the issue's
  own .org site); `TestRegistrableDomain` pins the mapping.

Concepts updated: `code/internal-dispatch.md`.
