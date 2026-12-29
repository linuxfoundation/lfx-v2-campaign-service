# 2026-12-29 — reddit: keep the plain words of a punctuated refusal (#794)

**Fix** — Reddit's message about a refused enum field (`redditEnumErrorFields`) was dropped whole when it
held one quote, bracket or other character outside `redditErrorMessageRe`, or ran past 160 characters.
`enumFieldMessage` now reduces such a message to its plain words and marks what it drops with `...`. In a
reduced message a URL and anything with a digit are dropped, and one holding `=` or `{` is dropped whole.
A message already in the plain shape is kept as it was, digits included, and messages about any other
field are still left out.

The 15 Dec `SIGN_UP` refusal came before any message was kept (#798). The 17 Dec one, with #798 live,
still showed no reason. Its message may have been outside the plain shape, or Reddit may have sent none:
the body was not recorded. The next paused create should tell.
