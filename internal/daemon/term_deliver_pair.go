package daemon

import (
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 记录配对（第 9 步）：解锁之后才做，锁内不等记录。
//
// 配对的两端：事务在提交（按回车）之前登记「这条要等记录里出现」，原生记录读取器读到第一条
// 文本和图片数都对得上的人类来源输入时回报 queued / paired。读取器那一端由会话装配时接上（pairer 与 pairNote）。

// pairExpectation 是一条待配对的送达：气泡里的文字与附件只从这里取，所以要在回车之前交齐。
type pairExpectation struct {
	ID          string
	Text        string // 用户原文，不含附件路径行
	Images      int    // 实际作为图片单独粘贴的张数
	Attachments []wire.ConvAttachment
	Sender      wire.ConvSender
	Since       time.Time // 记录里不早于它的才可能是这一条；空值取登记的时刻
}

// deliveryPairer 是原生记录读取器的登记入口。登记发生在回车之前，实现据此记下记录文件当时的偏移。
type deliveryPairer interface {
	Expect(e pairExpectation)
	ExpectInterject(e pairExpectation)
	Forget(id string)
}

// 记录读取器回报的进展。
const (
	pairQueued = "queued" // 智能体忙，这条进了它自己的排队（记录里出现 enqueue）
	pairPaired = "paired" // 记录里出现了对应的用户输入
	// pairWithdrawn：这条已从智能体的排队里撤回、在本地结案（claude_queue_withdraw.go），不必再等。
	pairWithdrawn = "withdrawn"
)

var (
	deliverPairTimeout = wire.DeliverPairTimeout
	// 配对超时之后仍然等迟到的记录，等多久为止。迟到的配对照样补上，状态改回「已送达」。
	deliverPairLate = time.Hour
)

type pairBook struct {
	mu   sync.Mutex
	ch   map[string]chan string
	seen atomic.Bool // 这个进程的记录里出现过云鸢送的话：程序已经在读输入
}

func (b *pairBook) register(id string) chan string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = map[string]chan string{}
	}
	c := make(chan string, 4)
	b.ch[id] = c
	return c
}

func (b *pairBook) get(id string) chan string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ch[id]
}

func (b *pairBook) drop(id string) {
	b.mu.Lock()
	delete(b.ch, id)
	b.mu.Unlock()
}

// recordsReadLatch 在进程退出后、记录读取器真正退出时关一次；零值可用。
type recordsReadLatch struct {
	init, done sync.Once
	ch         chan struct{}
}

func (l *recordsReadLatch) wait() <-chan struct{} {
	l.init.Do(func() { l.ch = make(chan struct{}) })
	return l.ch
}

func (l *recordsReadLatch) finish() {
	l.wait()
	l.done.Do(func() { close(l.ch) })
}

// finishRecords 在进程退出、面板收尾之后调：读取器已经退出（或本来就没有）就当场算读完；收尾没等到它的，
// 等它真正退出再算，调用方不等。迟到的内容只补进对话与送达配对，不再当成现场发生的上报：同一对话可能已经起了新进程。
func (s *ptySession) finishRecords(reader <-chan struct{}) {
	if reader != nil {
		select {
		case <-reader:
		default:
			if s.convProj != nil {
				s.convProj.Replaying(true)
			}
			go func() {
				<-reader
				s.convProcessExited() // 迟到的内容里没收尾的轮，同样记为已结束
				s.recordsRead.finish()
			}()
			return
		}
	}
	s.recordsRead.finish()
}

// finalRecordsLimit：对话停下后，最多等这么久让它收尾并读完记录。只有结论在等，关对话与切换权限都不等它。
const finalRecordsLimit = 12 * time.Second

// lastPairing 等停下的对话把记录读完，返回其间最后一次配对进展（空串：记录里没有这一条，或等到了上限）。
func (p *ProcSupervisor) lastPairing(ps *ptySession, ch <-chan string) (last string) {
	timer := time.NewTimer(finalRecordsLimit)
	defer timer.Stop()
	for {
		select {
		case last = <-ch:
			if last != pairQueued {
				return last
			}
		case <-ps.recordsRead.wait():
			for {
				select {
				case last = <-ch:
				default:
					return last
				}
			}
		case <-timer.C:
			return last
		case <-p.ctx.Done():
			return last
		}
	}
}

// pairExpect 在提交之前登记一条待配对的送达。pasted 是实际作为图片粘贴出去的张数，asFile 是想贴图、实际降成路径行的那几张。
func (s *ptySession) pairExpect(cmd wire.TermDeliver, spec attachmentSpec, pasted int, asFile []string) {
	s.pairs.register(cmd.DeliveryID)
	if s.pairer == nil {
		return
	}
	s.pairer.Expect(pairExpectation{
		ID: cmd.DeliveryID, Text: cmd.Text, Images: pasted,
		Attachments: convAttachmentsOf(cmd.Attachments, spec, asFile),
		Sender:      deliverySenderOf(cmd, s.initialClass),
	})
}

// pairForget 撤掉一条待配对：这条什么都没写进输入框，不该再等记录里出现它。
func (s *ptySession) pairForget(id string) {
	if s.pairer != nil {
		s.pairer.Forget(id)
	}
	s.pairs.drop(id)
}

