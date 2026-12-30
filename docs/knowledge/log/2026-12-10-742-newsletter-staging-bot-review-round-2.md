# 2026-12-10 — Newsletter staging: bot review round 2 (#742)

**Fix** — the second PR review round (Copilot, Greptile) found these. Each fix closes the class,
not only the instance, and each test fails with its fix reverted.

- **Rebuilt slot images vanished on the next issue.** The full-rebuild fallback wrote slot images
  inside the rich text, where the next issue's slot reader (`contentImagesOf`) cannot see them. The
  rebuild now writes them as image modules of the slot family (`RebuildEmailContentInput.ImageSlots`,
  `addSlottedBodySections`), and a supplied image no slot line names follows the content, before
  the button, as `planContentLayout` places one. The round trip is tested end to end.
  Tests: `TestRebuildEmailContent_SlotImagesAreModulesTheNextIssueReads`,
  `TestHubSpot_FooterlessNewsletterWritesItsSlotImagesAsModules`.
- **B's left-out slots went unreported.** Variant B's own body can name slots the issue's does not;
  under the rebuild those are now warned about for B (`newsletterSlotsNotKeptWarning(n, true)`).
  Test: `TestHubSpot_FooterlessNewsletterVariantSaysWhichOfItsSlotsWereLeftOut`.
- **An unconfirmed variant creation was silent.** `createABVariantOf` now tells an ambiguous answer
  (`hubspot.IsUnconfirmed`) from a definite refusal and warns for the first
  (`abVariantUnconfirmedWarning`), on the newsletter and the event path alike.
- **A failed newsletter variant was created again.** The footerless fallback fell through to the
  event path and asked HubSpot for a second variant. A newsletter's creation is now attempted once
  (`newsletterVariantTried`). Tests for both: `TestHubSpot_NewsletterVariantCreationThatIsNotConfirmedIsReportedOnce`,
  `TestHubSpot_NewsletterVariantCreationRefusedOutrightIsNotRetried`.
- **One asset charged per slot.** Ten slots naming one stored photo read it, held it and charged the
  shared memory budget ten times, and uploaded it ten times. Assets are now keyed by canonical
  uuid across the slots and the hero, as `meta.go`'s variants are, and uploaded once.
  Test: `TestHubSpot_NewsletterResolvesOneAssetOnceAcrossSlotsAndHero`.
- **The header reader had its own boundary.** It now calls the writer's `headerEndIndex`
  (`draftHeaderImage`), so the two cannot diverge: an image sharing a section with text, an image
  beside text in a row and a slot image are content on both sides. Test: `TestDraftHeaderImage`.

Concepts updated: `code/internal-dispatch.md`, `code/internal-platform-hubspot.md`.

**Fix** — follow-up (lfx-one, same round): the footerless A/B variant path is now pinned by
`TestHubSpot_FooterlessNewsletterVariantGetsTheIssuesSlotImages` and
`TestHubSpot_FooterlessNewsletterVariantThatCannotBeFinishedIsReported`. Two doc nits are also
fixed: the footer warning's comment is back above its const, and the shortlist paragraph's
headroom sentence is split out.
