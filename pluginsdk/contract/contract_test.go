package contract_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/pluginsdk/contract"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

// C22 builds the package fixture in the test and runs the real stdio contract.
func TestContractSuiteAgainstFixture(t *testing.T) {
	const fixture = "vellumcloud-contract-fixture"
	if slices.Contains(os.Args, fixture) {
		wd, err := os.Getwd()
		data, dataErr := filepath.EvalSymlinks(os.Getenv("PLUGIN_DATA"))
		if err != nil || dataErr != nil || wd != data ||
			os.Args[len(os.Args)-1] != os.Getenv("PLUGIN_ROOT") {
			os.Exit(2)
		}
		p, err := server.New("vellumcloud", "1.0.0", []server.Tool{{
			Name: "read",
			Call: func(_ context.Context, call server.Call) (server.Result, error) {
				return server.Result{StructuredContent: map[string]json.RawMessage{
					"args": call.Arguments, "fixture": call.Meta["fixture"],
				}}, nil
			},
		}})
		if err != nil || p.ServeStdio(context.Background(), os.Stdin, os.Stdout) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	name := "server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "bin", name)
	if err := os.Link(exe, destination); err != nil {
		data, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	plugin := `{"name":"vellumcloud","version":"1.0.0","extensions":{"com.lumenlan.kite":{
		"protocol":"1.0","toolPrefix":"vellumcloud","displayName":{"en":"Vellum Cloud"},
		"category":"other","tools":{"read":{"label":{"en":"Read"},"risk":"read"}}
	}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(plugin), 0600); err != nil {
		t.Fatal(err)
	}
	mcp := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"vellumcloud":{"type":"stdio","command":"./bin/` + name + `",
		"args":["-test.run=^TestContractSuiteAgainstFixture$","--","` + fixture + `","${PLUGIN_ROOT}"],
		"cwd":"${PLUGIN_DATA}"
	}}}`
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), []byte(mcp), 0600); err != nil {
		t.Fatal(err)
	}
	contract.Run(t, contract.Options{Root: root, Calls: []contract.Call{{
		Server: "vellumcloud", Tool: "read", Arguments: json.RawMessage(`{"ready":true}`),
		Meta: map[string]json.RawMessage{"fixture": json.RawMessage(`"fixture-only"`)},
		Check: func(t *testing.T, result json.RawMessage, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			var observed struct {
				Structured struct {
					Args    struct{ Ready bool }
					Fixture string
				} `json:"structuredContent"`
			}
			if json.Unmarshal(result, &observed) != nil || !observed.Structured.Args.Ready || observed.Structured.Fixture != "fixture-only" {
				t.Fatalf("unexpected call result: %s", result)
			}
		},
	}}})
}
