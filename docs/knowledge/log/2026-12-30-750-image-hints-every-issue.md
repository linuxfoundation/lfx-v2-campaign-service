# 2026-12-30 — Every listed newsletter issue carries its image hints

**Update** — `get-audience-brand-newsletters` returned `header_image` and `body_images` on the
newest issue only. The operator may clone an older issue, and the surface then had nothing to
show or replace, so it hid the header and image controls (#750).

- **One draft read per listed issue** (`BrandNewsletters`, `readIssueHints` in
  `internal/dispatch/audience_newsletters.go`), in the bounded group that already resolves the
  rows' list names. The hints come from the same reader as before, so `position` and the header
  boundary still follow `headerEndIndex`, as staging does. A draft that cannot be read costs its
  own row the hints and nothing else.
- **`source_url` stays on the newest issue**: it says where the brand publishes now.
- `hubspot.Client.NewestIssueHints` / `NewestIssue` are renamed `NewsletterIssueHints` /
  `NewsletterIssue`; they no longer read only the newest.

No new route and no change to the response's shape. The cost is one more read per listed issue
past the first: two at the default `limit` of 3, nine at its cap of 10. Resolving an email
configuration asks for one issue, so it reads what it did.

Tests: `audience_newsletters_walk_test.go`. Concept:
[internal/dispatch](../code/internal-dispatch.md).
