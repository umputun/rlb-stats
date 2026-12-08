---
worth: if wanted
where: app/web (new export handler), templates/partials
added: 2026-12-08
---
# CSV export of the dashboard tables

The dashboard shows the top 20 rows of Top Files, Top Countries, Top Apps and Top Cities, and the
Download History and Nodes tables, with no way to take them into a spreadsheet.

To build: a `GET /export?table=history|files|countries|apps|nodes&period=` endpoint writing every
row of the period as CSV, with raw byte counts, the history oldest first and in the dashboard's
zone with its offset, and a download link under each table. A node narrows the history as the
node selector does, checked against the whole history, as a node can be quiet in the period.
Names from RLB inserts can start with `=`, `+`, `-` or `@`, so text cells need a leading
apostrophe to stay text in a spreadsheet.
