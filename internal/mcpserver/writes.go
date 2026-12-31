package mcpserver

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addWriteTools adds the tools that change the cluster.
func (s *server) addWriteTools(m *mcp.Server) {
	s.addContainerWriteTools(m)
	s.addRecipeWriteTools(m)
	s.addNodeWriteTools(m)
	s.addNetworkFolderWriteTools(m)
	s.addImageWriteTools(m)
	s.addJobWriteTools(m)
	s.addUpdateWriteTools(m)
}

// hints are what a client is told of a tool that writes. They guard nothing:
// they help it choose which calls to put before a person.
type hints struct {
	destroys bool // it can replace, stop or delete something; otherwise it only adds
	again    bool // the same call made again right after changes nothing more
	outside  bool // it can have a node fetch from outside the cluster, as an image
	person   bool // a person is to approve every call
}

// writes returns the tool name, which changes something.
func writes(name, description string, h hints) *mcp.Tool {
	t := &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{
		DestructiveHint: &h.destroys,
		IdempotentHint:  h.again,
		OpenWorldHint:   &h.outside,
	}}
	if h.person {
		t.Meta = mcp.Meta{"anthropic/requiresUserInteraction": true}
	}
	return t
}

// doneOut is the answer of a tool that has nothing to give but that it did
// what it was asked.
type doneOut struct {
	Done string `json:"done" jsonschema:"what was done"`
}
