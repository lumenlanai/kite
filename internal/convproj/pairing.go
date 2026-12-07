package convproj

import (
	"sync"

	"github.com/lumenlanai/kite/wire"
)

// Delivery 是云鸢送出的一条用户消息（唯一真相）：气泡里的文字与附件只从这里取。
// Path / Offset 是 daemon 把消息写进终端那一刻，原生记录文件的路径与当前字节数；
// 配对只认这个偏移之后读到的人类来源输入。
type Delivery struct {
	ID          string
	Text        string
	Images      int // 作为图片单独粘贴的张数
	Attachments []wire.ConvAttachment
	Sender      wire.ConvSender
	Path        string
	Offset      int64
}

// PairEvent 是配对进展：queued = Claude 忙时先写了排队记录（已送达、排队中）；
// paired = 记录里出现了对应的那条用户输入（已读到）。
type PairEvent struct {
	DeliveryID string
	Kind       string // queued / paired
	ItemID     string
}

const (
	PairQueued = "queued"
	PairPaired = "paired"
)

// Pairing 登记待配对的送达。同一会话的送达由 daemon 单 worker 串行，
// 所以「偏移之后第一条规范化文本相等的输入」不会张冠李戴。
type Pairing struct {
	mu         sync.Mutex
	pending    []*Delivery
	interjects map[string]*Delivery // 只按钩子记录里的送达编号认领，不参与终端配对。
}

func NewPairing() *Pairing { return &Pairing{} }

// ExpectInterject 登记钩子插话的身份。同一编号只留第一份。
func (pr *Pairing) ExpectInterject(d Delivery) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.interjects == nil {
		pr.interjects = make(map[string]*Delivery)
	}
	if _, exists := pr.interjects[d.ID]; !exists {
		pr.interjects[d.ID] = &d
	}
}

func (pr *Pairing) claimInterject(id string) *Delivery {
	if pr == nil {
		return nil
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	d := pr.interjects[id]
	delete(pr.interjects, id)
	return d
}

// Expect 登记一条待配对的送达。同一编号重复登记只留一份。
func (pr *Pairing) Expect(d Delivery) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, p := range pr.pending {
		if p.ID == d.ID {
			return
		}
	}
	c := d
	pr.pending = append(pr.pending, &c)
}

// Forget 撤掉一条待配对（送达超时放弃、会话结束）。
func (pr *Pairing) Forget(id string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for i, p := range pr.pending {
		if p.ID == id {
			pr.pending = append(pr.pending[:i], pr.pending[i+1:]...)
			return
		}
	}
}

// Text 回一条还在等配对的送达的原文（不含附件路径行）。
func (pr *Pairing) Text(id string) (string, bool) {
	if pr == nil {
		return "", false
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, p := range pr.pending {
		if p.ID == id {
			return p.Text, true
		}
	}
	return "", false
}

// Pending 返回还没配上的送达数量（测试与送达前提用）。
func (pr *Pairing) Pending() int {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return len(pr.pending)
}

// match 找出 [path, off] 之后的这条输入对应的送达并把它从待配对里取走（按正文配对，
// 只给还在终端里送字的智能体用；codex 走 claim）。
// 登记时的文件与现在读的不是同一份时，偏移不可比，只看文本与图片数。
func (pr *Pairing) match(path string, off int64, text string, images int) *Delivery {
	if pr == nil {
		return nil
	}
	norm := NormalizeUserText(text)
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for i, p := range pr.pending {
		if p.Path == path && off < p.Offset {
			continue
		}
		if NormalizeUserText(p.Text) != norm || p.Images != images {
			continue
		}
		pr.pending = append(pr.pending[:i], pr.pending[i+1:]...)
		return p
	}
	return nil
}

// claim 按送达编号取走一条待配对（codex 把编号原样写进记录的 client_id）。没登记过的编号
// （用户在终端里自己打的那条，codex 也会给它一个编号）回 nil。
func (pr *Pairing) claim(id string) *Delivery {
	if pr == nil || id == "" {
		return nil
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for i, p := range pr.pending {
		if p.ID == id {
			pr.pending = append(pr.pending[:i], pr.pending[i+1:]...)
			return p
		}
	}
	return nil
}

// queued 是 Claude 忙时的 enqueue 记录：按规范化文本找最早的一条待配对，只返回编号、不取走。
func (pr *Pairing) queued(text string) string {
	if pr == nil {
		return ""
	}
	norm := NormalizeUserText(text)
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, p := range pr.pending {
		if NormalizeUserText(p.Text) == norm {
			return p.ID
		}
	}
	return ""
}
