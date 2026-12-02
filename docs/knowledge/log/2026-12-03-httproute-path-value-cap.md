# 2026-12-03 — HTTPRoute selector split under Gateway API's 1024-byte path value cap

**Fix** — the chart's single `/projects/` route regex grew past the Gateway API cap on an
`HTTPPathMatch.value` (`+kubebuilder:validation:MaxLength=1024`, enforced by the API server
from the CRD schema) in v1.0.44: 994 bytes through v1.0.43, 1052 bytes once
`linkedin-ads/lead-forms`, `audience-builder/lists/describe`, `brand-newsletters` and
`newsletter-brands` joined it, and 1059 with `audience-builder/events` on this branch. The
API server refused the HTTPRoute, ArgoCD applied the Deployment and RuleSet, and production
kept the v1.0.43 route, so those four paths answered the gateway's bare 404 while the same
release's service served them. Seen from LFX One as
`{"error":"Not Found","code":"NOT_FOUND","service":"api_client_service"}` on
`/api/campaigns/audience-builder/newsletter-brands`, with the older audience-builder paths
answering 200 and the v1.0.44 `match` filter on `connection-hubspot/emails` working, which
is what told the stale route apart from an old image.

- **One selector, three `path` matches** (`templates/httproute.yaml`). A rule matches when
  any of its matches does (Traefik builds one router per match, priority
  `10000 + 100 * len(value)`, the PathPrefix formula, so each still outranks
  project-service's `/projects/` prefix), so the regex is split by family with no change to
  the path set, checked offline on the parity table, every RuleSet witness and 37,120
  brute-force paths: the `connection-*` branches with the `briefs`/`jobs`/`hubspot` trees,
  `fetch-event-url` and `send-workflows`; the per-provider lookups and reads;
  `audience-builder`. Each is well under the cap. A leaf goes into the match of its family;
  a value nearing the cap is split again, not trimmed.
- **The cap is pinned** (`parity_test.go`). `extractRouteRegexValues` reads every
  `/projects/`-anchored value; `extractRouteRegexRaw` unions them, so every parity and
  witness check runs on the whole selector as before. The new
  `TestRouteRegexValuesFitTheGatewayAPICap` fails the build on a value over 1024 bytes, one
  that is not anchored `^/projects/[^/]+/…$`, or one that does not compile on its own.
- **Why nothing caught it**: `helm template` renders whatever it is given and the parity
  test compares the regex with the RuleSet, not with the CRD. After this chart deploys,
  confirm the HTTPRoute's `Accepted` condition is `True` and that
  `/projects/{slug}/audience-builder/newsletter-brands` answers through the gateway.

See [HTTPRoute](../kubernetes/httproute.md).
