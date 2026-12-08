---
worth: if wanted
where: app/store/record.go, app/web (dashboard)
added: 2026-12-08
---
# Distinct listeners of the selected period

Issue #9 asks for the show's unique audience per period. The request records allow it, but only
the episode page and the Live Stream section count listeners.

To build: a scan of the counted downloads' listener hashes in the period (as `CountedListeners`
does, from a start time), cached per period like Top Cities, shown on the dashboard with how
many of the period's downloads have a record. A listener is an IP address with a user agent, so
the figure reads high. The records and the total must cover the same whole minutes: the minute
in progress can be saved in parts, and a minute saved between the two reads would otherwise
count in one and not the other.
