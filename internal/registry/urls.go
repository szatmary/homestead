package registry

import "regexp"

// webURL is an http or https URL within a text; its group is the host, with
// the port. It ends at a space, a quote, or the backslash that escapes one.
var webURL = regexp.MustCompile(`(?i)https?://(?:[^/\s"\\?#@]*@)?([^/\s"\\?#@]+)[^\s"\\]*`)

// WithoutURLs returns text, what another program said of a registry, with each
// web URL cut to its host: a registry may send one to a URL whose query is a
// credential.
func WithoutURLs(text string) string { return webURL.ReplaceAllString(text, "$1") }
