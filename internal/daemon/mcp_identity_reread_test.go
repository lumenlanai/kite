package daemon

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// unregisteredDelegate 照 relay 的做法答身份：对话没登记就拒绝，登记后行动成员只回角色。
type unregisteredDelegate struct {
	*mockDelegate
	mu         sync.Mutex
	registered map[string]bool
	asked      map[string]int
}

func (d *unregisteredDelegate) ActionCall(_ context.Context, sid, method string, _ json.RawMessage) (wire.ActionToolResponse, error) {
	if method != actionMethodIdentity {
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`)}, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked[sid]++
	if !d.registered[sid] {
		return wire.ActionToolResponse{Status: wire.ActionToolStatusDenied, ErrorCode: "action_identity_denied"}, nil
	}
	data := `{"role":"","canEnrollMachines":true}`
	if sid == "member" {
		data = `{"role":"worker","canEnrollMachines":true}`
	}
	return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(data)}, nil
}

func (d *unregisteredDelegate) register(sid string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.registered[sid] = true
}

func (d *unregisteredDelegate) askedFor(sid string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked[sid]
}

// 起会话时的身份预取早于 relay 登记：问早了要在有限次数内再问，登记确认后立即再问，问到了让客户端重新列。
func TestAttendedToolsListedOnceRelayRegistersSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
		const changed = `"method":"notifications/tools/list_changed"`
		const gated = `"name":"kite_start_machine_enrollment"`
		d := &unregisteredDelegate{mockDelegate: &mockDelegate{}, registered: map[string]bool{}, asked: map[string]int{}}
		s := newMCPServer(d, nil)
		// start 走起会话的真实次序：签发身份（随即预取），之后智能体连上来。
		start := func(sid string, role wire.ActionRole) (*mcpIdentity, func() string, func() string) {
			ident, key, err := s.identities.issue(sid, false)
			if err != nil {
				t.Fatal(err)
			}
			ident.markActionRole(role)
			synctest.Wait()
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			go serveMCPConn(t.Context(), server, s)
			receive := func() string {
				line, ok := readMCPReply(t, client)
				if !ok {
					t.Fatalf("%s: no message from the daemon", sid)
				}
				return line
			}
			write := func(line string) {
				if _, err := client.Write([]byte(line)); err != nil {
					t.Fatal(err)
				}
			}
			write(helloLine(sid, key))
			return ident, func() string { write(list); return receive() }, receive
		}

		_, listTools, receive := start("late", "")
		asked := time.Now()
		if first := listTools(); strings.Contains(first, gated) || time.Since(asked) != 0 {
			t.Fatalf("first list waited %v or listed a tool relay had not confirmed", time.Since(asked))
		}
		synctest.Wait() // 首次列出之后的补读也早于登记
		d.register("late")
		if got := receive(); !strings.Contains(got, changed) {
			t.Fatalf("want list_changed after a failed read, got %.200s", got)
		}
		if !strings.Contains(listTools(), gated) {
			t.Fatal("tool missing after the identity became readable")
		}

		// 登记确认后立即重读：不靠定时重问，首次列出就带上。
		s.identityRereads.delays = []time.Duration{}
		_, listTools, _ = start("acked", "")
		d.register("acked")
		s.identities.registered("acked")
		synctest.Wait()
		if !strings.Contains(listTools(), gated) {
			t.Fatal("tool missing from the first list after registration")
		}
		s.identityRereads.delays = nil

		_, listTools, _ = start("member", wire.ActionRoleWorker)
		d.register("member")
		s.identities.registered("member")
		synctest.Wait()
		if strings.Contains(listTools(), gated) {
			t.Fatal("action member listed an attended-only tool")
		}

		// 一直问不到的会话次数有上限；凭据作废后不再问。
		for _, sid := range []string{"never", "gone"} {
			ident, _, err := s.identities.issue(sid, false)
			if err != nil {
				t.Fatal(err)
			}
			ident.markActionRole("")
			synctest.Wait()
			if sid == "gone" {
				s.identities.release(ident)
			}
		}
		time.Sleep(time.Hour) // poll-ok: synctest fake clock, runs out every retry
		synctest.Wait()
		if never, gone := d.askedFor("never"), d.askedFor("gone"); never != 1+len(defaultIdentityRereadDelays) || gone != 1 {
			t.Fatalf("identity asked never=%d gone=%d", never, gone)
		}
	})
}
