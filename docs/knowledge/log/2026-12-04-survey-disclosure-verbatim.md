# 2026-12-04 — Survey emails close with the research team's approved disclosure

**Fix** — a generated survey email ended with a "Privacy & Data Use" section the model had written
itself: it dropped the Privacy Policy link and the promise that the report is shared with all survey
participants, and it read as the research team's wording while not being it. The prompt asked the
model to write the PRIVACY / VISIBILITY / QUESTIONS disclosure "in its own words", and the
anti-invention rule could equally delete it, because the source document never states it. The
approved text is the same in every one of the team's survey copy docs (Open Data, State of Neocloud,
CNCF Annual Survey 2026, Virtual Machines), so it is fixed boilerplate, not something to generate.

- **`emailstage.SurveyDisclosureHTML`** holds the block verbatim, and **`HasDisclosure(stage)`** says
  which stages carry it: `Survey Promo`, `Survey Reminder` and `Survey Closing`, not `Report Promo`.
  The three participation prompts embed the block and ask for it unchanged, with an exception so the
  anti-invention rule does not remove it. The prompt-size budget test still passes.
- **Enforced in code on both generation paths.** `GenerateEmailCopy` (`ensureSurveyDisclosure`) and
  the wizard's `generateWizardVariant` (`ensureWizardSurveyDisclosure`) each remove every block that
  reads as a disclosure and append the approved one last. The wizard has its own parser and block
  shape, so one hook would have left it uncovered. They share `isSurveyDisclosureHTML`, so the two
  cannot disagree about what counts as the model's version. The result is the same whether the model
  paraphrased, copied, omitted or duplicated the block, and a second run changes nothing.
- **A block is replaced whole.** A model that folded the incentive paragraph into its disclosure
  section loses it. The prompt puts the disclosure in a section of its own, and the replaced count is
  logged so that regression shows up. The approved block does not count as the email's message, so a
  response with no body of its own (empty, or removed whole because it mentioned personally identifiable
  information or the research address) is refused with a 503 on the email-copy path and fails the wizard's
  generate step, instead of coming back as a button and a privacy notice.
- **Two spellings are the team's and kept as written:** "Reviews are attributed to your role" (every
  doc says "Reviews", not "Responses") and the Zenodo account as the dataset's home. The FINOS survey's
  doc names Data.World instead and omits "shared with all survey participants"; Zenodo is the wording
  of the four most recent campaigns, so it is the default.

Not changed: the incentive paragraph and its legal fine print, the "this survey has only N
questions" line and the Forum variants all appear in the team's docs, but they differ per campaign
and are only emitted when the source document states them.

See [internal/service](../code/internal-service.md).