// convAttachmentsOf 把送达的附件翻成对话里的附件：贴成图片的是 image，其余（含降级的图片）是路径行 as_file。
func convAttachmentsOf(atts []wire.DeliverAttachment, spec attachmentSpec, asFile []string) []wire.ConvAttachment {
	if len(atts) == 0 {
		return nil
	}
	downgraded := make(map[string]bool, len(asFile))
	for _, p := range asFile {
		downgraded[p] = true
	}
	images, _ := spec.split(atts)
	isImage := make(map[string]bool, len(images))
	for _, a := range images {
		isImage[a.Path] = !downgraded[a.Path]
	}
	out := make([]wire.ConvAttachment, 0, len(atts))
	for _, a := range atts {
		c := wire.ConvAttachment{Kind: "file", Path: a.Path, Name: a.Name, Mime: a.Mime, Size: a.Size, DeliveredAs: "as_file"}
		if isImage[a.Path] {
			c.Kind, c.DeliveredAs = "image", "image"
		}
		out = append(out, c)
	}
	return out
}

// convSenderOf：网页发的是用户本人；成员动静摘要与行动续接是云鸢自己送来的话（带类别）；其余来源（智能体）按会话发出。
// 云鸢送的话按送达来源认，不看正文开头——正文怎么写、哪天改措辞都不影响它被认出来。
func convSenderOf(source string) wire.ConvSender {
	switch source {
	case "web", wire.DeliverSourceAskReply:
		// 提问卡上的作答是用户本人答的，代发成消息也记在用户名下。
		return wire.ConvSender{Kind: wire.ConvSenderUser}
	case memberNoticeSource:
		return wire.ConvSender{Kind: wire.ConvSenderSystem, Class: wire.ConvClassNotice}
	case resumeTextSource:
		return wire.ConvSender{Kind: wire.ConvSenderSystem, Class: wire.ConvClassResume}
	}
	return wire.ConvSender{Kind: wire.ConvSenderSession}
}

// deliverySenderOf：一条送达在对话里记谁发的。首条是云鸢送入的开场（交接 / 派活 / 续接）时按它的类别认，
// 其余按送达来源。终端类对话与 ACP 对话共用这一处。
func deliverySenderOf(cmd wire.TermDeliver, initialClass string) wire.ConvSender {
	if cmd.Initial && isKiteInitialClass(initialClass) {
		return wire.ConvSender{Kind: wire.ConvSenderSystem, Class: initialClass}
	}
	return convSenderOf(cmd.Source)
}

// pairNote 由原生记录读取器调用：非阻塞，通道满了就丢最旧之外的（queued 之后一定还有 paired）。
func (s *ptySession) pairNote(id, kind string) {
	if kind == pairPaired {
		s.pairs.seen.Store(true)
	}
	if c := s.pairs.get(id); c != nil {
		select {
		case c <- kind:
		default:
		}
	}
}

// settleDelivery 把异步到的结果写回送达账本（同一编号，不新增条目）。
func (p *ProcSupervisor) settleDelivery(ps *ptySession, id, outcome, reason string) bool {
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	dir := p.deliveryDir(ps.sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		return false
	}
	if !ledger.advance(id, outcome, reason, p.deliveryTime(), outcome == wire.DeliverDelivered) {
		return false
	}
	return saveDeliveryLedger(dir, ledger) == nil
}

func (p *ProcSupervisor) emitDeliveryResult(res wire.TermDelivered) {
	if f, err := wire.NewFrame(wire.TypeTermDelivered, res); err == nil {
		p.emit(f)
	}
}

// watchDeliveryPair 在后台等配对：15 秒内没等到就标 not_confirmed（不重发），之后迟到的配对仍然补成已送达。
// outcome / reason 是事务已经给出的结果：not_confirmed 直接进入迟到等待；delivered/queued（屏幕上已见排队）
// 不会再被标成没确认，只等记录里真出现用户输入时补成已送达。
func (p *ProcSupervisor) watchDeliveryPair(ps *ptySession, cmd wire.TermDeliver, gen, outcome, reason string) {
	unconfirmed := outcome == wire.DeliverNotConfirmed
	alreadyQueued := outcome == wire.DeliverDelivered && reason == "queued"
	ch := ps.pairs.get(cmd.DeliveryID)
	if ch == nil {
		return // 没走到提交这一步，没有什么可等的
	}
	pairWindow, lateWindow := deliverPairTimeout, deliverPairLate
	go func() {
		defer ps.pairs.drop(cmd.DeliveryID)
		res := wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: gen}
		settle := func(outcome, reason string) {
			if !p.settleDelivery(ps, cmd.DeliveryID, outcome, reason) {
				return
			}
			logDeliveryStep(p.log, "配对结果", cmd.SessionID, cmd.DeliveryID, zap.String("outcome", outcome), zap.String("reason", reason))
			res.Outcome, res.Reason = outcome, reason
			p.emitDeliveryResult(res)
		}
		timer := time.NewTimer(pairWindow)
		defer timer.Stop()
		late := unconfirmed
		queued := alreadyQueued
		if unconfirmed {
			timer.Reset(lateWindow)
		}
		for {
			select {
			case kind := <-ch:
				if kind == pairWithdrawn {
					return
				}
				if kind == pairPaired {
					settle(wire.DeliverDelivered, "")
					return
				}
				queued = true
				settle(wire.DeliverDelivered, "queued")
			case <-timer.C:
				if late {
					if ps.pairer != nil {
						ps.pairer.Forget(cmd.DeliveryID)
					}
					return
				}
				late = true
				timer.Reset(lateWindow)
				if !queued {
					settle(wire.DeliverNotConfirmed, "pair_timeout")
				}
			case <-p.ctx.Done():
				return
			}
		}
	}()
}
