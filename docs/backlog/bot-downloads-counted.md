---
worth: after real traffic
where: app/nginx/consume.go, app/useragent
added: 2026-12-08
---
# Downloads by bots count like any other

The user-agent classifier names bots from the OPAWG list, and Top Apps shows them with their share,
but the counting rule does not look at the agent: a bot counts like any other listener, one
download per file in a rolling 24-hour window once its requests pass the byte threshold, in the
minute counts and in every total built on them.

Which bots fetch the episodes, how often and how much each takes is not known yet: the test logs
are generated, so their bots say nothing about real ones. Decide once the production records show
the bots' share per file. The request records keep the agent's kind, so a rule chosen then can also
recount the periods whose records are still kept.

To build: leave requests whose agent kind is `bot` out of the counted downloads, recorded as
requests but not counted, and say on the dashboard that bots are not counted. Optionally a flag
to keep counting them, for comparison with older figures.
