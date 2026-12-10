# 2026-12-10 — Newsletter staging: bot review round 4 (#742)

**Fix** — three findings, each closed as a class.

- **A body of slot lines alone was refused**, so the previous issue's content stayed. A newsletter
  body now has content when it has visible text OR a slot line (`hubspot.HasNewsletterContent`),
  one rule for both writers and the dispatcher. A slot-only body stages (its marker rides a
  marker-only module); a body with neither is refused before anything is written
  (`ErrNoNewsletterContent`), and the dispatcher leaves such an issue as the previous one with
  `newsletterNoCopyWarning`, plus `newsletterImagesWithoutCopyWarning` when images were given.
  Variant B takes the issue's body when its own has no content (`newsletterVariantBody`), on both
  paths. Tests: `TestNewsletterBodyMatrix` ({no text, text} x {no slots, slot lines, supplied
  only} x {kept chrome, rebuild}), `TestHubSpot_NewsletterVariantBodyMatrix` (B's bodies x both
  paths), `TestHubSpot_NewsletterWithoutCopyIsNotStagedAndSaysWhy`.
- **B kept previous-issue images silently.** Every warning a write's outcome calls for now comes
  from `newsletterWriteWarnings`, run on the issue's outcome and on B's; B's kept-image warning is
  named as B's, and a shared one (the header) is told once. Tests:
  `TestHubSpot_NewsletterVariantWarnsAboutItsOwnKeptImages`,
  `TestHubSpot_NewsletterHeaderWarningIsToldOnceForBothHalves`.
- **The module cap moved images.** Past 40 chunks the cap joined the tail into one module and
  placed the images after it. `capTextModules` merges only within a text run, never across an
  image. Tests: `TestCapTextModules_KeepsEveryImageInPlace` (a property test over 500 random
  layouts: the image/text-run sequence, the text and its order are unchanged, at most
  max(cap, runs) modules) and `TestReplaceEmailBodyKeepingChrome_CapKeepsAnImageBetweenItsChunks`.

Each test fails with its fix reverted.

Concepts updated: `code/internal-dispatch.md`, `code/internal-platform-hubspot.md`.
