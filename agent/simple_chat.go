package agent

import "strings"

// IsSimpleChatInput 判断输入是否为无需任何工具的简单对话：
// 问候、致谢、确认、告别、身份/能力询问等。
//
// 这类输入若走完整 agent 循环，模型会拿到全部工具定义，弱模型
// 常先调 sys_inspect 之类巡检工具「了解一下环境」再回答，一句
// 你好要跑多轮深度思考。判定为简单对话时，loop 首步禁用工具
// 直答（见 loop.go），app 的自动反问评估也据此跳过评估模型调用。
//
// 判定刻意保守：只认整句命中白名单（去空白与尾部标点后），
// 带具体任务内容的句子（「你好，帮我看看电脑为什么卡」）不命中，
// 照常走工具与反问评估，宁可漏判不可误判。
func IsSimpleChatInput(input string) bool {
	return matchSimpleChat(input, simpleChatPhrases)
}

// IsDirectAnswerInput 是 IsSimpleChatInput 的严格子集：问候、致谢、
// 告别、身份/能力询问——无论上下文如何都不需要工具，loop 首步
// 禁用工具直答。确认类短句（好/ok/收到）不在此列：它可能是对
// 上一轮提议的放行（「要我执行吗」→「好」），禁工具会误杀执行。
func IsDirectAnswerInput(input string) bool {
	return matchSimpleChat(input, directAnswerPhrases)
}

func matchSimpleChat(input string, phrases map[string]bool) bool {
	s := strings.ToLower(strings.TrimSpace(input))
	// 去掉内部空白与尾部标点/语气符号：「你 好！」「hello~」与「你好」等价。
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '　' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(s, "。！!？?~～、，,.；;：:…·")
	if s == "" {
		// 纯标点（如「？」「...」）也是简单对话：直答澄清即可，不调工具。
		return strings.TrimSpace(input) != ""
	}
	_, ok := phrases[s]
	return ok
}

// directAnswerPhrases 可禁用工具直答的短句（见 IsDirectAnswerInput）。
var directAnswerPhrases = map[string]bool{
	// 问候
	"你好": true, "您好": true, "你好呀": true, "你好啊": true,
	"哈喽": true, "哈啰": true, "嗨": true, "hi": true, "hello": true,
	"hey": true, "早上好": true, "上午好": true, "下午好": true,
	"晚上好": true, "早安": true, "晚安": true, "在吗": true,
	"在不在": true, "有人吗": true,
	// 身份 / 能力询问（能力清单在系统提示里，直答即可）
	"你是谁": true, "你叫什么": true, "你叫什么名字": true,
	"你能做什么": true, "你会什么": true, "你有什么功能": true,
	"你能干什么": true, "介绍一下你自己": true,
	// 致谢 / 告别
	"谢谢": true, "谢谢你": true, "多谢": true, "感谢": true,
	"辛苦了": true, "没事": true, "没事了": true,
	"再见": true, "拜拜": true, "bye": true,
}

// simpleChatPhrases = 直答短句 + 确认类短句。确认类只用于跳过
// 自动反问评估（direct 发送后 agent 仍带工具执行，不误杀放行）。
var simpleChatPhrases = func() map[string]bool {
	m := make(map[string]bool, len(directAnswerPhrases)+12)
	for k := range directAnswerPhrases {
		m[k] = true
	}
	for _, k := range []string{
		"好的", "好", "好嘞", "ok", "okay", "嗯", "嗯嗯",
		"知道了", "明白了", "收到", "不用了", "算了",
	} {
		m[k] = true
	}
	return m
}()
