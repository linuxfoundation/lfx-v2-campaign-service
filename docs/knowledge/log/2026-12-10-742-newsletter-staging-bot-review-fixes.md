# 2026-12-10 — Newsletter staging: bot review fixes (#742)

**Fix** — the PR review of the newsletter staging enhancements (Copilot, Greptile, lfx-one) found
these, each now tested.

- **The newest issue could be skipped.** The brand listing's shortlist cut one prefix of the
  projected send order, which puts undated rows last, so with more dated rows than the cut an
  undated row was dropped before its send date was read, even when it was the newest send, and an
  older issue became the clone source. `newsletterShortlist` now takes the dated head and every
  undated candidate as two groups, capped together at `maxSendDateReads`.
  Test: `TestBrandNewsletters_ReadsAnUndatedNewestIssueAmongDatedOnes`.
- **An unfinished variant B looked like a clean stage.** The variant is created from the previous
  issue before the issue's content, so a failed write leaves last issue's copy in B; the result
  still carried B's id and said nothing. `createNewsletterABVariant` now reports whether B was
  finished, the fallback rebuild's result is no longer discarded, and an unfinished B adds
  `newsletterVariantUnfinishedWarning` (its id is kept, for repair).
  Test: `TestHubSpot_NewsletterABVariantThatCannotBeFinishedIsReported`.
- **Variant B kept last issue's subject.** With `subjectB` blank (a preview-text-only or body-only
  test) B went out under the previous issue's subject. Both variant paths now default it to the
  issue's subject. Test: `TestHubSpot_NewsletterABVariantWithoutSubjectBTakesTheIssuesSubject`.
- **The header reader disagreed with the writer.** `leadingHeaderImage` took a top slot image of a
  headerless issue as the header, so it was offered as both header and slot 1. It now stops at a
  slot image, as `headerEndIndex` does. Test: `TestNewestIssueHints_TopSlotImageIsNotTheHeader`.
- **Slot lines under the full rebuild.** A newsletter with no footer to keep is rebuilt, which
  dropped this issue's uploaded slot images and wrote `[Image N]` as text. Slot lines are now
  rendered inline (`hubspot.RenderImageSlotsInline`), and slots with no image of the issue's own are
  removed with `newsletterSlotsNotKeptWarning`. Tests: `TestRenderImageSlotsInline`,
  `TestHubSpot_FooterlessNewsletterWritesItsSlotImagesInline`,
  `TestHubSpot_FooterlessNewsletterSaysWhichSlotsWereLeftOut`.
- **A moved hand-built image became the header.** A kept image under a legacy key, moved above every
  text block of a headerless issue, was read as the header by the next issue. It is now re-keyed
  into the slot family there (only there: elsewhere a kept image keeps its key).
  Test: `TestReplaceEmailBodyKeepingChrome_KeptLegacyImageMovedToTheTopStaysASlot`.

Each test fails with its fix reverted.

Concepts updated: `code/internal-dispatch.md`, `code/internal-platform-hubspot.md`.
