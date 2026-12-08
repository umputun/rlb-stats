---
worth: after real traffic
where: app/web/stream.go, app/web/templates/partials/stream.html
added: 2026-12-08
---
# Live stream listeners in more depth

The Live Stream section charts the newest broadcast's listeners minute by minute and lists up to
eight broadcasts of the last ten weeks, as far as records are kept, each with its peak, distinct
listeners and average session length. Each stream session is stored as a request record with its
app, device, country and city, so more can be drawn from the records already kept:

- apps, devices and countries of each broadcast's listeners, as the episode page shows them for a
  file;
- more than the last eight broadcasts, for example every broadcast of the period selected for the
  dashboard, to compare them over months.

Wait for real stream sessions before building it: the test logs have generated ones, and real
requests from the stream host may differ (players that reconnect every few minutes, relays that
show as one listener), which would change how sessions are joined into listeners.
