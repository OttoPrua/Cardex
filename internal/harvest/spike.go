package harvest

import (
	"strings"
	"unicode"
)

type SpikeResult struct {
	Conclusion string
	Evidence   string
	Blocked    string
}

func ParseSpikeResult(raw string) SpikeResult {
	var result SpikeResult
	for _, section := range splitSections(strings.TrimPrefix(raw, "\uFEFF")) {
		if section.level != 2 {
			continue
		}
		body := strings.TrimSpace(section.body)
		switch section.name {
		case "结论":
			if spikeConcrete(body) {
				result.Conclusion = body
			}
		case "执行状态":
			switch strings.ToLower(strings.Trim(body, "`")) {
			case "environment_blocked", "capability_missing":
				result.Blocked = strings.ToLower(strings.Trim(body, "`"))
			}
		case "执行依据":
			var command, output string
			for _, line := range strings.Split(body, "\n") {
				label, value, ok := strings.Cut(strings.Replace(line, "：", ":", 1), ":")
				if !ok {
					continue
				}
				value = strings.Trim(strings.TrimSpace(value), "`")
				switch strings.Trim(strings.TrimSpace(label), "-* ") {
				case "命令":
					command = value
				case "输出":
					output = value
				}
			}
			if spikeConcrete(command) && spikeValuePresent(spikeEvidenceToken(output)) {
				result.Evidence = body
			}
		}
	}
	return result
}

func spikeConcrete(text string) bool {
	text = spikeEvidenceToken(text)
	switch text {
	case "通过", "验证通过", "成功", "pass", "passed":
		return false
	}
	return spikeValuePresent(text)
}

func spikeValuePresent(token string) bool {
	switch token {
	case "", "无", "暂无", "未运行", "未执行", "略", "none", "n/a", "todo", "待补":
		return false
	}
	return true
}

func spikeEvidenceToken(text string) string {
	return strings.ToLower(strings.TrimFunc(text, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	}))
}
