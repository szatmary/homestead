// Package examples holds the example definitions shipped in this
// directory, embedded so that code and tests carry them.
package examples

import _ "embed"

// hello is examples/hello.container, Homestead's hello world.
//
//go:embed hello.container
var hello string

// Hello returns examples/hello.container, Homestead's hello world: a new
// copy on each call.
func Hello() []byte {
	return []byte(hello)
}
