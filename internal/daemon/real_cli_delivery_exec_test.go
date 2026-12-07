package daemon

import "os"

// The prebuilt test binary also handles the hook and app bridge subcommands used by
// these real CLI gates. This lets the executor run it without a Go toolchain
// or a repository working tree on the machine hosting the CLI.
func init() {
	if os.Getenv("KITE_REAL_CLI_TEST") == "" || len(os.Args) < 2 || (os.Args[1] != "tui-event" && os.Args[1] != "app-mcp-stdio") {
		return
	}
	if code, handled := runSubcommand(os.Args[1:]); handled {
		os.Exit(code)
	}
}
