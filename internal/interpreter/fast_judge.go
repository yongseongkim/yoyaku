package interpreter

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const fastJudgePromptVersion = "heuristic-fast-judge-v1"

var fastFillers = map[string]bool{
	// 한국어 추임새 단독
	"음": true, "어": true, "어어": true, "으음": true, "그": true,
	"저": true, "저기": true, "아": true, "에": true, "뭐": true, "잠깐": true,
	// 일본어 추임새 단독
	"ええと": true, "えーと": true, "えっと": true, "えー": true,
	"あの": true, "あのう": true, "あー": true, "うーん": true, "んー": true,
	"まあ": true, "その": true,
}

var fastCompleteAcks = map[string]bool{
	// 한국어 단독 인사·짧은 응대 (무음 700 ms 이상일 때만 적용)
	"네": true, "예": true, "네네": true,
	"알겠습니다": true, "알겠어요": true,
	"감사합니다": true, "고맙습니다": true,
	"안녕하세요": true, "여보세요": true,
	"잠시만요": true, "괜찮습니다": true, "괜찮아요": true,
	"부탁합니다": true, "부탁드립니다": true, "부탁드려요": true,
	// 일본어 단독 인사·짧은 응대
	"はい": true, "かしこまりました": true,
	"承知しました": true, "承知いたしました": true,
	"はい、承知しました": true, "はい、かしこまりました": true,
	"ありがとうございます": true, "ありがとうございました": true,
	"少々お待ちください": true, "少々お待ちくださいませ": true,
	"お待たせしました": true, "お待たせいたしました": true,
	"もしもし": true, "失礼いたします": true,
	"お願いします": true, "お願いいたします": true,
}

var fastIncompleteCorrections = []string{
	// 한국어 미완성 정정·부정 꼬리
	"아니라", "아니고", "말고", "아닌데", "않고", "못하고", "없고", "있고",
	// 일본어 미완성 정정·부정·동사 어간
	"ではなく", "ではなくて", "じゃなく", "じゃなくて",
	"してい", "できてい", "ありませ", "ございませ", "できませ", "なりませ", "いませ",
}

// 쉼표나 공백 뒤에 단독으로 붙는 짧은 정정 전환어("2명, 아니", "2名、いや")를 미완성 정정으로 잡는다.
var fastTrailingCorrectionCues = []string{
	"아니", "아뇨", "いや", "いえ",
}

func endsWithCorrectionCue(s string) bool {
	for _, cue := range fastTrailingCorrectionCues {
		if s == cue {
			return true
		}
		if strings.HasSuffix(s, cue) {
			prefix := s[:len(s)-len(cue)]
			if prefix == "" {
				return true
			}
			r, _ := utf8.DecodeLastRuneInString(prefix)
			if unicode.IsSpace(r) || strings.ContainsRune(",，、.。", r) {
				return true
			}
		}
	}
	return false
}

var fastIncompleteClauses = []string{
	// 한국어 미완성 조건·연결어미
	"없으면", "있으면", "하시면", "되면", "아니면", "이라면", "가능하면", "괜찮으면",
	"안 되면", "못 가면", "하려면", "하려고", "하고", "해서", "인데", "는데", "지만", "으니까", "니까", "거나",
	// 일본어 미완성 조건·연결어미
	"でしたら", "であれば", "なければ", "ないなら", "ですが", "けれど", "けれども", "けど", "ので", "まして", "ていて", "ながら",
}

var fastKoTrailingParticles = []string{
	"명으로", "분으로", "시에", "일에", "요일에", "에서는", "으로는",
	"인원은", "날짜는", "시간은", "예약은", "자리는", "이름은", "성함은", "알레르기는",
}

func endsWithTerminalPunct(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasSuffix(s, "...") || strings.HasSuffix(s, "…") {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return strings.ContainsRune(".!?。！？", r)
}

func stripTrailingPunct(s string) string {
	return strings.TrimRightFunc(strings.TrimSpace(s), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".,!?。、！？…~〜", r)
	})
}

func endsWithJaParticleAfterNoun(s string) bool {
	r, size := utf8.DecodeLastRuneInString(s)
	if !strings.ContainsRune("はがをにでへと", r) {
		return false
	}
	prev := s[:len(s)-size]
	if prev == "" {
		return false
	}
	pr, _ := utf8.DecodeLastRuneInString(prev)
	return unicode.IsDigit(pr) || unicode.In(pr, unicode.Han, unicode.Katakana)
}

// fastJudge는 LLM 판단을 부르기 전에 명백한 미완성 조각(W)과 고정 짧은 응대(R)를 결정론적으로 거른다.
// 애매한 문장이나 일반 종결어미는 건드리지 않고 기존 LLM 판단으로 넘긴다.
func fastJudge(in ChunkInput, quietMS, quietFor float64) (label, reason string, ok bool) {
	raw := strings.TrimSpace(in.Text)
	if raw == "" {
		return "", "", false
	}
	clean := stripTrailingPunct(raw)
	if clean == "" {
		return "W", "fast_filler", true
	}
	if fastFillers[clean] {
		return "W", "fast_filler", true
	}
	terminal := endsWithTerminalPunct(raw)
	if !terminal {
		if endsWithCorrectionCue(clean) {
			return "W", "fast_incomplete_correction", true
		}
		for _, suffix := range fastIncompleteCorrections {
			if strings.HasSuffix(clean, suffix) {
				return "W", "fast_incomplete_correction", true
			}
		}
		for _, suffix := range fastIncompleteClauses {
			if strings.HasSuffix(clean, suffix) {
				return "W", "fast_incomplete_clause", true
			}
		}
		// 직전 상대 발화가 없을 때만 명사+격조사 끝을 미완성 파편으로 보류한다.
		// 직전 질문이 있으면 "7시에"·"2名で"도 짧은 응답일 수 있어 LLM 판단에 맡긴다.
		if strings.TrimSpace(in.Previous) == "" {
			for _, suffix := range fastKoTrailingParticles {
				if strings.HasSuffix(clean, suffix) {
					return "W", "fast_trailing_particle", true
				}
			}
			if in.Language == "ja-JP" && endsWithJaParticleAfterNoun(clean) {
				return "W", "fast_trailing_particle", true
			}
		}
	}
	if quietFor <= 0 {
		quietFor = 700
	}
	if quietMS >= quietFor && fastCompleteAcks[clean] {
		return "R", "fast_ack", true
	}
	return "", "", false
}
