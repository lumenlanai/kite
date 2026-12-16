package convproj

// OpenCode 2.x: public event stream + public standalone session export. No
// private database, screen-derived content, or persistent event journal.
import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

const VendorOpenCode = "opencode"

var openCodeVersion2RE = regexp.MustCompile(`(?:^|\s)v?2\.[0-9]+\.[0-9]+(?:$|[-+\s])`)

func openCodeVersion2(version string) bool { return openCodeVersion2RE.MatchString(version) }

// openCodeMajorRE 与 openCodeVersion2RE 同一套写法，只是把主版本号取出来。
var openCodeMajorRE = regexp.MustCompile(`(?:^|\s)v?([0-9]+)\.[0-9]+\.[0-9]+(?:$|[-+\s])`)

// OpenCodeMajor 取 OpenCode 版本串的主版本号；读不出来回 0（1.x 回 version_unsupported，读不到仍是 unsupported_kind）。
func OpenCodeMajor(version string) int {
	m := openCodeMajorRE.FindStringSubmatch(version)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

type ocTime struct {
	Created   int64 `json:"created"`
	Ran       int64 `json:"ran"`
	Completed int64 `json:"completed"`
}
type ocContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type ocError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
type ocTool struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Time  ocTime `json:"time"`
	State struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Content  []ocContent     `json:"content"`
		Error    ocError         `json:"error"`
		Metadata struct {
			Answers [][]string `json:"answers"`
			Exit    *int       `json:"exit"`
		} `json:"metadata"`
	} `json:"state"`
}
type opencodeImpl struct {
	native      string
	user        string
	tools       map[string]*ocTool
	texts       map[string]string
	textDone    map[string]bool
	textAt      map[string]int64
	permissions map[string]string
	forms       map[string]string
}

func newOpenCodeImpl() *opencodeImpl {
	return &opencodeImpl{tools: map[string]*ocTool{}, texts: map[string]string{}, textDone: map[string]bool{}, textAt: map[string]int64{}, permissions: map[string]string{}, forms: map[string]string{}}
}
func (o *opencodeImpl) feed(p *Projection, line []byte, _, _ int64) {
	var ev struct {
		At   int64           `json:"at"`
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
		return
	}
	o.event(p, ev.Type, ev.Data, ev.At)
}
func (o *opencodeImpl) tool(id string) *ocTool {
	if o.tools[id] == nil {
		o.tools[id] = &ocTool{ID: id}
	}
	return o.tools[id]
}
func (o *opencodeImpl) userMessage(p *Projection, id, text string, at int64) {
	if p.st.get(p.id(id)) != nil {
		return
	}
	if p.turnOpen {
		p.endTurnLocked(wire.ConvTurnInterrupted, o.user, at, 0)
	}
	o.user = id
	p.beginTurn("oc:turn:"+id, at)
	p.emitUser(p.id(id), text, 0, at, 0, false)
}
func ocText(content []ocContent) string {
	var b strings.Builder
	for _, c := range content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}
