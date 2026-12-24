This is github.com/brutella/dnssd v1.2.14 (MIT, see LICENSE), used through a
replace directive in the module's go.mod. Only the library's sources are kept.

Upstream is written for short runs; these changes are for a daemon that browses
and announces for weeks:

- addIP keeps each address once, instead of appending it on every record.
- A socket reader ends when its context ends for any reason or its socket is
  closed, and does not wait for a consumer past the close.
- The browse's first queries are not left blocked when the browse ends.
- A responder whose registration fails closes its sockets.
- A closed netlink channel is subscribed again, not read in a loop.

Drop this copy when upstream does the same.
