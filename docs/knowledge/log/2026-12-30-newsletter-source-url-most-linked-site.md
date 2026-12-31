# 2026-12-30 — A newsletter's source site is the one its links name most, not any blog post's

**Fix** — The PyTorch Foundation's December 2026 issue opens with a link to a Linux Foundation
blog post, and `newsletterSourceURL` returned the first blog index it met, so LFX One's "Offers
and news from the brand's site" was pre-filled with `https://www.linuxfoundation.org/blog` for a
PyTorch issue. Seen on the live walk of the email flow on tlf.

- `newsletterSourceURL` now counts links per site (registrable domain, so sub-sites count for the
  brand) and lets the most-linked site decide; a blog index qualifies the answer only when it is
  on that site, else its most-linked host is returned. `registrableDomain` is the last two labels
  of a host, close enough for the hosts newsletters link to.
- `TestNewsletterSourceURL` adds the PyTorch shape twice: with the brand's own blog post linked
  (its blog index wins) and without (its most-linked host wins).

Concepts updated: `code/internal-dispatch.md`.
