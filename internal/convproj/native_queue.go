package convproj

// NativeQueued 返回智能体自己的输入排队里还有几句（目前只有 Claude 的记录写这项，其余恒为 0）。
// 2026-11-04 本机 600 余个 Claude 会话核对：按 enqueue / dequeue / remove / popAll 累计从不为负。
func (p *Projection) NativeQueued() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nativeQueued
}

// TakePopped 取走记录里新读到的「撤回输入框」各句（Claude 的 popAll，一句一条，按先后），取完清空。
func (p *Projection) TakePopped() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.popped
	p.popped = nil
	return out
}
