// Command homestead is the Homestead cluster node.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "usage: homestead daemon")
	os.Exit(2)
}
