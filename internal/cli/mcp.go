package cli

import "flag"

// mcp is `homestead mcp [--read-only]`: it serves the cluster's tools, with
// the saved login, to the assistant that started it, over standard input and
// output, until standard input ends (Env.MCP). Standard output carries the
// protocol alone.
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
	return c.env.MCP(r.conn, readOnly, c.stdin, c.out)
}
