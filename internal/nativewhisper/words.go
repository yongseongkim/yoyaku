package nativewhisper

import (
	"math"
	"strings"
	"unicode/utf8"

	"yoyaku/internal/interpreter"
)

// tokenPiece는 whisper.cpp에서 꺼낸 토큰 텍스트와 10 ms 단위 시작·끝 시각이다.
type tokenPiece struct {
	text   string
	t0, t1 int64
}

// assembleSegmentWords는 UTF-8 바이트가 여러 토큰에 걸쳐 나뉘거나 일부 토큰의 끝 시각이 0일 때도
// 원문 글자를 잃지 않고 단어 타임스탬프 목록으로 묶는다.
func assembleSegmentWords(segment string, segStart, segEnd, audioSec float64, tokens []tokenPiece) []interpreter.Word {
	segmentWords := []interpreter.Word{}
	pending := ""
	carry := ""
	hasCarryStart := false
	carryStart := segStart
	start := segStart
	for _, token := range tokens {
		if pending == "" && token.t0 >= 0 {
			start = float64(token.t0) / 100
		}
		pending += token.text
		if !utf8.ValidString(pending) {
			continue
		}
		tokenEnd := float64(token.t1) / 100
		if tokenEnd <= 0 {
			if len(segmentWords) > 0 {
				segmentWords[len(segmentWords)-1].Word += pending
			} else {
				if carry == "" {
					carryStart = start
					hasCarryStart = true
				}
				carry += pending
			}
			pending = ""
			continue
		}
		combined := carry + pending
		wordStart := start
		if hasCarryStart {
			wordStart = carryStart
		}
		carry = ""
		hasCarryStart = false
		if strings.TrimSpace(combined) != "" {
			segmentWords = append(segmentWords, interpreter.Word{
				Word:  combined,
				Start: math.Max(0, wordStart),
				End:   math.Min(audioSec, tokenEnd),
			})
		}
		pending = ""
	}
	tail := carry + pending
	if tail != "" && utf8.ValidString(tail) && len(segmentWords) > 0 {
		segmentWords[len(segmentWords)-1].Word += tail
	}
	if len(segmentWords) == 0 && strings.TrimSpace(segment) != "" && segEnd > 0 {
		segmentWords = append(segmentWords, interpreter.Word{
			Word:  segment,
			Start: math.Max(0, segStart),
			End:   math.Min(segEnd, audioSec),
		})
	}
	return segmentWords
}
