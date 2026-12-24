This is github.com/brutella/dnssd v1.2.14 (MIT, see LICENSE) with one change,
used through a replace directive in the module's go.mod. Only the library's
sources are kept.

The change: addIP (service.go) keeps each address once. Upstream appends it on
every record received, so a long-running browse grows without limit. Drop this
copy when upstream does the same.
