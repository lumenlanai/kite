package daemon

// ptySessionEnv keeps the clipboard destination attached to the PTY viewer.
// Codex 0.158 treats successful native clipboard writes as local-only unless SSH
// or tmux is detected. Kite is a remote terminal, but not an SSH connection:
// SSH_TTY is a compatibility signal only, not an address or an authentication
// claim. Do not fabricate SSH_CONNECTION or change DISPLAY/HOME/credentials.
// A fresh Kite PTY is not the daemon's inherited tmux pane either; retaining
// TMUX would send the copy to that unrelated server or wrap it for passthrough.
// This applies only to registered interactive TUIs, never headless processes.
func ptySessionEnv(tty ttySpec, extra []string) []string {
	env := append(ptyEnv(), extra...)
	if !tty.remoteClipboard {
		return env
	}
	env = envWithout(env, "TMUX", "TMUX_PANE", "SSH_TTY")
	return append(env, "SSH_TTY=kite-pty")
}
