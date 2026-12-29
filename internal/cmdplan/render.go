package cmdplan

import (
	"regexp"
	"strings"
)

// safeWordPattern 是可以不加引号直接出现在规范命令文本里的参数形态。
var safeWordPattern = regexp.MustCompile(`^[A-Za-z0-9_./:=,@+%-]+$`)

// QuoteWord 把单个 argv 片段渲染成可再解析的 shell 字面量。
// 只使用单引号，不引入变量、替换或通配符语义。
func QuoteWord(word string) string {
	if word != "" && safeWordPattern.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// RenderProgram 把受控执行计划渲染成规范命令文本。
// 该文本由平台生成、可再次被 Analyze 得到同一计划，用于冻结
// ExecutionSpec.arguments 中的 command；不接受 Runtime 自报文本。
func RenderProgram(program Program) string {
	var lines []string
	for _, command := range program.Commands {
		var stages []string
		for _, stage := range command.Stages {
			words := make([]string, len(stage.Argv))
			for i, word := range stage.Argv {
				words[i] = QuoteWord(word)
			}
			stages = append(stages, strings.Join(words, " "))
		}
		line := strings.Join(stages, " | ")
		if len(lines) != 0 {
			switch command.Op {
			case OpAnd:
				lines[len(lines)-1] += " && " + line
				continue
			case OpOr:
				lines[len(lines)-1] += " || " + line
				continue
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, " ; ")
}
