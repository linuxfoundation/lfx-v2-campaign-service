# 2026-12-17 — googleads: refuse animated GIFs before the budget (#808)

**Fix** — Google takes static images only, but `validateImageBytes` checked a GIF with
`image.DecodeConfig`, which reads the header alone, so an animated GIF passed preflight and was
refused at the asset or ad mutate after the budget and campaign existed. `validateImageBytes`,
shared by Display, Demand Gen, Performance Max and the Search image assets, now counts a GIF's
frames with `gifFrameCount` and refuses more than one (or none) with a message saying to export
a single frame. The counter walks the GIF block structure and skips the LZW data rather than
calling `gif.DecodeAll`, which would allocate every frame at full size and let a few MiB of
compressed frames expand to gigabytes.