func ocKind(name string) string {
	switch strings.ToLower(name) {
	case "read":
		return wire.ConvActionRead
	case "edit", "apply_patch":
		return wire.ConvActionEdit
	case "write":
		return wire.ConvActionWrite
	case "bash", "shell":
		return wire.ConvActionCommand
	case "grep", "glob":
		return wire.ConvActionSearch
	case "webfetch", "websearch":
		return wire.ConvActionWeb
	case "task":
		return wire.ConvActionAgent
	}
	return wire.ConvActionOther
}
func (o *opencodeImpl) action(p *Projection, t *ocTool) {
	if t.Name == "question" {
		o.exportQuestion(p, t)
		return
	}
	state := wire.ConvActionRunning
	switch t.State.Status {
	case "completed":
		state = wire.ConvActionDone
	case "error":
		state = wire.ConvActionFailed
	}
	id := p.id(t.ID)
	if cur := p.st.get(id); cur != nil && cur.State != wire.ConvActionRunning && state == wire.ConvActionRunning {
		return
	}
	var in struct {
		Path     string `json:"path"`
		FilePath string `json:"filePath"`
		Command  string `json:"command"`
		Pattern  string `json:"pattern"`
	}
	_ = json.Unmarshal(t.State.Input, &in)
	if in.Path == "" {
		in.Path = in.FilePath
	}
	summary := &wire.ConvActionSummary{Command: p.cut(in.Command, maxCommand), Path: p.cut(in.Path, maxCommand), Pattern: p.cut(in.Pattern, maxCommand)}
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindAction, At: t.Time.Created, StartedAt: t.Time.Ran, EndedAt: t.Time.Completed, State: state, Tool: t.Name, ActionKind: ocKind(t.Name), Summary: summary}
	if state != wire.ConvActionRunning {
		preview := ocText(t.State.Content)
		if t.State.Error.Message != "" {
			preview = t.State.Error.Message
		}
		it.Result = &wire.ConvActionResult{Preview: p.cut(preview, maxItemText), IsError: state == wire.ConvActionFailed, ExitCode: t.State.Metadata.Exit}
		if p.opt.BodySink != nil && it.ActionKind != wire.ConvActionImage {
			it.Result.Ref = p.bodyRef(preview, maxPreview)
			it.Result.Preview = p.resultPreview(preview)
			it.Result.Bytes = int64(len(preview))
		}
		if state == wire.ConvActionDone && (it.ActionKind == wire.ConvActionEdit || it.ActionKind == wire.ConvActionWrite) && in.Path != "" {
			it.Changes = []wire.ConvChange{{Path: in.Path, Op: wire.ConvChangeModify}}
		}
	}
	if cur := p.st.get(id); cur != nil {
		it.Turn = cur.Turn
		p.st.put(it)
	} else {
		p.addItem(it)
	}
	p.trackAction(id, state == wire.ConvActionRunning)
}
func (o *opencodeImpl) text(p *Projection, msg, kind string, ordinal int, text string, at int64, done bool) {
	key := msg + ":" + kind + ":" + strconv.Itoa(ordinal)
	if o.textDone[key] && !done {
		return
	}
	if done {
		o.texts[key] = text
		o.textDone[key] = true
	} else {
		o.texts[key] += text
	}
	k := wire.ConvKindText
	if kind == "reasoning" {
		k = wire.ConvKindThinking
	}
	if started := o.textAt[key]; started > 0 {
		at = started
	}
	it := wire.ConvItem{ID: p.id(key), Kind: k, Text: p.cut(o.texts[key], maxItemText), At: at}
	if cur := p.st.get(it.ID); cur != nil {
		if cur.At > 0 {
			it.At = cur.At
		}
		it.Turn = cur.Turn
		p.st.put(it)
	} else {
		p.addItem(it)
	}
}
func (o *opencodeImpl) question(p *Projection, tool string, qs []wire.ConvQuestion, answers [][]string, at int64, request string) {
	id := p.id("oc:q:" + tool)
	cur := p.st.get(id)
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindWaiting, WaitKind: wire.ConvWaitQuestion, State: wire.ConvWaitOpen, MenuID: "oc:q:" + tool, Questions: qs, At: at}
	if len(answers) > 0 {
		it.State = wire.ConvWaitAnswered
		parts := []string{}
		for i, a := range answers {
			parts = append(parts, strings.Join(a, ", "))
			if i < len(it.Questions) {
				it.Questions[i] = decodeAnswers(it.Questions[i:i+1], map[string]string{it.Questions[i].Text: strings.Join(a, ", ")}, nil)[0]
			}
		}
		it.Answer = strings.Join(parts, "; ")
	}
	if cur != nil {
		it.At = cur.At
		if cur.State != wire.ConvWaitOpen && it.State == wire.ConvWaitOpen {
			return
		}
	}
	if request != "" && it.State == wire.ConvWaitOpen {
		it.Drive = &wire.ConvDrive{RequestID: request}
	}
	if cur != nil {
		it.Turn = cur.Turn
		p.st.put(it)
	} else {
		p.addItem(it)
	}
	if it.State == wire.ConvWaitOpen {
		p.openWaits[id] = struct{}{}
	} else {
		delete(p.openWaits, id)
	}
}
func (o *opencodeImpl) exportQuestion(p *Projection, t *ocTool) {
	var in struct {
		Questions []struct {
			Question string `json:"question"`
			Header   string `json:"header"`
			Multiple bool   `json:"multiple"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(t.State.Input, &in) != nil || len(in.Questions) == 0 {
		return
	}
	qs := []wire.ConvQuestion{}
	for _, q := range in.Questions {
		w := wire.ConvQuestion{Text: q.Question, Header: q.Header, Multi: q.Multiple, Free: true}
		for i, op := range q.Options {
			w.Options = append(w.Options, wire.ConvQuestionOption{Index: i, Label: op.Label, Hint: op.Description})
		}
		qs = append(qs, w)
	}
	o.question(p, t.ID, qs, t.State.Metadata.Answers, t.Time.Created, "")
}
func (o *opencodeImpl) event(p *Projection, typ string, raw json.RawMessage, at int64) {
	var d struct {
		SessionID          string          `json:"sessionID"`
		ID                 string          `json:"id"`
		InboxID            string          `json:"inboxID"`
		AssistantMessageID string          `json:"assistantMessageID"`
		Ordinal            int             `json:"ordinal"`
		Name               string          `json:"name"`
		Text               string          `json:"text"`
		Delta              string          `json:"delta"`
		Input              json.RawMessage `json:"input"`
		Content            []ocContent     `json:"content"`
		Error              ocError         `json:"error"`
		Reply              string          `json:"reply"`
		RequestID          string          `json:"requestID"`
		Reason             string          `json:"reason"`
		Source             struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"source"`
		Item struct {
			Type    string `json:"type"`
			Payload struct {
				Text string `json:"text"`
			} `json:"payload"`
		} `json:"item"`
		Metadata struct {
			Answers [][]string `json:"answers"`
			Exit    *int       `json:"exit"`
		} `json:"metadata"`
		Form struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
			Metadata  struct {
				Kind string `json:"kind"`
				Tool struct {
					ID string `json:"id"`
				} `json:"tool"`
			} `json:"metadata"`
			Fields []struct {
				Key         string `json:"key"`
				Title       string `json:"title"`
				Description string `json:"description"`
				Type        string `json:"type"`
				Custom      bool   `json:"custom"`
				Options     []struct {
					Value       string `json:"value"`
					Label       string `json:"label"`
					Description string `json:"description"`
				} `json:"options"`
			} `json:"fields"`
		} `json:"form"`
		Answer map[string]json.RawMessage `json:"answer"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return
	}
	sid := d.SessionID
	if sid == "" {
		sid = d.Form.SessionID
	}
	if sid != "" {
		if o.native == "" {
			o.native = sid
		}
		if sid != o.native {
			return
		}
	}
	switch typ {
	case "session.inbox.enqueued":
		if d.Item.Type == "user" {
			o.userMessage(p, d.InboxID, d.Item.Payload.Text, at)
		}
	case "session.tool.input.started":
		t := o.tool(d.ID)
		t.Name = d.Name
		t.Time.Created = at
	case "session.tool.input.ended":
		o.tool(d.ID).State.Input = json.RawMessage(d.Text)
	case "session.tool.called":
		t := o.tool(d.ID)
		if t.Time.Ran == 0 {
			t.Time.Ran = at
		}
		t.State.Input = d.Input
		t.State.Status = "running"
		o.action(p, t)
	case "session.tool.success", "session.tool.failed":
		t := o.tool(d.ID)
		t.State.Status = "completed"
		if typ == "session.tool.failed" {
			t.State.Status = "error"
		}
		t.State.Content, t.State.Error, t.State.Metadata.Answers = d.Content, d.Error, d.Metadata.Answers
		t.State.Metadata.Exit = d.Metadata.Exit
		t.Time.Completed = at
		o.action(p, t)
	case "session.reasoning.started", "session.text.started":
		kind := "text"
		if strings.Contains(typ, "reasoning") {
			kind = "reasoning"
		}
		o.textAt[d.AssistantMessageID+":"+kind+":"+strconv.Itoa(d.Ordinal)] = at
	case "session.reasoning.delta", "session.text.delta", "session.reasoning.ended", "session.text.ended":
		kind := "text"
		if strings.Contains(typ, "reasoning") {
			kind = "reasoning"
		}
		done := strings.HasSuffix(typ, "ended")
		text := d.Delta
		if done {
			text = d.Text
		}
		o.text(p, d.AssistantMessageID, kind, d.Ordinal, text, at, done)
	case "permission.asked":
		key := d.ID
		if d.Source.Type == "tool" {
			key = d.Source.ID
		}
		menu := "oc:p:" + key
		o.permissions[d.ID] = menu
		id := p.id(menu)
		if cur := p.st.get(id); cur != nil {
			return
		}
		it := wire.ConvItem{ID: id, Kind: wire.ConvKindWaiting, WaitKind: wire.ConvWaitApproval, State: wire.ConvWaitOpen, MenuID: menu, ActionID: p.id(d.Source.ID), At: at, Drive: &wire.ConvDrive{RequestID: d.ID}}
		if action := p.st.get(it.ActionID); action != nil {
			it.Turn = action.Turn
			p.st.put(it)
		} else {
			p.addItem(it)
		}
		p.openWaits[id] = struct{}{}
	case "permission.replied":
		id := p.id(o.permissions[d.RequestID])
		if cur := p.st.get(id); cur != nil {
			it := *cur
			it.State = wire.ConvWaitAnswered
			it.Answer = ""
			switch d.Reply {
			case "once":
				it.PermissionDecision = wire.DecisionAllowOnce
			case "always":
				it.PermissionDecision = wire.DecisionAllowAlways
			case "reject":
				it.PermissionDecision = wire.DecisionDenyOnce
				it.Answer = wire.ConvAnswerDenied
			}
			it.Drive = nil
			p.st.put(it)
			delete(p.openWaits, id)
		}
	case "form.created":
		if d.Form.Metadata.Kind != "question" {
			return
		}
		tool := d.Form.Metadata.Tool.ID
		if tool == "" {
			return
		}
		o.forms[d.Form.ID] = tool
		qs := []wire.ConvQuestion{}
		for _, q := range d.Form.Fields {
			w := wire.ConvQuestion{Text: q.Description, Header: q.Title, Free: q.Custom}
			for i, op := range q.Options {
				w.Options = append(w.Options, wire.ConvQuestionOption{Index: i, Label: op.Label, Hint: op.Description})
			}
			qs = append(qs, w)
		}
		o.question(p, tool, qs, nil, at, d.Form.ID)
	case "form.replied":
		tool := o.forms[d.ID]
		cur := p.st.get(p.id("oc:q:" + tool))
		if tool == "" || cur == nil {
			return
		}
		answers := [][]string{}
		for i := range cur.Questions {
			var a string
			var many []string
			v := d.Answer["q"+strconv.Itoa(i)]
			if json.Unmarshal(v, &a) == nil {
				many = []string{a}
			} else {
				_ = json.Unmarshal(v, &many)
			}
			answers = append(answers, many)
		}
		o.question(p, tool, cur.Questions, answers, at, "")
	case "session.execution.succeeded":
		p.endTurnLocked(wire.ConvTurnDone, o.user, at, 0)
	case "session.execution.interrupted":
		if d.Reason == "user" {
			p.endTurnLocked(wire.ConvTurnInterrupted, o.user, at, 0)
		}
	}
}

// ReplayOpenCodeExport applies the public export in native message order before
// accepting buffered live events. Stable tool/card IDs make repeated export safe.
func (p *Projection) ReplayOpenCodeExport(raw []byte) error {
	var doc struct {
		Info struct {
			ID string `json:"id"`
		} `json:"info"`
		Messages []struct {
			ID      string            `json:"id"`
			Type    string            `json:"type"`
			Text    string            `json:"text"`
			Outcome string            `json:"outcome"`
			Time    ocTime            `json:"time"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	p.mu.Lock()
	o, ok := p.impl.(*opencodeImpl)
	if !ok {
		p.mu.Unlock()
		return nil
	}
	p.replaying = true
	o.native = doc.Info.ID
	for _, m := range doc.Messages {
		switch m.Type {
		case "user":
			o.userMessage(p, m.ID, m.Text, m.Time.Created)
		case "assistant":
			ordinals := map[string]int{}
			for _, part := range m.Content {
				var head struct {
					Type string `json:"type"`
					Text string `json:"text"`
					Time ocTime `json:"time"`
				}
				if json.Unmarshal(part, &head) != nil {
					continue
				}
				if head.Type == "tool" {
					var t ocTool
					if json.Unmarshal(part, &t) == nil {
						o.tools[t.ID] = &t
						o.action(p, &t)
					}
				} else if head.Type == "text" || head.Type == "reasoning" {
					ordinal := ordinals[head.Type]
					ordinals[head.Type]++
					o.text(p, m.ID, head.Type, ordinal, head.Text, head.Time.Created, true)
				}
			}
		case "idle":
			state := wire.ConvTurnDone
			if m.Outcome == "interrupted" {
				state = wire.ConvTurnInterrupted
			}
			p.endTurnLocked(state, o.user, m.Time.Created, 0)
		}
	}
	p.replaying = false
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return nil
}
