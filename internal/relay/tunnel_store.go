package relay

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

var (
	errTunnelPortsExhausted = errors.New("tunnel.ports_exhausted")
	errTunnelMemberLimit    = errors.New("tunnel.member_limit")
)

// ── 调试隧道的登记与凭据──
//
// 每条隧道使用承载域的一级子域，例如 `kite-debug-<id>.debug.example.com`。这样无需重写绝对路径，
// 多隧道同开互不串、独立源天然隔离（cookie / localStorage / Service Worker 互不可见）。
//
// 承载域使用泛解析时，任何人都可能访问某个候选子域。随机 ID 不承担认证职责。
// 进入时用一张**一次性短票**换一枚**该子域下 host-only 的签名 cookie**，此后每个请求都验它。

const (
	// tunnelSubdomainPrefix 是隧道子域的固定前缀。这个前缀在文档应用登记为 kite 占用，
	// 避免与平台其它服务撞名。
	tunnelSubdomainPrefix = "kite-debug-"
	// tunnelIDBytes 是隧道 id 的随机字节数（十六进制展开成 2 倍长度）。
	tunnelIDBytes = 10
	// tunnelTicketTTL 是一次性进入票的有效期。它只需要够浏览器跳一次 302。
	tunnelTicketTTL = 60 * time.Second
	// tunnelCookieName 是隧道会话 cookie 名。它是 host-only 的——只对这一个子域有效，
	// 别的隧道、控制台、账号域都读不到。
	tunnelCookieName = "__kite_tunnel"
)

