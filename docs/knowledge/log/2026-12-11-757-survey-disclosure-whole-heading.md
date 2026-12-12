# 2026-12-11 — Survey disclosure: whole headings only; newsletter subject warning

**Fix** — #756 widened `isSurveyDisclosureHTML` to recognise a section that
opens with one of the disclosure's headings, but matched the first WORD of the
section's text, so ordinary survey copy such as "Questions about Kubernetes
adoption? Share your experience." or a heading "Visibility into open source
adoption" was removed as a disclosure. A section now counts only when its
leading block (a heading, paragraph or div) has the heading as its whole text,
as `<h3>VISIBILITY</h3>` or `<p><strong>Privacy:</strong></p>` do. The marker
phrases are unchanged.

**Fix** — the newsletter path that keeps the previous issue's header and footer
reported nothing when the issue's body landed but its subject PATCH did not, so
the draft could go out under the previous issue's subject line.
`applyNewsletterContent` now adds the generated-copy-not-written warning in that
case; the full-rebuild path keeps its own check.
