package relay

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// 任务类别（「擅长做什么」「避免做什么」「这条路由管哪些任务」「这条工单是哪一类活」）是
// **用户自己写的词**，不是机器标识。
//
// 🔴 此前它和机器名 / 智能体名共用一套「ASCII 可见非空格」规则，于是用户填「架构设计」整份领队设置
// 直接被拒——中文用户写中文分类是最自然的做法，被规则挡住只能看到一个说不清原因的保存失败。
// 机器标识那套规则不放宽（它要参与路由键与跨系统比对），只有任务类别按下面的口径处理；
// 设置面与派发面共用这一把尺，避免「设置里存得进去、真派单时被硬拒」。

// normalizeTaskKind 规整一个任务类别：
// 去首尾空白 → Unicode NFC → ASCII 部分转小写 → 再做一次 NFC → 内部连续空白折叠为单个空格。
//
// 只小写 ASCII：其它文字体系的大小写映射会改变字形与含义（土耳其语 İ、希腊语 ς 等），不该由这里替用户决定。
//
// NFC 前后各做一次是必需的，**不是保险**：小写会打破 NFC 不变式，两个方向都会打破。
//   - "J"+U+030C（J 加组合抑扬符）没有合成形，NFC 后原样；小写成 "j"+U+030C 才可合成 U+01F0——
//     只在小写前规范一次，同一个词规范一次和两次得到的字节就不同。
//   - U+212A（开尔文记号）NFC 单例分解成 ASCII 大写 "K"——只在小写后规范一次，同样不幂等。
//
// 不幂等的规整会让路由与「擅长/避免」的比对静默错位，去重也识别不出两种写法其实是同一个词。
func normalizeTaskKind(value string) string {
	value = norm.NFC.String(strings.TrimSpace(value))
	value = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
	value = norm.NFC.String(value)
	return strings.Join(strings.Fields(value), " ")
}

// validTaskKind：非空、UTF-8 合法、≤64 字节、无控制字符、无不可见格式字符、不含逗号
// （逗号是界面上的分隔符，允许它进来会让「一个词」和「两个词」在输入框里无法区分）。
//
// 🔴 不可见格式字符（Cf：零宽 U+200B–U+200F、双向控制 U+202A–U+202E / U+2066–U+2069、
// U+FEFF、软连字符 U+00AD 等）必须和控制字符一起拒绝：
//   - 「架构<零宽空格>设计」与「架构设计」界面上一模一样却是两条不同类别，去重挡不住；
//   - 「<从右到左覆盖>部署上线」会让设置页那一行后续文字全部倒着渲染。
func validTaskKind(value string) bool {
	if value == "" || len(value) > maxOrchestratorPolicyListItemSize {
		return false
	}
	if !utf8.ValidString(value) || strings.ContainsRune(value, ',') {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// invalidTaskKindMessage 是派发侧拒绝任务类别时回给调用方的说明。
// 设置面走 reason/field（界面自己组织文案），派发面只有一句话可说，所以这里必须说清边界。
const invalidTaskKindMessage = "任务类别无效：不能为空或包含逗号、不可见字符，长度不超过 64 字节。"
