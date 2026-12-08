---
worth: if wanted
where: app/web/server.go (buildDashboardData), templates
added: 2026-12-08
---
# Change against the previous period, and a custom date range

The summary cards show the downloads of the last hour, day, week and month with nothing to
compare them with, and the period buttons offer only trailing windows.

To build: on each card, the change against the window of the same length before it; and two
date inputs beside the period buttons for a range of whole days, with every link that carries
the period (node selector, horizon buttons, exports) carrying the range instead.
