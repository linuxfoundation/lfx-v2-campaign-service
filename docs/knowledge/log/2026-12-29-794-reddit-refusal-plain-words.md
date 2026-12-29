# 2026-12-29 — reddit: keep the plain words of a punctuated refusal (#794)

**Fix** — Reddit's message about a refused enum field (`redditEnumErrorFields`) was dropped whole when it
held one quote, bracket or other character outside `redditErrorMessageRe`. The two refused `SIGN_UP`
creates (15 and 17 Dec) therefore gave no reason. `enumFieldMessage` now reduces such a message to its
plain words and marks what it drops with `...`: a URL, a key=value pair and anything with a digit still
never leave the process. A message already in the plain shape is unchanged, and messages about any other
field are still left out.

Why Reddit refuses `SIGN_UP` is still open. The next paused create should say.
