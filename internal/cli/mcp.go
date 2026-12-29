package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szatmary/homestead/internal/mcpserver"
)

// mcp is `homestead mcp [--read-only]`: it serves the tools of package
// mcpserver, with the saved login, to the assistant that started it, over
// standard input and output, until standard input ends. Standard output
// carries the protocol alone.
func (c *invocation) mcp(args []string) error {
	var readOnly bool
	if _, err := c.parse("mcp", args, NoOperand, func(flags *flag.FlagSet) {
		flags.BoolVar(&readOnly, "read-only", false, "offer only the tools that change nothing")
	}); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	access := mcpserver.ReadWrite
	if readOnly {
		access = mcpserver.ReadOnly
	}
	version, err := c.env.Version()
	if err != nil {
		return err
	}
	stdio := &mcp.IOTransport{Reader: io.NopCloser(c.stdin), Writer: unclosed{c.out}}
	if err := mcpserver.New(r.conn, version, access).Run(context.Background(), stdio); err != nil {
		return fmt.Errorf("serve the assistant: %w", err)
	}
	return nil
}

// unclosed is a writer whose Close leaves it open: the process's standard
// output is not the server's to close.
type unclosed struct{ io.Writer }

func (unclosed) Close() error { return nil }
