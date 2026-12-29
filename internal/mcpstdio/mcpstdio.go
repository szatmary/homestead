// Package mcpstdio serves the tools of package mcpserver to one assistant
// over a pair of streams, as homestead mcp does over its standard input and
// output. It is apart from package cli, which homestead-fix runs as root, so
// that the MCP SDK is no part of that program.
package mcpstdio

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szatmary/homestead/internal/mcpserver"
)

// Server returns a cli.Env.MCP that tells its assistants version. What it
// writes to out is the protocol alone, and it leaves both streams open.
func Server(version string) func(conn *connect.Client, readOnly bool, in io.Reader, out io.Writer) error {
	return func(conn *connect.Client, readOnly bool, in io.Reader, out io.Writer) error {
		access := mcpserver.ReadWrite
		if readOnly {
			access = mcpserver.ReadOnly
		}
		streams := &mcp.IOTransport{Reader: io.NopCloser(in), Writer: unclosed{out}}
		if err := mcpserver.New(conn, version, access).Run(context.Background(), streams); err != nil {
			return fmt.Errorf("serve the assistant: %w", err)
		}
		return nil
	}
}

// unclosed is a writer whose Close leaves it open: the process's standard
// output is not the server's to close.
type unclosed struct{ io.Writer }

func (unclosed) Close() error { return nil }
