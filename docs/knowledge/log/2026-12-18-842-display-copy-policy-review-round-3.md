# 2026-12-18 — Display copy policy: heavy equals emoji, lower-case version tokens (#842)

**Fix** — Third review round on #842 (#833).
- The editorial preflight now refuses 🟰 (U+1F7F0), a default-presentation emoji that the
  narrowed supplementary-plane ranges had missed.
- A token that carries a digit and has lower case ("v2") still counts as a word of the line.
  A line carrying it is therefore not read as written entirely in capitals. An all-capitals
  code such as "SUMMER26" is still skipped.
