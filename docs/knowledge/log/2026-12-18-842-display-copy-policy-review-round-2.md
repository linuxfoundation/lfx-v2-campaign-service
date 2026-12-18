# 2026-12-18 — Display copy policy: selector emoji refused, coupon codes allowed (#842)

**Fix** — Second review round on #842 (#833).
- **Selector emoji.** The editorial preflight now refuses a text-default emoji base followed by
  U+FE0F outside the symbol blocks — ↗️, ℹ️, ‼️, Ⓜ️, ㊗️ — because Google would refuse them at the
  ad mutate. The same base without the selector (↗) still passes, and so do ©, ® and ™ with a
  stray selector.
- **Coupon codes.** The capitals rule skips any token that carries a digit, so a coupon code
  such as "SUMMER26" is no longer cut down to "SUMMER" and refused. Google lets coupon codes
  keep their capitals.
- **Pictographs.** Only the emoji blocks of the supplementary plane are refused outright; copyleft
  🄯, the Creative Commons signs and Supplemental Arrows-C (🡒) pass, and 🅰 🅱 🅾 🅿 🈂 🈷 are
  refused only with U+FE0F.
- **Image findings.** A policy finding on a marketing image or logo is named by slot and
  position ("landscape image 1") instead of the bare "asset".
