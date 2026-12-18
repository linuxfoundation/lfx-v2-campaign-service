# 2026-12-18 — Display copy policy: false refusals removed, refused ad group named (#842)

**Fix** — Review round on #842 (#833). The editorial preflight refused copy Google allows:
- **Emoji detection.** It now matches Unicode's default-emoji-presentation symbols, the
  pictograph planes and a dingbat-block symbol followed by U+FE0F. A plain ✓, ★ or ♯, and
  ®/™ followed by a stray U+FE0F, pass.
- **Capitals.** Only cased letters form a word, so "CNCFカンファレンス" is the acronym "CNCF".
  Listed names no longer count towards an all-capitals line. That line also needs a word of
  five or more letters: "CNCF LFX OSPO SPDX" passes and "JOIN US AT A BIG EVENT" is refused.
- **Asterisks.** A star between letters or digits ("3*2*1") is not read as emphasis.

The policy reason also changed:
- With several Display ad groups it names the refused group by position ("ad group 2 of 2: ...").
- One finding with many topics keeps its field name and the topics that fit.
