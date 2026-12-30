# 2026-12-30 — A third email-copy variant, `alternate-angle`, for a newsletter's subject-line A/B test

**Fix** — A newsletter's variant B was a second plain draft from the same notes, and it landed on
the same subject A did (the brand's name and the issue's date), so the A/B test compared A against
A. Reproduced live on tlf with the PyTorch Foundation January 2027 issue: "Generate variant B"
returned subject A verbatim.

- `composeEmailCopyPrompt` recognises `alternate-angle` beside `urgency-fomo` and `community-story`.
  Its block asks for the SECOND of two drafts from the same facts: a subject that names one specific
  supplied item (never only the sender's name and the issue's date) and a preheader that supports it,
  with the stage's structure, rules and length limits unchanged. It is the only variant an issue of
  news can use; the other two frame an event.
- The `generate-email-copy` design description now lists all three values (it named one, while two
  were recognised). Generated code and the embedded OpenAPI documents regenerated.
- `TestComposeEmailCopyPrompt_AlternateAngleAppendsItsBlockOnANewsletter` pins the block on the
  newsletter stage and that the user prompt is untouched; the composed-floor sweep enumerates the new
  variant.
- LFX One (self-serve) sends `variant=alternate-angle` for a newsletter's variant B only.

Concepts updated: `code/internal-service-email-copy.md`.
