# 2026-12-30 — Newsletters with no usable copy keep the previous issue and say why (#754)

**Fix** — Two shapes only a hand-edited request can produce were staged wrongly.

- **A/B test on a newsletter with no copy.** Variant B went through the event-email writer, which
  replaced the brand's footer with the standard one and wrote `[Image N]` lines as text. No variant
  is created now, and the job says so.
- **Slot lines alone, with no image for any slot.** The write deleted the previous issue's content,
  put an invisible module in its place and reported success. The dispatcher now
  checks first (`NewsletterBodyPlaces`), creates no variant, and says why; both newsletter writers
  also return `ErrNoNewsletterContent` before the PATCH. Image-only issues still stage, including an image
  supplied for a slot no line names.

Concepts updated: `code/internal-dispatch.md`, `code/internal-platform-hubspot.md`.
