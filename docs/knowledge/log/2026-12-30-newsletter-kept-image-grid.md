# 2026-12-30 — A newsletter's kept logo grid stays in its columns

**Fix** — `ReplaceEmailBodyKeepingChrome` kept the previous issue's images, but an image that
shared its section got a full-width section of its own, so a project-logo grid (three logos across
one section) came back stacked: the PyTorch Foundation December 2026 issue showed its six logos in
six rows. Fixed on 2026-12-18 and cherry-picked onto the email-flow branch.

- `keptImageRow` reports a run of kept images that together make up one whole image-only section,
  in that section's order, two or more of them (one alone is `imageSlotSection`'s case). The run
  is written as that section byte for byte, columns and styles included, and
  `KeptChrome.ImageRowsKept` counts the sections kept whole.
- The fallback is one section per image, as before: a supplied (replaced) image in the run, an
  image whose section also held text, a section only partly kept or kept in another order, or a
  run above every text block of a draft with no header image, where `imageSlotSection` re-keys
  legacy modules so the next issue does not read them as the header.
- Tests: `content_images_test.go`.

Concepts updated: `code/internal-platform-hubspot.md`.
