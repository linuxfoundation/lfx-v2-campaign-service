# 2026-12-28 — Survey disclosure heading: read a leading div through nested blocks

**Fix** — `leadingBlockText` ended any leading block where the next block started.
That is right for an unclosed `<p>` or `<h1>`–`<h6>`, which cannot contain another
block, but wrong for a `<div>`, which can. So
`<div>Questions<p>about Kubernetes adoption?</p></div>` was read as the heading
`questions` and the section was removed, and `<div><h3>Privacy</h3></div>` was
read as empty and not recognised. A leading div is now read through nested
blocks to its matching `</div>`, with depth tracking; the implicit-close rule
for `p` and `h1`–`h6` is unchanged. See [internal/service](../code/internal-service.md).
