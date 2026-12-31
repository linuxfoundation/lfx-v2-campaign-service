# 2026-12-31 — A multiword brand finds its own master and opt-in lists

**Fix** — `MatchesBrandMaster` held the whole brand against single name tokens and
`MatchesBrandOptIn` set the generic words aside on the list's side only, so "The Linux Foundation"
never matched "26Q2 - The Linux Foundation - Master-list", "PyTorch Foundation" missed
"... or PyTorch Foundation" (its plan was never ready), and `planBrandMaster` could not rediscover
an existing master for "LF AI & Data": `CreateBrandMaster` would have built a second one beside
it. Found by the pre-PR review of the email-flow branch.

- `brandTokens` is the one canonical form of a brand and of a list's brand slot: trimmed,
  lower-cased alphanumeric tokens with the generic words (`brandGenericWords`: foundation, events,
  newsletter, the) set aside. `MatchesBrandMaster` requires the brand's tokens whole and in order
  in the name (`containsTokenSequence`); `MatchesBrandOptIn` compares the slot's tokens with the
  brand's.
- `brandAliasesOf` reads `brandAliases` both ways, so a brand given by its long name ("The Linux
  Foundation") also probes for and accepts the short token's lists ("LF"); the alias handling that
  existed is kept.
- Tests: `TestMatchesBrandMaster_MultiwordBrands` and the multiword rows of
  `TestMatchesBrandOptIn_ReadsTheBrandFromTheLastOrSegment` (`internal/audience`), and
  `TestPlanAndCreateBrandMaster_MultiwordBrandFindsTheExistingMaster` (`internal/dispatch`): for
  all three brands the plan finds the existing master and create returns it with `Created: false`.

Concepts updated: `code/internal-audience.md`, `code/internal-dispatch.md`.
