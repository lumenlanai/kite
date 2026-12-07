package relay

import (
	"errors"
	"io"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type sshPTY struct {
	conn    *sshOpenConnection
	session *ssh.Session
	input   io.WriteCloser
	target  wire.TerminalTarget
	output  chan []byte
	done    chan ext.HostedTerminalExit
	closed  chan struct{}
	once    sync.Once
}

func newSSHPTY(conn *sshOpenConnection, target wire.TerminalTarget, cols, rows int) (*sshPTY, error) {
	session, err := conn.client.NewSession()
	if err != nil {
		return nil, err
	}
	t := &sshPTY{conn: conn, session: session, target: target, output: make(chan []byte, 32),
		done: make(chan ext.HostedTerminalExit, 1), closed: make(chan struct{})}
	t.input, err = session.StdinPipe()
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	session.Stdout = sshPTYOutput{t}
	session.Stderr = sshPTYOutput{t}
	if err = session.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{}); err == nil {
		err = session.Shell()
	}
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	go t.wait()
	return t, nil
}

type sshPTYOutput struct{ terminal *sshPTY }

func (w sshPTYOutput) Write(data []byte) (int, error) {
	select {
	case w.terminal.output <- append([]byte(nil), data...):
		return len(data), nil
	case <-w.terminal.closed:
		return 0, io.ErrClosedPipe
	}
}

func (t *sshPTY) wait() {
	err := t.session.Wait()
	exit := ext.HostedTerminalExit{Reason: "exited"}
	var exitError *ssh.ExitError
	if errors.As(err, &exitError) {
		exit.Code = exitError.ExitStatus()
	} else if err != nil {
		exit.Reason = "connection_lost"
	}
	close(t.output)
	t.done <- exit
	close(t.done)
}

func (t *sshPTY) Target() wire.TerminalTarget         { return t.target }
func (t *sshPTY) Output() <-chan []byte               { return t.output }
func (t *sshPTY) Done() <-chan ext.HostedTerminalExit { return t.done }
func (t *sshPTY) Resize(cols, rows int) error         { return t.session.WindowChange(rows, cols) }
func (t *sshPTY) Write(data []byte) error {
	_, err := t.input.Write(data)
	return err
}

func (t *sshPTY) Close() error {
	t.once.Do(func() {
		close(t.closed)
		_ = t.conn.client.Close()
	})
	return nil
}
