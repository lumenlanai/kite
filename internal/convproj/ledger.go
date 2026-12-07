package convproj

import "github.com/lumenlanai/kite/wire"

// PairRecord 是一次配对的结果：云鸢送出的哪条消息（送达编号）对上了记录里的哪一条用户输入（条目编号）。
// 记录文件里只有「有人输入了这段文字」，看不出是用户本人、别的会话还是云鸢自己的提醒送的，
// 这一层关系只在配对那一刻知道——不落盘的话，daemon 重启 / 升级或整体重建重放之后，历史上的提醒会变回用户气泡。
type PairRecord struct {
	ItemID      string                `json:"itemId"`
	DeliveryID  string                `json:"deliveryId"`
	Text        string                `json:"text"`
	Norm        string                `json:"norm"`   // 记录里那条输入的规范化文本：重放时核对，对不上（记录被改写、回滚）就不套回
	Images      int                   `json:"images"` // 同上
	Attachments []wire.ConvAttachment `json:"attachments,omitempty"`
	Sender      wire.ConvSender       `json:"sender"`
}

// Ledger 是配对结果的持久化。实现自己保证同一个 ItemID 只落一份；读不到、写不进都不影响投影（回到只在内存里认）。
type Ledger interface {
	Load() []PairRecord
	Save(PairRecord)
}

// restoredPair 重放时给这条用户输入套回云鸢送达时的身份：文字与附件取送达时的、来源记云鸢、发送者原样。
func (p *Projection) restoredPair(id, text string, images int) (PairRecord, bool) {
	r, ok := p.restored[id]
	if !ok || r.Norm != NormalizeUserText(text) || r.Images != images {
		return PairRecord{}, false
	}
	return r, true
}
