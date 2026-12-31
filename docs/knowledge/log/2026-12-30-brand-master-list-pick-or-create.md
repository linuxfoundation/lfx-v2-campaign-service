# 2026-12-30 — A missing brand master list is picked from the portal's or created

**Update** — The custom builder's mailability gate was an empty id field whenever Interpret found
no master for the brand, with a note to "pick one before previewing" and nowhere to pick from. The
portal's masters were read (LF, CNCF, PyTorch, FINOS, Valkey): every one is the OR of `IN_LIST`
member lists — the brand's opt-in list, plus the education enrollees and all event registrations
where the brand uses them — so a brand's can be built the same way.

- `audience.BrandMasterComponents`, `MatchesBrandOptIn`, `BrandMasterPlan`, `BrandMasterListName`
  and `IsStandingMasterList` hold the recipe and the rules (`builder_brand_master.go`).
- `AudienceExplorer.MasterLists`, `PlanBrandMaster` and `CreateBrandMaster`
  (`dispatch/audience_brand_master.go`) read, plan and create; searches are strict, an existing
  master is returned rather than duplicated, and a brand with no opt-in list is refused with the
  name to create it under.
- Three audience-builder methods: `GET master-lists`, `GET master-lists/plan?brand=`, `POST
  master-lists` (`service/audience_brand_master.go`), spelled out in the HTTPRoute regex, the
  Heimdall RuleSet and `parity_test.go`; the MCP client gains the three endpoints.

Concepts updated: `code/internal-audience.md`, `code/internal-dispatch.md`,
`code/internal-service.md`, `code/design.md`, `code/cmd-campaign-service.md`,
`kubernetes/httproute.md`, `kubernetes/ruleset.md`.
