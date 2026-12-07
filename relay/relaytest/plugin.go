package relaytest

import (
	"context"
	"io/fs"

	"github.com/lumenlanai/kite/ext"
)

// MCPPlugin supplies tool declarations for tests that assemble a relay.
type MCPPlugin struct {
	PluginName    string
	DeclaredTools []ext.Tool
}

func (p MCPPlugin) Name() string                        { return p.PluginName }
func (p MCPPlugin) Tools() []ext.Tool                   { return p.DeclaredTools }
func (MCPPlugin) Migrations() (string, fs.FS)           { return "", nil }
func (MCPPlugin) Configure(func(string) string) error   { return nil }
func (MCPPlugin) Start(context.Context, ext.Host) error { return nil }