// tunnelRecord 是一条隧道的登记。
type tunnelRecord struct {
	ID           string `json:"id"`
	Owner        string `json:"-"` // account sub，不回给前端
	MachineID    string `json:"machineId"`
	Port         uint16 `json:"port"`
	ExternalPort int    `json:"-"`
	Label        string `json:"label,omitempty"` // 用户看的名字（如占用该端口的进程）
	// Title / Path / Agent 是「谁请你看、看哪一页」：从申请点开时随申请登记，
	// 手工开的可以为空。列表里按 Title → Label → 端口 的顺序取一个当名字。
	Title string `json:"title,omitempty"`
	Path  string `json:"path,omitempty"`
	Agent string `json:"agent,omitempty"`
	// Focus / FocusKey 是随申请带来的评审重点与它的身份（待看记录编号，折叠状态按它记）。
	// 供调试面板与本人已打开列表共用；FocusKey 不回给列表。
	Focus     *wire.ReviewFocus `json:"-"`
	FocusKey  string            `json:"-"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
	// LastSeen 是最近一次有人真的通过这条隧道访问页面的时刻。隧道开着只说明有人点过一次
	// 「打开」，不说明此刻有人在看（新窗口被拦、标签页关了、换了台设备）。
	LastSeen time.Time `json:"-"`
	// openedFor 是「哪一来源被允许打开了这一页」：来源（会话所在电脑 / 凭据或应用编号）、
	// 目标电脑与端口。同来源在这一页关闭或到期前进入、检查、续期不再重复问跨电脑授权。
	// 只存在内存里，随隧道关闭 / 到期一起消失。
	openedFor debugOpenedFor `json:"-"`
}

// debugOpenedFor 记一次被放行打开的来源、电脑与端口。
type debugOpenedFor struct {
	Origin    string
	MachineID string
	Port      int
}

func (o debugOpenedFor) matches(origin, machineID string, port int) bool {
	return o.Origin != "" && o.Origin == origin && o.MachineID == machineID && o.Port == port
}

// tunnelMeta 是开隧道时随手登记的几样「给人看的」信息。
type tunnelMeta struct {
	Label string
	Title string
	Path  string
	Agent string
	// Focus / FocusKey 见 tunnelRecord。
	Focus    *wire.ReviewFocus
	FocusKey string
}

// expired 判定这条登记是否已过期。
func (r *tunnelRecord) expired(now time.Time) bool { return !now.Before(r.ExpiresAt) }

// tunnelStore 是隧道登记表。
//
// 它是**内存态**：隧道的字节流本来就绑在 daemon 那条长连上，relay 重启后连接与流都不在了，
// 把登记持久化只会留下一批指向空气的地址。到期与关闭都会连带把流收干净。
type tunnelStore struct {
	mu             sync.Mutex
	byID           map[string]*tunnelRecord
	tickets        map[string]tunnelTicket
	hmacKey        []byte
	ports          []tunnelPortSlot
	portsPerMember int
	// now 可在测试里替换，用于把「到期」这一维验成必然而不是靠等。
	now func() time.Time
}

type tunnelPortSlot struct {
	port  int
	id    string
	freed time.Time
}

func (s *tunnelStore) configurePorts(ports tunnelPortRange, perMember int) {
	s.portsPerMember = perMember
	for port := ports.first; port <= ports.last; port++ {
		s.ports = append(s.ports, tunnelPortSlot{port: port})
	}
}

func (s *tunnelStore) allocatePort(rec *tunnelRecord, now time.Time) error {
	memberPages := 0
	for _, current := range s.byID {
		if current.Owner == rec.Owner && !current.expired(now) {
			memberPages++
		}
	}
	if memberPages >= s.portsPerMember {
		return errTunnelMemberLimit
	}
	var selected *tunnelPortSlot
	for i := range s.ports {
		slot := &s.ports[i]
		if slot.id == "" && (selected == nil || slot.freed.Before(selected.freed)) {
			selected = slot
		}
	}
	if selected == nil {
		return errTunnelPortsExhausted
	}
	selected.id, rec.ExternalPort = rec.ID, selected.port
	return nil
}

func (s *tunnelStore) ByExternalPort(port int) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ports) == 0 || port < s.ports[0].port || port > s.ports[len(s.ports)-1].port {
		return nil, false
	}
	id := s.ports[port-s.ports[0].port].id
	rec := s.byID[id]
	if rec == nil || rec.expired(s.now()) {
		return nil, false
	}
	copy := *rec
	return &copy, true
}

func (s *tunnelStore) releasePort(rec *tunnelRecord) {
	if rec.ExternalPort != 0 {
		slot := &s.ports[rec.ExternalPort-s.ports[0].port]
		slot.id, slot.freed = "", s.now()
	}
}

func tunnelCookieNameFor(rec *tunnelRecord) string {
	if rec.ExternalPort != 0 {
		return tunnelCookieName + "_" + rec.ID
	}
	return tunnelCookieName
}

type tunnelTicket struct {
	tunnelID  string
	expiresAt time.Time
}

func newTunnelStore(hmacKey []byte) *tunnelStore {
	return &tunnelStore{
		byID:    map[string]*tunnelRecord{},
		tickets: map[string]tunnelTicket{},
		hmacKey: hmacKey,
		now:     time.Now,
	}
}

// validTunnelID 判断一个页面编号是否符合隧道编号格式（20 位小写十六进制）。
func validTunnelID(id string) bool {
	if len(id) != tunnelIDBytes*2 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// newTunnelID 生成一个不可猜的隧道 id（子域那一段）。只用 [0-9a-f]，恒为合法的 DNS 标签。
func newTunnelID() (string, error) {
	buf := make([]byte, tunnelIDBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("relay: 生成隧道标识失败：%w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Create 登记一条隧道并签发一次性进入票。
func (s *tunnelStore) Create(owner, machineID string, port uint16, meta tunnelMeta, ttl time.Duration) (*tunnelRecord, string, error) {
	id, err := newTunnelID()
	if err != nil {
		return nil, "", err
	}
	ticket, err := newTunnelTicket()
	if err != nil {
		return nil, "", err
	}

	now := s.now()
	rec := &tunnelRecord{
		ID: id, Owner: owner, MachineID: machineID, Port: port,
		Label: meta.Label, Title: meta.Title, Path: meta.Path, Agent: meta.Agent,
		Focus: meta.Focus, FocusKey: meta.FocusKey,
		CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ports) != 0 {
		if current := s.findLiveLocked(owner, machineID, port, now); current != nil {
			s.tickets[ticket] = tunnelTicket{tunnelID: current.ID, expiresAt: now.Add(tunnelTicketTTL)}
			copy := *current
			return &copy, ticket, nil
		}
		if err := s.allocatePort(rec, now); err != nil {
			return nil, "", err
		}
	}
	s.byID[id] = rec
	s.tickets[ticket] = tunnelTicket{tunnelID: id, expiresAt: now.Add(tunnelTicketTTL)}
	copy := *rec
	return &copy, ticket, nil
}

func newTunnelTicket() (string, error) {
	ticketBuf := make([]byte, 24)
	if _, err := rand.Read(ticketBuf); err != nil {
		return "", fmt.Errorf("relay: 生成进入票失败：%w", err)
	}
	return hex.EncodeToString(ticketBuf), nil
}

// IssueTicket 给一条**仍然有效**的隧道再签一张一次性进入票。
//
// cookie 是 host-only 且只在兑过票的那个浏览器里——换一台设备、换一个浏览器，地址栏里那个
// 地址就是「已失效」。所以「打开」永远走这里：谁是 owner 由 API 守门，这里只管签票。
func (s *tunnelStore) IssueTicket(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[id]
	if !ok || rec.expired(s.now()) {
		return "", false
	}
	ticket, err := newTunnelTicket()
	if err != nil {
		return "", false
	}
	s.tickets[ticket] = tunnelTicket{tunnelID: id, expiresAt: s.now().Add(tunnelTicketTTL)}
	return ticket, true
}

// Get 取一条**仍然有效**的隧道登记。已过期的当作不存在——地址失效之后不许再复活。
func (s *tunnelStore) Get(id string) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[id]
	if !ok || rec.expired(s.now()) {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

// ListByOwner 列出某人名下所有仍然有效的隧道，新的在前。
func (s *tunnelStore) ListByOwner(owner string) []tunnelRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]tunnelRecord, 0, len(s.byID))
	for _, rec := range s.byID {
		if rec.Owner == owner && !rec.expired(now) {
			out = append(out, *rec)
		}
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].CreatedAt.After(out[i].CreatedAt) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func (s *tunnelStore) ListAll() []tunnelRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []tunnelRecord{}
	for _, rec := range s.byID {
		if !rec.expired(s.now()) {
			out = append(out, *rec)
		}
	}
	return out
}

// FindLive 找某人在这台机器这个端口上**仍然有效**的那一条隧道（有多条时取最新的）。
//
// 同一个端口只该有一条调试页：agent 反复请求、用户反复点开，此前每次都新开一条，
// 列表里挂着同一个端口的好几条、各自计时，每一次还都打扰用户一下。
func (s *tunnelStore) FindLive(owner, machineID string, port uint16) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	best := s.findLiveLocked(owner, machineID, port, s.now())
	if best == nil {
		return nil, false
	}
	cp := *best
	return &cp, true
}

func (s *tunnelStore) findLiveLocked(owner, machineID string, port uint16, now time.Time) *tunnelRecord {
	var best *tunnelRecord
	for _, rec := range s.byID {
		if rec.Owner != owner || rec.MachineID != machineID || rec.Port != port || rec.expired(now) {
			continue
		}
		if best == nil || rec.CreatedAt.After(best.CreatedAt) {
			best = rec
		}
	}
	return best
}

// tunnelRefresh 是对一条已开着的隧道的就地更新：名称 / 页面换成最新一次请求的，有效期可顺延。
type tunnelRefresh struct {
	// Title / Agent 为空表示不改；Path 总是换成这一次的（空 = 根路径，这也是一种明确的意图）。
	Title string
	Path  string
	Agent string
	// SetPath 为 false 时不动 Path（用户手动续期只续期，不改页面）。
	SetPath bool
	// SetFocus 为 true 时把评审重点整份换成这一次的（nil = 这一次没有重点，旧的也要撤掉，免得串到别的申请）。
	SetFocus bool
	Focus    *wire.ReviewFocus
	FocusKey string
	// Renew > 0 时把到期时刻改成「此刻 + Renew」：从现在起重新算满，不是往上累加，免得越续越长。
	Renew time.Duration
}

// Refresh 就地更新一条仍然有效的隧道。已过期的不复活——地址失效之后不许再用。
func (s *tunnelStore) Refresh(id string, change tunnelRefresh) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[id]
	now := s.now()
	if !ok || rec.expired(now) {
		return nil, false
	}
	if change.Title != "" {
		rec.Title = change.Title
	}
	if change.Agent != "" {
		rec.Agent = change.Agent
	}
	if change.SetPath {
		rec.Path = change.Path
	}
	if change.SetFocus {
		rec.Focus, rec.FocusKey = change.Focus, change.FocusKey
	}
	if change.Renew > 0 {
		if next := now.Add(change.Renew); next.After(rec.ExpiresAt) {
			rec.ExpiresAt = next
		}
	}
	cp := *rec
	return &cp, true
}

// Close 关掉一条隧道并返回它的登记（用于审计与收流）。
func (s *tunnelStore) Close(id string) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[id]
	if !ok {
		return nil, false
	}
	delete(s.byID, id)
	s.releasePort(rec)
	for t, tk := range s.tickets {
		if tk.tunnelID == id {
			delete(s.tickets, t)
		}
	}
	cp := *rec
	return &cp, true
}

// CloseMachine 关掉某台机器名下的全部隧道（机器离线 / 被移除时）。
func (s *tunnelStore) CloseMachine(machineID string) []tunnelRecord {
	s.mu.Lock()
	var ids []string
	for id, rec := range s.byID {
		if rec.MachineID == machineID {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	out := make([]tunnelRecord, 0, len(ids))
	for _, id := range ids {
		if rec, ok := s.Close(id); ok {
			out = append(out, *rec)
		}
	}
	return out
}

// SweepExpired 摘掉所有已过期的隧道，返回它们的登记。到期自动关就落在这里。
func (s *tunnelStore) SweepExpired() []tunnelRecord {
	s.mu.Lock()
	now := s.now()
	var ids []string
	for id, rec := range s.byID {
		if rec.expired(now) {
			ids = append(ids, id)
		}
	}
	for t, tk := range s.tickets {
		if !now.Before(tk.expiresAt) {
			delete(s.tickets, t)
		}
	}
	s.mu.Unlock()

	out := make([]tunnelRecord, 0, len(ids))
	for _, id := range ids {
		if rec, ok := s.Close(id); ok {
			out = append(out, *rec)
		}
	}
	return out
}

// RedeemTicket 兑换一次性进入票。票用一次即作废——它会出现在 URL 里，不能重放。
func (s *tunnelStore) RedeemTicket(ticket string) (*tunnelRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, ok := s.tickets[ticket]
	if !ok {
		return nil, false
	}
	delete(s.tickets, ticket) // 一次性：无论后面成不成，这张票都不能再用
	now := s.now()
	if !now.Before(tk.expiresAt) {
		return nil, false
	}
	rec, ok := s.byID[tk.tunnelID]
	if !ok || rec.expired(now) {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

// IssueCookie 为一条隧道签一枚会话 cookie 值：`<expUnix>.<hmac>`。
//
// cookie 里**不放身份**：它是 host-only 的，绑在这一个子域上，能出示它就等于当初兑过那张票。
// 谁开的这条隧道记在服务端的登记里，审计取那一份。
func (s *tunnelStore) IssueCookie(rec *tunnelRecord) string {
	exp := rec.ExpiresAt.Unix()
	return fmt.Sprintf("%d.%s", exp, s.sign(rec.ID, exp))
}

// VerifyCookie 校验一枚 cookie 值是否为这条隧道签发且未过期。
func (s *tunnelStore) VerifyCookie(tunnelID, value string) bool {
	parts := strings.SplitN(value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	if s.now().After(time.Unix(exp, 0)) {
		return false
	}
	want := s.sign(tunnelID, exp)
	return subtle.ConstantTimeCompare([]byte(want), []byte(parts[1])) == 1
}

// CookieStale 判一枚**已经验过**的 cookie 是否落后于这条隧道现在的到期时刻。
//
// cookie 里签的是签发那一刻的到期时间。隧道续过期之后，浏览器手上那枚还是旧的，
// 到了旧时刻就会被当成过期踢出去——续期等于白续。落后了就在下一次访问时换一枚新的。
func (s *tunnelStore) CookieStale(value string, rec *tunnelRecord) bool {
	parts := strings.SplitN(value, ".", 2)
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	return err == nil && exp < rec.ExpiresAt.Unix()
}

func (s *tunnelStore) sign(tunnelID string, exp int64) string {
	mac := hmac.New(sha256.New, s.hmacKey)
	fmt.Fprintf(mac, "kite-debug-tunnel|%s|%d", tunnelID, exp)
	return hex.EncodeToString(mac.Sum(nil))
}

// tunnelIDFromHost 从 Host 头解出隧道 id。
//
// 只认**一级**子域 `kite-debug-<id>.<domain>`：通配证书 `*.debug.example.com` 只覆盖一层，
// 更深的层级（`<id>.kite-debug.debug.example.com`）会证书失配。
func tunnelIDFromHost(host, domain string) (string, bool) {
	if domain == "" {
		return "", false
	}
	if h, _, err := splitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	suffix := "." + strings.ToLower(domain)
	if !strings.HasSuffix(host, suffix) {
		return "", false
	}
	label := strings.TrimSuffix(host, suffix)
	if strings.Contains(label, ".") { // 更深的层级不认
		return "", false
	}
	id, ok := strings.CutPrefix(label, tunnelSubdomainPrefix)
	if !ok || id == "" {
		return "", false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", false
		}
	}
	return id, true
}

// splitHostPort 是 net.SplitHostPort 的容错版：没有端口时返回原样。
func splitHostPort(hostport string) (string, string, error) {
	if !strings.Contains(hostport, ":") {
		return hostport, "", nil
	}
	i := strings.LastIndex(hostport, ":")
	return hostport[:i], hostport[i+1:], nil
}

// SetOpenedFor 记下这条隧道是被哪一来源、哪台电脑、哪个端口放行打开的。
// 只有仍然有效的隧道能记；不复活已过期 / 已关闭的页面。
func (s *tunnelStore) SetOpenedFor(id, origin, machineID string, port int) bool {
	if origin == "" || machineID == "" || port <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[id]
	if !ok || rec.expired(s.now()) || rec.MachineID != machineID || int(rec.Port) != port {
		return false
	}
	rec.openedFor = debugOpenedFor{Origin: origin, MachineID: machineID, Port: port}
	return true
}

// Touch 记一次真实访问（代理请求 / 进入）。
func (s *tunnelStore) Touch(id string) {
	s.mu.Lock()
	if rec, ok := s.byID[id]; ok {
		rec.LastSeen = s.now()
	}
	s.mu.Unlock()
}
