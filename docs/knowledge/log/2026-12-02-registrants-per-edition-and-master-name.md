# 2026-12-02 — Registrants suppression per edition; master name without a "Master" tag

**Update** — the Audience tab's custom build could not suppress a co-located event's
registrants, and a composed master defaulted to `<YYQN> - Audience - Master`.

- **One registrants list per edition.** Compose and attach take a further
  `current_registrants_events` array beside `current_registrants_event`. `resolveSuppressions`
  merges both through `audience.RegistrantsEditions` and finds or creates one
  `<edition> - Current Registrants` list per edition, each verified as before
  (`verifyRegistrantsList`), so Open Source Summit Japan and Embedded Linux Conference Asia are
  two lists and `RegistrantsListMatches` keeps its single-edition proof. A year-less edition among
  several is still refused before any write. `AttachExisting` now takes the editions as a slice.
- **The edition is matched by CONTAINS.** Live check on the tlf portal: Open Source Summit Japan
  2026 registrations carry `event_name` "Open Source Summit Japan + Automotive Linux Summit +
  Embedded Linux Conference Asia 2026" (two spellings), so the equality list this service had
  created for "Open Source Summit Japan 2026" held 0 contacts -- and so did a single contains on
  it, live, because the year ends the combined name. `CurrentRegistrantsFilter` now writes
  `event_name CONTAINS <name>` AND `CONTAINS <year>` (`RegistrantsFilterValues`; an edition whose
  year is not its own last word is matched whole). The QA readers (`exactEditions`) read that pair,
  or one yeared value, as the edition (`EditionFromContains`), so `RegistrantsListMatches`,
  `CoveredEditions` and check 4 follow. A list under the registrants name whose conditions are not
  today's (`RegistrantsFilterIsCurrentShape`) is rewritten in place on reuse. Live on tlf: list
  32491 "Embedded Linux Conference Asia 2026 - Current Registrants" filled to 796 at once (a
  suffix match); 32415 for OSSJ is rewritten on the next attach or compose.
- **The master name is the operator's.** `MasterListName` adds a suffix only when one is given;
  compose passes none, so a blank name derives `<YYQN> - <brand> - <event>` (or
  `<YYQN> - Audience` with no identity at all). An operator-supplied name is used verbatim, as
  before. `CombinedSuppressionName` still passes its own suffix.
- The UI (lfx-self-serve) prefills the name from the picked event, offers a "Suppress another
  list" search and a further-editions field on the Exclusions step, and takes the picked event as
  the planned event so the registrants row appears without first drafting from the event page.
