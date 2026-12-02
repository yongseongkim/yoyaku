package interpreter

import (
	"strings"
	"unicode"
)

// minCommaClauseRunes는 일본어 쉼표(、)에서 조기 TTS 송출을 허용하는 최소 실질 글자 수다.
// "2名、いえ、" 같은 짧은 조각을 쪼개지 않고, 자연스러운 절 단위 이상일 때만 먼저 합성한다.
const minCommaClauseRunes = 12

// clauseSplitter는 LLM 토큰 스트림을 1토큰 선행 확인(lookahead)으로 절·문장 단위로 나눈다.
// 문장 경계(。！？)나 긴 절 경계(、)에 도달한 뒤 다음 실질 문자가 이어질 때만 앞 절을 non-final로 즉시 내보내므로,
// 단문 발화는 불필요하게 쪼개지 않고 다문장·장문 발화만 첫 절 TTS를 앞당긴다.
type clauseSplitter struct {
	buf       strings.Builder
	readyText string
}

func isHardSentenceEnd(r rune) bool {
	return strings.ContainsRune("。！？!?\n", r)
}

func isSoftClauseEnd(r rune) bool {
	return r == '、' || r == ','
}

func isClosingOrPunct(r rune) bool {
	return strings.ContainsRune("。！？!?、,」』）】》\"'”’", r)
}

func countContentRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func (c *clauseSplitter) Push(delta string) []string {
	var emitted []string
	for _, r := range delta {
		if c.readyText != "" {
			if unicode.IsSpace(r) {
				continue
			}
			if isClosingOrPunct(r) {
				c.readyText += string(r)
				continue
			}
			emitted = append(emitted, c.readyText)
			c.readyText = ""
		}
		c.buf.WriteRune(r)
		if isHardSentenceEnd(r) && countContentRunes(c.buf.String()) >= 2 {
			c.readyText = strings.TrimSpace(c.buf.String())
			c.buf.Reset()
		} else if isSoftClauseEnd(r) && countContentRunes(c.buf.String()) >= minCommaClauseRunes {
			c.readyText = strings.TrimSpace(c.buf.String())
			c.buf.Reset()
		}
	}
	return emitted
}

func (c *clauseSplitter) Flush() []string {
	var emitted []string
	tail := strings.TrimSpace(c.buf.String())
	c.buf.Reset()
	if c.readyText != "" {
		if tail != "" && countContentRunes(tail) == 0 {
			emitted = append(emitted, c.readyText+tail)
			c.readyText = ""
			return emitted
		}
		emitted = append(emitted, c.readyText)
		c.readyText = ""
	}
	if tail != "" && countContentRunes(tail) > 0 {
		emitted = append(emitted, tail)
	}
	return emitted
}
