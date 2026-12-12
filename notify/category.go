package notify

import "strings"

// TypeAnnouncement 是运营公告的通知类型。「系统公告」页签（category=system）只收它。
const TypeAnnouncement = "announcement"

// IsAnnouncementType 报告这个类型是不是运营公告（含迁移期的别名）。
func IsAnnouncementType(typ string) bool {
	return typ == TypeAnnouncement || typ == "system.announcement"
}

// CategoryForType 按通知类型给出它该进的分类。分类在写入端定死，读的时候不再过滤。
//
//   - 运营公告 → system（唯一能进 system 的类型）
//   - security.* / share.* 按前缀进安全 / 分享
//   - 注册表 TargetKinds 里登记过的会话类、机器类（含容器）、决策类、行动类、发布类、密钥类、委托类、创作类 → session
//   - 其余（含完全认不出的类型）→ other
func CategoryForType(typ string) Category {
	switch {
	case IsAnnouncementType(typ):
		return CategorySystem
	case strings.HasPrefix(typ, "security."), typ == "authz.pending":
		return CategorySecurity
	case strings.HasPrefix(typ, "share."):
		return CategoryShare
	}
	if kind, ok := TargetKinds[typ]; ok {
		switch kind {
		case "session", "decision", "action", "debugAsk", "machine", "machine.upgrade", "container", "release", "secret", "delegation", "create", "bot":
			return CategorySession
		case "share":
			return CategoryShare
		case "security":
			return CategorySecurity
		}
	}
	for _, prefix := range []string{"session.", "turn.", "agent.", "decision.", "debug.", "action.", "machine.", "release.", "secret.", "delegation."} {
		if strings.HasPrefix(typ, prefix) {
			return CategorySession
		}
	}
	return CategoryOther
}

// ResolveCategory 是所有写入口共用的分类裁决：
//   - 调用方没写分类、写了非法分类（含只供旧客户端查询的 legacy-system）→ 按类型归位；
//   - 调用方写了合法分类，原样用，**但 system 只给运营公告**：别的类型写 system 一律改写成 other。
func (r Rules) ResolveCategory(c Category, typ string) Category {
	if !r.ValidCategory(c) {
		c = r.CategoryForType(typ)
	}
	if c == CategorySystem && !IsAnnouncementType(typ) {
		return CategoryOther
	}
	return c
}
